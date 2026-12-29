// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// fixture is a show's JSON as FRR 10.7.1 printed it (testdata, taken
// from two nodes of the UP image peering OSPF, OSPFv3 and iBGP in the
// default instance and in a VRF, 2026-11-27).
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// converge stages converged neighbors for every protocol labState
// configures (OSPF and BGP in the default instance, BGP in the
// internet VRF).
func converge(t *testing.T, f *scriptedFRR) {
	t.Helper()
	f.answers["vtysh show ip ospf neighbor json"] = fixture(t, "ospf-neighbor.json")
	f.answers["vtysh show bgp neighbors json"] = fixture(t, "bgp-neighbors.json")
	f.answers["vtysh show bgp vrf internet neighbors json"] = fixture(t, "bgp-neighbors-vrf.json")
}

// SWR-13 (rfc4724 section 2), SWR-4: a BGP neighbor has converged when
// it is Established and the End-of-RIB marker went both ways for one
// family. The fixture's second peer is Active, which holds nothing
// back (TR-459 6.7.5.4: at least one).
func TestBgpConvergedNeedsTheEndOfRibBothWays(t *testing.T) {
	full := fixture(t, "bgp-neighbors.json")
	never, now := time.Time{}, time.Now()
	if !bgpConverged(full, never, now) || !bgpConverged(fixture(t, "bgp-neighbors-vrf.json"), never, now) {
		t.Fatal("an Established neighbor with both markers is not converged")
	}
	for name, out := range map[string]string{
		"established, nothing exchanged yet":        `{"10.0.0.1":{"bgpState":"Established","gracefulRestartInfo":{"endOfRibSend":{},"endOfRibRecv":{}}}}`,
		"received and not sent":                     `{"10.0.0.1":{"bgpState":"Established","gracefulRestartInfo":{"endOfRibSend":{"ipv4Unicast":false},"endOfRibRecv":{"ipv4Unicast":true}}}}`,
		"sent for one family, received for another": `{"10.0.0.1":{"bgpState":"Established","gracefulRestartInfo":{"endOfRibSend":{"ipv4Unicast":true},"endOfRibRecv":{"ipv6Unicast":true}}}}`,
		"markers of a session that dropped":         `{"10.0.0.1":{"bgpState":"Active","gracefulRestartInfo":{"endOfRibSend":{"ipv4Unicast":true},"endOfRibRecv":{"ipv4Unicast":true}}}}`,
		"no neighbor":                               `{}`,
		"a value that is not a peer":                `{"warning":"none"}`,
		"a daemon that is not running":              "bgpd is not running\n",
	} {
		if bgpConverged(out, never, now) {
			t.Errorf("%s: converged", name)
		}
	}
}

// A session that outlived the dataplane it crossed is Established with
// both markers on both ends until a hold timer ends it. After a new
// dataplane life a neighbor counts only once a message was read from
// it since: the fixture's Established peer was last read 39 s ago, and
// bgpd counts that age in whole seconds.
func TestBgpConvergedNeedsAMessageSinceTheDataplaneCameBack(t *testing.T) {
	full := fixture(t, "bgp-neighbors.json")
	now := time.Now()
	for name, c := range map[string]struct {
		since time.Duration
		want  bool
	}{
		"the dataplane came back a second ago":            {time.Second, false},
		"the read may be the second before it came back":  {39*time.Second + 500*time.Millisecond, false},
		"the read is after it, whatever the second holds": {40 * time.Second, true},
		"the dataplane came back long before the read":    {time.Hour, true},
	} {
		if got := bgpConverged(full, now.Add(-c.since), now); got != c.want {
			t.Errorf("%s: converged %v, want %v", name, got, c.want)
		}
	}
	// A peer object without the read's age proves nothing.
	bare := `{"10.0.0.1":{"bgpState":"Established","gracefulRestartInfo":{"endOfRibSend":{"ipv4Unicast":true},"endOfRibRecv":{"ipv4Unicast":true}}}}`
	if bgpConverged(bare, now.Add(-time.Hour), now) || !bgpConverged(bare, time.Time{}, now) {
		t.Fatal("a peer with no read age: wrong either with a new life or without one")
	}
}

