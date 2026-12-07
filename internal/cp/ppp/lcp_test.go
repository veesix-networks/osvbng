// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"bytes"
	"net"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

var zero4 = []byte{0, 0, 0, 0}

// ceiling is the MRU ceiling the unit links are made with: rfc2516 sec
// 7's, as the pppoe frontend gives it.
const ceiling = 1492

// reply is one packet the link sent, taken apart: its PPP protocol,
// the control packet and its options.
type reply struct {
	ppp  uint16
	pkt  packet
	opts []option
	raw  []byte
}

// option returns the reply's option of a type.
func (r *reply) option(typ uint8) ([]byte, bool) { return optionOf(r.opts, typ) }

// recordingHost is a Host that records what the link sends, counts
// and reports, for the layer tests that need no frontend. It admits
// every credential, or answers as admit says when a test sets it, and
// installs every family. asked is every Authenticate call's arguments.
type recordingHost struct {
	link   *Link
	sent   []*reply
	counts map[string]uint64
	events []string
	admit  func() error
	asked  []askedOf
}

// askedOf is one call of Host.Authenticate.
type askedOf struct {
	peerID string
	cred   pipeline.Credentials
}

func (h *recordingHost) Send(protocol uint16, info []byte) {
	r := &reply{ppp: protocol, raw: append([]byte(nil), info...)}
	r.pkt, _ = parseControl(info, defaultMRU)
	r.opts, _ = parseOptions(r.pkt.data)
	h.sent = append(h.sent, r)
}
func (h *recordingHost) Count(leaf string)  { h.counts[leaf]++ }
func (h *recordingHost) Drop(reason string) { h.counts[reason]++ }
func (h *recordingHost) Authenticate(peerID string, cred pipeline.Credentials) error {
	h.asked = append(h.asked, askedOf{peerID, cred})
	if h.admit != nil {
		return h.admit()
	}
	return nil
}
func (h *recordingHost) Network(time.Time)         { h.events = append(h.events, "network") }
func (h *recordingHost) InstallIPv4() bool         { return true }
func (h *recordingHost) InstallIPv6() bool         { return true }
func (h *recordingHost) IPCPFinished()             { h.events = append(h.events, "ipcp-finished") }
func (h *recordingHost) IPv6Refused(reason string) { h.counts["refused ipv6: "+reason]++ }
func (h *recordingHost) IPv6CPDown()               { h.events = append(h.events, "ipv6cp-down") }
func (h *recordingHost) IPv6([]byte, time.Time)    { h.events = append(h.events, "ipv6") }
func (h *recordingHost) PeerTerminated(time.Time)  { h.events = append(h.events, "peer-terminated") }
func (h *recordingHost) Finished()                 { h.events = append(h.events, "finished") }

// take returns what the link sent since the last take.
func (h *recordingHost) take(t *testing.T) []*reply {
	t.Helper()
	out := h.sent
	h.sent = nil
	return out
}

// counted is the host's counters and drops in one map, a leaf by its
// name and a drop by its reason.
func (h *recordingHost) counted() map[string]uint64 { return h.counts }

// stdConfig is the leaves of the pppoe frontend's std test profile.
func stdConfig() Config {
	return Config{Authentication: "CHAP_THEN_PAP", EchoInterval: 30, EchoMisses: 3, RestartTimer: 3 * time.Second, MaxConfigure: 10, MaxTerminate: 2, MaxFailure: 5}
}

// unit is a link over a recording host, opened: the first
// Configure-Request sent.
func unit(t *testing.T, cfg Config) (*Link, *recordingHost) {
	t.Helper()
	host := &recordingHost{counts: map[string]uint64{}}
	s := New(host, cfg, Inputs{MRUCeiling: ceiling, Name: "osvbng-lab"})
	host.link = s
	s.Open(t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("open sent %+v", rs)
	}
	return s, host
}

// lcpIn delivers one LCP packet to a unit link.
func lcpIn(s *Link, p packet) {
	s.lcp.receive(p, t0)
}

// ackOurs acknowledges the last Configure-Request the link sent.
func ackOurs(s *Link) {
	lcpIn(s, packet{code: codeConfAck, id: s.lcp.reqID, data: encodeOptions(s.lcp.reqOpts)})
}

