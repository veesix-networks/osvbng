// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The EVPN mirror of a VXLAN terminator (ADR 0091 point 3; design/
// vxlan.md "EVPN type-3"): zebra announces a VNI only from a kernel VXLAN
// device enslaved to a bridge, and installs the remote VTEPs it learns
// from the fabric's IMET routes on that device as flood entries (the
// all-zeros MAC with a destination: head-end replication, rfc8365 9).
// The dataplane's own tunnel is VPP's; the mirror forwards nothing
// (EVPN-9): dynamic VTEP learning off on the VXLAN device, MAC learning
// off on its bridge port, the bridge holding no other port, and IPv6 off
// on both, since a link-local address on either would send ND and MLD
// through the mirror to every remote the routing stack installs.
//
// The names derive from the VNI, one EVPN VNI per box (design/vxlan.md
// E2), so a restarted agent finds its mirrors by name.

const (
	evpnVxlanPrefix  = "evpn"
	evpnBridgePrefix = "evbr"
)

// EvpnMirrorNames is the VXLAN device and the bridge of a VNI's mirror:
// at most twelve bytes for a 24-bit VNI, inside IFNAMSIZ.
func EvpnMirrorNames(vni uint32) (vxlan, bridge string) {
	n := strconv.FormatUint(uint64(vni), 10)
	return evpnVxlanPrefix + n, evpnBridgePrefix + n
}

// evpnMirrorVNI is the VNI a mirror's VXLAN device name carries, false
// for any other device.
func evpnMirrorVNI(name string) (uint32, bool) {
	rest, ok := strings.CutPrefix(name, evpnVxlanPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(rest, 10, 32)
	if err != nil || n < 1 || n > 0xffffff || strconv.FormatUint(n, 10) != rest {
		return 0, false
	}
	return uint32(n), true
}

// EvpnMirror is what a VNI's mirror is made of: the VNI, the VTEP (the
// terminator's local address, which zebra puts in the IMET route as its
// originator and next hop, rfc8365 5.1.3, 9) and the UDP port.
type EvpnMirror struct {
	VNI   uint32
	Local netip.Addr
	Port  uint16
}

// mirrorLink is the netlink calls a mirror's steps make, which
// *netlink.Handle provides. Each needs CAP_NET_ADMIN, so the steps'
// decisions are proven against a recording fake and the kernel's side on
// the lab (tests/52), as takeFromStack's are.
type mirrorLink interface {
	LinkByName(name string) (netlink.Link, error)
	LinkAdd(link netlink.Link) error
	LinkDel(link netlink.Link) error
	LinkSetIP6AddrGenMode(link netlink.Link, mode int) error
	LinkSetMaster(link, master netlink.Link) error
	LinkSetLearning(link netlink.Link, mode bool) error
	LinkSetUp(link netlink.Link) error
}

// EnsureEvpnMirror makes a VNI's mirror exist as m says, each step a
// no-op when already done. A VXLAN device of the name whose VNI, local
// address, port or learning differ is replaced: zebra reads its
// attributes when it appears, and the replacement withdraws the old
// announcement and makes the new one.
func (k *Handle) EnsureEvpnMirror(m EvpnMirror) error {
	return ensureEvpnMirror(k.h, m)
}

func ensureEvpnMirror(h mirrorLink, m EvpnMirror) error {
	vxName, brName := EvpnMirrorNames(m.VNI)
	br, err := h.LinkByName(brName)
	var notFound netlink.LinkNotFoundError
	switch {
	case errors.As(err, &notFound):
		br = &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: brName}}
		if err := h.LinkAdd(br); err != nil {
			return fmt.Errorf("evpn mirror %s: add: %w", brName, err)
		}
	case err != nil:
		return fmt.Errorf("evpn mirror %s: %w", brName, err)
	case br.Type() != "bridge":
		return fmt.Errorf("evpn mirror %s: a %s device holds the name", brName, br.Type())
	}
	vx, err := h.LinkByName(vxName)
	switch {
	case errors.As(err, &notFound):
		vx = nil
	case err != nil:
		return fmt.Errorf("evpn mirror %s: %w", vxName, err)
	default:
		if !mirrorMatches(vx, m) {
			if err := h.LinkDel(vx); err != nil {
				return fmt.Errorf("evpn mirror %s: replace: %w", vxName, err)
			}
			vx = nil
		}
	}
	if vx == nil {
		vx = &netlink.Vxlan{
			LinkAttrs: netlink.LinkAttrs{Name: vxName},
			VxlanId:   int(m.VNI),
			SrcAddr:   net.IP(m.Local.AsSlice()),
			Port:      int(m.Port),
			// nolearning: the remotes are the routing stack's alone
			// (FRR evpn, "Dynamic VTEP learning should be disabled").
			Learning: false,
		}
		if err := h.LinkAdd(vx); err != nil {
			return fmt.Errorf("evpn mirror %s: add: %w", vxName, err)
		}
	}
	for _, l := range []netlink.Link{br, vx} {
		if err := h.LinkSetIP6AddrGenMode(l, addrGenModeNone); err != nil {
			return fmt.Errorf("evpn mirror %s: ipv6 off: %w", l.Attrs().Name, err)
		}
	}
	if vx.Attrs().MasterIndex == 0 || vx.Attrs().MasterIndex != br.Attrs().Index {
		if err := h.LinkSetMaster(vx, br); err != nil {
			return fmt.Errorf("evpn mirror %s: master %s: %w", vxName, brName, err)
		}
	}
	if err := h.LinkSetLearning(vx, false); err != nil {
		return fmt.Errorf("evpn mirror %s: bridge port learning off: %w", vxName, err)
	}
	for _, l := range []netlink.Link{br, vx} {
		if err := h.LinkSetUp(l); err != nil {
			return fmt.Errorf("evpn mirror %s: up: %w", l.Attrs().Name, err)
		}
	}
	return nil
}