// DataplaneBack forgets what was read: the instance is not connected
// until its neighbors are read again, and a neighbor last heard from
// before the new life does not connect it.
func TestDataplaneBackForgetsWhatWasReadOfTheNeighbors(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	converge(t, f)
	d.readConvergence()
	if d.waiting() {
		t.Fatal("the fixture's instances did not converge")
	}
	d.DataplaneBack()
	if !d.waiting() {
		t.Fatal("a new dataplane life left the last read standing")
	}
	d.readConvergence()
	d.mu.Lock()
	reason := d.conv[""]
	d.mu.Unlock()
	if !strings.Contains(reason, "bgp has no neighbor") {
		t.Fatalf("a session last read before the new life connected the instance: %q", reason)
	}
}

// An OSPF neighbor counts in Full only; a VRF's answer is keyed by the
// VRF's name and OSPFv3's is a list.
func TestOspfConvergedIsANeighborInFull(t *testing.T) {
	if !ospfFull(fixture(t, "ospf-neighbor.json"), "") {
		t.Fatal("the default instance's Full neighbor not found")
	}
	if !ospfFull(fixture(t, "ospf-neighbor-vrf.json"), "red") {
		t.Fatal("the vrf's Full neighbor not found")
	}
	if ospfFull(fixture(t, "ospf-neighbor-vrf.json"), "blue") {
		t.Fatal("another vrf's neighbor counted")
	}
	if ospfFull(strings.ReplaceAll(fixture(t, "ospf-neighbor.json"), `"converged":"Full"`, `"converged":"2-Way"`), "") {
		t.Fatal("a 2-Way neighbor counted")
	}
	if ospfFull("{}", "red") || ospfFull("ospfd is not running", "") || ospfFull("", "red") {
		t.Fatal("no answer counted as a neighbor")
	}
	if !ospf6Full(fixture(t, "ospf6-neighbor.json")) {
		t.Fatal("the ospfv3 Full neighbor not found")
	}
	if ospf6Full(strings.ReplaceAll(fixture(t, "ospf6-neighbor.json"), `"state":"Full"`, `"state":"Init"`)) || ospf6Full("") {
		t.Fatal("an ospfv3 neighbor short of Full counted")
	}
}

