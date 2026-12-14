// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// l2tpCapsAll is bng_l2tp 1.0 with everything a test may ask of it.
func l2tpCapsAll() *L2tpCapabilities {
	return &L2tpCapabilities{APIVersion: 1 << 16, Lns: true, LacBridge: true, UnderlayIP4: true, UnderlayIP6: true,
		DataSequencing: true, ControlRateLimit: true, DscpMarking: true, LcpEchoOffload: true, ControlPunt: true,
		QosPolicer: true, QosScheduler: true, MaxTunnels: 4096, MaxSessions: 65536}
}

// withL2tp is an entity driver whose VPP answered bng_pppoe's and
// bng_l2tp's capability queries.
func withL2tp(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.L2tp = l2tpCapsAll()
	d.mu.Unlock()
	return d, api
}

func tunnelEntity(id string, mutate ...func(*upv1.L2TpTunnel)) *upv1.Entity {
	t := &upv1.L2TpTunnel{Id: id, LocalIp: "192.0.2.1", PeerIp: "198.51.100.7", LocalTunnelId: 11}
	for _, m := range mutate {
		m(t)
	}
	return &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: t}}
}

func lnsSessionEntity(id string, mutate ...func(*upv1.L2TpSession)) *upv1.Entity {
	s := &upv1.L2TpSession{Id: id, TunnelId: "t-1", LocalSessionId: 21, PeerSessionId: 31, AcId: "ac-lns",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.9.0.5"}}
	for _, m := range mutate {
		m(s)
	}
	return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: s}}
}

func lnsCircuitEntity(id string, mutate ...func(*upv1.L2TpTransport)) *upv1.Entity {
	tr := &upv1.L2TpTransport{LocalAddress: "192.0.2.1", Peers: []string{"198.51.100.0/24"}}
	for _, m := range mutate {
		m(tr)
	}
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: id, Transport: &upv1.AttachmentCircuit_L2Tp{L2Tp: tr}}}}
}

func lacEntity(id string, mutate ...func(*upv1.L2TpBridge)) *upv1.Entity {
	b := &upv1.L2TpBridge{TunnelId: "t-1", LocalSessionId: 7, PeerSessionId: 9}
	for _, m := range mutate {
		m(b)
	}
	return pppoeEntity(id, func(s *upv1.PppoeSession) {
		s.Addressing, s.LcpEchoOffload = nil, nil
		s.Handoff = &upv1.PppoeSession_L2Tp{L2Tp: b}
	})
}

const tunnelAdd = "l2tp tunnel add table=0 local=192.0.2.1 peer=198.51.100.7 id=11 peer-id=0 port=0 df=false csum=false dscp=false/0 rate=0/0"

// Rule 12 and ADR 0079 point 15 at the driver: a tunnel is one upsert,
// a re-assert is no call, the peer's id and port once learned are one
// add on the same index, and its identity and peer address never
// change in place (rfc2661 section 8.1); a delete is one call and
// idempotent.
func TestL2tpTunnelIsOneUpsert(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	assertCalls(t, api.calls, []string{tunnelAdd})

	api.calls = nil
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	assertCalls(t, api.calls, nil)

	learned := tunnelEntity("t-1", func(tn *upv1.L2TpTunnel) {
		tn.PeerTunnelId, tn.PeerPort, tn.DfBit, tn.DataChecksum = 4321, 50000, true, true
		dscp := uint32(46)
		tn.ControlDscp, tn.ControlRate, tn.ControlBurst = &dscp, 100, 20
	})
	mustApply(t, d, "l2tp_tunnel", "t-1", learned)
	assertCalls(t, api.calls, []string{
		"l2tp tunnel add table=0 local=192.0.2.1 peer=198.51.100.7 id=11 peer-id=4321 port=50000 df=true csum=true dscp=true/46 rate=100/20",
	})
	if idx, _ := d.l2tpLocked().tunnelIndex("t-1"); idx != 10 {
		t.Fatalf("the change moved the tunnel's index to %d", idx)
	}

	api.calls = nil
	mustFail(t, d.ApplyEntity("l2tp_tunnel", "t-1", tunnelEntity("t-1", func(tn *upv1.L2TpTunnel) { tn.PeerIp = "198.51.100.8" })),
		"do not change (rfc2661 section 8.1)")
	mustFail(t, d.ApplyEntity("l2tp_tunnel", "t-1", tunnelEntity("t-1", func(tn *upv1.L2TpTunnel) { tn.LocalTunnelId = 12 })),
		"do not change")
	assertCalls(t, api.calls, nil)

	if err := d.DeleteEntity("l2tp_tunnel", "t-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("l2tp_tunnel", "t-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2tp tunnel del table=0 local=192.0.2.1 id=11"})
}

// An LNS session (ADR 0073 point 2) is one upsert naming its tunnel by
// the index the tunnel's add returned; the PPP MRU defaults to
// rfc1661's 1500; a re-assert is no call; another local id is another
// session, whose old line leaves first.
func TestL2tpSessionIsOneUpsert(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil
	dscp := uint32(10)
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
		s.SrgId, s.SendSequence, s.SessionDscp = "srg-1", true, &dscp
		s.Addressing.SlaacPrefix = "2001:db8:9::/64"
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3, TxMagic: 1, RxMagic: 2}
	}))
	add := "l2tp session add tunnel=10 id=21 peer-id=31 ip=10.9.0.5 slaac=2001:db8:9::/64 pd= ip6= table=0 mtu=1500 seq=true dscp=true/10 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:1 RxMagic:2} srg=srg-1"
	assertCalls(t, api.calls, []string{add})

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
		s.SrgId, s.SendSequence, s.SessionDscp = "srg-1", true, &dscp
		s.Addressing.SlaacPrefix = "2001:db8:9::/64"
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3, TxMagic: 1, RxMagic: 2}
	}))
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.LocalSessionId = 22 }))
	assertCalls(t, api.calls, []string{
		"l2tp session del tunnel=10 id=21",
		"l2tp session add tunnel=10 id=22 peer-id=31 ip=10.9.0.5 slaac= pd= ip6= table=0 mtu=1500 seq=false dscp=false/0 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0}",
	})

	api.calls = nil
	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2tp session del tunnel=10 id=22"})
}

