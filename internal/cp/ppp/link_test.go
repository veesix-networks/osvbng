// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"bytes"
	"encoding/hex"
	"net"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// rfc1661 sec 2: the Protocol field's low octet has its least
// significant bit set and the high octet has it clear; anything else
// is unrecognized, a compressed field included (6.5: never negotiated
// here), on a link that does not receive compressed frames. On one
// that does, an odd first octet is the one octet form of the field
// (rfc1662 3.2, ADR 0079 point 4) and the rest is unchanged.
func TestProtocolFieldValidity(t *testing.T) {
	for _, tc := range []struct {
		frame      []byte
		ok         bool
		compressed bool
		protocol   uint16
	}{
		{[]byte{0xc0, 0x21}, true, true, 0xc021}, {[]byte{0x00, 0x21, 0x45}, true, true, 0x0021},
		{[]byte{0xc0, 0x20}, false, false, 0xc020}, {[]byte{0xc1, 0x21}, false, true, 0x00c1}, {[]byte{0x21}, false, true, 0x0021},
		{[]byte{0xc0}, false, false, 0}, {nil, false, false, 0},
	} {
		if _, _, ok := split(tc.frame, false); ok != tc.ok {
			t.Errorf("%x: %v", tc.frame, ok)
		}
		if protocol, _, ok := split(tc.frame, true); ok != tc.compressed || protocol != tc.protocol {
			t.Errorf("%x on a link that receives compressed frames: %#04x %v", tc.frame, protocol, ok)
		}
	}
}