// opened brings a unit link to LCP Opened with the peer's MRU and
// magic acked.
func opened(t *testing.T, s *Link, core *recordingHost, magic uint32) {
	t.Helper()
	ackOurs(s)
	lcpIn(s, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMRU, data: be16(ceiling)}, {typ: optMagic, data: be32(magic)}})})
	if !s.lcp.a.opened() {
		t.Fatalf("not opened: %s", s.lcp.a.state)
	}
	core.take(t)
}

// rfc2516 sec 7, rfc1661 6.5, 6.6, PP-16, PP-17, PP-60, PP-61: a
// request for FCS-Alternatives, ACFC or ACCM is Configure-Rejected
// (MUST), PFC too (NOT RECOMMENDED and the dataplane's fixed offset),
// as are Quality-Protocol, a peer's Authentication-Protocol (we are
// the authenticator only) and an unknown type; the Reject carries
// only those, in the request's order, and nothing is acked beside
// them. Reject takes precedence over a Nak the same request earns.
func TestPfcAcfcAccmFcsAreRejected(t *testing.T) {
	s, core := unit(t, stdConfig())
	req := []option{{typ: optMRU, data: be16(9000)}, {typ: optACCM, data: []byte{0, 0, 0, 0}}, {typ: optAuth, data: be16(protoPAP)},
		{typ: optQual, data: append(be16(0xc025), 0, 0, 0, 0)}, {typ: optMagic, data: be32(7)}, {typ: optPFC}, {typ: optACFC}, {typ: optFCS, data: []byte{2}}, {typ: 0x42, data: []byte{1}}}
	lcpIn(s, packet{code: codeConfReq, id: 9, data: encodeOptions(req)})
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfRej || rs[0].pkt.id != 9 {
		t.Fatalf("reply %+v", rs)
	}
	want := []option{req[1], req[2], req[3], req[5], req[6], req[7], req[8]}
	if !sameOptions(rs[0].opts, want) {
		t.Fatalf("rejected %+v, want %+v", rs[0].opts, want)
	}
	if s.lcp.a.state != stReqSent {
		t.Fatalf("state %s", s.lcp.a.state)
	}
}

// rfc1661 6.4, PP-59: a zero Magic-Number is Nak'd; a Magic equal to
// our last request's is Nak'd with a different value (a possible
// loop); a Nak of ours draws a fresh value of our own, never the
// peer's suggestion; a Reject of ours is treated as success with a
// Magic of zero (5.8); in Opened an Echo carrying our own Magic means
// a looped link and any value but the peer's a misconfigured one,
// both counted and dropped.
func TestMagicNumberLoopDetection(t *testing.T) {
	s, core := unit(t, stdConfig())
	ours := s.lcp.localMagic
	lcpIn(s, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMagic, data: be32(0)}})})
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfNak {
		t.Fatalf("zero magic: %+v", rs)
	}
	if m, _ := rs[0].option(optMagic); u32(m) == 0 || u32(m) == ours || u32(m) != s.lcp.lastNakMagic {
		t.Fatalf("nak magic %x", m)
	}
	lcpIn(s, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{{typ: optMagic, data: be32(ours)}})})
	rs = core.take(t)
	if m, _ := rs[0].option(optMagic); rs[0].pkt.code != codeConfNak || u32(m) == ours {
		t.Fatalf("our magic echoed: %+v", rs[0].pkt)
	}
	// A malformed Magic option is Nak'd with a well formed one.
	lcpIn(s, packet{code: codeConfReq, id: 3, data: encodeOptions([]option{{typ: optMagic, data: []byte{1}}})})
	if rs = core.take(t); rs[0].pkt.code != codeConfNak {
		t.Fatalf("short magic: %+v", rs[0].pkt)
	}
	// The peer Naks our magic: a new random value, not its suggestion.
	lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMagic, data: be32(0x55)}})})
	rs = core.take(t)
	if s.lcp.localMagic == ours || s.lcp.localMagic == 0x55 || len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("after the nak: magic %x reply %+v", s.lcp.localMagic, rs)
	}
	if m, _ := rs[0].option(optMagic); u32(m) != s.lcp.localMagic {
		t.Fatal("new request without the new magic")
	}
	// The peer Rejects our magic: agreed without one.
	lcpIn(s, packet{code: codeConfRej, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMagic, data: be32(s.lcp.localMagic)}})})
	rs = core.take(t)
	if !s.lcp.magicRejected || s.lcp.txMagic() != 0 {
		t.Fatal("rejected magic not treated as agreed")
	}
	if _, ok := rs[0].option(optMagic); ok {
		t.Fatal("rejected option sent again")
	}
	// In Opened, echo magics are inspected.
	opened(t, s, core, 0xabcd)
	lcpIn(s, packet{code: codeEchoReq, id: 1, data: be32(0xabcd)})
	if rs = core.take(t); len(rs) != 1 || rs[0].pkt.code != codeEchoRep || u32(rs[0].pkt.data) != 0 {
		t.Fatalf("echo reply %+v", rs)
	}
	lcpIn(s, packet{code: codeEchoReq, id: 2, data: be32(0x9999)})
	lcpIn(s, packet{code: codeEchoRep, id: 2, data: be32(0x9999)})
	if rs = core.take(t); len(rs) != 0 || core.counted()["echo magic mismatch"] != 2 {
		t.Fatalf("mismatch answered %+v", rs)
	}
	// Our own magic: the looped link, with a magic in force.
	s2, core2 := unit(t, stdConfig())
	opened(t, s2, core2, 0xabcd)
	lcpIn(s2, packet{code: codeEchoReq, id: 3, data: be32(s2.lcp.localMagic)})
	if rs = core2.take(t); len(rs) != 0 || s2.lcp.loops != 1 || core2.counted()["echo magic is ours: looped link"] != 1 {
		t.Fatalf("loop answered %+v", rs)
	}
}

