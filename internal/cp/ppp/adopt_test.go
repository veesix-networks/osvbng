// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"bytes"
	"errors"
	"net"
	"slices"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The options of the two Configure-Requests a handed-over link's other
// end ended on (rfc2661 4.4.5), as the tests vary them: what that end
// sent (an MRU of 1400, CHAP with MD5 or PAP, its Magic-Number) and
// what the peer sent (an MRU of 1480, its Magic-Number and ACFC).
var (
	optChap     = option{typ: optAuth, data: append(be16(protoCHAP), chapMD5)}
	optPap      = option{typ: optAuth, data: be16(protoPAP)}
	sentMagic   = option{typ: optMagic, data: be32(0x11111111)}
	peersMagic  = option{typ: optMagic, data: be32(0x22222222)}
	sentChap    = []option{{typ: optMRU, data: be16(1400)}, optChap, sentMagic}
	sentPap     = []option{{typ: optMRU, data: be16(1400)}, optPap, sentMagic}
	sentNone    = []option{{typ: optMRU, data: be16(1400)}, sentMagic}
	peersLast   = []option{{typ: optMRU, data: be16(1480)}, peersMagic, {typ: optACFC}}
	proxyDigest = bytes.Repeat([]byte{0x5a}, 16)
	proxyValue  = bytes.Repeat([]byte{0xc4}, 24)
)

// request is a Configure-Request as a Record keeps it: the packet from
// its Code field (rfc1661 5.1).
func request(id uint8, opts []option) []byte {
	return packet{code: codeConfReq, id: id, data: encodeOptions(opts)}.encode()
}

// proxyOf is a record with the two last requests given and no
// authentication exchange.
func proxyOf(sent, received []option) *Record {
	return &Record{FirstReceived: request(1, received), LastSent: request(3, sent), LastReceived: request(2, received)}
}

// chapProxy and papProxy are records that carry the authentication the
// other end ran: alice's CHAP Response to its Challenge of Identifier
// 7, or her PAP request of Identifier 9.
func chapProxy() *Record {
	p := proxyOf(sentChap, peersLast)
	p.AuthenticationProtocol, p.Name, p.Challenge, p.Identifier, p.Response = protoCHAP, "alice", proxyValue, 7, proxyDigest
	return p
}

func papProxy() *Record {
	p := proxyOf(sentPap, peersLast)
	p.AuthenticationProtocol, p.Name, p.Identifier, p.Response = protoPAP, "alice", 9, []byte("secret")
	return p
}

// handed is a link over a recording host made with the inputs given on
// a transport that receives compressed frames, opened.
func handed(authentication string, in Inputs) (*Link, *recordingHost) {
	cfg := stdConfig()
	cfg.Authentication = authentication
	host := &recordingHost{counts: map[string]uint64{}}
	in.Name, in.ReceivesCompressed = "lns-1", true
	if in.MRUCeiling == 0 {
		in.MRUCeiling = ceiling
	}
	l := New(host, cfg, in)
	host.link = l
	l.Open(t0)
	return l, host
}

