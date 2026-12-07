// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"slices"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// TestMockHoldsTheL2tpEntitiesWithTheDriversRefusals: the mock records
// the L2TP entities contract v0.15 added (ADR 0073; design/l2tp.md
// "The driver") and refuses what the VPP driver refuses by name: L2TP
// in an interface's punt protocols, a session or a LAC member before
// its tunnel, and a frame to a tunnel or a session it does not hold.
// Its default Hello advertises no L2TP, since the compose rig drives
// none. The session here is the install at the ICCN (ADR 0087 point
// 1): its circuit and no address.
func TestMockHoldsTheL2tpEntitiesWithTheDriversRefusals(t *testing.T) {
	m := NewMock()
	l2tpPunt := []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, upv1.PuntProtocol_PUNT_PROTOCOL_L2TP}
	session := &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: "s-1", TunnelId: "t-1", AcId: "tg-1"}}}
	lac := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "p-1",
		Handoff: &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: "t-1"}}}}}
	for _, tc := range []struct {
		typeName, id string
		entity       *upv1.Entity
		want         string
	}{
		{"l2tp_session", "s-1", session, `l2tp_session s-1: l2tp_tunnel "t-1" not programmed`},
		{"pppoe_session", "p-1", lac, `pppoe_session p-1: l2tp_tunnel "t-1" not programmed`},
		{"attachment_circuit", "ac-1", &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "ac-1", PuntProtocols: l2tpPunt}}},
			"attachment_circuit ac-1: punt protocol PUNT_PROTOCOL_L2TP is not an interface's"},
		{"core_interface", "ci-1", &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{Id: "ci-1", PuntProtocols: l2tpPunt}}},
			"core_interface ci-1: punt protocol PUNT_PROTOCOL_L2TP is not an interface's"},
	} {
		err := m.ApplyEntity(tc.typeName, tc.id, tc.entity)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: err = %v, want %q", tc.typeName, tc.id, err, tc.want)
		}
		if m.Has(tc.typeName, tc.id) {
			t.Errorf("%s %s: a refused entity is recorded", tc.typeName, tc.id)
		}
	}
	for want, frame := range map[string]*cpriv1.CpFrame{
		`l2tp_tunnel "t-1" is not held by this UP`:  {Target: &cpriv1.CpFrame_TunnelEntity{TunnelEntity: "t-1"}, Protocol: cpriv1.Protocol_PROTOCOL_L2TP},
		`l2tp_session "s-1" is not held by this UP`: {Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: "s-1"}, Protocol: cpriv1.Protocol_PROTOCOL_PPP},
	} {
		if err := m.Inject(frame); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("inject: err = %v, want %q", err, want)
		}
	}
	if n := len(m.Injected()); n != 0 {
		t.Fatalf("%d refused frames recorded", n)
	}

	// Held in order: the tunnel, then what names it, and the circuit.
	for _, tc := range []struct {
		typeName, id string
		entity       *upv1.Entity
	}{
		{"l2tp_tunnel", "t-1", &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "t-1"}}}},
		{"l2tp_session", "s-1", session},
		{"pppoe_session", "p-1", lac},
		{"attachment_circuit", "ac-lns", &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "ac-lns",
			Transport: &upv1.AttachmentCircuit_L2Tp{L2Tp: &upv1.L2TpTransport{LocalAddress: "192.0.2.1"}}}}}},
		{"srg", "g-1", &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "g-1",
			LocalAddresses: []*upv1.SrgLocalAddress{{Address: "192.0.2.1"}}}}}},
	} {
		if err := m.ApplyEntity(tc.typeName, tc.id, tc.entity); err != nil || !m.Has(tc.typeName, tc.id) {
			t.Fatalf("%s %s: %v", tc.typeName, tc.id, err)
		}
	}
	for _, frame := range []*cpriv1.CpFrame{
		{Target: &cpriv1.CpFrame_TunnelEntity{TunnelEntity: "t-1"}, Protocol: cpriv1.Protocol_PROTOCOL_L2TP},
		{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: "s-1"}, Protocol: cpriv1.Protocol_PROTOCOL_PPP},
	} {
		if err := m.Inject(frame); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(m.Injected()); n != 2 {
		t.Fatalf("%d frames recorded, want 2", n)
	}

	c := m.Capabilities()
	if !c.GetSrgLocalAddresses() {
		t.Fatalf("the mock does not advertise the group's local addresses it holds: %v", c)
	}
	if c.GetL2TpDataSequencing() || c.GetL2TpControlRateLimit() || c.GetL2TpDscpMarking() ||
		len(c.GetL2TpUnderlayFamilies()) != 0 || slices.Contains(c.GetTransports(), upv1.Transport_TRANSPORT_L2TP) ||
		slices.Contains(c.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC) ||
		slices.Contains(c.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS) {
		t.Fatalf("the default hello advertises l2tp: %v", c)
	}
}