// rfc2516 sec 7, rfc4638 5.1, rfc1661 6.1, PP-18, PP-30, PP-57: a
// peer MRU above 1492 is Nak'd to 1492, as is one below 64 or
// malformed; one in between is acked and becomes the entity's PPP MTU;
// with PPP-Max-Payload exchanged the cap is the lesser of the tag and
// max-payload, our request omits the MRU at the 1500 default and 1500
// is acked; a Nak of our MRU within the cap is adopted, outside it
// ignored.
func TestMruIsCappedAt1492UnlessMaxPayload(t *testing.T) {
	s, core := unit(t, stdConfig())
	for _, mru := range [][]byte{be16(1500), be16(32), {5}} {
		lcpIn(s, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMRU, data: mru}})})
		rs := core.take(t)
		if m, _ := rs[0].option(optMRU); rs[0].pkt.code != codeConfNak || u16(m) != ceiling {
			t.Fatalf("mru %x: %+v", mru, rs[0].pkt)
		}
	}
	lcpIn(s, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{{typ: optMRU, data: be16(1400)}})})
	if rs := core.take(t); rs[0].pkt.code != codeConfAck || s.lcp.peerMRU != 1400 {
		t.Fatalf("mru 1400: %+v peer %d", rs[0].pkt, s.lcp.peerMRU)
	}
	lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMRU, data: be16(1400)}})})
	core.take(t)
	if s.lcp.localMRU != 1400 {
		t.Fatalf("nak within the cap not adopted: %d", s.lcp.localMRU)
	}
	lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMRU, data: be16(9000)}, {typ: optMRU, data: []byte{1}}})})
	core.take(t)
	if s.lcp.localMRU != 1400 {
		t.Fatalf("nak outside the cap adopted: %d", s.lcp.localMRU)
	}
	lcpIn(s, packet{code: codeConfRej, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMRU, data: be16(1400)}})})
	rs := core.take(t)
	if _, ok := rs[0].option(optMRU); ok || s.lcp.agreedLocalMRU() != defaultMRU {
		t.Fatal("rejected mru sent again")
	}
	// A raised ceiling (rfc4638 5.1, as the pppoe frontend gives it for
	// an echoed PPP-Max-Payload of 1500): our request omits the MRU at
	// the 1500 default and the peer's 1500 is acked.
	jumboHost := &recordingHost{counts: map[string]uint64{}}
	jumbo := New(jumboHost, stdConfig(), Inputs{MRUCeiling: 1500})
	jumbo.Open(t0)
	if rs = jumboHost.take(t); len(rs) != 1 {
		t.Fatalf("open sent %+v", rs)
	} else if _, ok := rs[0].option(optMRU); ok {
		t.Fatal("mru option at the 1500 default")
	}
	lcpIn(jumbo, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMRU, data: be16(1500)}})})
	if rs = jumboHost.take(t); rs[0].pkt.code != codeConfAck || jumbo.PeerMRU() != 1500 {
		t.Fatalf("jumbo mru: %+v", rs[0].pkt)
	}
}