// ADR 0066 point 2 (SWR-2): an instance is connected when every
// dynamic protocol configured in it has a converged neighbor, the
// reason names each one that has not, and a VRF's shows name the VRF.
func TestInstanceConnectedWhenEachProtocolHasConverged(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	mustApply(t, d.st, "ospf_instance", "voice", &upv1.OspfInstance{Id: "voice", VrfId: "voice", RouterId: "10.254.2.1"})
	mustApply(t, d.st, "ospf6_instance", "voice", &upv1.Ospf6Instance{Id: "voice", VrfId: "voice", RouterId: "10.254.2.1"})
	// A VRF whose BGP has no neighbor of its own: its routes are the
	// default instance's VPN import (ADR 0057).
	mustApply(t, d.st, "routing_instance", "tv", &upv1.RoutingInstance{Id: "tv", VrfId: "tv", RouterId: "10.254.3.1",
		Bgp: &upv1.Bgp{Asn: 65000}})
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3, "voice": 4, "tv": 5}}
	for _, table := range []uint32{kernelnet.MainTable, 3, 4, 5} {
		d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_OSPF, Add: true})
	}
	byVrf := func() map[string]*upv1.NetworkInstanceStatus {
		out := map[string]*upv1.NetworkInstanceStatus{}
		for _, s := range d.InstanceStatuses() {
			out[s.GetVrfId()] = s
		}
		return out
	}

	// Nothing answers yet: OSPF and BGP both hold the default instance.
	f.answers["vtysh show ip ospf neighbor json"] = `{"neighbors":{}}`
	f.answers["vtysh show bgp neighbors json"] = `{}`
	d.readConvergence()
	st := byVrf()
	if s := st[""]; s.GetHealthy() || !strings.Contains(s.GetDetail(), "ospf has no neighbor in Full") || !strings.Contains(s.GetDetail(), "bgp has no neighbor Established") {
		t.Fatalf("default instance: %v", s)
	}
	if s := st["voice"]; s.GetHealthy() || !strings.Contains(s.GetDetail(), "ospf has no neighbor") || !strings.Contains(s.GetDetail(), "ospfv3 has no neighbor") {
		t.Fatalf("voice: %v", s)
	}
	// A BGP process with no neighbor of its own is fed by the default
	// instance's sessions and waits for the default instance: the
	// route in its table outlives a dataplane and the sessions it
	// came over (ADR 0120), so it says nothing of now.
	if s := st["tv"]; s.GetHealthy() || !strings.Contains(s.GetDetail(), "fed by the default instance, where ospf has no neighbor in Full; bgp has no neighbor Established") {
		t.Fatalf("tv: %v", s)
	}

	// OSPF Full, BGP still exchanging: the reason is BGP's alone.
	f.answers["vtysh show ip ospf neighbor json"] = fixture(t, "ospf-neighbor.json")
	d.readConvergence()
	if s := byVrf()[""]; s.GetHealthy() || strings.Contains(s.GetDetail(), "ospf") || !strings.Contains(s.GetDetail(), "bgp") {
		t.Fatalf("default instance with ospf full: %v", s)
	}

	f.answers["vtysh show bgp neighbors json"] = fixture(t, "bgp-neighbors.json")
	f.answers["vtysh show ip ospf vrf voice neighbor json"] = strings.ReplaceAll(fixture(t, "ospf-neighbor-vrf.json"), `"red"`, `"voice"`)
	f.answers["vtysh show ipv6 ospf6 vrf voice neighbor json"] = fixture(t, "ospf6-neighbor.json")
	d.readConvergence()
	st = byVrf()
	if !st[""].GetHealthy() || !st["voice"].GetHealthy() || !st["tv"].GetHealthy() {
		t.Fatalf("converged instances not connected: %v", st)
	}
	// A new dataplane life: what was read is forgotten, the routes are
	// still in every table, and the fed VRF is not connected on them
	// until the default instance is heard from again.
	d.DataplaneBack()
	f.answers["vtysh show bgp neighbors json"] = `{}`
	d.readConvergence()
	if s := byVrf()["tv"]; s.GetHealthy() || !strings.Contains(s.GetDetail(), "fed by the default instance") {
		t.Fatalf("tv after a new dataplane life, its imported routes still in the table: %v", s)
	}
	f.answers["vtysh show bgp neighbors json"] = fixture(t, "bgp-neighbors.json")
	d.mu.Lock()
	d.dataplaneSince = time.Time{}
	d.mu.Unlock()
	d.readConvergence()
	if !byVrf()["tv"].GetHealthy() {
		t.Fatalf("tv with the default instance converged again: %v", byVrf()["tv"])
	}

	// A show that cannot be run is not an answer: the last one stands.
	f.fail["vtysh show bgp neighbors json"] = true
	d.readConvergence()
	if !byVrf()[""].GetHealthy() {
		t.Fatal("a failed read isolated the instance")
	}
	// A session lost without a route leaving the table is found by the
	// next read.
	f.fail["vtysh show bgp neighbors json"] = false
	f.answers["vtysh show bgp neighbors json"] = `{}`
	d.readConvergence()
	if byVrf()[""].GetHealthy() {
		t.Fatal("a lost session left the instance connected")
	}
}

