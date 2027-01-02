// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

// When a network instance is connected (ADR 0066 point 2, amending ADR
// 0038 point 8; research/switchover-readiness.md SWR-2, SWR-4, SWR-13;
// context/design/access-handover-and-srg.md "Readiness").
//
// A route from a dynamic protocol in the instance's table says a
// neighbor delivered something; it does not say the exchange is over.
// A member that booted had its first OSPF route a second before the
// core held its BGP paths on the smallest table there is, and a group
// moved onto it in that second lost its upstream. So an instance is
// connected when its table holds a dynamic route, as before, and each
// dynamic protocol the CP configured in it on this UP has at least one
// converged neighbor:
//
//   - OSPF and OSPFv3: a neighbor in Full.
//   - BGP: a neighbor Established that has sent its End-of-RIB marker
//     for an address family and been sent ours for the same one
//     (rfc4724 section 2: the marker says the initial routing update
//     is complete, recommended of every speaker, graceful restart or
//     not).
//
// "At least one" is TR-459 6.7.5.4's own reading (neighbors not Idle):
// one dead route reflector does not hold a member out. A BGP process
// with no neighbor of its own, a VRF fed by the default instance's VPN
// import (ADR 0057), has no neighbor to wait for; the dynamic route in
// its table is its evidence.
//
// FRR pushes none of this, so the driver reads vtysh's JSON: on a
// kernel route event while an instance is still waiting, and on the
// period the daemon watch already runs at, since a session that
// carried no route into the table leaves no kernel event when it
// drops. The read runs on its own goroutine, never on the agent's
// stream loop, and its answer is what InstanceStatuses reports until
// the next one. No ZAPI client and no BMP decoder (ADR 0038 point 8).

// A new dataplane life makes what the daemons say of a session older
// than it worth nothing. BGP rides TCP between loopbacks and outlives
// the dataplane it crossed: both ends show Established, markers and
// all, until a hold timer runs out, however long nothing has passed
// between them. Read in that window the instance looked connected, a
// group was moved onto the member, and the session was reset under it
// a second later (tests/03 "Switchover To The Returned Backup Carries
// Them": the core's 9 s hold expired 1.4 s after the member was back,
// both bgpd logs saying Hold Timer Expired, and the group bounced).
// So from DataplaneBack a neighbor is converged only once bgpd has
// read a message from it since: the peer's next KEEPALIVE at the
// latest, which is the operator's timer and the only evidence there
// is that the far end still holds the session. OSPF needs no such
// rule today: its interfaces go with the dataplane and its neighbors
// with them.

// DataplaneBack tells the stack a new dataplane life has begun: what
// was read of the neighbors before it is forgotten and they are read
// again.
func (d *Driver) DataplaneBack() {
	d.mu.Lock()
	d.dataplaneSince = time.Now()
	d.conv, d.convKnown = nil, false
	d.mu.Unlock()
	d.kick()
}

// A table that lost its last dynamic route makes what was read of its
// instance's neighbors before worth nothing, as a new dataplane life
// does. A zebra that is killed takes every route with it, and the one
// that follows puts FRR's own static routes back within a second,
// which the kernel marks above RTPROT_STATIC and the tracker counts:
// the table looked connected again on a blackhole, eight seconds before
// OSPF had a neighbor (10.1.3.0/24 at 07:42:20.39, the first OSPF route
// at 07:42:28.43, tests/13 on 2026-12-27). Until the neighbors are read
// again the instance says so, and that read runs at once (waiting).
const unreadSinceEmptied = "the routing protocols' neighbors have not been read since the table lost its last dynamic route"

// tableEmptied forgets what was read of the instance whose table it
// is, and of the VRFs the default instance feeds when it is the
// default instance's.
func (d *Driver) tableEmptied(table uint32) {
	tables := d.tables()
	want := d.dynamicProtocols()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.convKnown {
		return
	}
	// A copy: InstanceStatuses reads the map it took outside the lock.
	next := maps.Clone(d.conv)
	for vrf := range next {
		if tables[vrf] == table || (table == tables[""] && want[vrf].fed) {
			next[vrf] = unreadSinceEmptied
		}
	}
	d.conv = next
}

// A VRF fed by the default instance waits for the default instance.
// A BGP process with no neighbor of its own has its routes from the
// default instance's VPN sessions (ADR 0057), and the route in its
// table was taken as all the evidence there is. That held while a
// dataplane's death took the kernel's routes with it. Since the
// kernel's interfaces and routes outlive a dataplane (ADR 0120) the
// imported routes are still in the table when a failed relaunch has
// dropped every session they came over, and the member reported its
// group UP 3 ms after the restore while the default instance's OSPF
// was still coming back (design/dataplane-restart.md, "Found, not
// fixed"). The routes say what was learned; whether it can still be
// reached is the question the instance they came through answers. So
// such a VRF is connected when its table holds a dynamic route and
// the default instance's protocols have converged, by the default
// instance's own rules and with its reason. This is one rule for
// every protocol that feeds a VRF, not one a protocol: nothing here
// asks which of them is slow.