// ADR 0077 point 7, L2TP-RAD-42, L2TP-84 to L2TP-86: a link opened with
// an acceptable record and ADOPT of LCP sends no Configure-Request. It
// is in LCP Opened with the record's last sent request as ours and its
// last received as the peer's (rfc2661 4.4.5), and with the record
// carrying no authentication (L2TP-87, L2TP-88: no Proxy Authen Type)
// it authenticates the peer itself with a fresh CHAP Challenge under
// our own Name (rfc1994 4.1). What it reports as State is what a link
// that negotiated the same values reports, the Echo-Reply carries the
// adopted Magic-Number (rfc1661 5.8), Restore makes the same link from
// that State, and Record gives the three requests back.
func TestAdoptTakesLcpFromTheLastSentAndLastReceived(t *testing.T) {
	proxy := proxyOf(sentChap, peersLast)
	l, host := handed("CHAP_THEN_PAP", Inputs{Proxy: proxy, AdoptLCP: true, AdoptAuthentication: true})
	rs := host.take(t)
	if len(rs) != 1 || rs[0].ppp != protoCHAP || rs[0].pkt.code != chapChallenge || string(rs[0].pkt.data[17:]) != "lns-1" {
		t.Fatalf("an adopted link sent %+v", rs)
	}
	if lcp, authentication := l.Adopted(); !lcp || authentication || !l.lcp.a.opened() || len(host.asked) != 0 {
		t.Fatalf("adopted %v %v, lcp %s, asked %+v", lcp, authentication, l.lcp.a.state, host.asked)
	}
	want := State{LocalMRU: 1400, PeerMRU: 1480, LocalMagic: 0x11111111, PeerMagic: 0x22222222, AuthenticationProtocol: "CHAP"}
	if got := l.State(); got != want || l.PeerMRU() != 1480 {
		t.Fatalf("state %+v", got)
	}
	id, value := rs[0].pkt.id, rs[0].pkt.data[1:17]
	l.Receive(frame(protoCHAP, append(append([]byte{chapResponse, id, 0, 26, 16}, proxyDigest...), "alice"...)...), t0)
	rs = host.take(t)
	if len(rs) != 1 || rs[0].pkt.code != chapSuccess || !l.InNetwork() || len(host.asked) != 1 {
		t.Fatalf("after the response: %+v asked %+v", rs, host.asked)
	}
	if c := host.asked[0].cred; host.asked[0].peerID != "alice" || c.ChapID != id || !bytes.Equal(c.ChapChallenge, value) || bytes.Equal(value, proxyValue) {
		t.Fatalf("our own challenge was not the one answered: %+v", host.asked[0])
	}
	want.AuthenticationOutcome = "ACCEPTED"
	if got := l.State(); got != want {
		t.Fatalf("state after authentication %+v", got)
	}
	l.Receive(frame(ProtoLCP, packet{code: codeEchoReq, id: 4, data: be32(0x22222222)}.encode()...), t0)
	if rs = host.take(t); len(rs) != 1 || rs[0].pkt.code != codeEchoRep || u32(rs[0].pkt.data) != 0x11111111 {
		t.Fatalf("echo %+v", rs)
	}
	if rec := l.Record(); !bytes.Equal(rec.FirstReceived, proxy.FirstReceived) || !bytes.Equal(rec.LastSent, proxy.LastSent) || !bytes.Equal(rec.LastReceived, proxy.LastReceived) {
		t.Fatalf("record %+v", rec)
	}
	// 5.2: a Configure-Ack is matched against the adopted request, so one
	// of other options is discarded and the link stays Opened.
	l.Receive(frame(ProtoLCP, packet{code: codeConfAck}.encode()...), t0)
	if rs = host.take(t); len(rs) != 0 || !l.lcp.a.opened() {
		t.Fatalf("a stray ack: %+v, lcp %s", rs, l.lcp.a.state)
	}
	restored := Restore(&recordingHost{counts: map[string]uint64{}}, stdConfig(), Inputs{MRUCeiling: ceiling, ReceivesCompressed: true}, want, IPv4{}, false, nil)
	if got := restored.State(); got != want || !restored.lcp.a.opened() || !restored.InNetwork() {
		t.Fatalf("restored from an adopted link's state: %+v", got)
	}

	// A ceiling of 1500 and a request that left the MRU out (6.1: the
	// default), under a profile with no authentication: the Authenticate
	// stage runs on the identity alone (3.5) and nothing is sent at all.
	l, host = handed("NONE", Inputs{MRUCeiling: 1500, Proxy: proxyOf([]option{sentMagic}, []option{peersMagic}), AdoptLCP: true, AdoptAuthentication: true})
	if lcp, authentication := l.Adopted(); !lcp || authentication || len(host.take(t)) != 0 || !l.InNetwork() || len(host.asked) != 1 || host.asked[0].cred.Protocol != "" {
		t.Fatalf("none: adopted %v %v, asked %+v", lcp, authentication, host.asked)
	}
	if got := l.State(); got != (State{LocalMRU: 1500, PeerMRU: 1500, LocalMagic: 0x11111111, PeerMagic: 0x22222222, AuthenticationProtocol: "NONE", AuthenticationOutcome: "ACCEPTED"}) {
		t.Fatalf("none: state %+v", got)
	}
}