// ADR 0087 points 1 and 2 at the mock, as the VPP driver answers: an
// L2tpSession that names no circuit is refused (its punts would carry
// an empty identity, rule 5); one with no address in either family is
// held, at the ICCN and as an authenticated link that outlived its
// addresses with its echo offload and its services (ADR 0040's
// amendment of 2026-12-06); the same entity again with its addressing
// takes them.
func TestMockRefusesAnL2tpSessionWithNoCircuitAndHoldsOneWithNoAddress(t *testing.T) {
	m := NewMock()
	if err := m.ApplyEntity("l2tp_tunnel", "t-1", &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "t-1"}}}); err != nil {
		t.Fatal(err)
	}
	session := func(mutate func(*upv1.L2TpSession)) *upv1.Entity {
		s := &upv1.L2TpSession{Id: "s-1", TunnelId: "t-1", AcId: "tg-1", LocalSessionId: 21, PeerSessionId: 31}
		mutate(s)
		return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: s}}
	}
	policer := &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 400, BcBytes: 1500}
	echo := &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3}
	if err := m.ApplyEntity("l2tp_session", "s-1", session(func(s *upv1.L2TpSession) { s.AcId = "" })); err == nil ||
		!strings.Contains(err.Error(), "l2tp_session s-1: no ac_id") || m.Has("l2tp_session", "s-1") {
		t.Fatalf("no circuit: err = %v", err)
	}
	if err := m.ApplyEntity("l2tp_session", "s-1", session(func(*upv1.L2TpSession) {})); err != nil {
		t.Fatalf("the session at the iccn: %v", err)
	}
	if err := m.ApplyEntity("l2tp_session", "s-1", session(func(s *upv1.L2TpSession) {
		s.LcpEchoOffload = echo
		s.Services = &upv1.ServiceBundle{UpstreamPolicer: policer, DownstreamPolicer: policer}
	})); err != nil {
		t.Fatalf("an authenticated link with no address left: %v", err)
	}
	for _, a := range []*upv1.SubscriberAddressing{
		{Ipv4Address: "10.9.0.5"}, {SlaacPrefix: "2001:db8:9::/64"}, {DelegatedPrefix: "2001:db8:a00::/56"}, {Ipv6Address: "2001:db8::5"},
	} {
		a.FramedRoutes = []string{"203.0.113.0/24"}
		if err := m.ApplyEntity("l2tp_session", "s-1", session(func(s *upv1.L2TpSession) {
			s.Addressing, s.LcpEchoOffload = a, echo
			s.Services = &upv1.ServiceBundle{UpstreamPolicer: policer, DownstreamPolicer: policer}
		})); err != nil {
			t.Fatalf("the session with %v: %v", a, err)
		}
	}
}

