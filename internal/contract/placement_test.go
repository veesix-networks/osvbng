// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func TestSessionCircuit(t *testing.T) {
	for _, c := range []struct {
		e    *upv1.Entity
		want string
	}{
		{&upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{AcId: "ac-1"}}}, "ac-1"},
		{&upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{AcId: "ac-2"}}}, "ac-2"},
		{&upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{AcId: "ac-3"}}}, "ac-3"},
		{&upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{AcId: "tg-1"}}}, "tg-1"},
		{&upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{}}}, ""},
	} {
		if got := SessionCircuit(c.e); got != c.want {
			t.Fatalf("%T: %q, want %q", c.e.GetKind(), got, c.want)
		}
	}
}

// An L2tpSession is the LNS's session (ADR 0073 point 2): it is placed
// on a UP that advertises the LNS and is counted like the other two
// subscriber kinds (reports.proto, SessionStatsReport). A tunnel is
// either role's and names no technology and no push.
func TestAnL2tpSessionNeedsTheLnsAndHasAStatsInterval(t *testing.T) {
	for typeName, want := range map[string]upv1.AccessTechnology{
		"ipoe_session":  upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE,
		"pppoe_session": upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE,
		"l2tp_session":  upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS,
		"l2gw_circuit":  upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW,
		"l2tp_tunnel":   upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED,
		"nat_mapping":   upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED,
	} {
		if got := SessionTechnology(typeName); got != want {
			t.Errorf("%s needs %v, want %v", typeName, got, want)
		}
	}
	services := &upv1.ServiceBundle{StatsIntervalSeconds: 45}
	for _, c := range []struct {
		e    *upv1.Entity
		want uint32
	}{
		{&upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Services: services}}}, 45},
		{&upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Services: services}}}, 45},
		{&upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Services: services}}}, 45},
		{&upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{}}}, 0},
		{&upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{}}}, 0},
	} {
		if got := StatsInterval(c.e); got != c.want {
			t.Errorf("%T: interval %d, want %d", c.e.GetKind(), got, c.want)
		}
	}
}

func TestCircuitParent(t *testing.T) {
	handover := func(h *upv1.Handover) *upv1.AttachmentCircuit {
		return &upv1.AttachmentCircuit{Transport: &upv1.AttachmentCircuit_Handover{Handover: h}}
	}
	for _, c := range []struct {
		ac   *upv1.AttachmentCircuit
		want string
	}{
		{handover(&upv1.Handover{Parent: &upv1.Handover_Port{Port: "access0"}}), "access0"},
		{handover(&upv1.Handover{Parent: &upv1.Handover_PseudowireHeadend{PseudowireHeadend: "pw-1"}}), "pw-1"},
		{handover(&upv1.Handover{Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: "vx-1"}}), "vx-1"},
		{handover(&upv1.Handover{}), ""},
		{&upv1.AttachmentCircuit{Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access1"}}}, "access1"},
		{&upv1.AttachmentCircuit{Transport: &upv1.AttachmentCircuit_Vxlan{Vxlan: &upv1.VxlanTransport{Vni: 7}}}, ""},
	} {
		if got := CircuitParent(c.ac); got != c.want {
			t.Fatalf("%v: %q, want %q", c.ac, got, c.want)
		}
	}
}

// session.proto, PppoeSession.handoff: a session with an l2tp member
// needs ACCESS_TECHNOLOGY_L2TP_LAC of its UP beside its own
// technology; every other entity needs nothing more.
func TestHandoffTechnology(t *testing.T) {
	bridged := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{
		Handoff: &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: "tun-1"}}}}}
	if got := HandoffTechnology(bridged); got != upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC {
		t.Errorf("a bridged session needs %v", got)
	}
	for _, e := range []*upv1.Entity{
		{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{}}},
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{}}},
		{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{}}},
	} {
		if got := HandoffTechnology(e); got != upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED {
			t.Errorf("%T needs %v", e.GetKind(), got)
		}
	}
}
