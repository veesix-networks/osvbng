// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

func pppoeEntity(id string, mutate ...func(*upv1.PppoeSession)) *upv1.Entity {
	s := &upv1.PppoeSession{
		Id: id, AcId: "ac-1", PppoeSessionId: 42, ClientMac: "02:00:00:00:00:07", PppMtu: 1492,
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
		LcpEchoOffload: &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3,
			TxMagic: 7, RxMagic: 9},
	}
	for _, m := range mutate {
		m(s)
	}
	return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: s}}
}

// withPppoe is an entity driver whose VPP answered the bng_pppoe
// capability query.
func withPppoe(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := newEntityDriver(t)
	d.mu.Lock()
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 5, LcpEchoOffload: true, IPv4: true, MaxSessions: 65536, Replace: true, FramedRoutes: true}
	d.mu.Unlock()
	return d, api
}

const pppoeAdd = "pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9}"

// PP-84 at the driver: the entity becomes one plugin add carrying the
// circuit's exact tags, the port's MAC as the local identity, the
// session's table, the MRU and the offload with both magics; a
// re-assert programs nothing, a change is a delete and an add, a
// delete is one call and is idempotent.
func TestPppoeSessionProgramsThePlugin(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoeAdd})
	if id, ok := d.circuits.pppoeIDByKey(pppoeKey{42, "02:00:00:00:00:07"}); !ok || id != "sess-1" {
		t.Fatalf("session not indexed by its wire identity: %q %v", id, ok)
	}

	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)

	// The CP left the MRU unset and disabled the offload: a new shape,
	// the one add (bng_pppoe 1.4's upsert, ADR 0047), never a delete.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) {
		s.PppMtu = 0
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: false}
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 mtu=1492 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0}",
	})

	// A session in a named VRF is routed in that VRF's table.
	if err := d.ApplyEntity("vrf", "vrf-1", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) {
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: false}
		s.Addressing.VrfId = "vrf-1"
	})); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || !strings.Contains(api.calls[0], " table=1 ") {
		t.Fatalf("calls %q", api.calls)
	}

	// The session on another circuit is another place to the plugin,
	// which refuses its identity on a second circuit: the old one
	// leaves first, then the add.
	second := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)
	second.GetAttachmentCircuit().Id = "ac-2"
	second.GetAttachmentCircuit().GetVlan().InnerVlan = 201
	if err := d.ApplyEntity("attachment_circuit", "ac-2", second); err != nil {
		t.Fatal(err)
	}
	moved := pppoeEntity("sess-1", func(s *upv1.PppoeSession) {
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: false}
		s.Addressing.VrfId = "vrf-1"
		s.AcId = "ac-2"
	})
	// The old session's delete refused: the move fails and the session
	// stays where it was.
	api.failNext = "pppoe del"
	if err := d.ApplyEntity("pppoe_session", "sess-1", moved); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1") {
		t.Fatalf("move with the delete refused: %v", err)
	}
	if s, ok := d.circuits.pppoeByID("sess-1"); !ok || s.EncapSwIfIndex != 101 {
		t.Fatalf("session after the refused move: %+v %v", s, ok)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", moved); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 2 || api.calls[0] != "pppoe del id=42 client=02:00:00:00:00:07" || !strings.Contains(api.calls[1], " if=102 ") {
		t.Fatalf("move calls %q", api.calls)
	}

	api.calls = nil
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"pppoe del id=42 client=02:00:00:00:00:07"})
	if _, ok := d.circuits.pppoeIDByKey(pppoeKey{42, "02:00:00:00:00:07"}); ok {
		t.Fatal("deleted session still indexed")
	}
	api.calls = nil
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
}