// ADR 0087 point 1 and rule 12: the session is installed at the ICCN
// with both ids, its circuit and no address in either family, which
// bng_l2tp takes as it stands (one add: nothing routed, no policer, no
// echo); a re-assert is no call; Commit's apply of the same entity
// with its addressing, services and echo offload is one add on the
// same index and no delete, so the session is never absent and the
// handle its PPP is redirected by stays as it was.
func TestL2tpSessionWithNoAddressIsInstalledThenAddressedInPlace(t *testing.T) {
	d, f, api := startL2tpDriver(t)
	d.mu.Lock()
	d.caps.Qos = &QosCapabilities{APIVersion: 1 << 16, Policer: true, Scheduler: true}
	d.mu.Unlock()
	atIccn := func() *upv1.Entity {
		return lnsSessionEntity("s-2", func(s *upv1.L2TpSession) {
			s.LocalSessionId, s.PeerSessionId, s.SrgId, s.Addressing = 22, 32, "srg-1", nil
		})
	}
	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-2", atIccn())
	assertCalls(t, api.calls, []string{
		"l2tp session add tunnel=10 id=22 peer-id=32 ip= slaac= pd= ip6= table=0 mtu=1500 seq=false dscp=false/0 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0} srg=srg-1",
	})
	d.l2tpMu.Lock()
	before := d.l2tpLocked().sessions["s-2"].Index
	d.l2tpMu.Unlock()

	api.calls = nil
	mustApply(t, d, "l2tp_session", "s-2", atIccn())
	assertCalls(t, api.calls, nil)

	// Its PPP is redirected and injected before it holds an address.
	lcp := []byte{0xc0, 0x21, 0x01, 0x01, 0x00, 0x04}
	f.puntAs(0, 3, protoPPP, puntKindL2tpSession, before, lcp, 1)
	if up := nextPunt(t, d); up.GetCircuit().GetAcId() != "ac-lns" || up.GetCircuit().GetL2Tp().GetSessionId() != "s-2" {
		t.Fatalf("the addressless session's arrival %v", up)
	}
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: "s-2"},
		Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: lcp}); err != nil {
		t.Fatal(err)
	}

	committed := lnsSessionEntity("s-2", func(s *upv1.L2TpSession) {
		s.LocalSessionId, s.PeerSessionId, s.SrgId = 22, 32, "srg-1"
		s.Addressing.FramedRoutes = []string{"203.0.113.0/24"}
		s.Services = &upv1.ServiceBundle{UpstreamPolicer: &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 400, BcBytes: 1500}}
		s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3, TxMagic: 1, RxMagic: 2}
	})
	mustApply(t, d, "l2tp_session", "s-2", committed)
	if len(api.calls) != 1 || !strings.HasPrefix(api.calls[0], "l2tp session add tunnel=10 id=22 peer-id=32 ip=10.9.0.5 ") ||
		!strings.Contains(api.calls[0], "echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:1 RxMagic:2}") ||
		!strings.Contains(api.calls[0], "203.0.113.0/24") {
		t.Fatalf("the addressing is not one add in place: %v", api.calls)
	}
	d.l2tpMu.Lock()
	after := d.l2tpLocked().sessions["s-2"].Index
	d.l2tpMu.Unlock()
	if after != before {
		t.Fatalf("the addressing moved the session's index from %d to %d", before, after)
	}

	// The circuit is the driver's own record, no argument of the plugin:
	// another one is no call and names the next arrival.
	api.calls = nil
	committed.GetL2TpSession().AcId = "ac-other"
	mustApply(t, d, "l2tp_session", "s-2", committed)
	assertCalls(t, api.calls, nil)
	f.puntAs(0, 3, protoPPP, puntKindL2tpSession, before, lcp, 2)
	if up := nextPunt(t, d); up.GetCircuit().GetAcId() != "ac-other" {
		t.Fatalf("the arrival after the circuit changed %v", up)
	}

	// The link outlives its addresses (ADR 0040's amendment of
	// 2026-12-06): the same session with none left keeps its echo
	// offload and its policer, one add in place on the same index.
	api.calls = nil
	bare := proto.Clone(committed).(*upv1.Entity)
	bare.GetL2TpSession().Addressing = nil
	mustApply(t, d, "l2tp_session", "s-2", bare)
	if len(api.calls) != 1 || !strings.HasPrefix(api.calls[0], "l2tp session add tunnel=10 id=22 peer-id=32 ip= slaac= pd= ip6= ") ||
		!strings.Contains(api.calls[0], "echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:1 RxMagic:2}") {
		t.Fatalf("the link with no address left is not one add in place: %v", api.calls)
	}
	d.l2tpMu.Lock()
	after = d.l2tpLocked().sessions["s-2"].Index
	d.l2tpMu.Unlock()
	if after != before {
		t.Fatalf("losing its addresses moved the session's index from %d to %d", before, after)
	}
}

// ADR 0079 point 5 and design/l2tp.md "As built (vbng #558)": a LAC
// session is two halves each naming the other's index, in the
// plugins' order (the PppoeSession, the bridge add with its index, the
// PppoeSession again with the bridge's); a re-assert is no call; a
// change of the peer's id is the one bridge add; the member leaving
// clears the access half before the tunnel half goes; a delete takes
// the access half first.
func TestLacSessionBridgesBothHalvesInThePluginsOrder(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil

	const access = "pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip= table=0 mtu=1492 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0}"
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	assertCalls(t, api.calls, []string{
		access,
		"l2tp bridge add tunnel=10 id=7 peer-id=9 access=500 dscp=false/0",
		access + " l2tp=20",
	})

	api.calls = nil
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	assertCalls(t, api.calls, nil)

	dscp := uint32(26)
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.PeerSessionId, b.SessionDscp = 10, &dscp }))
	assertCalls(t, api.calls, []string{"l2tp bridge add tunnel=10 id=7 peer-id=10 access=500 dscp=true/26"})

	// Another local id is another L2TP session: the new half first, the
	// access half names it, the old half goes last.
	api.calls = nil
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.LocalSessionId = 8 }))
	assertCalls(t, api.calls, []string{
		"l2tp bridge add tunnel=10 id=8 peer-id=9 access=500 dscp=false/0",
		access + " l2tp=21",
		"l2tp session del tunnel=10 id=7",
	})

	// The member leaves (the session terminates here again).
	api.calls = nil
	mustApply(t, d, "pppoe_session", "lac-1", pppoeEntity("lac-1"))
	assertCalls(t, api.calls, []string{pppoeAdd, "l2tp session del tunnel=10 id=8"})

	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.calls = nil
	if err := d.DeleteEntity("pppoe_session", "lac-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"pppoe del id=42 client=02:00:00:00:00:07", "l2tp session del tunnel=10 id=7"})
}

// L2TP-TR-24, L2TP-TR-15 and ADR 0071 point 4 at the driver: the
// session of a handoff is installed first with no address in either
// family, no echo and no member, which bng_pppoe takes as it stands
// (one add; its PPP control is punted and nothing is routed); a
// re-assert is no call; the member arriving is a change in place, the
// tunnel half naming the session the driver holds and the access half
// naming the tunnel half, with no delete of either.
func TestL2tpBridgeMemberIsAChangeInPlace(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil

	const access = "pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip= table=0 mtu=1492 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0}"
	pending := func() *upv1.Entity {
		return pppoeEntity("lac-1", func(s *upv1.PppoeSession) { s.Addressing, s.LcpEchoOffload = nil, nil })
	}
	mustApply(t, d, "pppoe_session", "lac-1", pending())
	assertCalls(t, api.calls, []string{access})

	api.calls = nil
	mustApply(t, d, "pppoe_session", "lac-1", pending())
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	assertCalls(t, api.calls, []string{
		"l2tp bridge add tunnel=10 id=7 peer-id=9 access=500 dscp=false/0",
		access + " l2tp=20",
	})
}

