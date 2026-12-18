// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// EVPN type-3 for the VXLAN terminators learned by EVPN (ADR 0091
// points 3 and 4 and its amendment of 2026-12-07; design/vxlan.md "EVPN
// type-3", "The UP"). zebra announces a VNI only from a kernel VXLAN
// device and installs the remotes it learns on that device, so the
// mirror is this driver's, not the dataplane's: a VPP UP and a non-VPP
// one need it alike, and a stack that is not FRR learns its own way.
// The driver keeps one mirror per VNI, renders the default instance's
// advertise-all-vni and the VNIs' RD and targets, and watches the flood
// entries; the agent picks the remote (the one-remote rule) and gives it
// to the dataplane.
//
// A UP with no such terminator does none of it: no device, no line in
// the configuration, and no netlink subscription, which starts at the
// first VNI.
//
// Resilience (rule 10): every member of the group keeps the mirror on
// the group's VTEP address and announces the IMET route from it, so the
// leaf has the VTEP from both and a switchover moves only the address's
// route; both learn the remote. An agent restart finds its mirrors by
// name and the watch's listing gives the remotes again; an FRR restart
// reinstalls the flood entries as its sessions come back.

// namespace is the dataplane namespace as the driver uses it, which
// *kernelnet.Handle provides.
type namespace interface {
	Vrfs() (map[string]uint32, error)
	EnsureEvpnMirror(kernelnet.EvpnMirror) error
	DeleteEvpnMirror(vni uint32) error
	EvpnMirrorVNIs() ([]uint32, error)
	// The subscriber routes (subroutes.go, ADR 0118).
	SubscriberRoutes() ([]kernelnet.SubscriberRoute, error)
	SetSubscriberRoute(kernelnet.SubscriberRoute) error
	DeleteSubscriberRoute(kernelnet.SubscriberRoute) error
}

// floodWatcher is the flood entries' feed, *kernelnet.Handle's.
type floodWatcher interface {
	WatchFloodEntries(ctx context.Context, reset func(), fn func(kernelnet.FloodEvent), listed func())
}

type evpnRuntime struct {
	// made is the mirror made in this agent life per VNI, the shape it
	// was made in; swept is true once the mirrors an earlier life left
	// were listed and those no VNI holds removed.
	made  map[uint32]kernelnet.EvpnMirror
	swept bool
	// flood is the remote VTEPs installed per VNI, as the watch reads
	// them; listed is true once the watch's listing of what is already
	// installed is done, before which an empty set means not read yet.
	flood  map[uint32]map[netip.Addr]bool
	listed bool
	// held is the last remote of each VNI whose flood entries all left
	// while graceful restart is on, kept until holdFor has passed or a
	// remote arrives (holdLast).
	held    map[uint32]heldRemote
	holdFor time.Duration
	// start closes at the first VNI: the watch waits for it.
	start     chan struct{}
	startOnce sync.Once
}

type heldRemote struct {
	remote netip.Addr
	until  time.Time
}

// grRestartTime is how long a remote is held: FRR's graceful-restart
// restart time, which the render leaves at FRR's default (bgpd's
// "configuredRestartTimer", 120 s), the time the routes are kept for.
const grRestartTime = 120 * time.Second

func newEvpnRuntime() evpnRuntime {
	return evpnRuntime{made: map[uint32]kernelnet.EvpnMirror{}, flood: map[uint32]map[netip.Addr]bool{},
		held: map[uint32]heldRemote{}, holdFor: grRestartTime, start: make(chan struct{})}
}

// Evpn is true: FRR announces the VNIs and learns the remotes when bgpd
// runs, and the agent reads bgpd from the protocols its Hello carries,
// so the two cannot disagree (a separate read here could time out where
// the Hello's succeeded, and the Hello would never be replaced).
func (d *Driver) Evpn() bool { return true }

