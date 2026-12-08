// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// fakeNamespace records the mirrors the driver keeps; left is the VNIs
// an earlier life left, fail refuses every mirror call and delFail the
// removals alone.
type fakeNamespace struct {
	vrfList
	calls   []string
	left    []uint32
	fail    error
	delFail error
}

func (f *fakeNamespace) EnsureEvpnMirror(m kernelnet.EvpnMirror) error {
	f.calls = append(f.calls, fmt.Sprintf("ensure %d %s %d", m.VNI, m.Local, m.Port))
	return f.fail
}

func (f *fakeNamespace) DeleteEvpnMirror(vni uint32) error {
	f.calls = append(f.calls, fmt.Sprintf("delete %d", vni))
	if f.delFail != nil {
		return f.delFail
	}
	return f.fail
}

func (f *fakeNamespace) EvpnMirrorVNIs() ([]uint32, error) { return f.left, f.fail }

func evpnTerminator(id string, vni uint32, local string, ev *upv1.VxlanEvpn) *upv1.VxlanTerminator {
	return &upv1.VxlanTerminator{Id: id, Vni: vni, LocalAddress: local, SrgId: "srg-1", Evpn: ev}
}

const evpnFamily = upv1.AddressFamily_ADDRESS_FAMILY_L2VPN_EVPN

// evpnState is the default instance with L2VPN_EVPN activated on the
// core and the terminators given.
func evpnState(t *testing.T, vts ...*upv1.VxlanTerminator) *state {
	s := newState()
	s.hostname = "up1"
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
		Bgp: &upv1.Bgp{Asn: 65000, AddressFamilies: []*upv1.BgpAddressFamily{{Family: v4}, {Family: evpnFamily}}}})
	mustApply(t, s, "bgp_neighbor", "default/10.254.0.100", &upv1.BgpNeighbor{Id: "default/10.254.0.100", InstanceId: "default",
		Address: "10.254.0.100", RemoteAsn: 65000, AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4}, {Family: evpnFamily}}})
	for _, vt := range vts {
		s.evpn[vt.GetId()] = vt
	}
	return s
}

// EVPN-1, EVPN-6; design/vxlan.md "The render": the default instance's
// l2vpn evpn block activates its peers, holds advertise-all-vni, and a
// VNI with an operator RD or targets gets its block in FRR 10.7.1's
// running-config spelling (one route-target line per target, import and
// export apart); a VNI without keeps the stack's and prints nothing.
func TestRenderEvpn(t *testing.T) {
	s := evpnState(t,
		evpnTerminator("vx2", 10102, "10.254.1.1", &upv1.VxlanEvpn{}),
		evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{RouteDistinguisher: "10.254.1.1:101",
			ImportRouteTargets: []string{"65000:999", "65000:998"}, ExportRouteTargets: []string{"65000:999"}}),
		evpnTerminator("vx3", 10103, "10.254.1.1", &upv1.VxlanEvpn{ExportRouteTargets: []string{"65000:3"}}))
	conf := render(s, nil).conf
	want := " !\n address-family l2vpn evpn\n" +
		"  neighbor 10.254.0.100 activate\n" +
		"  advertise-all-vni\n" +
		"  vni 10101\n   rd 10.254.1.1:101\n   route-target import 65000:999\n   route-target import 65000:998\n   route-target export 65000:999\n  exit-vni\n" +
		"  vni 10103\n   route-target export 65000:3\n  exit-vni\n" +
		" exit-address-family\n"
	if !strings.Contains(conf, want) {
		t.Fatalf("want\n%s\nin\n%s", want, conf)
	}
	if strings.Contains(conf, "vni 10102") {
		t.Fatalf("a VNI with the stack's RD and targets printed a block:\n%s", conf)
	}
	// After the IPv4 family, as bgpd prints the families.
	if strings.Index(conf, "address-family l2vpn evpn") < strings.Index(conf, "address-family ipv4 unicast") {
		t.Fatalf("family order:\n%s", conf)
	}

	// No L2VPN_EVPN on the instance, no block at all: a UP that is not
	// asked for EVPN gets no line of it.
	plain := newState()
	mustApply(t, plain, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
		Bgp: &upv1.Bgp{Asn: 65000, AddressFamilies: []*upv1.BgpAddressFamily{{Family: v4}}}})
	plain.evpn["vx1"] = evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{RouteDistinguisher: "65000:1"})
	if conf := render(plain, nil).conf; strings.Contains(conf, "evpn") || strings.Contains(conf, "vni") {
		t.Fatalf("evpn rendered without the family:\n%s", conf)
	}
	// The family is accepted on the stack now (checkFamilies).
	if err := checkFamilies("x", evpnFamily); err != nil {
		t.Fatal(err)
	}
}