// rfc1661 3.4, 3.5, rfc1332 sec 2, PP-32, PP-33, PP-62: during Link
// Establishment every non-LCP packet is silently discarded; during
// Authentication only LCP and the authentication protocol are
// answered, IPCP is discarded; an IP datagram is never answered; an
// LCP packet of a length beyond the Information field or the MRU is
// discarded without affecting the automaton (sec 5). The frontend's
// test of the same name proves it on the wire.
func TestNonLcpPacketsAreDiscardedOutsidePhase(t *testing.T) {
	s, core := unit(t, stdConfig())
	frame := func(protocol uint16, info []byte) []byte { return append(be16(protocol), info...) }
	s.Receive(frame(protoIPCP, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: ipcpAddress, data: zero4}})}.encode()), t0)
	s.Receive(frame(protoPAP, packet{code: papRequest, id: 1, data: []byte{1, 'a', 1, 'b'}}.encode()), t0)
	s.Receive(frame(protoCHAP, packet{code: chapResponse, id: 1, data: []byte{1, 0}}.encode()), t0)
	s.Receive(frame(protoIP, []byte{0x45, 0, 0, 20}), t0)
	// Malformed LCP lengths: nothing happens.
	for _, info := range [][]byte{{2, s.lcp.reqID, 0, 3}, {2, s.lcp.reqID, 0, 99, 0}, {2, s.lcp.reqID}} {
		s.Receive(frame(ProtoLCP, info), t0)
	}
	if rs := core.take(t); len(rs) != 0 || s.phase != phaseEstablish || s.lcp.a.state != stReqSent {
		t.Fatalf("phase %d state %s sent %+v", s.phase, s.lcp.a.state, rs)
	}
	if n := core.counted(); n["dropped: ipcp before the network phase"] != 1 || n["dropped: ip datagram"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// rfc1661 6.2, rfc1334 sec 2, PP-58, PP-68: one Authentication-Protocol
// option per request, CHAP with MD5 first; a Nak proposing PAP is
// taken under CHAP_THEN_PAP and ignored under CHAP_ONLY; a proposal of
// anything else repeats our choice; PAP_ONLY requests PAP and NONE
// requests nothing; a Reject of the option closes the link, since an
// unauthenticated peer is never admitted unless the profile says so.
func TestAuthenticationProtocolOptionOrder(t *testing.T) {
	s, core := unit(t, stdConfig())
	lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optAuth, data: be16(protoPAP)}})})
	rs := core.take(t)
	if a, _ := rs[0].option(optAuth); len(a) != 2 || u16(a) != protoPAP {
		t.Fatalf("pap not taken: %x", a)
	}
	d := stdConfig()
	d.Authentication = "CHAP_ONLY"
	s, core = unit(t, d)
	for _, proposal := range [][]byte{be16(protoPAP), append(be16(protoCHAP), 0x80), {1}} {
		lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optAuth, data: proposal}})})
		rs = core.take(t)
		if a, _ := rs[0].option(optAuth); len(a) != 3 || u16(a) != protoCHAP || a[2] != chapMD5 {
			t.Fatalf("proposal %x taken: %x", proposal, a)
		}
	}
	d.Authentication = "PAP_ONLY"
	s, _ = unit(t, d)
	if a, ok := optionOf(s.lcp.reqOpts, optAuth); !ok || u16(a) != protoPAP {
		t.Fatalf("pap_only request %x", a)
	}
	d.Authentication = "NONE"
	s, _ = unit(t, d)
	if _, ok := optionOf(s.lcp.reqOpts, optAuth); ok {
		t.Fatal("none requests authentication")
	}
	// A Reject of the option closes the link with Terminate-Request.
	s, core = unit(t, stdConfig())
	lcpIn(s, packet{code: codeConfRej, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optAuth, data: append(be16(protoCHAP), chapMD5)}})})
	rs = core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq || s.lcp.a.state != stClosing || core.counted()["refused: peer rejected authentication"] != 1 {
		t.Fatalf("reject of authentication: %+v %s", rs, s.lcp.a.state)
	}
}

func optionOf(opts []option, typ uint8) ([]byte, bool) {
	for _, o := range opts {
		if o.typ == typ {
			return o.data, true
		}
	}
	return nil, false
}