// ADR 0077 point 7, design/l2tp.md reading 31, L2TP-84 to L2TP-86:
// ADOPT with nothing acceptable renegotiates. LCP is negotiated from
// the start, the first Configure-Request sent with a Magic-Number of
// our own and nothing asked of the host, when the operator did not ask
// for adoption, when either last request is absent or is not a well
// formed Configure-Request, when ours holds an MRU outside the ceiling,
// no Magic-Number, an authentication protocol the profile does not
// allow or an option we would not have requested, and when the peer's
// is not one we would Configure-Ack (PFC, an MRU above the ceiling, a
// looped Magic-Number, ACFC on a transport that rejects it) or has no
// Magic-Number.
func TestLcpIsAdoptedOnlyWhenBothLastRequestsSatisfyTheProfile(t *testing.T) {
	mru := func(v uint16) option { return option{typ: optMRU, data: be16(v)} }
	raw := func(sent, received []byte) *Record { return &Record{LastSent: sent, LastReceived: received} }
	good, peer := request(3, sentChap), request(2, peersLast)
	for name, tc := range map[string]struct {
		authentication string
		in             Inputs
	}{
		"not asked":                          {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, peersLast)}},
		"no record":                          {"CHAP_THEN_PAP", Inputs{AdoptLCP: true}},
		"authentication asked, lcp not":      {"CHAP_THEN_PAP", Inputs{Proxy: chapProxy(), AdoptAuthentication: true}},
		"no last sent":                       {"CHAP_THEN_PAP", Inputs{Proxy: raw(nil, peer), AdoptLCP: true}},
		"no last received":                   {"CHAP_THEN_PAP", Inputs{Proxy: raw(good, nil), AdoptLCP: true}},
		"last sent is not a request":         {"CHAP_THEN_PAP", Inputs{Proxy: raw(packet{code: codeConfAck, data: encodeOptions(sentChap)}.encode(), peer), AdoptLCP: true}},
		"last sent has a broken option":      {"CHAP_THEN_PAP", Inputs{Proxy: raw([]byte{1, 3, 0, 6, 1, 9}, peer), AdoptLCP: true}},
		"last received has a broken option":  {"CHAP_THEN_PAP", Inputs{Proxy: raw(good, []byte{1, 2, 0, 6, 5, 9}), AdoptLCP: true}},
		"our mru above the ceiling":          {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{mru(1500), optChap, sentMagic}, peersLast), AdoptLCP: true}},
		"our mru left out under the ceiling": {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{optChap, sentMagic}, peersLast), AdoptLCP: true}},
		"our mru below the floor":            {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{mru(32), optChap, sentMagic}, peersLast), AdoptLCP: true}},
		"our mru malformed":                  {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{{typ: optMRU, data: []byte{5}}, optChap, sentMagic}, peersLast), AdoptLCP: true}},
		"no magic of ours":                   {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{mru(1400), optChap}, peersLast), AdoptLCP: true}},
		"a zero magic of ours":               {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{mru(1400), optChap, {typ: optMagic, data: be32(0)}}, peersLast), AdoptLCP: true}},
		"an option we never request":         {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(append(slices.Clone(sentChap), option{typ: optACCM, data: zero4}), peersLast), AdoptLCP: true}},
		"chap with another algorithm":        {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf([]option{mru(1400), {typ: optAuth, data: append(be16(protoCHAP), 0x80)}, sentMagic}, peersLast), AdoptLCP: true}},
		"no authentication, one required":    {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentNone, peersLast), AdoptLCP: true}},
		"pap under chap only":                {"CHAP_ONLY", Inputs{Proxy: papProxy(), AdoptLCP: true, AdoptAuthentication: true}},
		"chap under pap only":                {"PAP_ONLY", Inputs{Proxy: chapProxy(), AdoptLCP: true, AdoptAuthentication: true}},
		"chap under none":                    {"NONE", Inputs{Proxy: chapProxy(), AdoptLCP: true, AdoptAuthentication: true}},
		"the peer asked for pfc":             {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, append(slices.Clone(peersLast), option{typ: optPFC})), AdoptLCP: true}},
		"the peer's mru above the ceiling":   {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, []option{mru(9000), peersMagic}), AdoptLCP: true}},
		"the peer's magic is ours":           {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, []option{sentMagic}), AdoptLCP: true}},
		"the peer has no magic":              {"CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, []option{mru(1480)}), AdoptLCP: true}},
	} {
		l, host := handed(tc.authentication, tc.in)
		rs := host.take(t)
		if len(rs) != 1 || rs[0].ppp != ProtoLCP || rs[0].pkt.code != codeConfReq || l.lcp.a.state != stReqSent || len(host.asked) != 0 {
			t.Fatalf("%s: sent %+v, lcp %s, asked %+v", name, rs, l.lcp.a.state, host.asked)
		}
		if lcp, authentication := l.Adopted(); lcp || authentication {
			t.Fatalf("%s: reported adopted %v %v", name, lcp, authentication)
		}
		if m, ok := rs[0].option(optMagic); !ok || u32(m) == 0x11111111 || u32(m) != l.lcp.localMagic || l.lcp.peerMagic != 0 || l.lcp.peerMRU != defaultMRU {
			t.Fatalf("%s: the refused record left its values: magic %x, peer %x %d", name, m, l.lcp.peerMagic, l.lcp.peerMRU)
		}
	}
	// ACFC in the peer's request is acceptable only where the transport
	// receives compressed frames (ADR 0072 point 3).
	cfg := stdConfig()
	host := &recordingHost{counts: map[string]uint64{}}
	l := New(host, cfg, Inputs{MRUCeiling: ceiling, Proxy: proxyOf(sentChap, peersLast), AdoptLCP: true})
	l.Open(t0)
	if rs := host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("acfc adopted on a transport that rejects it: %+v", rs)
	}
}

