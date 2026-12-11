// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"net"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// DHCPv6 relayed from inside an LNS session (ADR 0106; research/
// ppp-dhcpv6-relay.md, the PPR ledger): the PPP relay is one
// implementation for both frontends (dhcpv6.ServePPP, UpstreamPPP), so
// what is proven here is the LNS's own part: the session's facts, the
// reply taken by the record's key and delivered at the entity.

var (
	lnsRelayGateway = net.ParseIP("2001:db8:f::1")
	lnsRelayServer  = net.ParseIP("2001:db8:ffff::547")
	lnsKeaDUID      = []byte{0, 1, 0, 1, 1, 2, 3, 4, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
)

// lnsGateway6 gives the tunnel group's unnumbered interface the IPv6
// address its sessions' DHCPv6 is relayed from.
const lnsGateway6 = `{"network-instances": {"network-instance": [{"config": {"name": "default"}, "interfaces": {"interface": [
  {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:f::1/128"]}}]}}]}}`

// offering stands where the ipoe frontend stands on a CP: the frontend
// of the DHCPV6 protocol, which offers a server's reply that is no
// transaction of its own to the frontends that relay.
type offering struct {
	accessFrontend
	taken []bool
}

func (f *offering) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_DHCPV6}
}
func (f *offering) AccessProtocol() string { return "IPOE" }
func (f *offering) HandleFrame(fctx *pipeline.FrameContext) {
	f.taken = append(f.taken, fctx.OfferReply())
}

// forward is the one datagram the session's message drew toward a
// network instance, taken off what the station injected.
func (st *station) forward(what string) *dhcpv6.Message {
	st.t.Helper()
	var frame *cpriv1.CpFrame
	st.eventually(what, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		for i, f := range st.access {
			if _, routed := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); routed {
				frame = f
				st.access = append(st.access[:i:i], st.access[i+1:]...)
				return true
			}
		}
		return false
	})
	p := frame.GetPayload()
	if len(p) < 48 || !net.IP(p[8:24]).Equal(lnsRelayGateway) || !net.IP(p[24:40]).Equal(lnsRelayServer) {
		st.t.Fatalf("%s: forward addressed %x", what, p[:40])
	}
	m, err := dhcpv6.ParseMessage(p[48:])
	if err != nil || len(m.Relays) != 1 || m.Relays[0].Type != dhcpv6.TypeRelayForw {
		st.t.Fatalf("%s: not one relay-forward level: %v %+v", what, err, m)
	}
	return m
}

// fromServer punts a server's message as an uplink's core_interface
// arrival, in the Relay-reply a server builds from our Relay-forward.
func (st *station) fromServer(inner []byte, peer net.IP) {
	msg := dhcpv6.RelayReply(dhcpv6.Relay{LinkAddress: lnsRelayGateway, PeerAddress: peer, InterfaceID: []byte("tg-1")}, inner, nil)
	frame := append([]byte{2, 0xfe, 0, 0, 0, 1, 2, 0xc0, 0, 0, 0, 1, 0x86, 0xdd}, dhcpv6.Datagram(lnsRelayServer, lnsRelayGateway, dhcpv6.ServerPort, dhcpv6.ServerPort, msg)...)
	st.pipe.HandlePunt("up1", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  frame,
	})
}