// The driver refuses by name what it cannot program honestly (rule 8a)
// and reports the plugin's refusals wrapped under the entity.
func TestPppoeSessionRefusals(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	anyInner := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-any", Enabled: true,
		Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0", OuterVlan: 300, InnerVlanAny: true}},
	}}}
	if err := d.ApplyEntity("attachment_circuit", "ac-any", anyInner); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		entity *upv1.Entity
		want   string
	}{
		"empty":        {&upv1.Entity{Kind: &upv1.Entity_PppoeSession{}}, "empty entity"},
		"ipv6 refused": {pppoeEntity("s", func(s *upv1.PppoeSession) { s.Addressing.SlaacPrefix = "2001:db8:3:1::/64" }), "does not forward IPv6"},
		"ra refused":   {pppoeEntity("s", func(s *upv1.PppoeSession) { s.Ipv6Ra = labRA() }), "needs bng_srg's RA sender"},
		"id zero":      {pppoeEntity("s", func(s *upv1.PppoeSession) { s.PppoeSessionId = 0 }), "not a session"},
		"id reserved":  {pppoeEntity("s", func(s *upv1.PppoeSession) { s.PppoeSessionId = 0xffff }), "not a session"},
		"lac without bng_l2tp": {pppoeEntity("s", func(s *upv1.PppoeSession) {
			s.Addressing, s.LcpEchoOffload = nil, nil
			s.Handoff = &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: "t-1", LocalSessionId: 7, PeerSessionId: 9}}
		}), "pppoe_session s: bng_l2tp is not loaded on this dataplane"},
		"lac with an address": {pppoeEntity("s", func(s *upv1.PppoeSession) {
			s.Handoff = &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: "t-1", LocalSessionId: 7, PeerSessionId: 9}}
		}), "a session handed off to l2tp carries no address"},
		"no circuit":  {pppoeEntity("s", func(s *upv1.PppoeSession) { s.AcId = "ac-9" }), `attachment_circuit "ac-9" not programmed`},
		"inner any":   {pppoeEntity("s", func(s *upv1.PppoeSession) { s.AcId = "ac-any" }), "matches any inner tag"},
		"unknown vrf": {pppoeEntity("s", func(s *upv1.PppoeSession) { s.Addressing.VrfId = "vrf-9" }), `vrf "vrf-9" not programmed`},
	} {
		api.failNext = "pppoe add"
		err := d.ApplyEntity("pppoe_session", "s", tc.entity)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	api.failNext = ""

	// The plugin refusing the add is the entity's error, and nothing
	// is remembered; a delete the plugin refuses keeps the session.
	api.failNext = "pppoe add"
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1: injected failure") {
		t.Fatalf("plugin refusal: %v", err)
	}
	if _, ok := d.circuits.pppoeByID("sess-1"); ok {
		t.Fatal("refused session remembered")
	}
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	api.failNext = "pppoe del"
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1") {
		t.Fatalf("plugin refusing the delete: %v", err)
	}
	if _, ok := d.circuits.pppoeByID("sess-1"); !ok {
		t.Fatal("session forgotten although the plugin kept it")
	}

	// A change the plugin refuses keeps the old session.
	api.failNext = "pppoe add"
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) { s.PppMtu = 1400 })); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1") {
		t.Fatalf("change refused: %v", err)
	}
	if s, ok := d.circuits.pppoeByID("sess-1"); !ok || s.MTU != 1492 {
		t.Fatalf("session after the refused change: %+v %v", s, ok)
	}

	// Without the plugin, or without the API, the entity is refused.
	d.mu.Lock()
	d.caps.Pppoe = nil
	d.mu.Unlock()
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2")); err == nil || !strings.Contains(err.Error(), "bng_pppoe is not loaded") {
		t.Fatalf("without the plugin: %v", err)
	}
	d.mu.Lock()
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1 << 16}
	d.client = nil
	d.mu.Unlock()
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2")); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("without the api: %v", err)
	}
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("delete without the api: %v", err)
	}
}