// The read is asked for by a kick and runs on the watcher, never on the
// caller; one pending kick covers every event before it, and a read
// that changes an instance's status calls the agent back.
func TestConvergenceIsReadOnAKickOffTheCaller(t *testing.T) {
	d, f, _ := testDriver(t)
	var changes atomic.Int32
	d.onChange = func() { changes.Add(1) }
	d.st = labState(t)
	d.tracker.Apply(kernelnet.RouteEvent{Table: kernelnet.MainTable, Dst: "10.0.0.0/8", Protocol: unix.RTPROT_BGP, Add: true})
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	d.tracker.Apply(kernelnet.RouteEvent{Table: 3, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_BGP, Add: true})
	converge(t, f)
	if !d.waiting() {
		t.Fatal("not waiting before the first read")
	}
	for range 5 {
		d.kick() // never blocks with no watcher running
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.watchConvergence(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for changes.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the watcher never reported")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !d.InstanceStatuses()[0].GetHealthy() {
		t.Fatalf("not connected after the read: %v", d.InstanceStatuses())
	}
	if d.waiting() {
		t.Fatal("still waiting with every instance converged")
	}
}

// ADR 0067 point 6 (SWR-16; TR-459 R-118): once an instance is
// connected, a dynamic route leaving its table asks for a read, so a
// neighbor lost is known with the protocol's own detection and not at
// the next period; a route arriving asks for none, and the removals
// that come while a read runs are one read more, never one each (ADR
// 0142).
func TestARouteRemovedAsksForAReadOnceConnected(t *testing.T) {
	d, f, _ := testDriver(t)
	var changes atomic.Int32
	d.onChange = func() { changes.Add(1) }
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	bgp := func(table uint32, dst string, add bool) kernelnet.RouteEvent {
		return kernelnet.RouteEvent{Table: table, Dst: dst, Protocol: unix.RTPROT_BGP, Add: add}
	}
	d.tracker.Apply(bgp(kernelnet.MainTable, "10.0.0.0/8", true))
	d.tracker.Apply(bgp(kernelnet.MainTable, "10.9.0.0/16", true))
	d.tracker.Apply(bgp(3, "0.0.0.0/0", true))
	converge(t, f)
	d.readConvergence()
	if d.waiting() {
		t.Fatal("waiting with every instance converged")
	}
	pending := func() bool {
		select {
		case <-d.convKick:
			return true
		default:
			return false
		}
	}
	pending()

	// An arrival on a converged driver asks for nothing.
	d.onRoute(bgp(kernelnet.MainTable, "10.8.0.0/16", true))
	if pending() {
		t.Fatal("a route arriving asked for a read with nothing waiting")
	}
	// A static route leaving says nothing of a protocol.
	d.onRoute(kernelnet.RouteEvent{Table: kernelnet.MainTable, Dst: "192.0.2.0/24", Protocol: unix.RTPROT_STATIC})
	if pending() {
		t.Fatal("a static route leaving asked for a read")
	}

	// The BGP session is lost and one of its routes leaves; others
	// remain, so the tracker has no edge and only the read finds it.
	f.answers["vtysh show bgp neighbors json"] = `{}`
	watch := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { d.watchConvergence(ctx); close(done) }()
		return func() { cancel(); <-done }
	}
	stop := watch()
	d.onRoute(bgp(kernelnet.MainTable, "10.9.0.0/16", false))
	deadline := time.Now().Add(5 * time.Second)
	for changes.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the removal was never read")
		}
		time.Sleep(2 * time.Millisecond)
	}
	stop()
	if s := d.InstanceStatuses()[0]; s.GetHealthy() || !strings.Contains(s.GetDetail(), "bgp has no neighbor Established") {
		t.Fatalf("default instance after the removal: %v", s)
	}

	// The session returns and the internet VRF's routes churn while a
	// read is held in its first show: the twenty removals are one
	// read more, which starts when the held one ends.
	converge(t, f)
	d.readConvergence()
	run := d.run
	entered, release := make(chan struct{}, 64), make(chan struct{})
	var shows atomic.Int32
	d.run = func(ctx context.Context, name string, args ...string) (string, error) {
		if shows.Add(1) == 1 {
			entered <- struct{}{}
			<-release
		}
		return run(ctx, name, args...)
	}
	stop = watch()
	d.onRoute(bgp(3, "10.20.0.0/16", false))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the removal was not read at once")
	}
	for range 20 {
		d.onRoute(bgp(3, "10.21.0.0/16", false))
	}
	close(release)
	// Three shows a read (OSPF and BGP in the default instance, BGP in
	// the VRF): the held read and the one for everything that came
	// meanwhile.
	deadline = time.Now().Add(5 * time.Second)
	for shows.Load() < 6 {
		if time.Now().After(deadline) {
			t.Fatalf("%d shows, want the 6 of two reads", shows.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	stop()
	if n := shows.Load(); n != 6 {
		t.Fatalf("%d shows for twenty removals during a read, want the 6 of two reads", n)
	}
}

// tests/52's bgpd kill under graceful restart: this UP's own bgpd gone
// and back is not lost connectivity (rfc4724 section 4, the restarting
// speaker forwards throughout), so the BGP part is held converged from
// the daemon watch seeing it go until its sessions converge again. A
// session lost with bgpd running is the far side's failure and is not
// held, and without graceful restart nothing is.
func TestALocalBgpdRestartUnderGracefulRestartIsNotIsolation(t *testing.T) {
	for _, gr := range []bool{true, false} {
		d, f, _ := testDriver(t)
		d.st = labState(t)
		mustApply(t, d.st, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
			Bgp: &upv1.Bgp{Asn: 65000, GracefulRestart: gr}})
		d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
		for _, table := range []uint32{kernelnet.MainTable, 3} {
			d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_OSPF, Add: true})
		}
		healthy := func() bool {
			for _, s := range d.InstanceStatuses() {
				if s.GetVrfId() == "" {
					return s.GetHealthy()
				}
			}
			return false
		}
		converge(t, f)
		f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd\n"
		d.checkDaemons()
		d.readConvergence()
		if !healthy() {
			t.Fatalf("graceful restart %v: converged instance not connected", gr)
		}
		// bgpd killed: the daemon watch sees it gone, and back under
		// watchfrr its sessions are not yet Established.
		f.answers["vtysh show daemons"] = " zebra ospfd staticd\n"
		d.checkDaemons()
		f.answers["vtysh show bgp neighbors json"] = `{}`
		d.readConvergence()
		if healthy() != gr {
			t.Fatalf("graceful restart %v: connected %v while bgpd restarts", gr, healthy())
		}
		// Converged again: the hold ends, so a session lost later with
		// bgpd running is the far side's and is not held.
		f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd\n"
		d.checkDaemons()
		converge(t, f)
		d.readConvergence()
		if !healthy() || !d.bgpRestartUntil.IsZero() {
			t.Fatalf("graceful restart %v: reconverged %v, hold %v", gr, healthy(), d.bgpRestartUntil)
		}
		f.answers["vtysh show bgp neighbors json"] = `{}`
		d.readConvergence()
		if healthy() {
			t.Fatalf("graceful restart %v: a session lost with bgpd running was held", gr)
		}
	}
}