// ADR 0077 point 7: adopted LCP with our own authentication is
// possible for CHAP alone. A record whose authentication the operator
// did not ask to adopt, or whose authentication is of another protocol
// than its LCP agreed, leaves a CHAP link adopted and challenged afresh
// (rfc1994 4.1: a new Identifier and Value, never the record's). A PAP
// peer that was acknowledged does not send its request again, so a PAP
// link whose authentication is not adopted, or whose record carries
// none, renegotiates LCP from the start.
func TestAdoptedLcpAuthenticatesItselfWithAFreshChallengeAndPapRenegotiates(t *testing.T) {
	mismatched := chapProxy()
	mismatched.AuthenticationProtocol = protoPAP
	for name, in := range map[string]Inputs{
		"authentication not asked":           {Proxy: chapProxy(), AdoptLCP: true},
		"authentication of another protocol": {Proxy: mismatched, AdoptLCP: true, AdoptAuthentication: true},
	} {
		l, host := handed("CHAP_THEN_PAP", in)
		rs := host.take(t)
		if len(rs) != 1 || rs[0].ppp != protoCHAP || rs[0].pkt.code != chapChallenge || bytes.Equal(rs[0].pkt.data[1:17], proxyValue[:16]) || len(host.asked) != 0 {
			t.Fatalf("%s: sent %+v, asked %+v", name, rs, host.asked)
		}
		if lcp, authentication := l.Adopted(); !lcp || authentication {
			t.Fatalf("%s: adopted %v %v", name, lcp, authentication)
		}
	}
	for name, in := range map[string]Inputs{
		"authentication not asked":         {Proxy: papProxy(), AdoptLCP: true},
		"the record has no authentication": {Proxy: proxyOf(sentPap, peersLast), AdoptLCP: true, AdoptAuthentication: true},
	} {
		l, host := handed("PAP_ONLY", in)
		rs := host.take(t)
		if lcp, _ := l.Adopted(); lcp || len(rs) != 1 || rs[0].pkt.code != codeConfReq || len(host.asked) != 0 {
			t.Fatalf("pap, %s: adopted %v, sent %+v", name, lcp, rs)
		}
	}
}

