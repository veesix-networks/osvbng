// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"net"
	"testing"
	"time"
)

// The virtual MAC 02:00:5e:00:01:01 as an interface identifier
// (rfc5072 4.1 case 1: ff:fe inserted, the u bit inverted), and the
// link-local it forms, ours on the unit links.
var (
	groupIID  = []byte{0x00, 0x00, 0x5e, 0xff, 0xfe, 0x00, 0x01, 0x01}
	linkLocal = net.ParseIP("fe80::5eff:fe00:101")
)

// bare is a link with the Restart timer and counters alone, for the
// IPv6CP layer built by hand.
func bare(restart time.Duration) *Link {
	return &Link{cfg: Config{RestartTimer: restart, MaxConfigure: 2, MaxTerminate: 2, MaxFailure: 2}}
}

// rfc5072 sec 3, rfc1661 5.2 to 5.4 (PP-89, PP-41): an IPv6CP packet
// that fails the automaton's matching rules is discarded and moves
// nothing, and a Code-Reject of a fundamental code finishes IPv6CP
// while IPCP keeps the link. The frontend's test of the same name
// proves it on the wire.
func TestIpv6cpDiscardsMismatchedControlAndFinishesOnACodeReject(t *testing.T) {
	s, core := unit(t, stdConfig())
	networked(t, s, core)
	s.OpenIPv6CP(IPv6{LinkLocal: linkLocal, PeerMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}}, t0)
	rs := core.take(t)
	if id, ok := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].ppp != protoIPV6CP || !ok || string(id) != string(groupIID) {
		t.Fatalf("ipv6cp open sent %+v", rs)
	}
	ours := rs[0].pkt
	for name, p := range map[string]packet{
		"malformed request":   {code: codeConfReq, id: 1, data: []byte{1}},
		"ack of another id":   {code: codeConfAck, id: ours.id + 1, data: ours.data},
		"nak of another id":   {code: codeConfNak, id: ours.id + 1, data: ours.data},
		"reject not a subset": {code: codeConfRej, id: ours.id, data: encodeOptions([]option{{typ: 7, data: []byte{1}}})},
		"terminate-ack":       {code: codeTermAck, id: 5},
		"code-reject of 9":    {code: codeCodeRej, id: 6, data: []byte{9, 1, 0, 4}},
	} {
		s.ipv6cp.receive(p, t0)
		if rs := core.take(t); len(rs) != 0 || s.ipv6cp.a.state != stReqSent {
			t.Fatalf("%s: sent %+v, ipv6cp %s", name, rs, s.ipv6cp.a.state)
		}
	}
	s.ipv6cp.receive(packet{code: codeCodeRej, id: 7, data: []byte{codeConfReq, 1, 0, 4}}, t0)
	if rs := core.take(t); len(rs) != 0 || s.ipv6cp.a.state != stStopped || !s.lcp.a.opened() || core.counted()["ncp-finished"] != 1 {
		t.Fatalf("after the code-reject: sent %+v, ipv6cp %s, counters %v", rs, s.ipv6cp.a.state, core.counted())
	}
}

// rfc5072 sec 5 and 4.1: no link-local for the peer before its
// identifier is acknowledged, and no Interface-Identifier option in our
// request after the peer Configure-Rejected it.
func TestIpv6cpLayerEdges(t *testing.T) {
	i := newIPv6CP(bare(1), IPv6{LinkLocal: linkLocal, PeerMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}})
	if i.peerLinkLocal() != nil {
		t.Fatalf("link-local before the peer's identifier: %v", i.peerLinkLocal())
	}
	i.localRejected = true
	if opts := i.options(); opts != nil {
		t.Fatalf("options after the reject: %+v", opts)
	}
}

// PP-107: the Accept's Framed-Interface-Id is the suggestion a zero or
// colliding peer identifier is Nak'd with, ahead of the MAC-derived one;
// a suggestion equal to ours is made different.
func TestFramedInterfaceIdIsTheNakSuggestion(t *testing.T) {
	s := bare(time.Second)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	i := newIPv6CP(s, IPv6{LinkLocal: linkLocal, InterfaceID: []byte{1, 2, 3, 4, 5, 6, 7, 8}, PeerMAC: mac})
	if string(i.suggestion[:]) != string([]byte{1, 2, 3, 4, 5, 6, 7, 8}) || string(i.local[:]) != string(groupIID) {
		t.Fatalf("suggestion %x local %x", i.suggestion, i.local)
	}
	i = newIPv6CP(s, IPv6{LinkLocal: linkLocal, PeerMAC: mac})
	if string(i.suggestion[:]) != string([]byte{0, 0, 0, 0xff, 0xfe, 0, 0, 1}) {
		t.Fatalf("mac-derived suggestion %x", i.suggestion)
	}
	i = newIPv6CP(s, IPv6{LinkLocal: linkLocal, PeerMAC: net.HardwareAddr{0, 0, 0x5e, 0, 1, 1}})
	if string(i.suggestion[:]) == string(groupIID) || i.suggestion[7] != 0 {
		t.Fatalf("colliding suggestion %x", i.suggestion)
	}
}