// ADR 0073 point 4: an L2TP-transport circuit is bng_l2tp's alone, one
// upsert with its peers in order; a re-assert is no call; another
// local address is another circuit, the old one gone first; a delete
// is one call.
func TestL2tpCircuitIsOneUpsert(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) {
		tr.Peers = append(tr.Peers, "203.0.113.9/32")
		tr.SetupRate, tr.SetupBurst = 50, 10
	}))
	assertCalls(t, api.calls, []string{"l2tp circuit add table=0 local=192.0.2.1 peers=198.51.100.0/24,203.0.113.9/32 rate=50/10"})

	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) {
		tr.Peers = append(tr.Peers, "203.0.113.9/32")
		tr.SetupRate, tr.SetupBurst = 50, 10
	}))
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.LocalAddress = "192.0.2.2" }))
	assertCalls(t, api.calls, []string{
		"l2tp circuit del table=0 local=192.0.2.1",
		"l2tp circuit add table=0 local=192.0.2.2 peers=198.51.100.0/24 rate=0/0",
	})

	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-lns"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"l2tp circuit del table=0 local=192.0.2.2"})
}

// Contract v0.15's refusals at the driver (design/l2tp.md "The
// contract"): each is by name, none half applied, none reaches VPP.
func TestL2tpRefusalsByName(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	api.calls = nil
	for name, tc := range map[string]struct {
		typeName string
		entity   *upv1.Entity
		want     string
	}{
		"tunnel families":  {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.PeerIp = "2001:db8::7" }), "two families"},
		"tunnel id zero":   {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.LocalTunnelId = 0 }), "rfc2661 section 3.1"},
		"tunnel id wide":   {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.PeerTunnelId = 0x10000 }), "peer tunnel id 65536"},
		"tunnel port":      {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.PeerPort = 0x10000 }), "is not a port"},
		"tunnel local":     {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.LocalIp = "nope" }), `local address "nope"`},
		"tunnel peer":      {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.PeerIp = "nope" }), `peer address "nope"`},
		"tunnel half rate": {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.ControlRate = 5 }), "both or neither"},
		"tunnel dscp":      {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { v := uint32(64); tn.ControlDscp = &v }), "six bit"},
		"tunnel vrf":       {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.VrfId = "vrf-9" }), `vrf "vrf-9" not programmed`},
		"tunnel group":     {"l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.SrgId = "srg-9" }), `srg "srg-9" not programmed`},
		"session tunnel":   {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.TunnelId = "t-9" }), `l2tp_tunnel "t-9" not programmed`},
		"session peer id":  {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.PeerSessionId = 0 }), "peer session id 0"},
		"session local id": {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.LocalSessionId = 0 }), "local session id 0"},
		"session circuit":  {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.AcId = "" }), "no ac_id"},
		"session mtu":      {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.PppMtu = 0x10000 }), "16 bit MRU"},
		"session dscp":     {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { v := uint32(99); s.SessionDscp = &v }), "six bit"},
		"session vrf":      {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.Addressing.VrfId = "vrf-9" }), `vrf "vrf-9"`},
		"session group":    {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.SrgId = "srg-9" }), `srg "srg-9"`},
		"session framed":   {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.Addressing.FramedRoutes = []string{"nope"} }), "nope"},
		"session mss": {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
			s.Services = &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: true, Ipv4Mss: 70000}}
		}), "not a 16 bit MSS"},
		"session down policer": {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
			s.Services = &upv1.ServiceBundle{DownstreamPolicer: &upv1.Policer{Type: upv1.Policer_TYPE_UNSPECIFIED, CirBps: 1, BcBytes: 1}}
		}), "downstream: "},
		"session scheduler": {"l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
			s.Services = &upv1.ServiceBundle{DownstreamScheduler: &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000400}}
		}), `scheduler profile "shaped" not programmed`},
		"circuit family": {"attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.Peers = []string{"2001:db8::/32"} }),
			"not of the local address's family"},
		"circuit peer":    {"attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.Peers = []string{"nope"} }), `peer "nope"`},
		"circuit local":   {"attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.LocalAddress = "nope" }), `local address "nope"`},
		"circuit rate":    {"attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.SetupBurst = 3 }), "both or neither"},
		"circuit vrf":     {"attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.NetworkInstance = "vrf-9" }), `vrf "vrf-9"`},
		"lac tunnel":      {"pppoe_session", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.TunnelId = "t-9" }), `l2tp_tunnel "t-9" not programmed`},
		"lac session id":  {"pppoe_session", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.PeerSessionId = 0 }), "peer session id 0"},
		"lac local id":    {"pppoe_session", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.LocalSessionId = 0x10000 }), "local session id 65536"},
		"lac dscp":        {"pppoe_session", lacEntity("lac-1", func(b *upv1.L2TpBridge) { v := uint32(64); b.SessionDscp = &v }), "six bit"},
		"circuits l2tp":   {"attachment_circuit", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_L2TP), "punt protocol PUNT_PROTOCOL_L2TP is not an interface's"},
		"session framing": {"l2tp_session", &upv1.Entity{Kind: &upv1.Entity_L2TpSession{}}, "empty entity"},
		"tunnel empty":    {"l2tp_tunnel", &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{}}, "empty entity"},
	} {
		if err := d.ApplyEntity(tc.typeName, "x", tc.entity); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	assertCalls(t, api.calls, nil)

	// What the plugin lacks is refused by name: each capability bit.
	for name, tc := range map[string]struct {
		caps     func(*L2tpCapabilities)
		typeName string
		entity   *upv1.Entity
		want     string
	}{
		"no punt": {func(c *L2tpCapabilities) { c.ControlPunt = false }, "l2tp_tunnel", tunnelEntity("t-2"), "redirects no control here"},
		"no role": {func(c *L2tpCapabilities) { c.Lns, c.LacBridge = false, false }, "l2tp_tunnel", tunnelEntity("t-2"), "neither role"},
		"no ip4":  {func(c *L2tpCapabilities) { c.UnderlayIP4 = false }, "l2tp_tunnel", tunnelEntity("t-2"), "does not carry here"},
		"no dscp": {func(c *L2tpCapabilities) { c.DscpMarking = false }, "l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { v := uint32(1); tn.ControlDscp = &v }), "does not mark"},
		"no rate": {func(c *L2tpCapabilities) { c.ControlRateLimit = false }, "l2tp_tunnel", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.ControlRate, tn.ControlBurst = 1, 1 }), "does not limit"},
		"no lns":  {func(c *L2tpCapabilities) { c.Lns = false }, "l2tp_session", lnsSessionEntity("s-1"), "terminates no session"},
		"no seq":  {func(c *L2tpCapabilities) { c.DataSequencing = false }, "l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.SendSequence = true }), "does not sequence"},
		"no echo": {func(c *L2tpCapabilities) { c.LcpEchoOffload = false }, "l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.LcpEchoOffload = &upv1.LcpEchoOffload{Enabled: true} }), "does not offload"},
		"no policer": {func(c *L2tpCapabilities) { c.QosPolicer = false }, "l2tp_session", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) {
			s.Services = &upv1.ServiceBundle{UpstreamPolicer: &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 400, BcBytes: 1500}}
		}), "bng_l2tp"},
		"no lns ac":   {func(c *L2tpCapabilities) { c.Lns = false }, "attachment_circuit", lnsCircuitEntity("ac-lns"), "needs bng_l2tp's lns"},
		"no ip4 ac":   {func(c *L2tpCapabilities) { c.UnderlayIP4 = false }, "attachment_circuit", lnsCircuitEntity("ac-lns"), "does not carry here"},
		"no peers":    {func(c *L2tpCapabilities) {}, "attachment_circuit", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.Peers = make([]string, 65) }), "at most 64"},
		"no bridge":   {func(c *L2tpCapabilities) { c.LacBridge = false }, "pppoe_session", lacEntity("lac-1"), "bridges no session"},
		"lac no dscp": {func(c *L2tpCapabilities) { c.DscpMarking = false }, "pppoe_session", lacEntity("lac-1", func(b *upv1.L2TpBridge) { v := uint32(1); b.SessionDscp = &v }), "does not mark"},
	} {
		c := l2tpCapsAll()
		tc.caps(c)
		d.mu.Lock()
		d.caps.L2tp = c
		d.mu.Unlock()
		if err := d.ApplyEntity(tc.typeName, "x", tc.entity); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	d.mu.Lock()
	d.caps.L2tp = nil
	d.mu.Unlock()
	mustFail(t, d.ApplyEntity("l2tp_tunnel", "t-2", tunnelEntity("t-2")), "bng_l2tp is not loaded")
	mustFail(t, d.ApplyEntity("l2tp_session", "s-2", lnsSessionEntity("s-2")), "bng_l2tp is not loaded")
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns")), "bng_l2tp is not loaded")
	assertCalls(t, api.calls, nil)

	// The plugin's own refusal is the entity's error and nothing is
	// recorded as applied.
	d.mu.Lock()
	d.caps.L2tp = l2tpCapsAll()
	d.mu.Unlock()
	for _, tc := range []struct {
		fail, typeName, id string
		e                  *upv1.Entity
	}{
		{"l2tp tunnel add", "l2tp_tunnel", "t-3", tunnelEntity("t-3", func(tn *upv1.L2TpTunnel) { tn.LocalTunnelId = 13 })},
		{"l2tp session add", "l2tp_session", "s-3", lnsSessionEntity("s-3")},
		{"l2tp circuit add", "attachment_circuit", "ac-3", lnsCircuitEntity("ac-3")},
	} {
		api.failNext = tc.fail
		mustFail(t, d.ApplyEntity(tc.typeName, tc.id, tc.e), "injected failure")
	}
	st := d.l2tpLocked()
	if _, ok := st.tunnels["t-3"]; ok {
		t.Fatal("a refused tunnel is held")
	}
}

