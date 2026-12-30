// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// LCP over a PPPoE session, on the wire. The layer's own rules are
// proven in internal/cp/ppp, on the engine (ADR 0072); the cases here
// are the ones that need discovery, rfc2516's policy or the install.

// rfc2516 sec 7, rfc4638 5.1, rfc1661 6.1, PP-18, PP-30, PP-57: with
// PPP-Max-Payload exchanged the cap is the lesser of the tag and
// max-payload, our request omits the MRU at the 1500 default, 1500 is
// acked and becomes the entity's PPP MTU; a tag above max-payload is
// not echoed and the cap stays 1492. The engine's test of the same
// name proves the cap itself.
func TestMruIsCappedAt1492UnlessMaxPayload(t *testing.T) {
	// The jumbo circuit: tag 1500 echoed, cap 1500.
	l := rig(t)
	c := newClient(t, l, "ac-jumbo", 1)
	c.tags = []Tag{{Type: tagPPPMaxPayload, Value: be16(1500)}}
	pado := c.padi()[0]
	c.cookie, _ = pado.fr.Tag(tagACCookie)
	c.id = c.padr()[0].fr.SessionID
	rs := c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: optMRU, data: be16(1500)}, {typ: optMagic, data: be32(c.magic)}})})
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq || rs[1].pkt.code != codeConfAck {
		t.Fatalf("jumbo mru: %+v", rs)
	}
	if _, ok := rs[0].option(optMRU); ok {
		t.Fatal("mru option at the 1500 default")
	}
	rs = c.ppp(protoLCP, packet{code: codeConfAck, id: rs[0].pkt.id, data: rs[0].pkt.data})
	if len(rs) != 1 {
		t.Fatalf("the ack of our request answered with %d frames", len(rs))
	}
	c.ipcp(rs[0])
	if sess := l.store.last(t); sess.GetPppMtu() != 1500 {
		t.Fatalf("ppp mtu %d", sess.GetPppMtu())
	}
	// A tag above max-payload is not echoed and the cap stays 1492.
	d := newClient(t, l, "ac-jumbo", 2)
	d.tags = []Tag{{Type: tagPPPMaxPayload, Value: be16(1600)}}
	d.cookie, _ = d.padi()[0].fr.Tag(tagACCookie)
	rs = d.start()
	if m, ok := rs[0].option(optMRU); !ok || u16(m) != pppoeMRU {
		t.Fatalf("cap raised without an echo: %x", m)
	}
}