// The rewrite's tags follow the circuit's shape: none on an untagged
// circuit, the dot1ad TPID on an 802.1ad outer tag; a port with no MAC
// of its own and no group cannot answer, so the session is refused.
func TestPppoeSessionTagsFollowTheCircuit(t *testing.T) {
	d, api := withPppoe(t)
	untagged := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-u", Enabled: true,
		Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0"}},
	}}}
	dot1ad := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-ad", Enabled: true,
		Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlan: 7,
			Tpid: tpidDot1ad}},
	}}}
	for _, ac := range []*upv1.Entity{untagged, dot1ad} {
		if err := d.ApplyEntity("attachment_circuit", ac.GetAttachmentCircuit().GetId(), ac); err != nil {
			t.Fatal(err)
		}
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "s-u", pppoeEntity("s-u", func(s *upv1.PppoeSession) { s.AcId = "ac-u" })); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("pppoe_session", "s-ad", pppoeEntity("s-ad", func(s *upv1.PppoeSession) { s.AcId, s.PppoeSessionId = "ac-ad", 43 })); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 2 || !strings.Contains(api.calls[0], "if=1 tags=0/0/0 ") || !strings.Contains(api.calls[1], "tags=100/7/88a8 ") {
		t.Fatalf("calls %q", api.calls)
	}

	bare := New(slog.Default(), Config{}, map[uint32]string{1: "access0"})
	bare.mu.Lock()
	bare.caps.Pppoe = &PppoeCapabilities{APIVersion: 1 << 16}
	bare.mu.Unlock()
	if err := bare.establishPorts(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	bare.mu.Lock()
	bare.client = api
	bare.mu.Unlock()
	if err := bare.ApplyEntity("attachment_circuit", "ac-u", untagged); err != nil {
		t.Fatal(err)
	}
	if err := bare.ApplyEntity("pppoe_session", "s-u", pppoeEntity("s-u", func(s *upv1.PppoeSession) { s.AcId = "ac-u" })); err == nil || !strings.Contains(err.Error(), `no local MAC for port "access0"`) {
		t.Fatalf("port without a MAC: %v", err)
	}
}

// PP-85 at the driver, rule 10: a session on a grouped port answers
// from the group's virtual MAC in every state (TR-459 4.4.6), and the
// group's state is mirrored onto its ports in the plugin as the echo
// gate: backup marks them, active clears them, the group's deletion
// clears them (ADR 0032 point 8, ADR 0034 point 4).
// Rule 12 for the echo rule's gate: a port is called only when its
// state changes, so a group created active touches no gate, and after
// an agent restart the gate the plugin holds is read back rather than
// assumed, so re-applying a backup group calls nothing either.
func TestPppoeGateIsCalledOnlyWhenAPortChanges(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	if gates := filterCalls(api.calls, "pppoe gate"); len(gates) != 0 {
		t.Fatalf("an active create gated its ports: %v", gates)
	}

	api = stagedDataplane(t)
	api.pppoeGroups = []pppoeGroup{{Name: "srg-1", Backup: true, Sessions: 1}, {Name: "srg-9", Backup: false}}
	d2 := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	d2.mu.Lock()
	d2.client = api
	d2.caps.Pppoe = &PppoeCapabilities{APIVersion: 2 << 16, Replace: true, GroupGate: true}
	d2.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 5, Replace: true, MultiGroup: true}
	d2.mu.Unlock()
	if _, err := d2.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	// A group the plugin holds active is not a gate.
	if len(d2.gated) != 1 || !d2.gated["srg-1"] {
		t.Fatalf("adopted gates %v", d2.gated)
	}
	api.calls = nil
	if err := d2.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)); err != nil {
		t.Fatal(err)
	}
	if gates := filterCalls(api.calls, "pppoe gate"); len(gates) != 0 {
		t.Fatalf("a gate the plugin holds was set again: %v", gates)
	}
	api.failDump = "pppoe_groups"
	if _, err := d2.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "pppoe_groups") {
		t.Fatalf("gate dump failure: %v", err)
	}
}