// EVPN-9, design/vxlan.md "The mirror": a VNI's mirror is made at the
// commit, once a life; an earlier life's mirror no VNI holds is
// removed; a VNI gone or reshaped is one call; nothing at all on a UP
// with no VNI, and the driver stays dirty until the namespace is open.
func TestCommitKeepsTheMirrors(t *testing.T) {
	d, f, _ := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd staticd\n"
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if !d.Dirty() {
		t.Fatal("clean with the namespace not open")
	}

	ns := &fakeNamespace{left: []uint32{10101, 777}}
	d.kn = ns
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"delete 777", "ensure 10101 10.254.1.1 4789"}; !slices.Equal(ns.calls, want) {
		t.Fatalf("calls %v, want %v", ns.calls, want)
	}
	ns.calls = nil
	if err := d.Commit(); err != nil || len(ns.calls) != 0 {
		t.Fatalf("an unchanged commit: %v %v", err, ns.calls)
	}
	d.SetEvpnVni("vx1", &upv1.VxlanTerminator{Id: "vx1", Vni: 10101, LocalAddress: "10.254.1.2", UdpPort: 4790, Evpn: &upv1.VxlanEvpn{}})
	d.SetEvpnVni("vx2", evpnTerminator("vx2", 10102, "::ffff:10.254.1.1", &upv1.VxlanEvpn{}))
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(ns.calls)
	if want := []string{"ensure 10101 10.254.1.2 4790", "ensure 10102 10.254.1.1 4789"}; !slices.Equal(ns.calls, want) {
		t.Fatalf("reshaped and new: %v", ns.calls)
	}
	ns.calls = nil
	d.DeleteEvpnVni("vx1")
	d.DeleteEvpnVni("vx1")
	if err := d.Commit(); err != nil || !slices.Equal(ns.calls, []string{"delete 10101"}) {
		t.Fatalf("a VNI gone: %v %v", err, ns.calls)
	}

	ns.fail = errors.New("refused")
	d.SetEvpnVni("vx3", evpnTerminator("vx3", 10103, "10.254.1.1", &upv1.VxlanEvpn{}))
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "refused") || !d.Dirty() {
		t.Fatalf("a refused mirror: %v", err)
	}
	ns.fail = nil
	d.SetEvpnVni("vx9", evpnTerminator("vx9", 9, "not an address", &upv1.VxlanEvpn{}))
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), `vxlan_terminator vx9: local address "not an address"`) {
		t.Fatalf("an unparsable VTEP: %v", err)
	}

	// A UP with no VNI never lists the namespace for mirrors.
	quiet, _, _ := testDriver(t)
	qns := &fakeNamespace{left: []uint32{5}}
	quiet.kn = qns
	quiet.evpn.swept = true
	if _, err := quiet.syncMirrors(); err != nil || len(qns.calls) != 0 {
		t.Fatalf("a UP with no VNI: %v %v", err, qns.calls)
	}
}

// fakeFlood lists its first event, reads the remotes as the agent would
// before the listing ends, ends the listing, then sends the rest.
type fakeFlood struct {
	events      []kernelnet.FloodEvent
	done        chan struct{}
	d           *Driver
	knownBefore bool
}