// waits is the dynamic protocols one VRF's connectivity waits for, and
// whether it is fed by the default instance's.
type waits struct{ ospf, ospf6, bgp, fed bool }

// dynamicProtocols is every routed VRF with what it waits for. A VRF
// with a process and nothing to wait for of its own (a BGP process
// without a neighbor) is present with no protocol set, and fed when
// the default instance has BGP neighbors to feed it from.
func (d *Driver) dynamicProtocols() map[string]waits {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]waits{}
	for _, o := range d.st.ospf {
		w := out[o.GetVrfId()]
		w.ospf = true
		out[o.GetVrfId()] = w
	}
	for _, o := range d.st.ospf6 {
		w := out[o.GetVrfId()]
		w.ospf6 = true
		out[o.GetVrfId()] = w
	}
	peered := map[string]bool{}
	for _, n := range d.st.neighbors {
		peered[n.GetInstanceId()] = true
	}
	for _, x := range d.st.instances {
		w := out[x.GetVrfId()]
		w.bgp = w.bgp || (x.GetBgp().GetAsn() != 0 && peered[x.GetId()])
		out[x.GetVrfId()] = w
	}
	if out[""].bgp {
		for _, x := range d.st.instances {
			if x.GetVrfId() != "" && x.GetBgp().GetAsn() != 0 && !peered[x.GetId()] {
				w := out[x.GetVrfId()]
				w.fed = true
				out[x.GetVrfId()] = w
			}
		}
	}
	return out
}

// kick asks the convergence watcher for a read; never blocks, and one
// pending request covers every event that arrives before it runs.
func (d *Driver) kick() {
	select {
	case d.convKick <- struct{}{}:
	default:
	}
}

// waiting reports whether a read could still change an instance to
// connected: nothing read yet, or an instance with a reason.
func (d *Driver) waiting() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.convKnown {
		return true
	}
	for _, reason := range d.conv {
		if reason != "" {
			return true
		}
	}
	return false
}

// watchConvergence runs one read per request until ctx ends and tells
// the agent when an instance's status moved.
//
// Every request is read at once, whether an instance is still waiting
// to connect or all have converged: the read that follows a route's
// withdrawal is what tells the CP a member lost its neighbor (ADR 0142,
// which takes the one second between a converged driver's reads out of
// ADR 0067 point 6; rule 15). The requests that arrive while a read
// runs are one request (kick), so the churn of a full table costs one
// read after another and never a vtysh per route.
func (d *Driver) watchConvergence(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.convKick:
		}
		d.readConvergence()
		d.reportIfChanged()
	}
}

// readConvergence asks each waited-for protocol of each routed VRF for
// its neighbors and stores the answer. A vtysh run that fails without
// saying why (a loaded box, a timeout) is not an answer: the last one
// stands, as checkDaemons holds its set, so a timeout never flaps a
// group's readiness.
//
// A run that fails because the daemon is not running is an answer: the
// daemon's neighbors are gone. It was taken for no answer too, and the
// read from before the daemon died stood. A member whose zebra was
// killed read its ospfd in the milliseconds it was gone, and a second
// later, with a dynamic route back in its table and that read still
// saying converged, reported its group UP for 26 ms: the CP moved the
// group onto it as the operator had just asked, the next read found no
// neighbor, and the CP moved the group away again and left it there
// (osvbng #830, tests/13 in 1.2.0's release cycle).
func (d *Driver) readConvergence() {
	want := d.dynamicProtocols()
	d.mu.Lock()
	d.bgpAwaited = false
	d.mu.Unlock()
	got := make(map[string]string, len(want))
	for _, vrf := range sortedKeys(want) {
		reason, ok := d.vrfConvergence(vrf, want[vrf])
		if !ok {
			return
		}
		got[vrf] = reason
	}
	// A fed VRF with nothing of its own to wait for takes the default
	// instance's reason, named as the default instance's.
	for vrf, w := range want {
		if w.fed && got[vrf] == "" && got[""] != "" {
			got[vrf] = "fed by the default instance, where " + got[""]
		}
	}
	d.mu.Lock()
	d.conv, d.convKnown = got, true
	if !d.bgpRestartUntil.IsZero() && !d.bgpAwaited {
		d.bgpRestartUntil = time.Time{}
		d.log.Info("bgp converged after the restart, hold ended")
	}
	d.mu.Unlock()
}