func TestSrgStateMarksTheGroupsPortsBackupInThePppoePlugin(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
		"pppoe gate srg-1 backup=true",
	})
	// The session names no group: the port's one group is its (ADR
	// 0065 point 4), its virtual MAC the local MAC and its name the
	// plugin's gate key.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(pppoeAdd, "local=02:fe:00:00:00:01", "local=02:00:5e:00:01:01", 1) + " srg=srg-1"})

	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true", "pppoe gate srg-1 backup=false"})
	// Unchanged state: no gate call.
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	api.calls = nil
	if err := d.DeleteEntity("srg", "srg-1"); err != nil {
		t.Fatal(err)
	}
	// The port was active already: deleting the group touches no gate
	// (rule 12).
	assertCalls(t, api.calls, []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=false"})

	// The gate refusing: on create the group is rolled back, on a state
	// change and on teardown the error is the group's.
	api.failNext = "pppoe gate"
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)); err == nil || !strings.Contains(err.Error(), "pppoe gate on srg-1") {
		t.Fatalf("gate refused on create: %v", err)
	}
	if g, _ := d.sessionGroup("access0", ""); g != nil {
		t.Fatal("group kept after the gate refused")
	}
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)); err != nil {
		t.Fatal(err)
	}
	api.failNext = "pppoe gate"
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)); err == nil || !strings.Contains(err.Error(), "pppoe gate on srg-1") {
		t.Fatalf("gate refused on the switchover: %v", err)
	}
	api.failNext = "pppoe gate"
	if err := d.DeleteEntity("srg", "srg-1"); err == nil || !strings.Contains(err.Error(), "pppoe gate on srg-1") {
		t.Fatalf("gate refused on teardown: %v", err)
	}
}

// srgOn is a group entity by id on the ports given, with its own
// virtual MAC per id, for the two-groups-on-one-port cases of ADR 0065
// point 4 (TR-459 4.4.8).
func srgOn(id string, state upv1.Srg_RequestedState, ports []string, gateways ...string) *upv1.Entity {
	vmac := "02:00:5e:00:01:01"
	if id == "srg-2" {
		vmac = "02:00:5e:00:01:02"
	}
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
		Id: id, VirtualMac: vmac, RequestedState: state,
		LogicalPorts: ports, BackupStrategy: upv1.Srg_BACKUP_STRATEGY_FULL,
		GatewayIpv4Addresses: gateways,
	}}}
}

