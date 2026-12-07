// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// frame is a PPP frame from its Protocol field (rfc1661 sec 2).
func frame(protocol uint16, info ...byte) []byte { return append(be16(protocol), info...) }

// The peer's PAP Authenticate-Request (rfc1334 2.2.1): Peer-ID-Length,
// Peer-ID "alice", Passwd-Length, Password "secret".
func papRequestOf(id uint8) []byte {
	return frame(protoPAP, 1, id, 0, 17, 5, 'a', 'l', 'i', 'c', 'e', 6, 's', 'e', 'c', 'r', 'e', 't')
}

// holding is a link under one authentication leaf whose host holds
// every reply, LCP not yet opened.
func holding(t *testing.T, authentication string) (*Link, *recordingHost) {
	t.Helper()
	cfg := stdConfig()
	cfg.Authentication = authentication
	s, host := unit(t, cfg)
	host.admit = func() error {
		s.HoldReply()
		return nil
	}
	return s, host
}

// ADR 0077 point 1, L2TP-84 to L2TP-86, L2TP-RAD-42: the record holds
// the first Configure-Request received, the last received and the last
// sent as the packets were on the wire from the Code field to the
// Length's end (rfc1661 5.1), padding left out, and from the
// Authentication phase the protocol LCP agreed, the Peer-ID, the
// Password and the Identifier of the Authenticate-Request (rfc1334
// 2.2.1; rfc2661 4.4.5 Proxy Authen ID: for PAP "the Identifier value
// of the Authenticate-Request").
func TestRecordKeepsTheThreeConfigureRequestsRaw(t *testing.T) {
	cfg := stdConfig()
	cfg.Authentication = "PAP_ONLY"
	host := &recordingHost{counts: map[string]uint64{}}
	l := New(host, cfg, Inputs{MRUCeiling: ceiling})
	l.Open(t0)
	first := host.take(t)
	if rec := l.Record(); rec.FirstReceived != nil || rec.LastReceived != nil || !bytes.Equal(rec.LastSent, first[0].raw) || rec.AuthenticationProtocol != 0 {
		t.Fatalf("record before the peer spoke: %+v", rec)
	}
	// rfc1661 6.1, 6.4: MRU 9000, above the ceiling and Nak'd, and a
	// Magic-Number; two octets of padding beyond the Length.
	req1 := []byte{1, 0x21, 0, 14, 1, 4, 0x23, 0x28, 5, 6, 0xde, 0xad, 0xbe, 0xef}
	l.Receive(frame(ProtoLCP, append(slices.Clone(req1), 0xff, 0xff)...), t0)
	// 5.3: the peer Naks our MRU down to 1400, so our next request is
	// another packet.
	l.Receive(frame(ProtoLCP, 3, first[0].pkt.id, 0, 8, 1, 4, 0x05, 0x78), t0)
	rs := host.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeConfNak || rs[1].pkt.code != codeConfReq || bytes.Equal(rs[1].raw, first[0].raw) {
		t.Fatalf("nak and second request: %+v", rs)
	}
	second := rs[1].raw
	req2 := []byte{1, 0x22, 0, 14, 1, 4, 0x05, 0xd4, 5, 6, 0xde, 0xad, 0xbe, 0xef}
	l.Receive(frame(ProtoLCP, req2...), t0)
	ack := slices.Clone(second)
	ack[0] = codeConfAck
	l.Receive(frame(ProtoLCP, ack...), t0)
	if !l.lcp.a.opened() {
		t.Fatalf("not opened: %s", l.lcp.a.state)
	}
	rec := l.Record()
	if !bytes.Equal(rec.FirstReceived, req1) || !bytes.Equal(rec.LastReceived, req2) || !bytes.Equal(rec.LastSent, second) {
		t.Fatalf("record %x / %x / %x", rec.FirstReceived, rec.LastReceived, rec.LastSent)
	}
	if rec.AuthenticationProtocol != 0xc023 || rec.Name != "" || rec.Response != nil {
		t.Fatalf("record before the request: %+v", rec)
	}
	l.Receive(papRequestOf(9), t0)
	rec = l.Record()
	if rec.Name != "alice" || string(rec.Response) != "secret" || rec.Identifier != 9 || rec.Challenge != nil {
		t.Fatalf("pap record %+v", rec)
	}
}