// ADR 0087 points 6 and 15 at the mock, as the VPP driver answers: an
// L2tpSession's ipv6_ra is held with a group, an address and a ppp_mtu
// on a dataplane that advertises nd_offload, and refused by name
// without any one of them; the session it was refused on stays as it
// was.
func TestMockRefusesAnL2tpSessionsIpv6RaWhereTheDriverDoes(t *testing.T) {
	m := NewMock()
	if err := m.ApplyEntity("l2tp_tunnel", "t-1", &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "t-1"}}}); err != nil {
		t.Fatal(err)
	}
	session := func(mutate func(*upv1.L2TpSession)) *upv1.Entity {
		s := &upv1.L2TpSession{Id: "s-1", TunnelId: "t-1", AcId: "tg-1", LocalSessionId: 21, PeerSessionId: 31,
			SrgId: "srg-1", PppMtu: 1400, Addressing: &upv1.SubscriberAddressing{SlaacPrefix: "2001:db8:9::/64"},
			Ipv6Ra: &upv1.Ipv6Ra{MaxIntervalSeconds: 6, RouterLifetimeSeconds: 18}}
		mutate(s)
		return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: s}}
	}
	for name, tc := range map[string]struct {
		mutate func(*upv1.L2TpSession)
		want   string
	}{
		"no group":   {func(s *upv1.L2TpSession) { s.SrgId = "" }, "l2tp_session s-1: ipv6_ra on a session that names no srg_id"},
		"no ppp_mtu": {func(s *upv1.L2TpSession) { s.PppMtu = 0 }, "l2tp_session s-1: ipv6_ra on a session with no ppp_mtu"},
	} {
		err := m.ApplyEntity("l2tp_session", "s-1", session(tc.mutate))
		if err == nil || !strings.Contains(err.Error(), tc.want) || m.Has("l2tp_session", "s-1") {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if err := m.ApplyEntity("l2tp_session", "s-1", session(func(*upv1.L2TpSession) {})); err != nil {
		t.Fatalf("the session with its link ra: %v", err)
	}
	caps := m.Capabilities()
	caps.NdOffload = false
	m.SetCapabilities(caps)
	err := m.ApplyEntity("l2tp_session", "s-1", session(func(*upv1.L2TpSession) {}))
	if err == nil || !strings.Contains(err.Error(), "l2tp_session s-1: ipv6_ra needs the RA of an l2tp link") {
		t.Fatalf("ipv6_ra without nd_offload: %v", err)
	}
	if err := m.ApplyEntity("l2tp_session", "s-1", session(func(s *upv1.L2TpSession) { s.Ipv6Ra = nil })); err != nil {
		t.Fatalf("the session without ipv6_ra on a dataplane with no nd_offload: %v", err)
	}
}

// ADR 0069 point 2 at the agent: a group's local address reaches the
// routing stack as its host route among the group's prefixes, in the
// address's instance with its flag and both policies and with
// advertise_only set (the dataplane owns the address, so no blackhole
// static), and its instance is one the group waits on (ADR 0066).
func TestGroupLocalAddressIsAdvertisedAsItsHostRoute(t *testing.T) {
	a, dp, r := routedAgent(t)
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	group := groupEntity("srg-1", "10.1.1.0/24")
	group.GetSrg().LocalAddresses = []*upv1.SrgLocalAddress{
		{Address: "192.0.2.1", NetworkInstance: "blue", AdvertiseWhenBackup: true, ActivePolicy: "pref-high", BackupPolicy: "pref-low"},
		{Address: "2001:db8::1"},
		{Address: "not-an-address"},
	}
	runScript(t, a, 0, []*upv1.CpMessage{welcome(), applyMsg(1, []*upv1.Entity{group})})
	prefixes, _, known := r.Group("srg-1")
	if !known || len(prefixes) != 4 {
		t.Fatalf("the group's routes %v %v", prefixes, known)
	}
	if p := prefixes[0]; p.GetPrefix() != "10.1.1.0/24" || p.GetAdvertiseOnly() {
		t.Errorf("the pool prefix %v", p)
	}
	if p := prefixes[1]; p.GetPrefix() != "192.0.2.1/32" || p.GetVrfId() != "blue" || !p.GetAdvertiseOnly() || !p.GetAdvertiseWhenBackup() ||
		p.GetActivePolicy() != "pref-high" || p.GetBackupPolicy() != "pref-low" {
		t.Errorf("the ipv4 host route %v", p)
	}
	if p := prefixes[2]; p.GetPrefix() != "2001:db8::1/128" || p.GetVrfId() != "" || !p.GetAdvertiseOnly() || p.GetAdvertiseWhenBackup() {
		t.Errorf("the ipv6 host route %v", p)
	}
	// What does not parse is the stack's to report (6.9.22), not dropped.
	if p := prefixes[3]; p.GetPrefix() != "not-an-address" {
		t.Errorf("the unparsed address %v", p)
	}
	if got := groupInstances(group.GetSrg()); len(got) != 2 || got[0] != "" || got[1] != "blue" {
		t.Errorf("the group's instances %v", got)
	}
}