// LB-4, LB-2, LB-25 at the driver (TR-459 4.4.8, 4.4.3; ADR 0065 points
// 3 and 4): a port in two groups of opposite states on this member. A
// session names its group and takes that group's virtual MAC and gate
// key; one naming none is refused, since the port has two; one naming
// a group the port is not in, or one not held, is refused by name
// (6.7.6). The gate is per group: the backup group's sessions are
// gated, the active group's are not. The punt gate holds only when
// every group of the port is backup. An injected frame names its group
// for its source MAC; one naming none on a port with two active groups
// is refused.
func TestTwoGroupsOnOnePort(t *testing.T) {
	// Two ports, so a group off the session's port exists to be refused.
	d := New(slog.Default(), Config{}, map[uint32]string{1: "access0", 2: "access1"})
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 5, Replace: true, MultiGroup: true}
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 2 << 16, LcpEchoOffload: true, IPv4: true, MaxSessions: 65536, Replace: true, GroupGate: true}
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgOn("srg-1", upv1.Srg_REQUESTED_STATE_BACKUP, []string{"access0"}, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("srg", "srg-2", srgOn("srg-2", upv1.Srg_REQUESTED_STATE_ACTIVE, []string{"access0"}, "10.1.2.1")); err != nil {
		t.Fatal(err)
	}
	// The responder resolves by target in the plugin: both groups are
	// programmed on the same circuit with their own gateways, and only
	// the backup group is gated.
	assertCalls(t, api.calls, []string{
		"srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=true",
		"srg srg-1 gateway 10.1.1.1 add=true",
		"pppoe gate srg-1 backup=true",
		"srg srg-2 vmac=02:00:5e:00:01:02 members=[101] add=true",
		"srg srg-2 gateway 10.1.2.1 add=true",
		"srg srg-2 active=true",
	})
	if d.allGroupsBackupOnPort("access0") {
		t.Fatal("a port with an active group is gated")
	}

	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", func(s *upv1.PppoeSession) { s.SrgId = "srg-1" })); err != nil {
		t.Fatal(err)
	}
	two := pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.SrgId, s.PppoeSessionId, s.ClientMac = "srg-2", 43, "02:00:00:00:00:08"
		s.Addressing.Ipv4Address = "10.1.2.10"
	})
	if err := d.ApplyEntity("pppoe_session", "sess-2", two); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		strings.Replace(pppoeAdd, "local=02:fe:00:00:00:01", "local=02:00:5e:00:01:01", 1) + " srg=srg-1",
		strings.NewReplacer("id=42", "id=43", "client=02:00:00:00:00:07", "client=02:00:00:00:00:08",
			"local=02:fe:00:00:00:01", "local=02:00:5e:00:01:02", "ip=10.1.1.10", "ip=10.1.2.10").Replace(pppoeAdd) + " srg=srg-2",
	})
	for name, mutate := range map[string]func(*upv1.PppoeSession){
		"names none":             func(s *upv1.PppoeSession) {},
		"names one not held":     func(s *upv1.PppoeSession) { s.SrgId = "srg-9" },
		"names one off the port": func(s *upv1.PppoeSession) { s.SrgId = "srg-3" },
	} {
		if name == "names one off the port" {
			if err := d.ApplyEntity("srg", "srg-3", &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
				Id: "srg-3", VirtualMac: "02:00:5e:00:01:03", RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE,
				LogicalPorts: []string{"access1"}, BackupStrategy: upv1.Srg_BACKUP_STRATEGY_FULL}}}); err != nil {
				t.Fatal(err)
			}
		}
		err := d.ApplyEntity("pppoe_session", "sess-3", pppoeEntity("sess-3", func(s *upv1.PppoeSession) {
			s.PppoeSessionId, s.ClientMac = 44, "02:00:00:00:00:09"
			mutate(s)
		}))
		if err == nil {
			t.Fatalf("%s: admitted", name)
		}
		t.Logf("%s: %v", name, err)
	}

	// The punt gate holds once every group of the port is backup, and
	// the inject source follows the frame's group.
	if mac, err := d.injectSourceMAC("access0", "srg-2"); err != nil || mac.String() != "02:00:5e:00:01:02" {
		t.Fatalf("inject for the active group: %v %v", mac, err)
	}
	if _, err := d.injectSourceMAC("access0", "srg-1"); err == nil {
		t.Fatal("inject for the backup group was sourced from its MAC")
	}
	if mac, err := d.injectSourceMAC("access0", ""); err != nil || mac.String() != "02:00:5e:00:01:02" {
		t.Fatalf("inject naming no group with one active: %v %v", mac, err)
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-1", srgOn("srg-1", upv1.Srg_REQUESTED_STATE_ACTIVE, []string{"access0"}, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=true", "pppoe gate srg-1 backup=false"})
	if _, err := d.injectSourceMAC("access0", ""); err == nil {
		t.Fatal("inject naming no group with two active groups was sourced")
	}
	api.calls = nil
	if err := d.ApplyEntity("srg", "srg-2", srgOn("srg-2", upv1.Srg_REQUESTED_STATE_BACKUP, []string{"access0"}, "10.1.2.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-2 active=false", "pppoe gate srg-2 backup=true"})
	if d.allGroupsBackupOnPort("access0") {
		t.Fatal("a port with one active group is gated")
	}
	if err := d.ApplyEntity("srg", "srg-1", srgOn("srg-1", upv1.Srg_REQUESTED_STATE_BACKUP, []string{"access0"}, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	if !d.allGroupsBackupOnPort("access0") {
		t.Fatal("a port whose every group is backup is not gated")
	}
	// A group's state flip touched no session (rule 10).
	if adds := filterCalls(api.calls, "pppoe add"); len(adds) != 0 {
		t.Fatalf("a state change reinstalled sessions: %v", adds)
	}
}

// A dataplane whose bng_srg cannot hold a circuit in two groups (no
// multi_group capability, api 1.4 and before) refuses the second group
// on a port by name rather than programming a group the plugin would
// refuse circuit by circuit.
func TestSecondGroupOnAPortNeedsMultiGroup(t *testing.T) {
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 4, Replace: true}
	d.mu.Unlock()
	if err := d.ApplyEntity("srg", "srg-1", srgOn("srg-1", upv1.Srg_REQUESTED_STATE_ACTIVE, []string{"access0"})); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	err := d.ApplyEntity("srg", "srg-2", srgOn("srg-2", upv1.Srg_REQUESTED_STATE_ACTIVE, []string{"access0"}))
	if err == nil || !strings.Contains(err.Error(), "no multi_group capability") {
		t.Fatalf("second group without multi_group: %v", err)
	}
	assertCalls(t, api.calls, nil)
}

