// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// stagedDataplane is a VPP a previous agent life programmed: one host
// port, a loopback in a VRF, a QinQ circuit borrowing from it with
// DHCPv4 punted, one subscriber on the circuit, and an interface that
// is not ours.
func stagedDataplane(t *testing.T) *fakeAPI {
	t.Helper()
	punts, err := puntSet([]upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4})
	if err != nil {
		t.Fatal(err)
	}
	var dhcp uint8
	for p := range punts {
		dhcp = p
	}
	flags, subID := subifSpec(fromVlan("ac-1", &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlan: 200}))
	return &fakeAPI{
		ifs: []ifDetail{
			{Index: 0, Name: "local0"},
			{Index: 1, Name: "host-eth1", AdminUp: true, MAC: net.HardwareAddr{2, 0xfe, 0, 0, 0, 1}, MTU: 1500},
			{Index: 3, Name: "loop0", Tag: "osvbng:core_interface:core-1", AdminUp: true, MTU: 1500},
			{Index: 5, Name: "host-eth1.100", Sup: 1, Tag: "osvbng:attachment_circuit:ac-1", AdminUp: true,
				SubID: subID, NTags: 2, Outer: 100, Inner: 200, SubFlags: uint32(flags)},
			{Index: 9, Name: "memif0/0", AdminUp: true},
		},
		tables: []tableDetail{
			{ID: 0, Name: "ipv4-VRF:0"}, {ID: 0, IP6: true, Name: "ipv6-VRF:0"},
			{ID: 7, Name: "osvbng:vrf:vrf-1"}, {ID: 7, IP6: true, Name: "osvbng:vrf:vrf-1"},
		},
		ifTables:   map[uint32]uint32{3: 7},
		addrs:      map[uint32][]string{3: {"10.1.1.1/24"}},
		unnumbered: [][2]uint32{{5, 3}},
		punts:      map[uint32][]uint8{5: {dhcp}},
		ipoeIfs:    []uint32{5},
		ipoeSessions: []ipoeDetail{{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
			EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", TableID: 7}},
	}
}

// adoptingDriver is a driver about to adopt a dataplane whose bng_ipoe
// answered its capability query.
func adoptingDriver(ports map[string]string) *Driver {
	d := New(slog.Default(), Config{HostPorts: ports}, nil)
	d.caps.Ipoe = ipoeCaps()
	return d
}

func newAdoptedDriver(t *testing.T) (*Driver, *fakeAPI, adoptReport) {
	t.Helper()
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	api := stagedDataplane(t)
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	return d, api, rep
}

// The entities the staged dataplane was programmed from.
func stagedEntities() map[[2]string]*upv1.Entity {
	ac := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "core-1"
	return map[[2]string]*upv1.Entity{
		{"vrf", "vrf-1"}:               {Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1", Name: "internet"}}},
		{"core_interface", "core-1"}:   loopbackCI("vrf-1", "10.1.1.1/24"),
		{"attachment_circuit", "ac-1"}: ac,
		{"ipoe_session", "sess-1"}: {Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
			Addressing: &upv1.SubscriberAddressing{VrfId: "vrf-1", Ipv4Address: "10.1.1.10"},
		}}},
	}
}

// UPS-11: the registry is rebuilt from the dumps alone.
func TestAdoptionRebuildsRegistryWithoutProgramming(t *testing.T) {
	d, api, rep := newAdoptedDriver(t)
	if len(api.calls) != 0 {
		t.Fatalf("adoption programmed: %v", api.calls)
	}
	want := adoptReport{PortsAdopted: 1, Circuits: 1, CoreIfs: 1, Vrfs: 1, Sessions: 1, Unknown: 1}
	if rep != want {
		t.Fatalf("report %+v, want %+v", rep, want)
	}
	if idx, ok := d.circuits.PortIndex("access0"); !ok || idx != 1 {
		t.Fatalf("port access0 = %d ok=%v", idx, ok)
	}
	c, ok := d.circuits.circuitByAC("ac-1")
	if !ok || c.SwIfIndex != 5 || c.PortName != "access0" || c.Unnumbered != "core-1" || !c.AdminUp || len(c.Punts) != 1 {
		t.Fatalf("circuit %+v", c)
	}
	if table, ok := d.circuits.vrfTable("vrf-1"); !ok || table != 7 {
		t.Fatalf("vrf-1 table %d ok=%v", table, ok)
	}
	ci, ok := d.circuits.coreIfByID("core-1")
	if !ok || ci.SwIfIndex != 3 || !ci.IsLoopback || ci.VrfID != "vrf-1" || !ci.Addrs["10.1.1.1/24"] || ci.MTU != 1500 {
		t.Fatalf("core if %+v", ci)
	}
	// Allocation continues above every table seen.
	if table, existed := d.circuits.allocVrf("vrf-2"); existed || table != 8 {
		t.Fatalf("next table %d existed=%v", table, existed)
	}
	if n := len(d.circuits.orphans); n != 1 {
		t.Fatalf("orphans %d", n)
	}
}