func (d *Driver) SetEvpnVni(id string, vt *upv1.VxlanTerminator) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old, ok := d.st.evpn[id]; ok && proto.Equal(old, vt) {
		return
	}
	d.st.evpn[id] = proto.Clone(vt).(*upv1.VxlanTerminator)
	d.dirty = true
	d.evpn.startOnce.Do(func() { close(d.evpn.start) })
}

func (d *Driver) DeleteEvpnVni(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.st.evpn[id]; ok {
		delete(d.st.evpn, id)
		d.dirty = true
	}
}

// EvpnRemotes is the remotes installed on each terminator's mirror,
// sorted, its own VTEP left out: the group's other member announces the
// IMET route from the same address (EVPN-10), which is no remote. False
// until the watch has listed what is installed: an agent restarted under
// a running FRR acting on an empty set before then would take the
// remote off every tunnel for the moment the listing takes.
func (d *Driver) EvpnRemotes() (map[string][]netip.Addr, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string][]netip.Addr, len(d.st.evpn))
	for id, vt := range d.st.evpn {
		own, _ := netip.ParseAddr(vt.GetLocalAddress())
		var remotes []netip.Addr
		for r := range d.evpn.flood[vt.GetVni()] {
			if r != own.Unmap() {
				remotes = append(remotes, r)
			}
		}
		if h, ok := d.evpn.held[vt.GetVni()]; ok && len(remotes) == 0 && h.remote != own.Unmap() {
			remotes = append(remotes, h.remote)
		}
		slices.SortFunc(remotes, func(a, b netip.Addr) int { return a.Compare(b) })
		out[id] = remotes
	}
	return out, d.evpn.listed
}

// mirrorOf is a terminator's mirror: its VNI, its VTEP and its port, the
// IANA port when the entity carries none (rfc7348 5).
func mirrorOf(vt *upv1.VxlanTerminator) (kernelnet.EvpnMirror, error) {
	local, err := netip.ParseAddr(vt.GetLocalAddress())
	if err != nil {
		return kernelnet.EvpnMirror{}, fmt.Errorf("vxlan_terminator %s: local address %q: %w", vt.GetId(), vt.GetLocalAddress(), err)
	}
	port := vt.GetUdpPort()
	if port == 0 {
		port = 4789
	}
	return kernelnet.EvpnMirror{VNI: vt.GetVni(), Local: local.Unmap(), Port: uint16(port)}, nil
}

// syncMirrors brings the namespace's mirrors to the VNIs held: one made
// for each VNI new or reshaped in this life, one removed for each VNI
// gone, and, once a life, those an earlier one left that no VNI holds.
// True while the namespace is not open (before Run, in the tests), when
// nothing is done and the driver stays dirty. Called under d.mu.
func (d *Driver) syncMirrors() (bool, error) {
	if len(d.st.evpn) == 0 && len(d.evpn.made) == 0 && d.evpn.swept {
		return false, nil
	}
	if d.kn == nil {
		return len(d.st.evpn) > 0, nil
	}
	want := map[uint32]kernelnet.EvpnMirror{}
	for _, id := range sortedKeys(d.st.evpn) {
		m, err := mirrorOf(d.st.evpn[id])
		if err != nil {
			return false, err
		}
		want[m.VNI] = m
	}
	if !d.evpn.swept {
		held, err := d.kn.EvpnMirrorVNIs()
		if err != nil {
			return false, err
		}
		for _, vni := range held {
			if _, ok := want[vni]; !ok {
				if err := d.kn.DeleteEvpnMirror(vni); err != nil {
					return false, err
				}
				d.log.Info("evpn mirror of an earlier life removed", "vni", vni)
			}
		}
		d.evpn.swept = true
	}
	for vni := range d.evpn.made {
		if _, ok := want[vni]; !ok {
			if err := d.kn.DeleteEvpnMirror(vni); err != nil {
				return false, err
			}
			delete(d.evpn.made, vni)
			d.log.Info("evpn mirror removed", "vni", vni)
		}
	}
	for vni, m := range want {
		if have, ok := d.evpn.made[vni]; ok && have == m {
			continue
		}
		if err := d.kn.EnsureEvpnMirror(m); err != nil {
			return false, err
		}
		d.evpn.made[vni] = m
		d.log.Info("evpn mirror held", "vni", vni, "vtep", m.Local, "port", m.Port)
	}
	return false, nil
}