// The LAC path's failures stop where they happen, each the entity's
// error by name.
func TestLacSessionFailuresAreTheEntitysError(t *testing.T) {
	for _, fail := range []string{"pppoe add", "l2tp bridge add", "l2tp=20"} {
		d, api := withL2tp(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
		mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
		api.failNext = fail
		mustFail(t, d.ApplyEntity("pppoe_session", "lac-1", lacEntity("lac-1")), "pppoe_session lac-1: ")
	}
	// The old half's delete and the member's leaving fail by name too.
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.failNext = "l2tp session del"
	mustFail(t, d.ApplyEntity("pppoe_session", "lac-1", lacEntity("lac-1", func(b *upv1.L2TpBridge) { b.LocalSessionId = 8 })), "the old l2tp half")
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.failNext = "l2tp session del"
	mustFail(t, d.ApplyEntity("pppoe_session", "lac-1", pppoeEntity("lac-1")), "the l2tp half")
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.failNext = "l2tp session del"
	mustFail(t, d.DeleteEntity("pppoe_session", "lac-1"), "the l2tp half")
	// A tunnel that still holds sessions is the plugin's refusal.
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.failNext = "l2tp tunnel del"
	mustFail(t, d.DeleteEntity("l2tp_tunnel", "t-1"), "l2tp_tunnel t-1: injected failure")
}

// startL2tpDriver is a running driver over a fake bng_punt region with
// the entity API faked, bng_l2tp loaded, and a tunnel, an LNS session
// and an L2TP circuit applied, so a test punts and injects by the
// handles the adds returned (tunnel 10, session 20, circuit 30).
func startL2tpDriver(t *testing.T) (*Driver, *fakePlugin, *fakeAPI) {
	t.Helper()
	f := newFakePlugin(t, 1, 8, 8, 256)
	d := startDriver(t, f, map[uint32]string{7: "access0"})
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.caps.L2tp = l2tpCapsAll()
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 6, Replace: true, MultiGroup: true, LocalAddress: true}
	d.mu.Unlock()
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1", func(tn *upv1.L2TpTunnel) { tn.SrgId = "srg-1" }))
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1"))
	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns"))
	return d, f, api
}

func nextPunt(t *testing.T, d *Driver) *cpriv1.UpFrame {
	t.Helper()
	select {
	case up := <-d.Punts():
		return up
	case <-time.After(5 * time.Second):
		t.Fatal("no punt")
	}
	return nil
}

// l2tpSender is bng_punt_l2tp_peer_t as bng_l2tp writes it in front of
// a control message: the address in network order with an IPv4 one in
// the first four octets, the port in network order, the family.
func l2tpSender(addr string, port uint16) []byte {
	b := make([]byte, l2tpPeerPrefixSize)
	a := netip.MustParseAddr(addr)
	copy(b, a.AsSlice())
	binary.BigEndian.PutUint16(b[16:], port)
	if a.Is6() {
		b[18] = 1
	}
	return b
}

// L2TP-TR-13 (TR-459 R-47; ADR 0080 point 5): each kind of arrival
// inside a tunnel reaches the CP named by the entity ids the driver
// applied, never by the handle: a control message by its tunnel, an
// LNS session's PPP by its tunnel and session and the circuit its
// entity names (ADR 0087 point 2), a first SCCRQ by its circuit and
// its sender (L2TP-TR-12). A control message of either kind has the sender bng_punt
// put in front of it, which is stripped from the payload.
func TestL2tpArrivalResolvesTheHandleToTheEntityId(t *testing.T) {
	d, f, _ := startL2tpDriver(t)

	sccrq := []byte{0xc8, 0x02, 0x00, 0x14, 0x00, 0x00, 0x00, 0x00}
	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 10, append(l2tpSender("198.51.100.7", 1701), sccrq...), 41)
	up := nextPunt(t, d)
	if a := up.GetCircuit().GetL2Tp(); a.GetTunnelId() != "t-1" || a.GetSessionId() != "" || up.GetCircuit().GetAcId() != "" ||
		up.GetProtocol() != cpriv1.Protocol_PROTOCOL_L2TP || !bytes.Equal(up.GetPayload(), sccrq) || up.GetRxNs() != 41 {
		t.Fatalf("tunnel arrival %v", up)
	}

	lcp := []byte{0xc0, 0x21, 0x09, 0x01, 0x00, 0x08, 0x00, 0x00, 0x00, 0x07}
	f.puntAs(0, 3, protoPPP, puntKindL2tpSession, 20, lcp, 42)
	up = nextPunt(t, d)
	if a := up.GetCircuit().GetL2Tp(); a.GetTunnelId() != "t-1" || a.GetSessionId() != "s-1" || up.GetCircuit().GetAcId() != "ac-lns" ||
		up.GetProtocol() != cpriv1.Protocol_PROTOCOL_PPP || !bytes.Equal(up.GetPayload(), lcp) {
		t.Fatalf("session arrival %v", up)
	}

	// bng_punt_l2tp_peer_t: the address, the port in network order, the
	// family; an IPv4 sender in the first four octets.
	sender := make([]byte, l2tpPeerPrefixSize)
	copy(sender, []byte{198, 51, 100, 7})
	sender[16], sender[17] = 0x06, 0xa5
	f.puntAs(0, 3, protoL2TP, puntKindL2tpCircuit, 30, append(sender, sccrq...), 43)
	up = nextPunt(t, d)
	if a := up.GetCircuit().GetL2Tp(); a.GetTunnelId() != "" || a.GetPeerAddress() != "198.51.100.7" || a.GetPeerPort() != 1701 ||
		up.GetCircuit().GetAcId() != "ac-lns" || !bytes.Equal(up.GetPayload(), sccrq) {
		t.Fatalf("circuit arrival %v", up)
	}

	sender6 := make([]byte, l2tpPeerPrefixSize)
	copy(sender6, []byte{0x20, 0x01, 0x0d, 0xb8, 15: 7})
	sender6[16], sender6[17], sender6[18] = 0xc3, 0x50, 1
	f.puntAs(0, 3, protoL2TP, puntKindL2tpCircuit, 30, append(sender6, sccrq...), 44)
	up = nextPunt(t, d)
	if a := up.GetCircuit().GetL2Tp(); a.GetPeerAddress() != "2001:db8::7" || a.GetPeerPort() != 50000 {
		t.Fatalf("ipv6 sender %v", up)
	}
	if s := d.Stats(); s.L2tpUnresolved != 0 || s.Punted != 4 {
		t.Fatalf("stats %+v", s)
	}
}