// rfc1661 4.3 RXJ, 5.6, 5.7, PP-41, PP-45, PP-52, PP-53: a Code-Reject
// of a fundamental code or a Protocol-Reject of LCP ends the link
// (RXJ-); a Code-Reject of another code changes nothing (RXJ+); a
// Protocol-Reject of IPCP or of the authentication protocol closes
// the link since nothing can proceed without them; a Protocol-Reject
// outside Opened is discarded; an unknown Code draws a Code-Reject
// and an unknown Protocol in Opened a Protocol-Reject, each with the
// copy truncated to the peer's MRU and a fresh Identifier; a
// Code-Reject of IPCP's fundamental codes finishes IPCP.
func TestCodeAndProtocolRejectHandling(t *testing.T) {
	s, core := unit(t, stdConfig())
	lcpIn(s, packet{code: codeProtoRej, id: 1, data: append(be16(ProtoLCP), 1, 2, 0, 4)})
	if s.lcp.a.state != stReqSent {
		t.Fatal("protocol-reject outside opened acted on")
	}
	lcpIn(s, packet{code: codeCodeRej, id: 1, data: []byte{codeEchoReq, 1, 0, 4}})
	if s.lcp.a.state != stReqSent {
		t.Fatal("permitted code-reject acted on")
	}
	lcpIn(s, packet{code: codeCodeRej, id: 1, data: []byte{codeConfReq, 1, 0, 4}})
	if s.lcp.a.state != stStopped || s.closeCause != journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR {
		t.Fatalf("catastrophic code-reject: %s", s.lcp.a.state)
	}
	core.take(t)
	// Unknown code, with the copy truncated to the peer's MRU.
	s, core = unit(t, stdConfig())
	opened(t, s, core, 0xabcd)
	s.lcp.peerMRU = 16
	big := make([]byte, 40)
	lcpIn(s, packet{code: 0x55, id: 7, data: big})
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeCodeRej || len(rs[0].pkt.data) != 12 || rs[0].pkt.data[0] != 0x55 || rs[0].pkt.data[1] != 7 {
		t.Fatalf("code-reject %+v", rs)
	}
	first := rs[0].pkt.id
	lcpIn(s, packet{code: 0x55, id: 8})
	if rs = core.take(t); rs[0].pkt.id == first {
		t.Fatal("code-reject identifier did not change")
	}
	// Unknown protocol in Opened: Protocol-Reject, truncated, to
	// nothing but the protocol under a tiny MRU; outside Opened none.
	s.lcp.protocolReject(0x8057, big)
	rs = core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeProtoRej || u16(rs[0].pkt.data) != 0x8057 || len(rs[0].pkt.data) != 12 {
		t.Fatalf("protocol-reject %+v", rs)
	}
	s.lcp.peerMRU = 4
	s.lcp.protocolReject(0x8057, big)
	if rs = core.take(t); len(rs[0].pkt.data) != 2 {
		t.Fatalf("protocol-reject under a tiny mru %+v", rs[0].pkt)
	}
	s.lcp.peerMRU = 1500
	before, beforeCore := unit(t, stdConfig())
	before.lcp.protocolReject(0x8057, big)
	if rs = beforeCore.take(t); len(rs) != 0 {
		t.Fatal("protocol-reject outside opened")
	}
	// Protocol-Reject of LCP: the link ends.
	lcpIn(s, packet{code: codeProtoRej, id: 1, data: append(be16(ProtoLCP), 1, 2, 0, 4)})
	rs = core.take(t)
	if s.lcp.a.state != stStopping || rs[0].pkt.code != codeTermReq {
		t.Fatalf("protocol-reject of lcp: %s %+v", s.lcp.a.state, rs)
	}
	// Protocol-Reject of IPCP or CHAP: a close with Terminate-Request.
	for _, proto := range []uint16{protoIPCP, protoCHAP} {
		s, core = unit(t, stdConfig())
		opened(t, s, core, 0xabcd)
		lcpIn(s, packet{code: codeProtoRej, id: 1, data: append(be16(proto), 1, 2, 0, 4)})
		rs = core.take(t)
		if s.lcp.a.state != stClosing || len(rs) != 1 || rs[0].pkt.code != codeTermReq {
			t.Fatalf("protocol-reject of %x: %s %+v", proto, s.lcp.a.state, rs)
		}
	}
	// Protocol-Reject of something else and a short one: nothing.
	s, core = unit(t, stdConfig())
	opened(t, s, core, 0xabcd)
	lcpIn(s, packet{code: codeProtoRej, id: 1, data: append(be16(0x8057), 1, 2, 0, 4)})
	lcpIn(s, packet{code: codeProtoRej, id: 1, data: []byte{1}})
	if rs = core.take(t); len(rs) != 0 || !s.lcp.a.opened() {
		t.Fatal("permitted protocol-reject acted on")
	}
	// IPCP: unknown codes Code-Rejected, a catastrophic Code-Reject
	// finishes it and the link closes, a permitted one does nothing.
	s.phase = phaseNetwork
	s.lcp.peerMRU = 16
	s.ipcp.a.handle(evOpen, t0)
	s.ipcp.a.handle(evUp, t0)
	core.take(t)
	s.ipcp.receive(packet{code: codeEchoReq, id: 3, data: big}, t0)
	rs = core.take(t)
	if len(rs) != 1 || rs[0].ppp != protoIPCP || rs[0].pkt.code != codeCodeRej || len(rs[0].pkt.data) != 12 {
		t.Fatalf("ipcp code-reject %+v", rs)
	}
	s.ipcp.receive(packet{code: codeCodeRej, id: 1, data: []byte{codeEchoReq}}, t0)
	if s.ipcp.a.state != stReqSent {
		t.Fatal("permitted ipcp code-reject acted on")
	}
	s.ipcp.receive(packet{code: codeCodeRej, id: 1, data: []byte{codeConfReq}}, t0)
	rs = core.take(t)
	if s.ipcp.a.state != stStopped || s.lcp.a.state != stClosing || len(rs) != 1 || rs[0].ppp != ProtoLCP || rs[0].pkt.code != codeTermReq {
		t.Fatalf("catastrophic ipcp code-reject: ipcp %s lcp %s %+v", s.ipcp.a.state, s.lcp.a.state, rs)
	}
}