// ADR 0022 applied to the PppoeSession entity: the sessions bng_pppoe
// holds are adopted from its dump and claimed by the mirror's re-apply
// without a call; one the plugin holds in another shape is replaced;
// one on an interface that is not a circuit is left alone and counted.
func TestPppoeAdoptionClaimsTheSessionsThePluginHolds(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	held := pppoeDetail{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", TableID: 0, MTU: 1492,
		Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}
	other := held
	other.SessionID, other.ClientMAC, other.IPv4 = 43, "02:00:00:00:00:08", "10.1.1.11"
	foreign := held
	foreign.SessionID, foreign.EncapSwIfIndex = 44, 77
	api.pppoeSessions = []pppoeDetail{held, other, foreign}
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 4, LcpEchoOffload: true, Replace: true}
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pppoe != 2 || rep.Unknown != 2 || len(api.calls) != 0 {
		t.Fatalf("report %+v, calls %v", rep, api.calls)
	}

	// The mirror names the first one as it is: claimed, no call.
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if id, ok := d.circuits.pppoeIDByKey(pppoeKey{42, "02:00:00:00:00:07"}); !ok || id != "sess-1" {
		t.Fatalf("claimed session not indexed: %q %v", id, ok)
	}
	// The second one differs (another address): changed in place, the
	// one add on its own circuit (ADR 0047).
	if err := d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.PppoeSessionId, s.ClientMac, s.Addressing.Ipv4Address = 43, "02:00:00:00:00:08", "10.1.1.12"
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"pppoe add id=43 client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=5 tags=100/200/8100 ip=10.1.1.12 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9}",
	})

	// An orphan the plugin will not change stays the apply's error; a
	// plugin without replace refuses the change by name.
	api.pppoeSessions = []pppoeDetail{other}
	api.calls = nil
	d2 := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	d2.mu.Lock()
	d2.client = api
	d2.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 4, Replace: true}
	d2.mu.Unlock()
	if _, err := d2.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	changed := pppoeEntity("sess-2", func(s *upv1.PppoeSession) {
		s.PppoeSessionId, s.ClientMac, s.Addressing.Ipv4Address = 43, "02:00:00:00:00:08", "10.1.1.12"
	})
	api.failNext = "pppoe add"
	if err := d2.ApplyEntity("pppoe_session", "sess-2", changed); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-2: injected failure") {
		t.Fatalf("orphan change refused: %v", err)
	}
	if _, err := d2.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	d2.caps.Pppoe.Replace = false
	if err := d2.ApplyEntity("pppoe_session", "sess-2", changed); err == nil || !strings.Contains(err.Error(), "no replace capability") {
		t.Fatalf("change without replace: %v", err)
	}

	// The dump failing fails the adoption, like every other dump.
	api.failDump = "pppoe_sessions"
	if _, err := d2.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "adopt: injected failure at pppoe_sessions") {
		t.Fatalf("dump failure: %v", err)
	}
}