// L2TP-184, L2TP-SEC-7 (rfc2661 section 8.1; ADR 0073 point 1, ADR
// 0079 point 2) at the driver's edge: an LNS answers our SCCRQ from a
// port of its choosing, the tunnel's entity says nothing of it yet,
// and the arrival of the held tunnel's control message carries the
// port the datagram came from, in either family. Without it the CP
// has nothing to learn the port from and sends to 1701 for ever.
func TestAHeldTunnelsArrivalCarriesTheSendersPort(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	sccrp := []byte{0xc8, 0x02, 0x00, 0x0c, 0x00, 0x0b, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}
	for _, c := range []struct {
		addr string
		port uint16
	}{
		{"198.51.100.7", 40001},
		{"2001:db8::7", 50000},
	} {
		f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 10, append(l2tpSender(c.addr, c.port), sccrp...), 1)
		up := nextPunt(t, d)
		a := up.GetCircuit().GetL2Tp()
		if a.GetTunnelId() != "t-1" || a.GetPeerAddress() != c.addr || a.GetPeerPort() != uint32(c.port) || !bytes.Equal(up.GetPayload(), sccrp) {
			t.Fatalf("sender %s port %d: arrival %v", c.addr, c.port, up)
		}
	}
}

// L2TP-184, L2TP-SEC-7 (ADR 0073 point 1; rule 12): the port the CP
// learned from that arrival comes back on the same entity and is one
// add on the tunnel's index, never a delete and an add, so the
// tunnel's sessions and the handle its arrivals resolve by stay as
// they were; the same entity again is no call.
func TestL2tpPeerPortChangesInPlace(t *testing.T) {
	d, f, api := startL2tpDriver(t)
	before, _ := d.l2tpLocked().tunnelIndex("t-1")
	withPort := func(tn *upv1.L2TpTunnel) { tn.SrgId, tn.PeerTunnelId, tn.PeerPort = "srg-1", 4321, 40001 }

	api.calls = nil
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1", withPort))
	assertCalls(t, api.calls, []string{
		"l2tp tunnel add table=0 local=192.0.2.1 peer=198.51.100.7 id=11 peer-id=4321 port=40001 df=false csum=false dscp=false/0 rate=0/0",
	})
	if after, _ := d.l2tpLocked().tunnelIndex("t-1"); after != before {
		t.Fatalf("the port moved the tunnel's index from %d to %d", before, after)
	}

	api.calls = nil
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1", withPort))
	assertCalls(t, api.calls, nil)

	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, before, append(l2tpSender("198.51.100.7", 40001), 0xc8, 0x02), 1)
	if a := nextPunt(t, d).GetCircuit().GetL2Tp(); a.GetTunnelId() != "t-1" || a.GetPeerPort() != 40001 {
		t.Fatalf("after the port is learned: %v", a)
	}
}

// ADR 0080 point 5 and rule 5: a handle this life did not hand out, a
// protocol that does not go with its kind, a control arrival of a
// circuit or a tunnel with no sender and a kind the driver does not
// know are each dropped and counted, never sent with an empty or
// guessed identity.
func TestL2tpUnresolvedHandleIsDroppedAndCounted(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 999, []byte{0xc8, 0x02}, 1)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpSession, 20, []byte{0xc0, 0x21}, 2)
	f.puntAs(0, 3, protoPPP, puntKindL2tpCircuit, 30, []byte{0xc0, 0x21}, 3)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpCircuit, 30, []byte{1, 2, 3}, 4)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpSession, 999, []byte{0xc0, 0x21}, 5)
	f.puntAs(0, 3, protoL2TP, 9, 10, []byte{0xc8, 0x02}, 6)
	f.puntAs(0, 3, 77, puntKindL2tpTunnel, 10, []byte{0xc8, 0x02}, 7)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 10, []byte{0xc8, 0x02}, 8)
	waitFor(t, "eight drops", func() bool { return d.Stats().L2tpUnresolved == 8 })
	select {
	case up := <-d.Punts():
		t.Fatalf("an unresolved arrival reached the cp: %v", up)
	default:
	}

	// A deleted entity's handle names nothing from then on.
	if err := d.DeleteEntity("l2tp_session", "s-1"); err != nil {
		t.Fatal(err)
	}
	f.puntAs(0, 3, protoPPP, puntKindL2tpSession, 20, []byte{0xc0, 0x21}, 9)
	waitFor(t, "the deleted session's drop", func() bool { return d.Stats().L2tpUnresolved == 9 })
}

// ADR 0080 point 7 (L2TP-TR-23's control half): a backup member holds
// the tunnel and matches the same packets; what it redirects is
// dropped and counted at the edge, the group read from the entity the
// arrival names (the tunnel's for control and PPP, the circuit's
// through the group's local addresses); active again, it passes.
func TestL2tpArrivalOfABackupGroupIsDroppedAndCounted(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
	// The circuit's address as a local address of the group, as bng_srg
	// holds it (the entity's form needs a network instance's table,
	// which srg_local_test.go covers).
	d.srgMu.Lock()
	d.srgs["srg-1"].locals = []srgLocal{{table: 0, address: "192.0.2.1"}}
	d.srgMu.Unlock()

	sender := make([]byte, l2tpPeerPrefixSize)
	copy(sender, []byte{198, 51, 100, 7})
	control := append(append([]byte(nil), sender...), 0xc8, 0x02)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 10, control, 1)
	f.puntAs(0, 3, protoPPP, puntKindL2tpSession, 20, []byte{0xc0, 0x21}, 2)
	f.puntAs(0, 3, protoL2TP, puntKindL2tpCircuit, 30, control, 3)
	waitFor(t, "three backup drops", func() bool { return d.Stats().BackupDrops == 3 })

	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	f.puntAs(0, 3, protoL2TP, puntKindL2tpTunnel, 10, control, 4)
	if up := nextPunt(t, d); up.GetCircuit().GetL2Tp().GetTunnelId() != "t-1" {
		t.Fatalf("active again: %v", up)
	}
}