// ADR 0077 point 8, L2TP-RAD-43: adopted authentication hands the
// record's name, challenge, identifier and response to the Authenticate
// stage as the subscriber's credentials (the challenge and response as
// they were on the wire under CHAP, the response as the password under
// PAP) and exchanges no packet: the link is in the Network-Layer phase
// with nothing sent, and reads back as a link that ran the exchange. A
// request the peer repeats is answered with the verdict as after any
// completed phase (rfc1334 2.2.1 note, rfc1994 4.1 note).
func TestAdoptedAuthenticationGoesToTheHostWithNoPacketExchanged(t *testing.T) {
	l, host := handed("CHAP_THEN_PAP", Inputs{Proxy: chapProxy(), AdoptLCP: true, AdoptAuthentication: true})
	if rs := host.take(t); len(rs) != 0 || !l.InNetwork() || !slices.Equal(host.events, []string{"network"}) {
		t.Fatalf("chap: sent %+v events %v", rs, host.events)
	}
	if len(host.asked) != 1 || host.asked[0].peerID != "alice" {
		t.Fatalf("chap: asked %+v", host.asked)
	}
	if c := host.asked[0].cred; c.Protocol != "CHAP" || c.ChapID != 7 || !bytes.Equal(c.ChapChallenge, proxyValue) || !bytes.Equal(c.ChapResponse, proxyDigest) || c.Password != "" {
		t.Fatalf("chap: credentials %+v", c)
	}
	if lcp, authentication := l.Adopted(); !lcp || !authentication {
		t.Fatalf("chap: adopted %v %v", lcp, authentication)
	}
	if got := l.State(); got != (State{LocalMRU: 1400, PeerMRU: 1480, LocalMagic: 0x11111111, PeerMagic: 0x22222222, AuthenticationProtocol: "CHAP", AuthenticationOutcome: "ACCEPTED"}) {
		t.Fatalf("chap: state %+v", got)
	}
	if rec := l.Record(); rec.AuthenticationProtocol != protoCHAP || rec.Name != "alice" || rec.Identifier != 7 || !bytes.Equal(rec.Challenge, proxyValue) || !bytes.Equal(rec.Response, proxyDigest) {
		t.Fatalf("chap: record %+v", rec)
	}
	l.Receive(frame(protoCHAP, append(append([]byte{chapResponse, 7, 0, 26, 16}, proxyDigest...), "alice"...)...), t0)
	if rs := host.take(t); len(rs) != 1 || !bytes.Equal(rs[0].raw, []byte{chapSuccess, 7, 0, 4}) || len(host.asked) != 1 {
		t.Fatalf("chap: repeated response %+v", rs)
	}

	l, host = handed("PAP_ONLY", Inputs{Proxy: papProxy(), AdoptLCP: true, AdoptAuthentication: true})
	if rs := host.take(t); len(rs) != 0 || !l.InNetwork() || len(host.asked) != 1 || host.asked[0].peerID != "alice" || host.asked[0].cred.Protocol != "PAP" || host.asked[0].cred.Password != "secret" {
		t.Fatalf("pap: sent %+v asked %+v", rs, host.asked)
	}
	if lcp, authentication := l.Adopted(); !lcp || !authentication || l.State().AuthenticationProtocol != "PAP" || l.State().AuthenticationOutcome != "ACCEPTED" {
		t.Fatalf("pap: adopted %v %v state %+v", lcp, authentication, l.State())
	}
	l.Receive(papRequestOf(9), t0)
	if rs := host.take(t); len(rs) != 1 || !bytes.Equal(rs[0].raw, []byte{papAck, 9, 0, 5, 0}) || len(host.asked) != 1 {
		t.Fatalf("pap: repeated request %+v", rs)
	}

	// A host that holds the reply (HoldReply) holds the advance of an
	// adopted link as of any other.
	cfg := stdConfig()
	host = &recordingHost{counts: map[string]uint64{}}
	l = New(host, cfg, Inputs{MRUCeiling: ceiling, ReceivesCompressed: true, Proxy: chapProxy(), AdoptLCP: true, AdoptAuthentication: true})
	host.admit = func() error {
		l.HoldReply()
		return nil
	}
	l.Open(t0)
	if rs := host.take(t); len(rs) != 0 || l.InNetwork() || len(host.events) != 0 || l.State().AuthenticationOutcome != "ACCEPTED" {
		t.Fatalf("held: sent %+v events %v", rs, host.events)
	}
}