// design/l2tp.md reading 10, rfc1662 3.2, rfc1661 6.5, L2TP-103: on a
// link that receives compressed frames a one octet Protocol field is
// read per packet although PFC was never agreed, so a peer that
// compresses anyway is not black-holed: an IPv6 datagram reaches the
// host, an IP datagram is discarded as IP and not Protocol-Rejected,
// and an unknown one octet Protocol is Protocol-Rejected under its own
// number (5.7). The two octet form is read as ever. A link that does
// not receive compressed frames treats the same octets as an
// unrecognized Protocol (rfc1661 sec 2), which is PPPoE unchanged.
func TestAOneOctetProtocolFieldIsReceivedWhateverWasNegotiated(t *testing.T) {
	st := State{LocalMRU: 1492, PeerMRU: 1400, LocalMagic: 0x1111, PeerMagic: 0x2222, AuthenticationOutcome: "ACCEPTED", PeerInterfaceID: "0200000000000001"}
	link := func(compressed bool) (*Link, *recordingHost) {
		host := &recordingHost{counts: map[string]uint64{}}
		return Restore(host, stdConfig(), Inputs{MRUCeiling: ceiling, ReceivesCompressed: compressed}, st, IPv4{}, true, &IPv6{LinkLocal: linkLocal}), host
	}
	l, host := link(true)
	l.Receive([]byte{0x57, 0x60, 0, 0, 0}, t0)
	l.Receive([]byte{0x00, 0x57, 0x60, 0, 0, 0}, t0)
	l.Receive([]byte{0x21, 0x45, 0, 0, 20}, t0)
	if rs := host.take(t); len(rs) != 0 || len(host.events) != 2 || host.events[0] != "ipv6" || host.events[1] != "ipv6" || host.counted()["dropped: ip datagram"] != 1 {
		t.Fatalf("compressed data: sent %+v events %v counters %v", rs, host.events, host.counted())
	}
	l.Receive([]byte{0x23, 1, 2}, t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeProtoRej || !bytes.Equal(rs[0].pkt.data, []byte{0x00, 0x23, 1, 2}) {
		t.Fatalf("unknown one octet protocol: %+v", rs)
	}
	l, host = link(false)
	l.Receive([]byte{0x57, 0x60, 0, 0, 0}, t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeProtoRej || !bytes.Equal(rs[0].pkt.data, []byte{0x57, 0x60, 0, 0, 0}) || len(host.events) != 0 {
		t.Fatalf("one octet field on a link that does not receive it: %+v events %v", rs, host.events)
	}
}

// RS-7, ADR 0032 point 1, PP-97: a link restored from its record is
// in the Network-Layer phase with LCP, IPCP and IPv6CP Opened and both
// ends' values as recorded, sends nothing, answers a repeated PAP
// request with the code it gave and an Echo-Request with our magic,
// and reads back as the State it was made from. An identifier the
// record does not hold in full leaves the link without IPv6CP.
func TestRestoredLinkIsOpenedWithoutRenegotiation(t *testing.T) {
	st := State{LocalMRU: 1492, PeerMRU: 1400, LocalMagic: 0x1111, PeerMagic: 0x2222, AuthenticationProtocol: "PAP", AuthenticationOutcome: "ACCEPTED",
		LocalInterfaceID: hex.EncodeToString(groupIID), PeerInterfaceID: "0200000000000001"}
	v4 := IPv4{Local: net.IPv4(10, 1, 1, 1).To4(), Peer: net.IPv4(10, 1, 1, 10)}
	host := &recordingHost{counts: map[string]uint64{}}
	v6 := &IPv6{LinkLocal: linkLocal, PeerMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}}
	l := Restore(host, stdConfig(), Inputs{MRUCeiling: ceiling}, st, v4, true, v6)
	if rs := host.take(t); len(rs) != 0 || !l.InNetwork() || !l.lcp.a.opened() || !l.ipcp.a.opened() || !l.IPv6Opened() {
		t.Fatalf("restored: sent %+v, lcp %s, ipcp %s", rs, l.lcp.a.state, l.ipcp.a.state)
	}
	if got := l.State(); got != st || l.PeerMRU() != 1400 || l.PeerLinkLocal().String() != "fe80::200:0:0:1" {
		t.Fatalf("state %+v, peer link-local %v", got, l.PeerLinkLocal())
	}
	l.Receive(append(be16(protoPAP), packet{code: papRequest, id: 7, data: []byte{1, 'a', 1, 'b'}}.encode()...), t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].ppp != protoPAP || rs[0].pkt.code != papAck || rs[0].pkt.id != 7 {
		t.Fatalf("repeated pap request %+v", rs)
	}
	l.Receive(append(be16(ProtoLCP), packet{code: codeEchoReq, id: 8, data: be32(0x2222)}.encode()...), t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeEchoRep || u32(rs[0].pkt.data) != 0x1111 {
		t.Fatalf("echo %+v", rs)
	}
	// CHAP, IPCP not opened, our magic rejected and a short identifier.
	st.AuthenticationProtocol, st.LocalMagic, st.PeerInterfaceID = "CHAP", 0, "0200"
	l = Restore(host, stdConfig(), Inputs{MRUCeiling: ceiling}, st, v4, false, v6)
	if l.auth.replyCode != chapSuccess || l.ipcp.a.opened() || !l.lcp.magicRejected || l.IPv6Opened() || l.PeerLinkLocal() != nil || l.State().LocalInterfaceID != "" {
		t.Fatalf("restored without ipcp and ipv6cp: %+v", l.State())
	}
}

// ADR 0146, rfc1661 4.2 Starting, 4.3 Up (PP-119): on a transport whose
// peer speaks first, Open sends nothing and LCP waits in Starting; the
// peer's first frame is the Up event, so our Configure-Request leaves
// ahead of the Configure-Ack of the peer's, once; a peer that sends
// nothing gets the request one Restart time after Open, and the
// Restart timer runs from there; a link closed while it waits finishes
// with nothing sent (4.1: Close in Starting is tlf).
func TestLcpComesUpAtThePeersFirstFrameOrOneRestartTimeAfterOpen(t *testing.T) {
	make := func() (*Link, *recordingHost) {
		host := &recordingHost{counts: map[string]uint64{}}
		l := New(host, stdConfig(), Inputs{MRUCeiling: ceiling, Name: "vbng-lab", PeerSpeaksFirst: true})
		host.link = l
		l.Open(t0)
		if rs := host.take(t); len(rs) != 0 || l.lcp.a.state != stStarting {
			t.Fatalf("open sent %d packets in %s", len(rs), l.lcp.a.state)
		}
		return l, host
	}
	peers := append(be16(ProtoLCP), packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMRU, data: be16(ceiling)}, {typ: optMagic, data: be32(0x2222)}})}.encode()...)

	// The peer speaks: our request, then the ack of its own.
	l, host := make()
	l.Tick(t0.Add(time.Second))
	if rs := host.take(t); len(rs) != 0 {
		t.Fatalf("a tick before the restart time sent %+v", rs)
	}
	l.Receive(peers, t0.Add(time.Second))
	rs := host.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq || rs[1].pkt.code != codeConfAck || l.lcp.a.state != stAckSent {
		t.Fatalf("the peer's first frame drew %d packets in %s", len(rs), l.lcp.a.state)
	}
	// The same request again is acked again and ours is not repeated.
	l.Receive(peers, t0.Add(1100*time.Millisecond))
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("the peer's second frame drew %+v", rs)
	}
	// The Restart timer runs from the Up, not from Open.
	l.Tick(t0.Add(3 * time.Second))
	if rs := host.take(t); len(rs) != 0 {
		t.Fatalf("a retransmission %v after the request", 2*time.Second)
	}
	l.Tick(t0.Add(4 * time.Second))
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("no retransmission one restart time after the request: %+v", rs)
	}

	// The peer says nothing: the request at one Restart time, once.
	l, host = make()
	l.Tick(t0.Add(2900 * time.Millisecond))
	if rs := host.take(t); len(rs) != 0 {
		t.Fatalf("a request before the restart time: %+v", rs)
	}
	l.Tick(t0.Add(3 * time.Second))
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq || l.lcp.a.state != stReqSent {
		t.Fatalf("a silent peer got %d packets in %s", len(rs), l.lcp.a.state)
	}
	l.Tick(t0.Add(3100 * time.Millisecond))
	if rs := host.take(t); len(rs) != 0 {
		t.Fatalf("the request was repeated at once: %+v", rs)
	}

	// Closed while it waits: finished, nothing sent, no Up afterwards.
	l, host = make()
	l.Close(journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET, "test", t0)
	if rs := host.take(t); len(rs) != 0 || len(host.events) != 1 || host.events[0] != "finished" || l.lcp.a.state != stInitial {
		t.Fatalf("closed while waiting: sent %d, events %v, %s", len(rs), host.events, l.lcp.a.state)
	}
}