// ADR 0080 point 6: a CpFrame to a tunnel or a session entity leaves
// on the egress ring with the handle and the v3 flag, the payload as
// the CP wrote it; an entity this driver does not hold, or a protocol
// the target does not carry, is refused by name and counted.
func TestInjectAddressesL2tpEntitiesByHandle(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	scccn := []byte{0xc8, 0x02, 0x00, 0x0c, 0x10, 0xe1, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01}
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_TunnelEntity{TunnelEntity: "t-1"},
		Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: scccn}); err != nil {
		t.Fatal(err)
	}
	lcp := []byte{0xc0, 0x21, 0x0a, 0x01, 0x00, 0x08, 0, 0, 0, 7}
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: "s-1"},
		Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: lcp}); err != nil {
		t.Fatal(err)
	}
	out := f.readEgress()
	if len(out) != 2 || out[0].SwIfIndex != 10 || out[0].Flags != egressFlagL2tpTunnel || !bytes.Equal(out[0].Payload, scccn) ||
		out[1].SwIfIndex != 20 || out[1].Flags != egressFlagL2tpSession || !bytes.Equal(out[1].Payload, lcp) {
		t.Fatalf("egress %+v", out)
	}

	mustFail(t, d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_TunnelEntity{TunnelEntity: "t-1"},
		Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: lcp}), "takes PROTOCOL_L2TP")
	mustFail(t, d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: "s-1"},
		Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: scccn}), "takes PROTOCOL_PPP")
	if s := d.Stats(); s.InjectDrops != 2 || s.Injected != 2 {
		t.Fatalf("drops=%d injected=%d", s.InjectDrops, s.Injected)
	}
	if _, _, err := d.l2tpInject(&cpriv1.CpFrame{}); err == nil {
		t.Fatal("a frame with no l2tp target resolved")
	}
}

// ADR 0087's amendment of 2026-12-14 (osvbng #666): a frame for a
// tunnel or a session this driver has not been handed yet is held for
// the entity and leaves, in the order it came, when the entity is
// applied; an entity takes four at most; a frame past its two seconds
// is dropped and counted, at the apply or at the next sweep.
func TestAFrameForAnL2tpEntityNotAppliedYetIsHeldForIt(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	session := func(id string, n byte) *cpriv1.CpFrame {
		return &cpriv1.CpFrame{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: id},
			Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: []byte{0xc0, 0x21, 0x01, n, 0x00, 0x04}}
	}
	sccrp := []byte{0xc8, 0x02, 0x00, 0x0c, 0x10, 0xe1, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}
	for n := byte(1); n <= 4; n++ {
		if err := d.Inject(session("s-2", n)); err != nil {
			t.Fatalf("frame %d for a session not applied yet: %v", n, err)
		}
	}
	mustFail(t, d.Inject(session("s-2", 5)), `l2tp_session "s-2" is not held by this UP`)
	if err := d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_TunnelEntity{TunnelEntity: "t-2"},
		Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: sccrp}); err != nil {
		t.Fatalf("a control message for a tunnel not applied yet: %v", err)
	}
	if s, out := d.Stats(), f.readEgress(); s.InjectHeld != 5 || s.InjectDrops != 1 || s.Injected != 0 || len(out) != 0 {
		t.Fatalf("held=%d drops=%d injected=%d egress=%d", s.InjectHeld, s.InjectDrops, s.Injected, len(out))
	}

	// The applies send what was held, each entity's in its order.
	mustApply(t, d, "l2tp_session", "s-2", lnsSessionEntity("s-2", func(s *upv1.L2TpSession) { s.LocalSessionId, s.PeerSessionId = 22, 32 }))
	out := f.readEgress()
	if len(out) != 4 {
		t.Fatalf("%d frames left for the applied session, want 4", len(out))
	}
	for i, o := range out {
		if o.Flags != egressFlagL2tpSession || o.Payload[3] != byte(i+1) {
			t.Fatalf("frame %d of the applied session: %+v", i, o)
		}
	}
	mustApply(t, d, "l2tp_tunnel", "t-2", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.SrgId, tn.LocalTunnelId, tn.PeerIp = "srg-1", 12, "198.51.100.8" }))
	if out := f.readEgress(); len(out) != 1 || out[0].Flags != egressFlagL2tpTunnel || !bytes.Equal(out[0].Payload, sccrp) {
		t.Fatalf("the applied tunnel's control message: %+v", out)
	}
	if s := d.Stats(); s.Injected != 5 || s.InjectDrops != 1 || d.heldCount != 0 || len(d.held) != 0 {
		t.Fatalf("after the applies: injected=%d drops=%d held=%d", s.Injected, s.InjectDrops, d.heldCount)
	}

	// Past its two seconds: dropped at the apply.
	if err := d.Inject(session("s-3", 1)); err != nil {
		t.Fatal(err)
	}
	d.heldMu.Lock()
	d.held["s-3"][0].until = time.Now().Add(-time.Second)
	d.heldMu.Unlock()
	mustApply(t, d, "l2tp_session", "s-3", lnsSessionEntity("s-3", func(s *upv1.L2TpSession) { s.LocalSessionId, s.PeerSessionId = 23, 33 }))
	if s, out := d.Stats(), f.readEgress(); s.InjectDrops != 2 || len(out) != 0 || d.heldCount != 0 {
		t.Fatalf("a frame past its bound at the apply: drops=%d egress=%d held=%d", s.InjectDrops, len(out), d.heldCount)
	}
	// And for an entity that never arrives: dropped by the sweep the
	// next held frame runs.
	if err := d.Inject(session("s-4", 1)); err != nil {
		t.Fatal(err)
	}
	d.heldMu.Lock()
	d.held["s-4"][0].until = time.Now().Add(-time.Second)
	d.heldSwept = time.Now().Add(-2 * l2tpHoldFor)
	d.heldMu.Unlock()
	if err := d.Inject(session("s-5", 1)); err != nil {
		t.Fatal(err)
	}
	if s := d.Stats(); s.InjectDrops != 3 || d.heldCount != 1 || len(d.held["s-4"]) != 0 || len(d.held["s-5"]) != 1 {
		t.Fatalf("after the sweep: drops=%d held=%d", s.InjectDrops, d.heldCount)
	}
}