// PPR-1, PPR-2, PPR-4, PPR-5, PPR-6, PPR-9 for an LNS session (rfc9915
// 19.1.1, 19.2; rfc6939 5; TR-187 R-41, R-42): the message leaves as a
// Relay-forward from the tunnel group's gateway with the circuit as
// the Interface-Id and no Client Link-Layer Address, since the session
// has no link-layer address; the reply is taken by this frontend,
// delivered at the session's entity from the group's link-local, and
// binds what the upstream granted behind the peer's link-local; a
// reply that is nobody's is not taken.
func TestDhcpv6InsideAnLnsSessionIsRelayedAndTheReplyBindsTheSession(t *testing.T) {
	w := lnsWorld()
	w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "preferred-lifetime": 1800, "valid-lifetime": 3600, "ra-interval": 6, "hop-limit": 64, "mtu": 1400,
	  "mode": "RELAY", "dhcpv6-server": ["2001:db8:ffff::547"], "remote-id": "$circuit$/$mac-address$", "subscriber-id": "$circuit$"}`
	st := newLnsStation(t, w, lnsGateway6)
	offer := &offering{}
	st.pipe.Register(offer)
	_, p := v6Session(st, 0x7001)
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9}
	client := dhcpv6.Option(dhcpv6.OptClientID, duid)
	// The link's RA says M: the upstream is an address source, though
	// the subscriber profile names no ipv6-pool (L2TP-V6-9's rule with
	// the relay as a source).
	if ra := st.plane.l2tpSession(p.entity).GetIpv6Ra(); !ra.GetManaged() || !ra.GetOther() {
		t.Fatalf("a relayed session's RA: M %v O %v", ra.GetManaged(), ra.GetOther())
	}
	addr := net.ParseIP("2001:db8:aa::10")
	_, pfx, _ := net.ParseCIDR("2001:db8:bb00::/56")

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, client, ia(dhcpv6.OptIANA, 5), ia(dhcpv6.OptIAPD, 7))
	level := st.forward("the solicit's forward").Relays[0]
	if level.HopCount != 0 || !level.LinkAddress.Equal(lnsRelayGateway) || !level.PeerAddress.Equal(peerLinkLocal) || string(level.InterfaceID) != "tg-1" ||
		level.ClientLinkLayer != nil || string(level.RemoteIDText()) != "tg-1" || string(level.SubscriberID) != "tg-1" {
		t.Fatalf("the relay-forward: %+v", level)
	}
	if !p.silent(pppIPv6) || st.counter("dhcpv6-relay-forwards") != 1 || st.counter("dhcpv6-advertises") != 0 {
		t.Fatalf("a relayed solicit was answered here: forwards %d", st.counter("dhcpv6-relay-forwards"))
	}

	grant := func(typ uint8, xid uint32) []byte {
		return dhcpv6.Build(dhcpv6.Reply{Type: typ, XID: xid, ServerID: lnsKeaDUID, ClientID: duid, Options: [][]byte{
			dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0, dhcpv6.IAAddrOption(addr, 3600, 7200)),
			dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(pfx, 3600, 7200)),
		}})
	}
	// Nobody's transaction: offered, not taken.
	st.fromServer(grant(dhcpv6.TypeAdvertise, 0x0f0f0f), peerLinkLocal)
	if len(offer.taken) != 1 || offer.taken[0] || !p.silent(pppIPv6) {
		t.Fatalf("an unknown transaction's reply: taken %v", offer.taken)
	}
	st.fromServer(grant(dhcpv6.TypeAdvertise, 1), peerLinkLocal)
	adv := p.answer("the relayed Advertise")
	if len(offer.taken) != 2 || !offer.taken[1] || adv.Type != dhcpv6.TypeAdvertise || !adv.SrcIP.Equal(lnsLinkLocal) || !adv.DstIP.Equal(peerLinkLocal) ||
		adv.SrcPort != dhcpv6.ServerPort || adv.DstPort != dhcpv6.ClientPort || !bytes.Equal(adv.ServerID, lnsKeaDUID) {
		t.Fatalf("the relayed Advertise %+v, taken %v", adv, offer.taken)
	}

	server := dhcpv6.Option(dhcpv6.OptServerID, lnsKeaDUID)
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRequest, 2, client, server, ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0)))
	st.forward("the request's forward")
	st.fromServer(grant(dhcpv6.TypeReply, 2), peerLinkLocal)
	if rep := p.answer("the relayed Reply"); rep.Type != dhcpv6.TypeReply || !bytes.Equal(rep.ServerID, lnsKeaDUID) || st.counter("dhcpv6-relayed-replies") != 1 {
		t.Fatalf("the relayed Reply %+v", rep)
	}
	e := st.plane.l2tpSession(p.entity).GetAddressing()
	if e.GetIpv6Address() != addr.String() || e.GetDelegatedPrefix() != pfx.String() || e.GetIpv6NextHop() != peerLinkLocal.String() || e.GetSlaacPrefix() == "" {
		t.Fatalf("the entity after the Reply %+v", e)
	}
	if b := st.binding(p.key); b.NA == nil || !b.NA.Bound || !bytes.Equal(b.NA.UpstreamDUID, lnsKeaDUID) || b.PD == nil || !b.PD.Bound {
		t.Fatalf("the binding after the Reply %+v", b)
	}
	if ev := st.record(p.key).GetDhcpv6(); ev.GetIaidNa() != 5 || ev.GetIaidPd() != 7 || ev.GetLinkLocal() != peerLinkLocal.String() {
		t.Fatalf("the evidence %+v", ev)
	}

	// A Release on the way up frees both arms; the session stays.
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRelease, 3, client, server, ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0)))
	st.forward("the release's forward")
	if b := st.binding(p.key); b.NA != nil || b.PD != nil || st.counter("dhcpv6-releases") != 1 {
		t.Fatalf("the binding after the Release %+v", b)
	}
	if e := st.plane.l2tpSession(p.entity).GetAddressing(); e.GetIpv6Address() != "" || e.GetDelegatedPrefix() != "" || e.GetSlaacPrefix() == "" {
		t.Fatalf("the entity after the Release %+v", e)
	}
}

// PPR-11: the l2tp profile's relay leaves are held to the mode at
// commit, by the rule a pppoe profile's are.
func TestAnL2tpProfilesRelayLeavesAreHeldToItsMode(t *testing.T) {
	refusals(t, map[string]refusal{
		"relay without a server": {func(w *world) { w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "mode": "RELAY"}` },
			"l2tp profile lns: ipv6 mode RELAY needs at least one dhcpv6-server"},
		"proxy without client-lease": {func(w *world) {
			w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "mode": "PROXY", "dhcpv6-server": ["2001:db8::1"]}`
		}, "l2tp profile lns: ipv6 mode PROXY needs client-lease"},
		"a valid proxy": {func(w *world) {
			w.profileIPv6 = `{"enabled": true, "server-duid": "osvbng-lns", "mode": "PROXY", "dhcpv6-server": ["2001:db8::1"], "client-lease": 600}`
		}, ""},
	})
}