// tests/52 again, with bgpd restarted at its death (ADR 0140): it is back
// before any poll sees it gone, and the read that meets the new process
// holds the instance all the same. A bgpd that took over nothing, which
// is what follows zebra's death, is not held, and ends a hold begun when
// it was seen gone.
func TestABgpdReplacedBetweenTwoReadsIsARestart(t *testing.T) {
	for _, preserved := range []bool{true, false} {
		d, f, _ := testDriver(t)
		d.st = labState(t)
		mustApply(t, d.st, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
			Bgp: &upv1.Bgp{Asn: 65000, GracefulRestart: true}})
		d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
		for _, table := range []uint32{kernelnet.MainTable, 3} {
			d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_OSPF, Add: true})
		}
		running := bgpdLife{pid: "10"}
		d.bgpd = func() (bgpdLife, bool) { return running, true }
		reason := func() string {
			d.readConvergence()
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.conv[""]
		}
		f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd\n"
		d.checkDaemons()
		converge(t, f)
		if got := reason(); got != "" {
			t.Fatalf("converged: %q", got)
		}
		running = bgpdLife{pid: "20", preserved: preserved}
		// The show was the old bgpd's last answer: it ends no hold.
		if got := reason(); (got == "") != preserved {
			t.Fatalf("preserved %v, the first read of the new bgpd: %q", preserved, got)
		}
		f.answers["vtysh show bgp neighbors json"] = `{}`
		if got := reason(); (got == "") != preserved {
			t.Fatalf("preserved %v, its sessions not back: %q", preserved, got)
		}
		converge(t, f)
		if got := reason(); got != "" || !d.bgpRestartUntil.IsZero() {
			t.Fatalf("preserved %v, converged again: %q, hold %v", preserved, got, d.bgpRestartUntil)
		}
		// Lost with the same bgpd running: the far side's.
		f.answers["vtysh show bgp neighbors json"] = `{}`
		if reason() == "" {
			t.Fatalf("preserved %v: a session lost with bgpd running was held", preserved)
		}
	}
}