// ADR 0077 point 2 under PAP: a host that holds the reply gets no
// Authenticate-Ack sent, no Network-Layer phase (rfc1661 3.5) and so
// no NCP, a repeated request ignored (rfc1334 2.2.1: the peer repeats
// until a reply) and no phase timer; the outcome reads ACCEPTED for
// the host's record. On the host's word the Ack leaves with the
// Identifier of the request that caused it and a zero Msg-Length
// (2.2.2), and the link still does not advance.
func TestAHeldPapReplyIsSentOnTheHostsWordAndTheLinkDoesNotAdvance(t *testing.T) {
	s, host := holding(t, "PAP_ONLY")
	opened(t, s, host, 0xabcd)
	s.Receive(papRequestOf(7), t0)
	s.Receive(papRequestOf(8), t0)
	s.Receive(frame(protoIPCP, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: ipcpAddress, data: zero4}})}.encode()...), t0)
	s.Tick(t0.Add(time.Hour))
	if rs := host.take(t); len(rs) != 0 || len(host.events) != 0 || s.InNetwork() || !s.lcp.a.opened() || s.State().AuthenticationOutcome != "ACCEPTED" {
		t.Fatalf("held: sent %+v events %v state %+v", rs, host.events, s.State())
	}
	if n := host.counted(); n["dropped: ipcp before the network phase"] != 1 || n["refused: authentication timed out"] != 0 {
		t.Fatalf("counters %v", n)
	}
	s.SendHeldReply()
	rs := host.take(t)
	if len(rs) != 1 || rs[0].ppp != protoPAP || !bytes.Equal(rs[0].raw, []byte{2, 7, 0, 5, 0}) {
		t.Fatalf("held reply %+v", rs)
	}
	if len(host.events) != 0 || s.InNetwork() {
		t.Fatalf("advanced after the reply: %v", host.events)
	}
}

// The same under CHAP: no Success until the host says so, a repeated
// Response ignored, no further Challenge on the Restart timer, and
// the record holds the Challenge Value we sent, its Identifier, the
// Response Value and the Name (rfc1994 4.1; rfc2661 4.4.5). The
// Success carries the Response's Identifier and no Message (4.2).
func TestAHeldChapReplyIsSentOnTheHostsWordAndTheLinkDoesNotAdvance(t *testing.T) {
	s, host := holding(t, "CHAP_ONLY")
	ackOurs(s)
	lcpIn(s, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMagic, data: be32(0xabcd)}})})
	rs := host.take(t)
	if len(rs) != 2 || rs[1].ppp != protoCHAP || rs[1].pkt.code != chapChallenge || rs[1].pkt.data[0] != 16 {
		t.Fatalf("challenge %+v", rs)
	}
	id, value := rs[1].pkt.id, rs[1].pkt.data[1:17]
	digest := bytes.Repeat([]byte{0x5a}, 16)
	// rfc1994 4.1: Value-Size, Value, Name.
	response := frame(protoCHAP, append(append([]byte{2, id, 0, 26, 16}, digest...), "alice"...)...)
	s.Receive(response, t0)
	s.Receive(response, t0)
	s.Tick(t0.Add(time.Hour))
	if rs := host.take(t); len(rs) != 0 || len(host.events) != 0 || s.InNetwork() {
		t.Fatalf("held: sent %+v events %v", rs, host.events)
	}
	rec := s.Record()
	if rec.AuthenticationProtocol != 0xc223 || rec.Name != "alice" || !bytes.Equal(rec.Challenge, value) || rec.Identifier != id || !bytes.Equal(rec.Response, digest) {
		t.Fatalf("chap record %+v", rec)
	}
	s.SendHeldReply()
	rs = host.take(t)
	if len(rs) != 1 || rs[0].ppp != protoCHAP || !bytes.Equal(rs[0].raw, []byte{3, id, 0, 4}) || s.InNetwork() {
		t.Fatalf("held reply %+v", rs)
	}
}

// L2TP-RAD-39, ADR 0077 point 2: a link closed while its reply is
// held sends the Terminate-Request (rfc1661 5.5) and neither an Ack
// nor a Nak, and finishes on the peer's Terminate-Ack.
func TestAHeldLinkClosedSendsATerminateRequestAndNoVerdict(t *testing.T) {
	s, host := holding(t, "PAP_ONLY")
	opened(t, s, host, 0xabcd)
	s.Receive(papRequestOf(7), t0)
	s.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, "the host gave up", t0)
	rs := host.take(t)
	if len(rs) != 1 || rs[0].ppp != ProtoLCP || rs[0].pkt.code != codeTermReq {
		t.Fatalf("close sent %+v", rs)
	}
	s.Receive(papRequestOf(8), t0)
	s.Receive(frame(ProtoLCP, codeTermAck, rs[0].pkt.id, 0, 4), t0)
	if rs := host.take(t); len(rs) != 0 || !slices.Equal(host.events, []string{"finished"}) {
		t.Fatalf("after the ack: sent %+v events %v", rs, host.events)
	}
}