// ADR 0073 point 8: the Hello carries bng_l2tp's own bits, the LAC with
// the bridge, the LNS and the L2TP transport with the terminating
// mode; nothing L2TP without the control redirect or without the
// plugin; an LNS whose plugin polices nothing takes the policer bit
// down with it. design/l2tp.md reading 12, L2TP-TR-8: the LNS
// technology is advertised only by a bng_l2tp that says both lns and
// lcp_echo_offload, the transport by lns alone, and the Hello's own
// lcp_echo_offload bit is bng_pppoe's answer whatever bng_l2tp says.
func TestCapabilitiesAdvertiseL2tpFromThePlugin(t *testing.T) {
	d, _ := withL2tp(t)
	d.mu.Lock()
	d.caps.Qos = &QosCapabilities{APIVersion: 1 << 16, Policer: true, Scheduler: true}
	d.caps.Pppoe.QosPolicer, d.caps.Pppoe.QosScheduler = true, true
	d.mu.Unlock()
	c := d.Capabilities()
	has := func(at upv1.AccessTechnology) bool {
		for _, x := range c.GetAccessTechnologies() {
			if x == at {
				return true
			}
		}
		return false
	}
	l2tpTransport := false
	for _, tr := range c.GetTransports() {
		l2tpTransport = l2tpTransport || tr == upv1.Transport_TRANSPORT_L2TP
	}
	if !has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC) || !has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS) || !l2tpTransport ||
		!c.GetL2TpDataSequencing() || !c.GetL2TpControlRateLimit() || !c.GetL2TpDscpMarking() || len(c.GetL2TpUnderlayFamilies()) != 2 ||
		c.GetPluginVersions()["bng_l2tp"] != "1.0" || !c.GetQosPolicer() || !c.GetQosScheduler() {
		t.Fatalf("capabilities %v", c)
	}

	for name, tc := range map[string]struct {
		lns, echo, technology, transport bool
	}{
		"lns and the echo offload": {true, true, true, true},
		"lns without the offload":  {true, false, false, false},
		"the offload without lns":  {false, true, false, false},
		"neither of the two":       {false, false, false, false},
	} {
		d.mu.Lock()
		d.caps.L2tp.Lns, d.caps.L2tp.LcpEchoOffload = tc.lns, tc.echo
		pppoeEcho := d.caps.Pppoe.LcpEchoOffload
		d.mu.Unlock()
		c = d.Capabilities()
		l2tpTransport = false
		for _, tr := range c.GetTransports() {
			l2tpTransport = l2tpTransport || tr == upv1.Transport_TRANSPORT_L2TP
		}
		if has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS) != tc.technology || l2tpTransport != tc.transport ||
			!has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC) || c.GetLcpEchoOffload() != pppoeEcho {
			t.Fatalf("%s: capabilities %v", name, c)
		}
	}

	d.mu.Lock()
	d.caps.L2tp.Lns, d.caps.L2tp.LcpEchoOffload, d.caps.L2tp.UnderlayIP6, d.caps.L2tp.QosPolicer = false, true, false, false
	d.mu.Unlock()
	c = d.Capabilities()
	if has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS) || !has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC) ||
		len(c.GetL2TpUnderlayFamilies()) != 1 || c.GetQosPolicer() {
		t.Fatalf("lac only %v", c)
	}

	d.mu.Lock()
	d.caps.L2tp.ControlPunt = false
	d.mu.Unlock()
	c = d.Capabilities()
	if has(upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC) || c.GetL2TpDataSequencing() || len(c.GetL2TpUnderlayFamilies()) != 0 {
		t.Fatalf("no redirect %v", c)
	}
}

// TR-459 R-108 on bng_l2tp: the echo offload's gate follows the group,
// one call per change beside bng_pppoe's, none for a state it is in.
func TestL2tpEchoGateFollowsTheGroup(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
	if !containsCall(api.calls, "l2tp gate srg-1 backup=true") {
		t.Fatalf("calls %v", api.calls)
	}
	api.calls = nil
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
	if hasCallWith(api.calls, "l2tp gate") {
		t.Fatalf("a re-assert gated again: %v", api.calls)
	}
	mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE))
	if !containsCall(api.calls, "l2tp gate srg-1 backup=false") {
		t.Fatalf("calls %v", api.calls)
	}
	api.failNext = "l2tp gate"
	mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)), "l2tp gate on srg-1")
}

func hasCallWith(calls []string, s string) bool {
	for _, c := range calls {
		if strings.Contains(c, s) {
			return true
		}
	}
	return false
}

// ADR 0022 applied to bng_l2tp: after an agent restart what the plugin
// holds is adopted and claimed by the mirror's re-apply without a
// call, the bridged session through its PppoeSession, and the backup
// gate as the plugin holds it.
func TestL2tpAdoptionClaimsWithoutACall(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	tunnel := l2tpTunnelArgs{Local: "192.0.2.1", Peer: "198.51.100.7", LocalID: 11}
	api.l2tpTunnels = map[uint32]l2tpTunnelArgs{4: tunnel}
	api.l2tpCircuits = map[uint32]l2tpCircuitArgs{6: {Local: "192.0.2.1", Peers: "198.51.100.0/24"}}
	api.pppoeSessions = []pppoeDetail{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, MTU: 1492, L2tpBridged: true, L2tpIndex: 9}}
	api.l2tpSessions = []l2tpHeldSession{
		{Index: 8, Term: l2tpSessionArgs{TunnelIndex: 4, LocalID: 21, PeerID: 31, IPv4: "10.9.0.5", MTU: 1500}},
		{Index: 9, Bridged: true, Bridge: l2tpBridgeArgs{TunnelIndex: 4, LocalID: 7, PeerID: 9, Access: 500}},
	}
	api.l2tpBackup = []string{"srg-9"}
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 2 << 16, Replace: true}
	d.caps.L2tp = l2tpCapsAll()
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.L2tp != 4 || len(api.calls) != 0 || !d.l2tpGated["srg-9"] {
		t.Fatalf("report %+v, calls %v", rep, api.calls)
	}

	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1"))
	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns"))
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	assertCalls(t, api.calls, nil)
	st := d.l2tpLocked()
	if st.tunnelAt[4] != "t-1" || st.sessionAt[8] != "s-1" || st.circuitAt[6] != "ac-lns" {
		t.Fatalf("handles %v %v %v", st.tunnelAt, st.sessionAt, st.circuitAt)
	}

	// Each dump's failure is adoption's.
	for _, dump := range []string{"l2tp_tunnels", "l2tp_sessions", "l2tp_circuits", "l2tp_groups"} {
		api.failDump = dump
		if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), dump) && !strings.Contains(err.Error(), "injected") {
			t.Fatalf("%s: %v", dump, err)
		}
	}
}

// ADR 0073 point 9: SessionCounters serves the L2tpSession kind from
// bng_l2tp's per-session counters, nothing for a session not held.
func TestL2tpSessionCounters(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1"))
	api.l2tpSessions = []l2tpHeldSession{
		{Index: 20, Counters: l2tpCounters{RxPackets: 3, RxBytes: 300, TxPackets: 4, TxBytes: 400, Rx6Packets: 5, Tx6Bytes: 600}},
		{Index: 21, Bridged: true},
	}
	c, ok := sessionCounters(d, "l2tp_session", "s-1")
	if !ok || c.GetIpv4RxPackets() != 3 || c.GetIpv4TxBytes() != 400 || c.GetIpv6RxPackets() != 5 || c.GetIpv6TxBytes() != 600 {
		t.Fatalf("counters %v %v", c, ok)
	}
	if _, ok := sessionCounters(d, "l2tp_session", "s-9"); ok {
		t.Fatal("counters for a session not held")
	}
	api.l2tpSessions = nil
	if _, ok := sessionCounters(d, "l2tp_session", "s-1"); ok {
		t.Fatal("counters for a session the plugin no longer counts")
	}
	api.failDump = "l2tp_counters"
	if _, ok := sessionCounters(d, "l2tp_session", "s-1"); ok {
		t.Fatal("counters from a failed read")
	}
}