// ADR 0142 (rule 15, osvbng #1012): a converged driver's read follows
// its request with no time of the product's own between them, where
// ADR 0067 point 6 held two reads a second apart. Each of three
// requests, made as the read before it ends, is read at once.
func TestAConvergedDriversReadFollowsItsRequestAtOnce(t *testing.T) {
	d, f, _ := testDriver(t)
	var reads atomic.Int32
	d.onChange = func() {}
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	for _, table := range []uint32{kernelnet.MainTable, 3} {
		d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_BGP, Add: true})
	}
	converge(t, f)
	run := d.run
	var mu sync.Mutex
	var at []time.Time
	d.run = func(ctx context.Context, name string, args ...string) (string, error) {
		if len(args) > 1 && args[1] == "show bgp neighbors json" {
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			reads.Add(1)
		}
		return run(ctx, name, args...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.watchConvergence(ctx)
	began := time.Now()
	deadline := began.Add(5 * time.Second)
	for want := int32(1); want <= 3; want++ {
		d.kick()
		for reads.Load() < want && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(at) != 3 {
		t.Fatalf("%d reads, want 3", len(at))
	}
	// The gap that was here made this two seconds; the reads are the
	// scripted vtysh's, which answers at once.
	if took := at[2].Sub(began); took > 500*time.Millisecond {
		t.Fatalf("three requests were read over %s: something held them apart", took)
	}
}

// The other sign of the restart: a read that finds bgpd gone before the
// daemon watch has seen it (vtysh: "bgpd is not running") starts the
// hold too, so the read after bgpd is back, with its sessions not yet
// converged, is held; any other failed read starts nothing.
func TestBgpdNotRunningOnAReadStartsTheHold(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	mustApply(t, d.st, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
		Bgp: &upv1.Bgp{Asn: 65000, GracefulRestart: true}})
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	for _, table := range []uint32{kernelnet.MainTable, 3} {
		d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_OSPF, Add: true})
	}
	converge(t, f)
	d.readConvergence()

	f.fail["vtysh show bgp neighbors json"] = true
	d.readConvergence()
	if !d.bgpRestartUntil.IsZero() {
		t.Fatal("a failed read that is not bgpd's absence started the hold")
	}
	f.failOutput = map[string]string{"vtysh show bgp neighbors json": "bgpd is not running"}
	d.readConvergence()
	if d.bgpRestartUntil.IsZero() {
		t.Fatal("bgpd not running did not start the hold")
	}
	until := d.bgpRestartUntil
	d.readConvergence()
	if d.bgpRestartUntil != until {
		t.Fatal("a second read of bgpd's absence moved the hold")
	}
	f.fail["vtysh show bgp neighbors json"] = false
	f.answers["vtysh show bgp neighbors json"] = `{}`
	d.readConvergence()
	for _, s := range d.InstanceStatuses() {
		if s.GetVrfId() == "" && !s.GetHealthy() {
			t.Fatalf("bgpd back and not yet converged was not held: %v", s)
		}
	}
}