// rfc1661 sec 5, 5.1 to 5.5, PP-45, PP-46, PP-47, PP-51: codes 1 to 7
// carry no negotiated option; a Terminate-Request is acked with its
// own Identifier; a Terminate-Ack is taken; a Configure-Request's
// Identifier changes after a valid reply and when the options change
// and stays on a retransmit; a packet with a Length below its header
// or beyond the frame is discarded.
func TestLcpPacketRules(t *testing.T) {
	s, core := unit(t, stdConfig())
	first := s.lcp.reqID
	s.lcp.a.tick(t0.Add(3 * time.Second))
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfReq || !bytes.Equal(encodeOptions(s.lcp.reqOpts), rs[0].pkt.data) {
		t.Fatalf("retransmit %+v", rs)
	}
	lcpIn(s, packet{code: codeConfNak, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optMRU, data: be16(1400)}})})
	rs = core.take(t)
	if rs[0].pkt.id == first {
		t.Fatal("identifier unchanged after a valid reply")
	}
	for _, info := range [][]byte{{5, 1, 0, 2}, {5, 1, 0, 9, 0}, {5}} {
		if _, ok := parseControl(info, ceiling); ok {
			t.Errorf("%x parsed", info)
		}
	}
	if p, ok := parseControl([]byte{5, 1, 0, 4, 0xde, 0xad}, ceiling); !ok || len(p.data) != 0 {
		t.Fatal("padding beyond the length not ignored")
	}
	if _, ok := parseControl(make([]byte, 20), 16); ok {
		t.Fatal("a length above the mru accepted")
	}
	lcpIn(s, packet{code: codeTermReq, id: 0x33, data: []byte("bye")})
	rs = core.take(t)
	if len(rs) < 1 || rs[0].pkt.code != codeTermAck || rs[0].pkt.id != 0x33 || len(rs[0].pkt.data) != 0 {
		t.Fatalf("terminate-ack %+v", rs)
	}
	s2, core2 := unit(t, stdConfig())
	s2.lcp.a.handle(evClose, t0)
	core2.take(t)
	lcpIn(s2, packet{code: codeTermAck, id: 1})
	if s2.lcp.a.state != stClosed {
		t.Fatalf("terminate-ack not taken: %s", s2.lcp.a.state)
	}
}