// TR-459 4.5.39: bng_l2tp's keepalive timeout reaches the agent as the
// session's SessionEvent by its entity id; one for an index this
// driver does not hold is dropped and counted.
func TestL2tpKeepaliveBecomesASessionEvent(t *testing.T) {
	d, _ := withL2tp(t)
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1"))
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	events := make(chan l2tpKeepalive, 2)
	api := &fakeAPI{l2tpKeepalives: events}
	events <- l2tpKeepalive{SessionIndex: 20, Missed: 3}
	events <- l2tpKeepalive{SessionIndex: 99, Missed: 3}
	close(events)
	d.watchL2tpKeepalives(context.Background(), api)
	waitFor(t, "both events", func() bool { s := d.Stats(); return s.EventsForwarded+s.EventsUnknown == 2 })
	if len(got) != 1 || got[0].GetSessionId() != "s-1" || got[0].GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
		t.Fatalf("events %v", got)
	}
	api.watchErr = context.Canceled
	d.watchL2tpKeepalives(context.Background(), api)
	// With no one listening the event is still counted as forwarded.
	d.cfg.OnSessionEvent = nil
	d.onL2tpKeepalive(l2tpKeepalive{SessionIndex: 20, Missed: 4})
	if d.Stats().EventsForwarded != 2 {
		t.Fatalf("forwarded %d", d.Stats().EventsForwarded)
	}
}

// The paths between the happy ones: a named instance resolves to its
// table; every apply and every held delete needs the API and says so
// without it, while a delete of what is not held succeeds; a failed
// delete on the way to another key is the entity's error; the
// counters need the API too.
func TestL2tpPathsBetween(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "vrf", "vrf-1", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}})
	api.calls = nil
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1", func(tn *upv1.L2TpTunnel) { tn.VrfId = "vrf-1" }))
	if !strings.Contains(api.calls[0], "table=1 ") {
		t.Fatalf("calls %v", api.calls)
	}
	mustApply(t, d, "l2tp_session", "s-1", lnsSessionEntity("s-1"))
	mustApply(t, d, "attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns"))

	api.failNext = "l2tp session del"
	mustFail(t, d.ApplyEntity("l2tp_session", "s-1", lnsSessionEntity("s-1", func(s *upv1.L2TpSession) { s.LocalSessionId = 22 })),
		"l2tp_session s-1: injected failure")
	api.failNext = "l2tp circuit del"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-lns", lnsCircuitEntity("ac-lns", func(tr *upv1.L2TpTransport) { tr.LocalAddress = "192.0.2.9" })),
		"attachment_circuit ac-lns: injected failure")
	for _, tc := range []struct{ typeName, id, fail string }{
		{"l2tp_session", "s-1", "l2tp session del"},
		{"attachment_circuit", "ac-lns", "l2tp circuit del"},
	} {
		api.failNext = tc.fail
		mustFail(t, d.DeleteEntity(tc.typeName, tc.id), "injected failure")
	}
	api.failNext = ""

	api.l2tpSessions = []l2tpHeldSession{{Index: 20, Counters: l2tpCounters{RxPackets: 1}}}
	if _, ok := sessionCounters(d, "l2tp_session", "s-1"); !ok {
		t.Fatal("no counters")
	}

	disconnect(d)
	if _, ok := sessionCounters(d, "l2tp_session", "s-1"); ok {
		t.Fatal("counters with no api")
	}
	for _, tc := range []struct {
		typeName, id string
		e            *upv1.Entity
	}{
		{"l2tp_tunnel", "t-2", tunnelEntity("t-2", func(tn *upv1.L2TpTunnel) { tn.LocalTunnelId = 12 })},
		{"l2tp_session", "s-2", lnsSessionEntity("s-2")},
		{"attachment_circuit", "ac-2", lnsCircuitEntity("ac-2")},
		{"pppoe_session", "lac-1", lacEntity("lac-1")},
	} {
		mustFail(t, d.ApplyEntity(tc.typeName, tc.id, tc.e), "not connected")
	}
	for _, tc := range []struct{ typeName, id string }{
		{"l2tp_tunnel", "t-1"}, {"l2tp_session", "s-1"}, {"attachment_circuit", "ac-lns"},
	} {
		mustFail(t, d.DeleteEntity(tc.typeName, tc.id), "not connected")
	}
	for _, tc := range []struct{ typeName, id string }{
		{"l2tp_tunnel", "t-9"}, {"l2tp_session", "s-9"},
	} {
		if err := d.DeleteEntity(tc.typeName, tc.id); err != nil {
			t.Fatalf("%s %s not held: %v", tc.typeName, tc.id, err)
		}
	}
}

// A LAC session that becomes another PPPoE session (rfc2516 section 4:
// another id is another session) takes its old access half and the
// tunnel half with it before the new one is built; a refused teardown
// is the entity's error.
func TestLacSessionOfAnotherIdentityIsRebuilt(t *testing.T) {
	d, api := withL2tp(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	api.calls = nil
	other := lacEntity("lac-1")
	other.GetPppoeSession().PppoeSessionId = 43
	mustApply(t, d, "pppoe_session", "lac-1", other)
	const access = "pppoe add id=43 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip= table=0 mtu=1492 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0}"
	assertCalls(t, api.calls, []string{
		"pppoe del id=42 client=02:00:00:00:00:07",
		"l2tp session del tunnel=10 id=7",
		access,
		"l2tp bridge add tunnel=10 id=7 peer-id=9 access=501 dscp=false/0",
		access + " l2tp=20",
	})
	api.failNext = "pppoe del"
	mustFail(t, d.ApplyEntity("pppoe_session", "lac-1", lacEntity("lac-1")), "pppoe_session lac-1: injected failure")
}

// An adopted bridged session whose tunnel half the plugin no longer
// holds is adopted as the access half alone, and the entity's re-apply
// builds the tunnel half again.
func TestLacAdoptionWithoutItsTunnelHalf(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	api.l2tpTunnels = map[uint32]l2tpTunnelArgs{4: {Local: "192.0.2.1", Peer: "198.51.100.7", LocalID: 11}}
	api.pppoeSessions = []pppoeDetail{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, MTU: 1492, L2tpBridged: true, L2tpIndex: 77}}
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 2 << 16, Replace: true}
	d.caps.L2tp = l2tpCapsAll()
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "l2tp_tunnel", "t-1", tunnelEntity("t-1"))
	mustApply(t, d, "pppoe_session", "lac-1", lacEntity("lac-1"))
	assertCalls(t, api.calls, []string{
		"l2tp bridge add tunnel=4 id=7 peer-id=9 access=500 dscp=false/0",
		"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=5 tags=100/200/8100 ip= table=0 mtu=1492 echo={Enabled:false Interval:0 MaxMissed:0 TxMagic:0 RxMagic:0} l2tp=20",
	})
}