// Choice 4 of design/l2tp.md (rfc1661 3.5: authentication is not
// mandatory): under NONE a host that holds has no reply to hold, the
// Network-Layer phase is not entered and the host's word sends
// nothing. A link that holds nothing sends nothing either.
func TestNoneHoldsTheAdvanceAndHasNoReply(t *testing.T) {
	s, host := holding(t, "NONE")
	opened(t, s, host, 0xabcd)
	s.SendHeldReply()
	if rs := host.take(t); len(rs) != 0 || len(host.events) != 0 || s.InNetwork() || s.Record().AuthenticationProtocol != 0 {
		t.Fatalf("none held: sent %+v events %v", rs, host.events)
	}
	cfg := stdConfig()
	cfg.Authentication = "PAP_ONLY"
	s, host = unit(t, cfg)
	opened(t, s, host, 0xabcd)
	s.Receive(papRequestOf(7), t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != papAck || !s.InNetwork() {
		t.Fatalf("not held: %+v", rs)
	}
	s.SendHeldReply()
	if rs := host.take(t); len(rs) != 0 {
		t.Fatalf("a link that holds nothing sent %+v", rs)
	}
}

// rfc1661 3.4: a Configure-Request in Opened renegotiates the link. A
// link whose reply is held has given its record away, so the second
// Authentication phase asks the host nothing and answers nothing, and
// ends on the phase's bound with the link closed (3.5 note: Link
// Termination after the attempts are exceeded).
func TestARenegotiationWhileHeldEndsOnThePhasesBound(t *testing.T) {
	s, host := holding(t, "NONE")
	asked := 0
	host.admit = func() error {
		asked++
		s.HoldReply()
		return nil
	}
	opened(t, s, host, 0xabcd)
	lcpIn(s, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{{typ: optMagic, data: be32(0xabce)}})})
	ackOurs(s)
	if rs := host.take(t); !s.lcp.a.opened() || asked != 1 || len(rs) != 2 || s.InNetwork() {
		t.Fatalf("renegotiated: asked %d, sent %+v, state %s", asked, rs, s.lcp.a.state)
	}
	s.Tick(t0.Add(time.Hour))
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeTermReq || host.counted()["refused: authentication timed out"] != 1 {
		t.Fatalf("after the bound: %+v %v", rs, host.counted())
	}
}

// A host that held the reply and then refused the admission holds
// nothing: the refusal is answered with the Nak (rfc1334 2.2.2) and
// the link closes. Under NONE the refusal closes the link from
// This-Layer-Up, and the close is the automaton's own (rfc1661 4.3
// Close): the Terminate-Request is repeated on the Restart timer and
// the link finishes at Max-Terminate, not left reading Opened.
func TestARefusalAfterTheHoldIsAnswered(t *testing.T) {
	s, host := holding(t, "PAP_ONLY")
	host.admit = func() error {
		s.HoldReply()
		return errors.New("refused")
	}
	opened(t, s, host, 0xabcd)
	s.Receive(papRequestOf(7), t0)
	rs := host.take(t)
	if len(rs) != 2 || rs[0].pkt.code != papNak || rs[0].pkt.id != 7 || rs[1].pkt.code != codeTermReq || s.State().AuthenticationOutcome != "REFUSED" {
		t.Fatalf("refused after the hold: %+v, %+v", rs, s.State())
	}

	n, nhost := holding(t, "NONE")
	nhost.admit = func() error {
		n.HoldReply()
		return errors.New("refused")
	}
	ackOurs(n)
	lcpIn(n, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMagic, data: be32(0xabcd)}})})
	rs = nhost.take(t)
	if len(rs) != 2 || rs[1].pkt.code != codeTermReq || n.lcp.a.state != stClosing || n.State().AuthenticationOutcome != "" {
		t.Fatalf("none refused: %+v state %s", rs, n.lcp.a.state)
	}
	n.Tick(t0.Add(3 * time.Second))
	n.Tick(t0.Add(6 * time.Second))
	if rs := nhost.take(t); len(rs) != 1 || rs[0].pkt.code != codeTermReq || !slices.Equal(nhost.events, []string{"finished"}) {
		t.Fatalf("none refused, the close: %+v events %v", rs, nhost.events)
	}
}