// rfc1661 5.2 to 5.4, sec 6, PP-48, PP-49, PP-50, PP-56: a
// Configure-Ack must carry the last request's Identifier and exactly
// its options, a Nak its Identifier, a Reject its Identifier and a
// subset of its options, else each is silently discarded without
// affecting the automaton; an option whose Length runs beyond the
// packet discards the whole packet; an Ack is sent with the options
// unmodified and in order; an absent option takes its default.
func TestConfigureAckNakRejectRules(t *testing.T) {
	s, core := unit(t, stdConfig())
	id := s.lcp.reqID
	lcpIn(s, packet{code: codeConfAck, id: id + 1, data: encodeOptions(s.lcp.reqOpts)})
	lcpIn(s, packet{code: codeConfAck, id: id, data: encodeOptions([]option{{typ: optMRU, data: be16(1492)}})})
	same := append([]option(nil), s.lcp.reqOpts...)
	same[0] = option{typ: optMRU, data: be16(1400)}
	lcpIn(s, packet{code: codeConfAck, id: id, data: encodeOptions(same)})
	lcpIn(s, packet{code: codeConfAck, id: id, data: []byte{1, 9}})
	lcpIn(s, packet{code: codeConfNak, id: id + 1, data: encodeOptions([]option{{typ: optMRU, data: be16(1400)}})})
	lcpIn(s, packet{code: codeConfNak, id: id, data: []byte{1, 9}})
	lcpIn(s, packet{code: codeConfRej, id: id + 1, data: encodeOptions([]option{{typ: optMagic, data: be32(s.lcp.localMagic)}})})
	lcpIn(s, packet{code: codeConfRej, id: id, data: encodeOptions([]option{{typ: optPFC}})})
	lcpIn(s, packet{code: codeConfRej, id: id, data: []byte{1, 9}})
	lcpIn(s, packet{code: codeConfReq, id: 1, data: []byte{1, 4, 5}})
	if rs := core.take(t); len(rs) != 0 || s.lcp.a.state != stReqSent || s.lcp.localMRU != ceiling {
		t.Fatalf("invalid replies acted on: %+v %s", rs, s.lcp.a.state)
	}
	req := []option{{typ: optMagic, data: be32(0xabcd)}, {typ: optMRU, data: be16(1400)}}
	lcpIn(s, packet{code: codeConfReq, id: 5, data: encodeOptions(req)})
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || rs[0].pkt.id != 5 || !sameOptions(rs[0].opts, req) {
		t.Fatalf("ack %+v", rs)
	}
	s2, core2 := unit(t, stdConfig())
	lcpIn(s2, packet{code: codeConfReq, id: 6})
	if rs := core2.take(t); rs[0].pkt.code != codeConfAck || s2.lcp.peerMRU != defaultMRU || s2.lcp.peerMagic != 0 {
		t.Fatalf("empty request: %+v peer mru %d", rs, s2.lcp.peerMRU)
	}
}

// rfc1661 5.8, PP-54: an Echo-Request is answered in Opened only, with
// the Identifier and the Data copied and our Magic-Number; outside
// Opened it is silently discarded, as is a short one.
func TestEchoRequestIsAnsweredInOpenedOnly(t *testing.T) {
	s, core := unit(t, stdConfig())
	lcpIn(s, packet{code: codeEchoReq, id: 1, data: be32(0)})
	if rs := core.take(t); len(rs) != 0 {
		t.Fatalf("echo answered before opened: %+v", rs)
	}
	opened(t, s, core, 0xabcd)
	lcpIn(s, packet{code: codeEchoReq, id: 9, data: append(be32(0xabcd), 1, 2, 3)})
	rs := core.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || rs[0].pkt.id != 9 || u32(rs[0].pkt.data) != s.lcp.localMagic || !bytes.Equal(rs[0].pkt.data[4:], []byte{1, 2, 3}) {
		t.Fatalf("echo reply %+v", rs)
	}
	lcpIn(s, packet{code: codeEchoReq, id: 10, data: []byte{1}})
	if rs := core.take(t); len(rs) != 0 || !s.lcp.a.opened() {
		t.Fatal("short echo acted on")
	}
}

// rfc1661 5.9, PP-55: a Discard-Request is silently discarded, in
// Opened and outside it.
func TestDiscardRequestIsSilentlyDiscarded(t *testing.T) {
	s, core := unit(t, stdConfig())
	lcpIn(s, packet{code: codeDiscard, id: 1, data: be32(0)})
	opened(t, s, core, 0xabcd)
	lcpIn(s, packet{code: codeDiscard, id: 2, data: be32(0xabcd)})
	if rs := core.take(t); len(rs) != 0 || !s.lcp.a.opened() {
		t.Fatalf("discard acted on: %+v", rs)
	}
}