// watchFlood feeds the flood entries into the remotes from the first
// VNI on, until ctx ends.
func (d *Driver) watchFlood(ctx context.Context, w floodWatcher) {
	select {
	case <-ctx.Done():
		return
	case <-d.evpn.start:
	}
	w.WatchFloodEntries(ctx, d.resetFlood, d.onFlood, d.onListed)
}

// resetFlood starts the remotes over before a listing; the listing's
// own events call back with what is there. Until onListed, the remotes
// are not known (EvpnRemotes), so a resubscribe takes no remote away.
func (d *Driver) resetFlood() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.evpn.flood = map[uint32]map[netip.Addr]bool{}
	d.evpn.listed = false
}

// holdLast keeps a VNI's last remote after its flood entry left, while
// the default instance's BGP has graceful restart on (Brandon,
// 2026-12-07; ADR 0091's amendment point 5). zebra drops every flood
// entry bgpd installed the moment bgpd dies, where graceful restart
// keeps the routes (ADR 0038 point 11): without the hold a bgpd restart
// took the remote off every EVPN tunnel for the 10 to 20 s it took
// (tests/52, by hand). The hold ends when a remote arrives or after the
// restart time, the time the routes are kept for; a fabric withdrawal
// shows that much later, its traffic lost either way. With graceful
// restart off, a bgpd restart is a routing outage and nothing is held.
// Called under d.mu.
func (d *Driver) holdLast(vni uint32, remote netip.Addr) {
	if !d.st.evpnGracefulRestart() {
		return
	}
	until := time.Now().Add(d.evpn.holdFor)
	d.evpn.held[vni] = heldRemote{remote: remote, until: until}
	d.log.Info("evpn remote held for graceful restart", "vni", vni, "remote", remote, "until", until)
	time.AfterFunc(d.evpn.holdFor, func() {
		d.mu.Lock()
		h, ok := d.evpn.held[vni]
		expired := ok && h.until.Equal(until)
		if expired {
			delete(d.evpn.held, vni)
		}
		d.mu.Unlock()
		if expired {
			d.log.Info("evpn remote hold ended", "vni", vni, "remote", remote)
			d.changed()
		}
	})
}

// evpnGracefulRestart reports whether the EVPN underlay, the default
// instance's BGP, has graceful restart on.
func (s *state) evpnGracefulRestart() bool {
	for _, inst := range s.instances {
		if inst.GetVrfId() == "" && inst.GetBgp().GetGracefulRestart() {
			return true
		}
	}
	return false
}

// onListed is the end of a listing: the remotes are known, and the
// agent is called back to act on them.
func (d *Driver) onListed() {
	d.mu.Lock()
	d.evpn.listed = true
	d.mu.Unlock()
	d.changed()
}

// onFlood records one remote arriving or leaving and calls the agent
// back when that changed a VNI's set (EVPN-7), outside d.mu: the
// agent's answer reads EvpnRemotes.
func (d *Driver) onFlood(ev kernelnet.FloodEvent) {
	d.mu.Lock()
	set := d.evpn.flood[ev.VNI]
	changed := set[ev.Remote] != ev.Add
	if changed {
		if ev.Add {
			if set == nil {
				set = map[netip.Addr]bool{}
				d.evpn.flood[ev.VNI] = set
			}
			set[ev.Remote] = true
			delete(d.evpn.held, ev.VNI)
		} else {
			delete(set, ev.Remote)
			if len(set) == 0 {
				d.holdLast(ev.VNI, ev.Remote)
			}
		}
	}
	d.mu.Unlock()
	if changed {
		d.log.Info("evpn remote vtep", "vni", ev.VNI, "remote", ev.Remote, "installed", ev.Add)
		d.changed()
	}
}