// vrfConvergence is why one VRF's protocols have not converged, empty
// when they have; false when a show could not be run.
func (d *Driver) vrfConvergence(vrf string, w waits) (string, bool) {
	// FRR's name for the VRF, which its shows take and key their
	// answers by.
	d.mu.Lock()
	name := d.st.dev(vrf)
	d.mu.Unlock()
	in := ""
	if vrf != "" {
		if name == "" {
			// No device, so no name to ask FRR by and nothing running
			// in it (state.dev).
			return "its vrf device is not present", true
		}
		in = " vrf " + name
	}
	var reasons []string
	check := func(waited bool, daemon, cmd string, converged func(string) bool, reason string) bool {
		if !waited {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := d.run(ctx, d.cfg.Vtysh, "-c", cmd)
		if err != nil {
			d.log.Warn("routing neighbors not read", "command", cmd, "err", err, "output", lastLines(out))
			if !strings.Contains(out, daemon+" is not running") {
				return false
			}
			// vtysh's own word that the daemon is gone is an answer:
			// its neighbors went with it. bgpd's is held where its
			// forwarding was preserved (below).
			if daemon == "bgpd" {
				d.mu.Lock()
				if d.bgpRestartUntil.IsZero() {
					d.bgpdGoneLocked()
				}
				d.mu.Unlock()
				if d.bgpRestartHeld(vrf) {
					return true
				}
			}
			reasons = append(reasons, daemon+" is not running")
			return true
		}
		if !converged(out) {
			reasons = append(reasons, reason)
		}
		return true
	}
	d.mu.Lock()
	since := d.dataplaneSince
	d.mu.Unlock()
	bgpOrHeld := func(out string) bool {
		if renewed := d.noteBgpd(); !renewed && bgpConverged(out, since, time.Now()) {
			return true
		}
		return d.bgpRestartHeld(vrf)
	}
	ok := check(w.ospf, "ospfd", "show ip ospf"+in+" neighbor json", func(out string) bool { return ospfFull(out, name) },
		"ospf has no neighbor in Full") &&
		check(w.ospf6, "ospf6d", "show ipv6 ospf6"+in+" neighbor json", ospf6Full,
			"ospfv3 has no neighbor in Full") &&
		check(w.bgp, "bgpd", "show bgp"+in+" neighbors json", bgpOrHeld,
			"bgp has no neighbor Established with the End-of-RIB received and sent (rfc4724 section 2)")
	return strings.Join(reasons, "; "), ok
}

// A restart of this UP's own bgpd under graceful restart is not lost
// connectivity. The restarting speaker keeps its forwarding state
// (rfc4724 section 4) and zebra keeps the routes (ADR 0038 point 11),
// so the member forwards throughout; reading it as isolated moved the
// group to the other member for nothing, and the move itself cost the
// upstream a second or more (tests/52's bgpd kill, whenever the read
// landed after bgpd was back and before its sessions sent End-of-RIB).
// So from the moment this UP's bgpd is seen gone (the daemon watch, or
// vtysh saying it is not running) or is seen to be another process than
// the one last read, the BGP part of an instance with graceful restart
// on is held converged, until the sessions converge again or the restart
// time FRR advertises has passed, after which the routes are gone and
// the reason stands. A failure on the far side leaves this bgpd running
// and is never held.
//
// The process is what says it for certain: watchfrr restarts a bgpd at
// its death (ADR 0140), so it is back in a few hundred milliseconds and
// no poll need ever see it gone. A read that met the new bgpd alone took
// the member for isolated and moved the group (tests/52, 4.7 s of
// upstream lost).

// bgpdLife is one bgpd process: its pid, and whether it was started to
// take over forwarding that was preserved. docker/frr-restart.sh gives
// FRR's -K to a bgpd that follows one that died by itself, whose routes
// zebra kept, and to no other: after zebra's death the routes went with
// it, and nothing is held for the bgpd that follows.
type bgpdLife struct {
	pid       string
	preserved bool
}

// bgpdPidFile is where FRR's bgpd writes its pid; a test's own.
var bgpdPidFile = "/var/run/frr/bgpd.pid"

// readBgpd reads the bgpd that runs; false when there is none.
func readBgpd() (bgpdLife, bool) {
	pid, err := os.ReadFile(bgpdPidFile)
	if err != nil {
		return bgpdLife{}, false
	}
	l := bgpdLife{pid: strings.TrimSpace(string(pid))}
	args, err := os.ReadFile("/proc/" + l.pid + "/cmdline")
	if err != nil {
		return bgpdLife{}, false
	}
	l.preserved = slices.Contains(strings.Split(string(args), "\x00"), "-K")
	return l, true
}

// noteBgpd starts the hold when the bgpd that runs is not the one last
// read, or ends it when the new one took over nothing. It reports whether
// it is a new one: what a show said just before may be the old one's.
func (d *Driver) noteBgpd() bool {
	now, ok := d.bgpd()
	if !ok {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	was := d.bgpdSeen
	d.bgpdSeen = now
	if was.pid == "" || was.pid == now.pid {
		return false
	}
	if !now.preserved {
		d.bgpRestartUntil = time.Time{}
	} else if d.bgpRestartUntil.IsZero() {
		d.bgpdGoneLocked()
	}
	return true
}

// bgpdGoneLocked starts the hold when an instance has graceful restart
// on. Called under d.mu.
func (d *Driver) bgpdGoneLocked() {
	for _, inst := range d.st.instances {
		if inst.GetBgp().GetGracefulRestart() {
			d.bgpRestartUntil = time.Now().Add(grRestartTime)
			d.log.Info("bgpd restarting under graceful restart, connectivity held", "until", d.bgpRestartUntil)
			return
		}
	}
}

// bgpRestartHeld reports whether the VRF's BGP is held converged
// through a restart of this UP's bgpd.
func (d *Driver) bgpRestartHeld(vrf string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bgpRestartUntil.IsZero() || !time.Now().Before(d.bgpRestartUntil) {
		return false
	}
	for _, inst := range d.st.instances {
		if inst.GetVrfId() == vrf && inst.GetBgp().GetGracefulRestart() {
			d.bgpAwaited = true
			return true
		}
	}
	return false
}

// ospfNeighbors is `show ip ospf neighbor json` (FRR 10.7.1): the
// neighbors by router id, one entry per adjacency.
type ospfNeighbors struct {
	Neighbors map[string][]struct {
		Converged string `json:"converged"`
	} `json:"neighbors"`
}

// ospfFull reports whether an OSPF neighbor is Full. The default
// instance's answer is the neighbors object itself; a VRF's is keyed
// by the VRF name. Output that does not parse (a daemon that is not
// running answers with text) has no converged neighbor.
func ospfFull(out, vrf string) bool {
	var n ospfNeighbors
	if vrf == "" {
		if json.Unmarshal([]byte(out), &n) != nil {
			return false
		}
	} else {
		var byVrf map[string]ospfNeighbors
		if json.Unmarshal([]byte(out), &byVrf) != nil {
			return false
		}
		n = byVrf[vrf]
	}
	for _, adjacencies := range n.Neighbors {
		for _, a := range adjacencies {
			if a.Converged == "Full" {
				return true
			}
		}
	}
	return false
}

// ospf6Full reports whether an OSPFv3 neighbor is Full, from `show
// ipv6 ospf6 [vrf X] neighbor json` (FRR 10.7.1: a list, the same
// shape with and without a VRF, empty output for a VRF with no
// process).
func ospf6Full(out string) bool {
	var n struct {
		Neighbors []struct {
			State string `json:"state"`
		} `json:"neighbors"`
	}
	if json.Unmarshal([]byte(out), &n) != nil {
		return false
	}
	for _, a := range n.Neighbors {
		if a.State == "Full" {
			return true
		}
	}
	return false
}

// bgpConverged reports whether a BGP neighbor is Established with the
// End-of-RIB marker both received and sent for one address family
// (rfc4724 section 2), from `show bgp [vrf X] neighbors json` (FRR
// 10.7.1: an object keyed by peer address, each with bgpState and
// gracefulRestartInfo.endOfRibSend and endOfRibRecv by family; the
// two are empty objects until the session is up).
//
// With a dataplane life that began at since, the neighbor must also
// have been heard from after it. bgpTimerLastRead is the age of the
// last message read, in milliseconds and counted in whole seconds
// (bgpd keeps the time of a read to the second), so a read is known
// to be after since only when its age and that second of resolution
// both fit in the time since. A zero since asks for nothing.
func bgpConverged(out string, since, now time.Time) bool {
	var peers map[string]json.RawMessage
	if json.Unmarshal([]byte(out), &peers) != nil {
		return false
	}
	for _, raw := range peers {
		var p struct {
			BgpState            string `json:"bgpState"`
			LastRead            *int64 `json:"bgpTimerLastRead"`
			GracefulRestartInfo struct {
				EndOfRibSend map[string]bool `json:"endOfRibSend"`
				EndOfRibRecv map[string]bool `json:"endOfRibRecv"`
			} `json:"gracefulRestartInfo"`
		}
		// A value that is not a peer object is not a peer.
		if json.Unmarshal(raw, &p) != nil || p.BgpState != "Established" {
			continue
		}
		if !since.IsZero() {
			if p.LastRead == nil {
				continue
			}
			age := time.Duration(*p.LastRead)*time.Millisecond + time.Second
			if age > now.Sub(since) {
				continue
			}
		}
		for family, sent := range p.GracefulRestartInfo.EndOfRibSend {
			if sent && p.GracefulRestartInfo.EndOfRibRecv[family] {
				return true
			}
		}
	}
	return false
}