// rfc1661 3.4 note, 4.3 RCR, PP-38: a Configure-Request received in
// Opened renegotiates at once: This-Layer-Down returns the link to
// Link Establishment and takes IPCP down, a new Configure-Request and
// the reply follow.
func TestConfigureRequestInOpenedRenegotiates(t *testing.T) {
	s, core := unit(t, stdConfig())
	opened(t, s, core, 0xabcd)
	s.phase = phaseNetwork
	s.ipcp.a.handle(evOpen, t0)
	s.ipcp.a.handle(evUp, t0)
	core.take(t)
	lcpIn(s, packet{code: codeConfReq, id: 7, data: encodeOptions([]option{{typ: optMagic, data: be32(0xabce)}})})
	rs := core.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq || rs[1].pkt.code != codeConfAck || s.lcp.a.state != stAckSent {
		t.Fatalf("renegotiation %+v %s", rs, s.lcp.a.state)
	}
	if s.phase != phaseEstablish || s.ipcp.a.state != stStarting {
		t.Fatalf("phase %d ipcp %s", s.phase, s.ipcp.a.state)
	}
}

// rfc1661 4.3 RCA note, PP-39: an out of sequence or otherwise invalid
// Ack, Nak or Reject is silently discarded without affecting the
// automaton; a correctly formed one in Ack-Rcvd or Opened is the
// crossed connection the section says to log.
func TestInvalidAcksAreDiscarded(t *testing.T) {
	s, core := unit(t, stdConfig())
	ackOurs(s)
	if s.lcp.a.state != stAckRcvd {
		t.Fatalf("state %s", s.lcp.a.state)
	}
	ackOurs(s)
	rs := core.take(t)
	if s.lcp.a.state != stReqSent || s.lcp.a.crossed != 1 || len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("crossed ack: %s crossed %d %+v", s.lcp.a.state, s.lcp.a.crossed, rs)
	}
	lcpIn(s, packet{code: codeConfAck, id: s.lcp.reqID + 9, data: encodeOptions(s.lcp.reqOpts)})
	if s.lcp.a.state != stReqSent || len(core.take(t)) != 0 {
		t.Fatal("stale ack acted on")
	}
}

// rfc1661 4.6 Max-Failure, PP-44: after Max-Failure Configure-Naks
// the next Nak for the peer's options becomes a Configure-Reject and
// locally desired options are no longer appended (the IPCP address
// append); an Ack resets the count.
func TestMaxFailureTurnsNaksIntoRejects(t *testing.T) {
	d := stdConfig()
	d.MaxFailure = 2
	s, core := unit(t, d)
	for i := 1; i <= 3; i++ {
		lcpIn(s, packet{code: codeConfReq, id: uint8(i), data: encodeOptions([]option{{typ: optMRU, data: be16(9000)}})})
		rs := core.take(t)
		want := uint8(codeConfNak)
		if i == 3 {
			want = codeConfRej
		}
		if rs[0].pkt.code != want {
			t.Fatalf("request %d answered with %d, want %d", i, rs[0].pkt.code, want)
		}
	}
	lcpIn(s, packet{code: codeConfReq, id: 4, data: encodeOptions([]option{{typ: optMRU, data: be16(1492)}})})
	core.take(t)
	if s.lcp.a.naks != 0 {
		t.Fatal("ack did not reset the failure count")
	}
	// IPCP: the address is appended until Max-Failure, then no more.
	s.phase = phaseNetwork
	s.ipcp.v4.Peer = net.IPv4(10, 1, 1, 10)
	s.ipcp.a.handle(evOpen, t0)
	s.ipcp.a.handle(evUp, t0)
	core.take(t)
	for i := 1; i <= 2; i++ {
		s.ipcp.receive(packet{code: codeConfReq, id: uint8(i)}, t0)
		rs := core.take(t)
		if a, ok := rs[0].option(ipcpAddress); rs[0].pkt.code != codeConfNak || !ok || !net.IP(a).Equal(net.IPv4(10, 1, 1, 10)) {
			t.Fatalf("request %d: %+v", i, rs[0].pkt)
		}
	}
	if p := s.ipcp.answer(3, nil); p.code != codeConfAck {
		t.Fatalf("after max-failure the empty request was not acked: %+v", p)
	}
	if p := s.ipcp.answer(4, []option{{typ: ipcpAddress, data: zero4}}); p.code != codeConfRej {
		t.Fatalf("after max-failure a nak was not turned into a reject: %+v", p)
	}
}