// osvbng #830: a read that finds a daemon not running is an answer, its
// neighbors are gone, and the read from before it died does not stand.
// A bgpd with nothing preserved is the same; one under graceful restart
// is held (TestBgpdNotRunningOnAReadStartsTheHold).
func TestADaemonThatIsNotRunningHasNoNeighbors(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	for _, table := range []uint32{kernelnet.MainTable, 3} {
		d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_OSPF, Add: true})
	}
	def := func() *upv1.NetworkInstanceStatus {
		for _, s := range d.InstanceStatuses() {
			if s.GetVrfId() == "" {
				return s
			}
		}
		t.Fatal("no default instance")
		return nil
	}
	converge(t, f)
	d.readConvergence()
	if !def().GetHealthy() {
		t.Fatalf("converged instance: %v", def())
	}

	f.failOutput = map[string]string{
		"vtysh show ip ospf neighbor json": "ospfd is not running",
		"vtysh show bgp neighbors json":    "bgpd is not running",
	}
	f.fail["vtysh show ip ospf neighbor json"] = true
	d.readConvergence()
	if s := def(); s.GetHealthy() || !strings.Contains(s.GetDetail(), "ospfd is not running") {
		t.Fatalf("ospfd gone, the route still in the table: %v", s)
	}
	f.fail["vtysh show ip ospf neighbor json"] = false
	d.readConvergence()
	if !def().GetHealthy() {
		t.Fatalf("ospfd back and Full: %v", def())
	}
	f.fail["vtysh show bgp neighbors json"] = true
	d.readConvergence()
	if s := def(); s.GetHealthy() || !strings.Contains(s.GetDetail(), "bgpd is not running") {
		t.Fatalf("bgpd gone with nothing preserved: %v", s)
	}
}

// osvbng #830: a table that lost its last dynamic route has its
// instance's neighbors read again before it is connected. The route
// that comes back first after a zebra restart is FRR's own static one
// (kernel protocol 196, above RTPROT_STATIC), which says nothing of a
// neighbor; another instance's reading is left alone.
func TestATableThatEmptiedIsNotConnectedOnWhatWasReadBefore(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	ospf := func(table uint32, add bool) kernelnet.RouteEvent {
		return kernelnet.RouteEvent{Table: table, Dst: "10.100.0.0/24", Protocol: unix.RTPROT_OSPF, Add: add}
	}
	d.onRoute(ospf(kernelnet.MainTable, true))
	d.onRoute(ospf(3, true))
	byVrf := func() map[string]*upv1.NetworkInstanceStatus {
		out := map[string]*upv1.NetworkInstanceStatus{}
		for _, s := range d.InstanceStatuses() {
			out[s.GetVrfId()] = s
		}
		return out
	}
	converge(t, f)
	d.readConvergence()
	if st := byVrf(); !st[""].GetHealthy() || !st["internet"].GetHealthy() {
		t.Fatalf("converged instances: %v", st)
	}

	d.onRoute(ospf(kernelnet.MainTable, false))
	d.onRoute(kernelnet.RouteEvent{Table: kernelnet.MainTable, Dst: "10.1.3.0/24", Protocol: 196, Add: true})
	st := byVrf()
	if s := st[""]; s.GetHealthy() || s.GetDetail() != unreadSinceEmptied {
		t.Fatalf("default instance on a static route, its neighbors not read since: %v", s)
	}
	if !st["internet"].GetHealthy() {
		t.Fatalf("the other instance lost its reading: %v", st["internet"])
	}
	if !d.waiting() {
		t.Fatal("the read that would connect it is not asked for at once")
	}
	d.readConvergence()
	if !byVrf()[""].GetHealthy() {
		t.Fatalf("default instance read again and converged: %v", byVrf()[""])
	}
}