func (f *fakeFlood) WatchFloodEntries(ctx context.Context, reset func(), fn func(kernelnet.FloodEvent), listed func()) {
	reset()
	fn(f.events[0])
	_, f.knownBefore = f.d.EvpnRemotes()
	listed()
	for _, ev := range f.events[1:] {
		fn(ev)
	}
	close(f.done)
	<-ctx.Done()
}

// ADR 0091's amendment point 5: with graceful restart on, a VNI's last
// remote leaving (zebra flushes them all when bgpd dies) is held for the
// restart time, a remote arriving ends the hold at once, and the hold's
// end calls back with none; with graceful restart off nothing is held.
func TestTheLastRemoteIsHeldForGracefulRestart(t *testing.T) {
	leaf, leaf2 := netip.MustParseAddr("10.100.3.2"), netip.MustParseAddr("10.100.4.2")
	gr := func(on bool) (*Driver, chan struct{}) {
		d, _, _ := testDriver(t)
		changes := make(chan struct{}, 16)
		d.onChange = func() { changes <- struct{}{} }
		mustApply(t, d.st, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
			Bgp: &upv1.Bgp{Asn: 65000, GracefulRestart: on}})
		d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
		d.evpn.holdFor = 50 * time.Millisecond
		d.onListed()
		d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: leaf, Add: true})
		return d, changes
	}
	remotes := func(d *Driver) []netip.Addr { r, _ := d.EvpnRemotes(); return r["vx1"] }

	d, changes := gr(true)
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: leaf, Add: false})
	if got := remotes(d); !slices.Equal(got, []netip.Addr{leaf}) {
		t.Fatalf("held: %v", got)
	}
	for len(changes) > 0 {
		<-changes
	}
	select {
	case <-changes:
	case <-time.After(2 * time.Second):
		t.Fatal("the hold's end called nothing back")
	}
	if got := remotes(d); len(got) != 0 {
		t.Fatalf("after the hold: %v", got)
	}

	d, _ = gr(true)
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: leaf, Add: false})
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: leaf2, Add: true})
	if got := remotes(d); !slices.Equal(got, []netip.Addr{leaf2}) {
		t.Fatalf("a new remote during the hold: %v", got)
	}
	time.Sleep(100 * time.Millisecond)
	if got := remotes(d); !slices.Equal(got, []netip.Addr{leaf2}) {
		t.Fatalf("after the old hold's time: %v", got)
	}

	d, _ = gr(false)
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: leaf, Add: false})
	if got := remotes(d); len(got) != 0 {
		t.Fatalf("held with graceful restart off: %v", got)
	}
}