// ADR 0077 point 8, L2TP-DC-14's cause: adopted credentials the
// Authenticate stage refuses end the link as a failed authentication
// does (the cause and reason auth.go closes with), with a
// Terminate-Request (rfc1661 5.5) and no Failure or Nak, since no
// request of the peer's is being answered. LCP is not renegotiated for
// a second attempt: no Configure-Request leaves, and the link finishes
// on the peer's Terminate-Ack.
func TestRefusedAdoptedAuthenticationEndsTheLinkWithNoSecondAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		authentication string
		proxy          *Record
	}{"chap": {"CHAP_ONLY", chapProxy()}, "pap": {"PAP_ONLY", papProxy()}} {
		cfg := stdConfig()
		cfg.Authentication = tc.authentication
		host := &recordingHost{counts: map[string]uint64{}, admit: func() error { return errors.New("refused") }}
		l := New(host, cfg, Inputs{MRUCeiling: ceiling, ReceivesCompressed: true, Proxy: tc.proxy, AdoptLCP: true, AdoptAuthentication: true})
		l.Open(t0)
		rs := host.take(t)
		if len(rs) != 1 || rs[0].ppp != ProtoLCP || rs[0].pkt.code != codeTermReq || l.InNetwork() || len(host.asked) != 1 {
			t.Fatalf("%s: sent %+v, asked %+v", name, rs, host.asked)
		}
		if l.CloseCause() != journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR || l.Reason() != "authentication refused" || l.State().AuthenticationOutcome != "REFUSED" || host.counted()["refused: authenticate"] != 1 {
			t.Fatalf("%s: cause %v reason %q state %+v counters %v", name, l.CloseCause(), l.Reason(), l.State(), host.counted())
		}
		if lcp, authentication := l.Adopted(); !lcp || !authentication {
			t.Fatalf("%s: adopted %v %v", name, lcp, authentication)
		}
		l.Receive(frame(ProtoLCP, codeTermAck, rs[0].pkt.id, 0, 4), t0)
		if rs := host.take(t); len(rs) != 0 || !slices.Equal(host.events, []string{"finished"}) {
			t.Fatalf("%s: after the terminate-ack: sent %+v events %v", name, rs, host.events)
		}
	}
}

// ADR 0072 point 3, rfc1661 6.5, 6.6: on a transport that receives
// compressed frames the peer's ACFC option is acknowledged with the
// rest of an acceptable request, PFC is Configure-Rejected alone, and
// an ACFC option with Data is Nak'd with the option as it should be
// (sec 6). Our own request never asks for PFC; what it says of ACFC is
// TestOurRequestCarriesAcfcWhereCompressedFramesAreReceived. The PPPoE
// half, both rejected, is TestPfcAcfcAccmFcsAreRejected.
func TestAcfcIsAcknowledgedAndPfcRejectedWhereCompressedFramesAreReceived(t *testing.T) {
	host := &recordingHost{counts: map[string]uint64{}}
	l := New(host, stdConfig(), Inputs{MRUCeiling: ceiling, ReceivesCompressed: true})
	l.Open(t0)
	rs := host.take(t)
	if _, pfc := rs[0].option(optPFC); len(rs) != 1 || pfc {
		t.Fatalf("our request asks for pfc: %+v", rs)
	}
	lcpIn(l, packet{code: codeConfReq, id: 1, data: encodeOptions([]option{peersMagic, {typ: optPFC}, {typ: optACFC}})})
	if rs = host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfRej || !sameOptions(rs[0].opts, []option{{typ: optPFC}}) {
		t.Fatalf("pfc with acfc: %+v", rs)
	}
	lcpIn(l, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{peersMagic, {typ: optACFC, data: []byte{1}}})})
	if rs = host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfNak || !sameOptions(rs[0].opts, []option{{typ: optACFC}}) {
		t.Fatalf("acfc with data: %+v", rs)
	}
	lcpIn(l, packet{code: codeConfReq, id: 3, data: encodeOptions(peersLast)})
	if rs = host.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfAck || !sameOptions(rs[0].opts, peersLast) || l.PeerMRU() != 1480 {
		t.Fatalf("acfc: %+v", rs)
	}
}

// rfc1661 6.6, ADR 0072 point 3: on a transport that receives
// compressed frames our Configure-Request carries ACFC, the option
// with no Data after the Magic-Number, and never PFC: it tells the peer
// what we can receive. What we send stays in full, from a two octet
// Protocol field (the Address and Control fields are the transport's to
// write). The peer's Configure-Ack of that request opens LCP.
func TestOurRequestCarriesAcfcWhereCompressedFramesAreReceived(t *testing.T) {
	l, host := handed("CHAP_THEN_PAP", Inputs{})
	rs := host.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("open sent %+v", rs)
	}
	want := []option{{typ: optMRU, data: be16(ceiling)}, optChap, {typ: optMagic, data: be32(l.lcp.localMagic)}, {typ: optACFC}}
	if !sameOptions(rs[0].opts, want) {
		t.Fatalf("our request %+v", rs[0].opts)
	}
	if tail := rs[0].raw[len(rs[0].raw)-2:]; !bytes.Equal(tail, []byte{optACFC, 2}) {
		t.Fatalf("the option on the wire: % x", tail)
	}
	ackOurs(l)
	lcpIn(l, packet{code: codeConfReq, id: 1, data: encodeOptions(peersLast)})
	rs = host.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeConfAck || !l.lcp.a.opened() {
		t.Fatalf("after the ack: %+v, lcp %s", rs, l.lcp.a.state)
	}
	if rs[1].ppp != protoCHAP || len(rs[1].raw) < 2 || rs[1].raw[0] != chapChallenge {
		t.Fatalf("the challenge was not sent in full: %+v", rs[1])
	}
}