// mirrorMatches says whether an existing device is the mirror m asks
// for: a VXLAN device of the VNI, the VTEP, the port and no learning.
func mirrorMatches(l netlink.Link, m EvpnMirror) bool {
	vx, ok := l.(*netlink.Vxlan)
	if !ok {
		return false
	}
	local, ok := netip.AddrFromSlice(vx.SrcAddr)
	return ok && local.Unmap() == m.Local.Unmap() && vx.VxlanId == int(m.VNI) && vx.Port == int(m.Port) && !vx.Learning
}

// DeleteEvpnMirror removes a VNI's mirror, which withdraws its
// announcement; an absent device is success.
func (k *Handle) DeleteEvpnMirror(vni uint32) error {
	return deleteEvpnMirror(k.h, vni)
}

func deleteEvpnMirror(h mirrorLink, vni uint32) error {
	vxName, brName := EvpnMirrorNames(vni)
	for _, name := range []string{vxName, brName} {
		l, err := h.LinkByName(name)
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("evpn mirror %s: %w", name, err)
		}
		if err := h.LinkDel(l); err != nil {
			return fmt.Errorf("evpn mirror %s: del: %w", name, err)
		}
	}
	return nil
}

// EvpnMirrorVNIs is the VNI of every mirror VXLAN device in the
// namespace, so a restarted agent removes the mirrors of VNIs it no
// longer holds.
func (k *Handle) EvpnMirrorVNIs() ([]uint32, error) {
	links, err := dump(k.h.LinkList)
	if err != nil {
		return nil, fmt.Errorf("evpn mirrors: %w", err)
	}
	var out []uint32
	for _, l := range links {
		if vni, ok := evpnMirrorVNI(l.Attrs().Name); ok && l.Type() == "vxlan" {
			out = append(out, vni)
		}
	}
	return out, nil
}

// FloodEvent is one remote VTEP of a mirror's VNI arriving or leaving:
// a flood entry the routing stack installed or removed.
type FloodEvent struct {
	VNI    uint32
	Remote netip.Addr
	Add    bool
}

// floodEvent reads a bridge FDB entry on the device named name as a
// remote VTEP of a mirror: the all-zeros MAC with a destination, which
// is how zebra installs head-end replication (rfc8365 9). A MAC entry
// (a type-2 route's), an entry on any other device or one with no
// destination is not one.
func floodEvent(n netlink.Neigh, name string, add bool) (FloodEvent, bool) {
	vni, ok := evpnMirrorVNI(name)
	if !ok || n.Family != unix.AF_BRIDGE || len(n.IP) == 0 {
		return FloodEvent{}, false
	}
	for _, b := range n.HardwareAddr {
		if b != 0 {
			return FloodEvent{}, false
		}
	}
	remote, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return FloodEvent{}, false
	}
	return FloodEvent{VNI: vni, Remote: remote.Unmap(), Add: add}, true
}

// WatchFloodEntries feeds the remote VTEPs of every mirror, the existing
// ones first and then each change, to fn until ctx ends; a dropped
// subscription is reopened as WatchRoutes does it, reset called before
// each listing so the consumer starts its sets over and listed after
// it, so the consumer can tell an empty set from one not read yet.
// Blocks; run it in a goroutine.
func (k *Handle) WatchFloodEntries(ctx context.Context, reset func(), fn func(FloodEvent), listed func()) {
	for ctx.Err() == nil {
		k.watchFloodOnce(ctx, reset, fn, listed)
		select {
		case <-ctx.Done():
		case <-time.After(WatchRetry):
		}
	}
}

func (k *Handle) watchFloodOnce(ctx context.Context, reset func(), fn func(FloodEvent), listed func()) {
	updates := make(chan netlink.NeighUpdate, 256)
	done := make(chan struct{})
	defer close(done)
	// Subscribe first, list second, for the reason WatchRoutes gives.
	// The bridge FDB's notifications are RTM_NEWNEIGH and RTM_DELNEIGH
	// of family AF_BRIDGE on the neighbour group.
	err := netlink.NeighSubscribeWithOptions(updates, done, netlink.NeighSubscribeOptions{Namespace: &k.ns})
	if err != nil {
		return
	}
	reset()
	// A device's name by its index, cached for this subscription: the
	// kernel numbers a namespace's devices upward and does not hand an
	// index out again until it wraps, so a cached name stays the
	// device's.
	names := map[int]string{}
	name := func(index int) string {
		if n, ok := names[index]; ok {
			return n
		}
		l, err := k.h.LinkByIndex(index)
		if err != nil {
			// A device that went away: its entries left with it.
			return ""
		}
		names[index] = l.Attrs().Name
		return names[index]
	}
	entries, err := dump(func() ([]netlink.Neigh, error) { return k.h.NeighList(0, unix.AF_BRIDGE) })
	if err != nil {
		return
	}
	for _, n := range entries {
		if ev, ok := floodEvent(n, name(n.LinkIndex), true); ok {
			fn(ev)
		}
	}
	listed()
	for {
		select {
		case <-ctx.Done():
			return
		case u, ok := <-updates:
			if !ok {
				return
			}
			if ev, ok := floodEvent(u.Neigh, name(u.LinkIndex), u.Type == unix.RTM_NEWNEIGH); ok {
				fn(ev)
			}
		}
	}
}
