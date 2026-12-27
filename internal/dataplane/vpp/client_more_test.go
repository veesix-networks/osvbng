// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bond"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	interfaces "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lacp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vlib"
)

// The calls of the aggregated ports, the worker placement, the IPoE
// groups and linux-cp's resync, held to the rule of every other call
// of the client (TestGovppClientWrapsEveryUnaryFailure, and the dumps'
// two): a refusal is wrapped under its message's name, at the request,
// at the open of a dump and at a receive.
func TestTheLaterCallsWrapARefusalUnderTheirMessage(t *testing.T) {
	ctx := context.Background()
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	unary := func(c *govppClient) map[string]func() error {
		return map[string]func() error{
			"bond_create2":                    func() error { _, err := c.CreateBond(ctx, defaultAgg, mac); return err },
			"bond_add_member":                 func() error { return c.AddBondMember(ctx, 9, 1, false, false) },
			"show_threads":                    func() error { _, err := c.ShowThreads(ctx); return err },
			"bng_ipoe_group_set_backup":       func() error { return c.IpoeSetGroupBackup(ctx, "srg-1", true) },
			"lcp_kernel_resync":               func() error { return c.LcpKernelResync(ctx) },
			"sw_interface_set_s_tag_type 0x8": func() error { return c.SetInterfaceSTagType(ctx, 5, 0x88a8) },
		}
	}
	for name, call := range unary(newGovppClient(&fakeConn{invokeErr: errVPP})) {
		if err := call(); !errors.Is(err, errVPP) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, call := range unary(newGovppClient(&fakeConn{})) {
		if err := call(); err != nil {
			t.Errorf("%s taken: %v", name, err)
		}
	}
	// A VPP with no netlink listener mirrors nothing: no error.
	if err := newGovppClient(&fakeConn{invokeErr: api.FEATURE_DISABLED}).LcpKernelResync(ctx); err != nil {
		t.Errorf("a resync with no listener loaded: %v", err)
	}
	listings := func(c *govppClient) map[string]func() error {
		return map[string]func() error{
			"sw_member_interface_dump":       func() error { _, err := c.DumpBondMembers(ctx, 9); return err },
			"sw_interface_lacp_dump":         func() error { _, err := c.DumpLACP(ctx); return err },
			"sw_interface_rx_placement_dump": func() error { _, err := c.RxPlacement(ctx, 1); return err },
			"bng_ipoe_group_dump":            func() error { _, err := c.IpoeGroupDump(ctx); return err },
		}
	}
	for stage, conn := range map[string]*fakeConn{"open": {streamErr: errVPP}, "receive": {stream: fakeStream{recvErr: errVPP}}} {
		for name, call := range listings(newGovppClient(conn)) {
			if err := call(); !errors.Is(err, errVPP) || !strings.Contains(err.Error(), name) {
				t.Errorf("%s at %s: %v", name, stage, err)
			}
		}
	}
	bad := &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", EncapSwIfIndex: 5, IPv4: "10.1.1.10",
		Bfd: bfdArgs{Enabled: true, LocalAddress: "nowhere"}}
	if err := addIpoe(ctx, newGovppClient(&fakeConn{}), bad); err == nil || !strings.Contains(err.Error(), `bfd local address "nowhere"`) {
		t.Errorf("a session whose bfd address is none: %v", err)
	}
}