// rfc1661 5.4, 6.6: a peer that Configure-Rejects ACFC gets a request
// without it, with every other option as it was, and the link opens on
// the default, the peer sending the Address and Control fields. A
// request sent again after that, here on a peer's renegotiation, still
// leaves it out.
func TestARejectedAcfcIsLeftOutOfTheNextRequest(t *testing.T) {
	l, host := handed("CHAP_THEN_PAP", Inputs{})
	host.take(t)
	lcpIn(l, packet{code: codeConfRej, id: l.lcp.reqID, data: encodeOptions([]option{{typ: optACFC}})})
	rs := host.take(t)
	want := []option{{typ: optMRU, data: be16(ceiling)}, optChap, {typ: optMagic, data: be32(l.lcp.localMagic)}}
	if len(rs) != 1 || rs[0].pkt.code != codeConfReq || !sameOptions(rs[0].opts, want) {
		t.Fatalf("after the reject: %+v", rs)
	}
	ackOurs(l)
	lcpIn(l, packet{code: codeConfReq, id: 1, data: encodeOptions(peersLast)})
	if !l.lcp.a.opened() {
		t.Fatalf("lcp %s", l.lcp.a.state)
	}
	host.take(t)
	lcpIn(l, packet{code: codeConfReq, id: 2, data: encodeOptions(peersLast)})
	rs = host.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq || !sameOptions(rs[0].opts, want) {
		t.Fatalf("the renegotiation's request: %+v", rs)
	}
}

// rfc1661 5.3: an option with no value field is refused with a
// Configure-Reject, never a Configure-Nak, and a Nak says how an
// option MAY be modified. A Nak of ACFC has nothing to modify, so the
// next request is the last one again with a new Identifier (5.1), ACFC
// in it.
func TestANakOfAcfcRepeatsTheRequestUnchanged(t *testing.T) {
	l, host := handed("CHAP_THEN_PAP", Inputs{})
	first := host.take(t)
	lcpIn(l, packet{code: codeConfNak, id: l.lcp.reqID, data: encodeOptions([]option{{typ: optACFC}})})
	rs := host.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfReq || rs[0].pkt.id == first[0].pkt.id || !sameOptions(rs[0].opts, first[0].opts) {
		t.Fatalf("after the nak: %+v, first %+v", rs, first[0].opts)
	}
	if _, acfc := rs[0].option(optACFC); !acfc || l.lcp.a.state != stReqSent {
		t.Fatalf("acfc left the request: %+v, lcp %s", rs[0].opts, l.lcp.a.state)
	}
}

// rfc2516 sec 7: a PPPoE link's request is what it always was, the
// MRU, the Authentication-Protocol and the Magic-Number and no ACFC,
// and a Configure-Reject that names ACFC is not a subset of it and is
// discarded (rfc1661 5.4).
func TestAPppoeLinksRequestCarriesNoAcfc(t *testing.T) {
	s, host := unit(t, stdConfig())
	want := []option{{typ: optMRU, data: be16(ceiling)}, optChap, {typ: optMagic, data: be32(s.lcp.localMagic)}}
	if !sameOptions(s.lcp.reqOpts, want) || !bytes.Equal(s.lcp.lastSent[4:], encodeOptions(want)) {
		t.Fatalf("our request %+v", s.lcp.reqOpts)
	}
	lcpIn(s, packet{code: codeConfRej, id: s.lcp.reqID, data: encodeOptions([]option{{typ: optACFC}})})
	if rs := host.take(t); len(rs) != 0 || s.lcp.acfcRejected {
		t.Fatalf("a reject of an option we never sent was taken: %+v", rs)
	}
}