// rfc1661 3.4, 3.5, rfc1332 sec 2, PP-32, PP-33, PP-62: during Link
// Establishment every non-LCP packet is silently discarded; during
// Authentication only LCP and the authentication protocol are
// answered, IPCP is discarded; an IP datagram is never answered; an
// LCP packet of a length beyond the Information field or the MRU is
// discarded without affecting the automaton (sec 5), which then opens
// on the Ack and the request that follow.
func TestNonLcpPacketsAreDiscardedOutsidePhase(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	rs := c.padr()
	c.id = rs[0].fr.SessionID
	zero := []byte{0, 0, 0, 0}
	// The first frame of the host brings LCP up, whatever it is (ADR
	// 0146): our Configure-Request leaves and the frame is discarded.
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: ipcpAddress, data: zero}})})
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeConfReq {
		t.Fatalf("the first frame answered with %s", describe(rs))
	}
	req := rs[0]
	c.ppp(protoPAP, packet{code: papRequest, id: 1, data: []byte{1, 'a', 1, 'b'}})
	c.ppp(protoCHAP, packet{code: chapResponse, id: 1, data: []byte{1, 0}})
	l.punt("ac-chap", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, protoIP, []byte{0x45, 0, 0, 20}))
	l.inj.none(t)
	// Malformed LCP lengths: nothing happens.
	for _, info := range [][]byte{{2, req.pkt.id, 0, 3}, {2, req.pkt.id, 0, 99, 0}, {2, req.pkt.id}} {
		l.punt("ac-chap", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, protoLCP, info))
	}
	l.inj.none(t)
	// Authentication phase: IPCP discarded, counted.
	c.ppp(protoLCP, packet{code: codeConfAck, id: req.pkt.id, data: req.pkt.data})
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: optMagic, data: be32(c.magic)}})})
	if len(rs) != 2 || rs[1].ppp != protoCHAP {
		t.Fatalf("open %+v", rs)
	}
	c.ppp(protoIPCP, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{{typ: ipcpAddress, data: zero}})})
	l.inj.none(t)
	if n := l.fe.counted(); n["dropped: ipcp before the network phase"] != 2 || n["dropped: ip datagram"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// PP-54, PP-83, ADR 0032 point 8: the CP answers Echo-Requests itself
// between LCP Opened and the install (the Authentication and NCP
// window) and keeps answering what the UP punts afterwards.
func TestCpAnswersEchoesBetweenOpenedAndInstall(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	rs := c.open()
	if len(rs) != 2 || rs[1].ppp != protoCHAP {
		t.Fatalf("open %+v", rs)
	}
	challenge := rs[1]
	rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 5, data: be32(c.magic)})
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || rs[0].pkt.id != 5 {
		t.Fatalf("echo in the authentication window %+v", rs)
	}
	rs = c.chapResponse(challenge, "alice", "secret")
	if len(rs) != 2 || rs[0].pkt.code != chapSuccess {
		t.Fatalf("response %+v", rs)
	}
	ipcpReq := rs[1]
	rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 6, data: be32(c.magic)})
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || rs[0].pkt.id != 6 {
		t.Fatalf("echo in the ncp window %+v", rs)
	}
	c.ipcp(ipcpReq)
	rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 7, data: be32(c.magic)})
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || rs[0].pkt.id != 7 || u32(rs[0].pkt.data) != l.store.last(t).GetLcpEchoOffload().GetTxMagic() {
		t.Fatalf("echo after the install %+v", rs)
	}
}

// The timer never waits on a session its frame path holds (a RADIUS
// exchange or a commit can take seconds; design/cp-performance-and-
// logging.md rule 2): the busy session is skipped and its due
// retransmission goes on the first tick after the frame path lets go.
func TestTickSkipsABusySession(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-fast", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	c.padr()
	s := l.session(c.key)
	s.mu.Lock()
	l.fe.Tick(t0.Add(time.Second))
	l.inj.none(t)
	s.mu.Unlock()
	l.fe.Tick(t0.Add(1100 * time.Millisecond))
	if rs := l.inj.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("retransmit after the skip %+v", rs)
	}
}

// rfc1661 4.6 Max-Configure, PP-43, PP-44: a peer that never answers
// is given Max-Configure Configure-Requests at the Restart timer, then
// the attempt is abandoned and the PPPoE session ends with a PADT; the
// client returns to discovery (rfc2516 sec 7).
func TestMaxConfigureAbandons(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-fast", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	rs := c.padr()
	c.id = rs[0].fr.SessionID
	if len(rs) != 1 {
		t.Fatalf("pads %+v", rs)
	}
	// A host that sends nothing: LCP comes up one Restart time after
	// the PADS (ADR 0146), and the first Configure-Request leaves then.
	l.fe.Tick(t0.Add(500 * time.Millisecond))
	l.inj.none(t)
	l.fe.Tick(t0.Add(time.Second))
	if rs := l.inj.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("the first request %+v", rs)
	}
	t0 := t0.Add(time.Second)
	l.fe.Tick(t0.Add(500 * time.Millisecond))
	l.inj.none(t)
	l.fe.Tick(t0.Add(time.Second))
	if rs := l.inj.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq || rs[0].up != "up1" || rs[0].acID != "ac-fast" {
		t.Fatalf("retransmit %+v", rs)
	}
	l.fe.Tick(t0.Add(2 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != c.id {
		t.Fatalf("abandon %+v", rs)
	}
	if l.session(c.key) != nil {
		t.Fatal("session survived max-configure")
	}
	if n := l.fe.counted(); n["goodbye-padts"] != 1 || n["pads-sent"] != 1 {
		t.Fatalf("counters %v", n)
	}
}