// ADR 0032 point 4 at the UP's edge: the plugin's keepalive report
// names a session by its wire identity, the driver hands the agent the
// contract's SessionEvent with the entity id; a report for a session
// the driver does not hold is counted and dropped, never guessed.
func TestKeepaliveTimeoutsBecomeSessionEvents(t *testing.T) {
	d, api := withPppoe(t)
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}

	api.keepalives = make(chan pppoeKeepalive, 4)
	d.watchKeepalives(context.Background(), api)
	api.keepalives <- pppoeKeepalive{SessionID: 42, ClientMAC: "02:00:00:00:00:07", EncapSwIfIndex: 101, Missed: 3}
	api.keepalives <- pppoeKeepalive{SessionID: 99, ClientMAC: "02:00:00:00:00:09", Missed: 3}
	close(api.keepalives)
	waitFor(t, "the events", func() bool { return d.Stats().EventsUnknown == 1 && d.Stats().EventsForwarded == 1 })
	if len(got) != 1 || got[0].GetSessionId() != "sess-1" || got[0].GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT ||
		got[0].GetDetail() != "3 echo intervals missed" || got[0].GetUpLocalTimeNs() == 0 {
		t.Fatalf("events %v", got)
	}

	// No agent hook: counted, nothing else; a watch the plugin refuses
	// is logged and the epoch goes on without events.
	d.cfg.OnSessionEvent = nil
	d.onKeepalive(pppoeKeepalive{SessionID: 42, ClientMAC: "02:00:00:00:00:07"})
	if d.Stats().EventsForwarded != 2 {
		t.Fatalf("stats %+v", d.Stats())
	}
	api.watchErr = errors.New("no events here")
	d.watchKeepalives(context.Background(), api)
}

// ADR 0147 (#1023): what bng_ipoe and bng_pppoe answer to a session's
// add is marked for the agent. A value the plugin refuses, a line
// without its tags and a feature it does not have are rejections; the
// session limit and a conflict with another session are no room; an
// interface or a table not there yet, and an error that is no answer
// of the plugin's, carry neither. The text the operator reads is the
// same either way.
func TestASessionPluginsAnswerIsMarkedForTheAgent(t *testing.T) {
	for _, c := range []struct {
		answer             error
		rejected, crowding bool
	}{
		{api.INVALID_VALUE, true, false},
		{api.INVALID_VLAN, true, false},
		{api.FEATURE_DISABLED, true, false},
		{api.LIMIT_EXCEEDED, false, true},
		{api.ENTRY_ALREADY_EXISTS, false, true},
		{api.INVALID_SW_IF_INDEX, false, false},
		{api.NO_SUCH_FIB, false, false},
		{nil, false, false},
	} {
		d, fake := withPppoe(t)
		d.mu.Lock()
		d.caps.Ipoe = ipoeCaps()
		d.mu.Unlock()
		if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
			t.Fatal(err)
		}
		ipoe := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-2", AcId: "ac-1", ClientMac: "02:00:00:00:00:08",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.20"},
		}}}
		for _, s := range []struct {
			typeName, id, call string
			entity             *upv1.Entity
		}{{"pppoe_session", "sess-1", "pppoe add", pppoeEntity("sess-1")}, {"ipoe_session", "sess-2", "ipoe add", ipoe}} {
			fake.failNext, fake.failWith = s.call, c.answer
			err := d.ApplyEntity(s.typeName, s.id, s.entity)
			if err == nil || !strings.HasPrefix(err.Error(), s.typeName+" "+s.id+": injected failure at "+s.call) {
				t.Fatalf("%s answered %v: err = %v", s.typeName, c.answer, err)
			}
			if errors.Is(err, contract.ErrRejected) != c.rejected || errors.Is(err, contract.ErrNoRoom) != c.crowding {
				t.Fatalf("%s answered %v: rejected %v, no room %v", s.typeName, c.answer, errors.Is(err, contract.ErrRejected), errors.Is(err, contract.ErrNoRoom))
			}
		}
	}
}