// ADR 0111 point 3: a bond is made with the mode and the hash its
// role's aggregation holds, STATIC as VPP's XOR, under the MAC it
// keeps, and its members and their LACP state are read back by
// interface name and index.
func TestABondIsMadeAndReadAsItsRoleHoldsIt(t *testing.T) {
	ctx := context.Background()
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	for s, want := range map[aggSettings][2]uint32{
		defaultAgg:                         {uint32(bond.BOND_API_MODE_LACP), uint32(bond.BOND_API_LB_ALGO_L34)},
		{LagType: lagStatic, Hash: hashL2}: {uint32(bond.BOND_API_MODE_XOR), uint32(bond.BOND_API_LB_ALGO_L2)},
		{LagType: lagLACP, Hash: hashL23}:  {uint32(bond.BOND_API_MODE_LACP), uint32(bond.BOND_API_LB_ALGO_L23)},
	} {
		conn := &fakeConn{reply: func(_, reply api.Message) { reply.(*bond.BondCreate2Reply).SwIfIndex = 9 }}
		idx, err := newGovppClient(conn).CreateBond(ctx, s, mac)
		req := conn.requests[0].(*bond.BondCreate2)
		if err != nil || idx != 9 || uint32(req.Mode) != want[0] || uint32(req.Lb) != want[1] || !req.UseCustomMac ||
			net.HardwareAddr(req.MacAddress[:]).String() != mac.String() {
			t.Errorf("%s: index %d, request %+v, %v", s, idx, req, err)
		}
	}
	stream := func(msgs ...api.Message) *govppClient {
		return newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}})
	}
	members, err := stream(&bond.SwMemberInterfaceDetails{SwIfIndex: 1, InterfaceName: "access0-0\x00\x00"},
		&bond.SwMemberInterfaceDetails{SwIfIndex: 2, InterfaceName: "access0-1"}).DumpBondMembers(ctx, 9)
	if err != nil || !reflect.DeepEqual(members, map[string]uint32{"access0-0": 1, "access0-1": 2}) {
		t.Fatalf("the members: %v %v", members, err)
	}
	states, err := stream(&lacp.SwInterfaceLacpDetails{SwIfIndex: 1, ActorState: lacpCollecting | lacpDistributing,
		PartnerSystem: ethernet_types.MacAddress{2, 0, 0, 0, 0, 9}, PartnerKey: 7}).DumpLACP(ctx)
	if err != nil || len(states) != 1 || states[0].SwIfIndex != 1 || states[0].ActorState != lacpCollecting|lacpDistributing ||
		states[0].PartnerSystem.String() != "02:00:00:00:00:09" || states[0].PartnerKey != 7 {
		t.Fatalf("the lacp state: %+v %v", states, err)
	}
}

// ADR 0134: the threads the driver reports are VPP's main thread and
// its workers, never a plugin's own, and an interface's receive queues
// come with the thread that polls each.
func TestTheWorkersAndTheirQueuesAreRead(t *testing.T) {
	ctx := context.Background()
	conn := &fakeConn{reply: func(_, reply api.Message) {
		reply.(*vlib.ShowThreadsReply).ThreadData = []vlib.ThreadData{
			{ID: 0, Name: "vpp_main", CPUID: 2}, {ID: 1, Type: "workers", CPUID: 4}, {ID: 2, Type: "workers", CPUID: 6}, {ID: 3, Type: "stats", CPUID: 3}}
	}}
	threads, err := newGovppClient(conn).ShowThreads(ctx)
	want := []threadDetail{{Index: 0, CPU: 2}, {Index: 1, CPU: 4, Worker: true}, {Index: 2, CPU: 6, Worker: true}}
	if err != nil || !reflect.DeepEqual(threads, want) {
		t.Fatalf("the threads: %+v %v", threads, err)
	}
	queues, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: []api.Message{
		&interfaces.SwInterfaceRxPlacementDetails{SwIfIndex: 1, QueueID: 0, WorkerID: 1},
		&interfaces.SwInterfaceRxPlacementDetails{SwIfIndex: 1, QueueID: 1, WorkerID: 2}}}}).RxPlacement(ctx, 1)
	if err != nil || !reflect.DeepEqual(queues, []rxPlacement{{Queue: 0, Thread: 1}, {Queue: 1, Thread: 2}}) {
		t.Fatalf("the queues: %+v %v", queues, err)
	}
}