// ADR 0077 point 7, rfc1661 6.6: the record's Last Sent
// Configure-Request with ACFC in it is adopted where the transport
// receives compressed frames, as one without it is: the option changes
// nothing point 7 judges, and it is what our own request would carry.
// With Data it is not a well formed option, and on a transport that
// rejects compressed frames it is one we never request; both
// renegotiate.
func TestAdoptTakesALastSentRequestWithOrWithoutAcfc(t *testing.T) {
	withACFC := append(slices.Clone(sentChap), option{typ: optACFC})
	l, host := handed("CHAP_THEN_PAP", Inputs{Proxy: proxyOf(withACFC, peersLast), AdoptLCP: true})
	if lcp, _ := l.Adopted(); !lcp || !l.lcp.a.opened() || !sameOptions(l.lcp.reqOpts, withACFC) {
		t.Fatalf("with acfc: adopted %v, lcp %s", lcp, l.lcp.a.state)
	}
	if rs := host.take(t); len(rs) != 1 || rs[0].ppp != protoCHAP {
		t.Fatalf("with acfc: sent %+v", rs)
	}
	l, _ = handed("CHAP_THEN_PAP", Inputs{Proxy: proxyOf(sentChap, peersLast), AdoptLCP: true})
	if lcp, _ := l.Adopted(); !lcp {
		t.Fatal("without acfc: not adopted")
	}
	l, host = handed("CHAP_THEN_PAP", Inputs{Proxy: proxyOf(append(slices.Clone(sentChap), option{typ: optACFC, data: []byte{1}}), peersLast), AdoptLCP: true})
	if lcp, _ := l.Adopted(); lcp || l.lcp.a.state != stReqSent || len(host.take(t)) != 1 {
		t.Fatalf("acfc with data: adopted %v, lcp %s", lcp, l.lcp.a.state)
	}
	host = &recordingHost{counts: map[string]uint64{}}
	l = New(host, stdConfig(), Inputs{MRUCeiling: ceiling, Proxy: proxyOf(withACFC, []option{peersMagic}), AdoptLCP: true})
	l.Open(t0)
	if lcp, _ := l.Adopted(); lcp || l.lcp.a.state != stReqSent {
		t.Fatalf("acfc on a transport that rejects it: adopted %v, lcp %s", lcp, l.lcp.a.state)
	}
}

// ADR 0087 point 5, rfc5072 4.1 item 3: a peer with no MAC and no
// Framed-Interface-Id is suggested a random identifier with the u bit
// zero, not zero, different from ours and from the last link's; the
// Accept's identifier still comes first, and a zero identifier from
// the peer is Nak'd with the suggestion.
func TestAPeerWithNoMacIsSuggestedARandomIdentifierWithTheUBitZero(t *testing.T) {
	s := bare(1)
	i, other := newIPv6CP(s, IPv6{LinkLocal: linkLocal}), newIPv6CP(s, IPv6{LinkLocal: linkLocal})
	if i.suggestion[0]&0x02 != 0 || i.suggestion == [ipv6cpIDLen]byte{} || i.suggestion == i.local || i.suggestion == other.suggestion {
		t.Fatalf("suggestions %x and %x, ours %x", i.suggestion, other.suggestion, i.local)
	}
	reply, refuse := i.answer(1, []option{{typ: ipv6cpInterfaceID, data: make([]byte, ipv6cpIDLen)}})
	if opts, _ := parseOptions(reply.data); refuse != "" || reply.code != codeConfNak || !sameOptions(opts, []option{{typ: ipv6cpInterfaceID, data: i.suggestion[:]}}) {
		t.Fatalf("zero identifier answered %+v %q", reply, refuse)
	}
	i = newIPv6CP(s, IPv6{LinkLocal: linkLocal, InterfaceID: []byte{1, 2, 3, 4, 5, 6, 7, 8}})
	if i.suggestion != [ipv6cpIDLen]byte{1, 2, 3, 4, 5, 6, 7, 8} {
		t.Fatalf("framed-interface-id not taken: %x", i.suggestion)
	}
	// A MAC of another length than six octets is no MAC.
	i = newIPv6CP(s, IPv6{LinkLocal: linkLocal, PeerMAC: net.HardwareAddr{2, 0}})
	if i.suggestion[0]&0x02 != 0 || i.suggestion == [ipv6cpIDLen]byte{} {
		t.Fatalf("short mac: %x", i.suggestion)
	}
}