// EVPN-7, EVPN-10; design/vxlan.md "The watch": the remotes are the
// flood entries per VNI, the terminator's own VTEP left out, each change
// called back once; the watch starts at the first VNI and not before.
func TestEvpnRemotesFollowTheFloodEntries(t *testing.T) {
	d, _, changes := testDriver(t)
	leaf, leaf2, own := netip.MustParseAddr("10.100.3.2"), netip.MustParseAddr("10.100.4.2"), netip.MustParseAddr("10.254.1.1")
	w := &fakeFlood{d: d, done: make(chan struct{}), events: []kernelnet.FloodEvent{
		{VNI: 10101, Remote: leaf, Add: true},
		{VNI: 10101, Remote: own, Add: true},
		{VNI: 10101, Remote: leaf, Add: true},
		{VNI: 10101, Remote: leaf2, Add: true},
		{VNI: 10101, Remote: leaf2, Add: false},
		{VNI: 10101, Remote: leaf2, Add: false},
		{VNI: 999, Remote: leaf, Add: true},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.watchFlood(ctx, w)
	select {
	case <-w.done:
		t.Fatal("the watch ran with no VNI")
	case <-time.After(50 * time.Millisecond):
	}
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
	<-w.done
	if w.knownBefore {
		t.Fatal("the remotes were known before the listing ended")
	}
	got, known := d.EvpnRemotes()
	if !known || !slices.Equal(got["vx1"], []netip.Addr{leaf}) || len(got) != 1 {
		t.Fatalf("remotes %v %v", got, known)
	}
	if *changes != 6 {
		t.Fatalf("%d callbacks, want one per change and one at the listing's end (6)", *changes)
	}
	d.resetFlood()
	if got, known := d.EvpnRemotes(); len(got["vx1"]) != 0 || known {
		t.Fatalf("after a reset: %v %v", got, known)
	}
	// The agent reads bgpd from the Hello's protocols; the stack says
	// only that it learns remotes when bgpd runs.
	if !d.Evpn() {
		t.Fatal("frr does not learn remotes")
	}
}

// EVPN-9: a refused listing of an earlier life's mirrors, or a refused
// removal, fails the commit with the namespace's error and leaves the
// step owed: the sweep runs again at the next commit, and a VNI gone
// keeps its mirror on the books until the removal succeeds.
func TestARefusedSweepOrRemovalIsRetried(t *testing.T) {
	d, f, _ := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd staticd\n"
	ns := &fakeNamespace{fail: errors.New("listing refused")}
	d.kn = ns
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "listing refused") || d.evpn.swept || len(ns.calls) != 0 {
		t.Fatalf("a refused listing: %v, swept %v, calls %v", err, d.evpn.swept, ns.calls)
	}

	ns.fail, ns.left, ns.delFail = nil, []uint32{777}, errors.New("removal refused")
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "removal refused") || d.evpn.swept ||
		!slices.Equal(ns.calls, []string{"delete 777"}) {
		t.Fatalf("a refused sweep: %v, swept %v, calls %v", err, d.evpn.swept, ns.calls)
	}
	ns.calls, ns.delFail = nil, nil
	if err := d.Commit(); err != nil || !d.evpn.swept || !slices.Equal(ns.calls, []string{"delete 777", "ensure 10101 10.254.1.1 4789"}) {
		t.Fatalf("the sweep retried: %v, calls %v", err, ns.calls)
	}

	ns.calls, ns.delFail = nil, errors.New("removal refused")
	d.DeleteEvpnVni("vx1")
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "removal refused") {
		t.Fatalf("a refused removal of a VNI gone: %v", err)
	}
	if _, kept := d.evpn.made[10101]; !kept {
		t.Fatal("a mirror whose removal was refused was forgotten")
	}
	ns.calls, ns.delFail = nil, nil
	if err := d.Commit(); err != nil || !slices.Equal(ns.calls, []string{"delete 10101"}) || len(d.evpn.made) != 0 {
		t.Fatalf("the removal retried: %v, calls %v, made %v", err, ns.calls, d.evpn.made)
	}
}

// A terminator set again as it is changes nothing, so an agent that
// re-asserts its entities (a full sync) costs no commit; a changed one
// makes the driver dirty.
func TestAnUnchangedEvpnVniLeavesTheDriverClean(t *testing.T) {
	d, f, _ := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd staticd\n"
	d.kn = &fakeNamespace{}
	vt := evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{})
	d.SetEvpnVni("vx1", vt)
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("commit %v, dirty %v", err, d.Dirty())
	}
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
	if d.Dirty() {
		t.Fatal("the same terminator again made the driver dirty")
	}
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.2", &upv1.VxlanEvpn{}))
	if !d.Dirty() {
		t.Fatal("a new VTEP left the driver clean")
	}
}

// EVPN-7: a VNI with several remotes reports them in address order,
// whatever order their flood entries arrived in, so the agent's one-
// remote rule reads a stable set.
func TestEvpnRemotesAreSorted(t *testing.T) {
	d, _, _ := testDriver(t)
	d.SetEvpnVni("vx1", evpnTerminator("vx1", 10101, "10.254.1.1", &upv1.VxlanEvpn{}))
	d.onListed()
	low, high := netip.MustParseAddr("10.100.3.2"), netip.MustParseAddr("10.100.4.2")
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: high, Add: true})
	d.onFlood(kernelnet.FloodEvent{VNI: 10101, Remote: low, Add: true})
	if got, known := d.EvpnRemotes(); !known || !slices.Equal(got["vx1"], []netip.Addr{low, high}) {
		t.Fatalf("remotes %v %v", got, known)
	}
}