// ADR 0109 point 4: bng_ipoe's groups are adopted as the ones marked
// backup, a session's BFD comes back from the dump as the arguments it
// was added with, and the BFD watch has WatchPppoeKeepalives' shape:
// registered after the watch is open, typed, closed with the watch,
// refused when either half fails.
func TestIpoeGroupsAndBfdAreReadAndWatched(t *testing.T) {
	ctx := context.Background()
	stream := func(msgs ...api.Message) *govppClient {
		return newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}})
	}
	backup, err := stream(&bng_ipoe.BngIpoeGroupDetails{Group: "srg-1"}, &bng_ipoe.BngIpoeGroupDetails{Group: "srg-2", Backup: true}).IpoeGroupDump(ctx)
	if err != nil || !reflect.DeepEqual(backup, []string{"srg-2"}) {
		t.Fatalf("the groups marked backup: %v %v", backup, err)
	}
	local, _ := ip_types.ParseIP4Address("10.1.1.1")
	sessions, err := stream(&bng_ipoe.BngIpoeSessionDetails{EncapSwIfIndex: 5, BfdEnabled: true, BfdLocalDiscriminator: 3000000007, BfdLocalIP4: local,
		BfdDesiredMinTxMs: 300, BfdRequiredMinRxMs: 300, BfdDetectMult: 3}).IpoeSessionDump(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].Bfd != (bfdArgs{Enabled: true, Discriminator: 3000000007, LocalAddress: "10.1.1.1",
		DesiredMinTxMs: 300, RequiredMinRxMs: 300, DetectMult: 3}) {
		t.Fatalf("a session's bfd from the dump: %+v %v", sessions, err)
	}

	if _, err := newGovppClient(&fakeConn{}).WatchIpoeBfd(ctx); err == nil || !strings.Contains(err.Error(), "bng_ipoe_bfd_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 4)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchIpoeBfd(ctx); err == nil || !strings.Contains(err.Error(), "want_bng_ipoe_bfd_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 4)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchIpoeBfd(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*bng_ipoe.WantBngIpoeBfdEvents); !ok || !reg.EnableDisable || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	client, _ := ip_types.ParseIP4Address("10.1.1.10")
	w.events <- &bng_ipoe.BngIpoeGroupDetails{}
	w.events <- &bng_ipoe.BngIpoeBfdEvent{EncapSwIfIndex: 5, ClientIP4: client, State: 3, PreviousState: 1, RemoteState: 3, LocalDiag: 1, RemoteDiag: 2}
	close(w.events)
	want := ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.10"}, State: 3, PreviousState: 1, RemoteState: 3, LocalDiag: 1, RemoteDiag: 2}
	if ev, ok := <-out; !ok || ev != want {
		t.Fatalf("event %+v %v", ev, ok)
	}
	if _, ok := <-out; ok {
		t.Fatal("channel open after the watch closed")
	}
}

// The unreachable watch of bng_srg, in the same shape, and an RA whose
// probe target is no address refused before anything is sent.
func TestSrgUnreachableIsWatched(t *testing.T) {
	ctx := context.Background()
	if _, err := newGovppClient(&fakeConn{}).WatchSrgUnreachable(ctx); err == nil || !strings.Contains(err.Error(), "bng_srg_unreachable_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 4)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchSrgUnreachable(ctx); err == nil || !strings.Contains(err.Error(), "want_bng_srg_unreachable_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 4)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchSrgUnreachable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*bng_srg.WantBngSrgUnreachableEvents); !ok || !reg.EnableDisable || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	w.events <- &bng_srg.BngSrgDetails{}
	w.events <- &bng_srg.BngSrgUnreachableEvent{SwIfIndex: 5, ClientMac: ethernet_types.MacAddress{2, 0, 0, 0, 0, 7}, InnerVlan: 200, Missed: 3}
	close(w.events)
	if ev, ok := <-out; !ok || ev != (srgUnreachable{SwIfIndex: 5, ClientMAC: "02:00:00:00:00:07", InnerVlan: 200, Missed: 3}) {
		t.Fatalf("event %+v %v", ev, ok)
	}
	if _, ok := <-out; ok {
		t.Fatal("channel open after the watch closed")
	}
	conn = &fakeConn{}
	err = newGovppClient(conn).SrgRaConfig(ctx, raTarget{swIfIndex: 5, clientMAC: "02:00:00:00:00:07"},
		&raParams{MaxInterval: 600, RouterLifetime: 1800, ProbeInterval: 5, ProbeMaxMissed: 3, ProbeTarget: "nowhere"}, true)
	if err == nil || !strings.Contains(err.Error(), `probe target "nowhere"`) || len(conn.requests) != 0 {
		t.Fatalf("an RA whose probe target is none: %v, %d sent", err, len(conn.requests))
	}
}