// UPS-12, UPS-13: re-applying the mirror onto an adopted dataplane
// programs nothing, in any order.
func TestReapplyAfterAdoptionProgramsNothing(t *testing.T) {
	d, api, _ := newAdoptedDriver(t)
	for _, key := range [][2]string{
		{"ipoe_session", "sess-1"}, {"attachment_circuit", "ac-1"},
		{"vrf", "vrf-1"}, {"core_interface", "core-1"},
	} {
		if err := d.ApplyEntity(key[0], key[1], stagedEntities()[key]); err != nil {
			// Order is not a contract; a refusal is retried by the
			// agent. The second pass below must then converge.
			continue
		}
	}
	for key, e := range stagedEntities() {
		if err := d.ApplyEntity(key[0], key[1], e); err != nil {
			t.Fatalf("%s %s: %v", key[0], key[1], err)
		}
	}
	if len(api.calls) != 0 {
		t.Fatalf("re-apply programmed: %v", api.calls)
	}
	if s, ok := d.circuits.sessionByID("sess-1"); !ok || s.SwIfIndex != 5 || s.TableID != 7 {
		t.Fatalf("session not claimed: %+v ok=%v", s, ok)
	}
	if len(d.circuits.orphans) != 0 {
		t.Fatal("claimed session still an orphan")
	}
}

// An apply or delete that arrives while the adoption is rebuilding the
// registry is refused, never programmed beside what the dataplane
// holds (tests/20's agent kill); once the adoption is over the same
// apply converges on what was adopted.
func TestApplyDuringAdoptionIsRefused(t *testing.T) {
	d, api, _ := newAdoptedDriver(t)
	d.mu.Lock()
	d.adopting = true
	d.mu.Unlock()
	ac := stagedEntities()[[2]string{"attachment_circuit", "ac-1"}]
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); !errors.Is(err, errAdopting) {
		t.Fatalf("apply during adoption: %v", err)
	}
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); !errors.Is(err, errAdopting) {
		t.Fatalf("delete during adoption: %v", err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("programmed during adoption: %v", api.calls)
	}
	d.mu.Lock()
	d.adopting = false
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("re-apply programmed: %v", api.calls)
	}
}

// A changed entity after adoption reconciles the difference only.
func TestReapplyAfterAdoptionReconcilesTheDifference(t *testing.T) {
	d, api, _ := newAdoptedDriver(t)
	e := stagedEntities()
	ac := e[[2]string{"attachment_circuit", "ac-1"}]
	ac.GetAttachmentCircuit().PuntProtocols = append(ac.GetAttachmentCircuit().PuntProtocols,
		upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || !strings.HasPrefix(api.calls[0], "punt 5 ") || !strings.HasSuffix(api.calls[0], "enable=true") {
		t.Fatalf("calls %v", api.calls)
	}

	// A session whose MAC moved is reshaped by the one add, not left
	// stale.
	api.calls = nil
	sess := e[[2]string{"ipoe_session", "sess-1"}]
	sess.GetIpoeSession().ClientMac = "02:00:00:00:00:08"
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=5 tags=100/200/8100 ip=10.1.1.10 table=7",
	})
}

// A new dataplane has nothing to adopt: the ports are created, which
// is what the old reset-and-recreate path did.
func TestAdoptionOfAnEmptyDataplaneCreatesPorts(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := &fakeAPI{ifs: []ifDetail{{Index: 0, Name: "local0"}}}
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PortsCreated != 1 || rep.PortsAdopted != 0 || rep.Unknown != 0 {
		t.Fatalf("report %+v", rep)
	}
	if _, ok := d.circuits.PortIndex("access0"); !ok {
		t.Fatal("port not created")
	}
}

// Everything the driver creates carries its contract id, so the next
// life can adopt it.
func TestCreatedObjectsAreTagged(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC()); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("core_interface", "core-1", loopbackCI("", "10.255.0.1/32")); err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, c := range api.calls {
		if strings.HasPrefix(c, "tag ") {
			tags = append(tags, c)
		}
	}
	if len(tags) != 2 || !strings.HasSuffix(tags[0], "osvbng:attachment_circuit:ac-1") ||
		!strings.HasSuffix(tags[1], "osvbng:core_interface:core-1") {
		t.Fatalf("tags %v", tags)
	}
}

func TestTagHelpers(t *testing.T) {
	tag, err := tagFor("attachment_circuit", "ac-1")
	if err != nil || tag != "osvbng:attachment_circuit:ac-1" {
		t.Fatalf("%q %v", tag, err)
	}
	if _, err := tagFor("attachment_circuit", strings.Repeat("x", 60)); err == nil {
		t.Fatal("overlong id accepted")
	}
	typeName, id, ok := parseTag(tag)
	if !ok || typeName != "attachment_circuit" || id != "ac-1" {
		t.Fatalf("%q %q %v", typeName, id, ok)
	}
	for _, bad := range []string{"", "memif", "osvbng:", "osvbng:x", "other:vrf:1"} {
		if _, _, ok := parseTag(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
	if id, ok := vrfIDFromTableName("osvbng:vrf:vrf-1"); !ok || id != "vrf-1" {
		t.Fatalf("vrf table name %q %v", id, ok)
	}
}

// osvbng #882: a kernel interface has a receive queue a worker, as a DPDK
// port has, and one where the worker count is not known or is none.
func TestAHostPortHasAReceiveQueueAWorker(t *testing.T) {
	d := New(slog.Default(), Config{Launch: defaultLaunchConfig()}, nil)
	if got := d.hostRxQueues(); got != 1 {
		t.Errorf("%d queues with no launch known, want 1", got)
	}
	for workers, want := range map[uint32]uint16{0: 1, 1: 1, 8: 8, 300: 255} {
		d.launched = &launchSettings{Workers: workers}
		if got := d.hostRxQueues(); got != want {
			t.Errorf("%d queues with %d workers, want %d", got, workers, want)
		}
	}
}
