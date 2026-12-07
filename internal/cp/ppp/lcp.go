// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The Link Control Protocol layer: the packet rules of rfc1661 sec 5,
// the options of sec 6 and the phase gates of 3.4 to 3.7, over the
// automaton. We request the MRU (6.1, never above the transport's
// ceiling, Inputs.MRUCeiling: rfc2516 sec 7's cap for PPPoE unless
// rfc4638 raised it), a random Magic-Number (6.4) and the
// Authentication-Protocol the profile requires (6.2; rfc1334 sec 2:
// CHAP before PAP), and ACFC (6.6) where the transport receives
// compressed frames. We reject PFC for every transport and ACFC unless
// the transport receives compressed frames (rfc2516 sec 7 and
// research/pppoe.md: the PPPoE dataplane reads the Protocol field at a
// fixed offset; ADR 0072 point 3, Inputs.ReceivesCompressed), ACCM and
// FCS-Alternatives (rfc2516 sec 7 MUST reject), Quality-Protocol and a
// peer's request that we authenticate to it (we are the authenticator
// only).

const (
	optMRU   = 1 // rfc1661 6.1
	optACCM  = 2 // rfc1662 7.1, rejected per rfc2516 sec 7
	optAuth  = 3 // rfc1661 6.2
	optQual  = 4 // rfc1661 6.3
	optMagic = 5 // rfc1661 6.4
	optPFC   = 7 // rfc1661 6.5
	optACFC  = 8 // rfc1661 6.6
	optFCS   = 9 // rfc1570 2.1, rejected per rfc2516 sec 7

	codeConfReq  = 1
	codeConfAck  = 2
	codeConfNak  = 3
	codeConfRej  = 4
	codeTermReq  = 5
	codeTermAck  = 6
	codeCodeRej  = 7
	codeProtoRej = 8
	codeEchoReq  = 9
	codeEchoRep  = 10
	codeDiscard  = 11

	// rfc1661 6.1: the default MRU.
	defaultMRU = 1500
	// A peer MRU below this is Nak'd to the cap (research/pppoe.md,
	// v0's floor kept): no IP datagram fits under it.
	minMRU = 64
	// CHAP with MD5 (rfc1994 sec 3).
	chapMD5 = 5
)

type lcp struct {
	s *Link // the link this layer belongs to
	a automaton

	// The transport's ceiling (Inputs.MRUCeiling): for PPPoE the cap of
	// rfc2516 sec 7, raised by rfc4638 5.1 when both sides exchanged
	// PPP-Max-Payload above 1492.
	mruCap uint16
	// Our options: the MRU we request (omitted at the 1500 default,
	// 5.1), the Magic-Number chosen before it is requested (6.4), the
	// Authentication-Protocol wanted (6.2; zero under NONE).
	localMRU      uint16
	mruRejected   bool
	localMagic    uint32
	magicRejected bool
	acfcRejected  bool
	authWanted    uint16
	// What the peer agreed to by Configure-Ack (6.2: its agreement to
	// authenticate with the protocol).
	authAgreed uint16
	// The last Configure-Request sent: its Identifier and options, for
	// the 5.2 to 5.4 matching rules.
	reqID   uint8
	reqOpts []option
	// The link record's three Configure-Requests as raw packets (ADR
	// 0077 point 1; Record): the first one received on the link, and
	// the last received and the last sent, which once LCP is Opened are
	// the two that were acknowledged.
	firstReceived []byte
	lastReceived  []byte
	lastSent      []byte
	// The Magic-Number in our last Configure-Nak to the peer (6.4).
	lastNakMagic uint32
	// The peer's options as acknowledged: its MRU (default 1500) and
	// its Magic-Number (zero when it negotiated none).
	peerMRU   uint16
	peerMagic uint32

	// Replies the automaton's actions send: the Configure reply the
	// last RCR computed, the Terminate-Ack's Identifier, the Code-Reject
	// and the Echo-Reply.
	reply  packet
	termID uint8
	reject packet
	echo   packet
	// The Terminate-Request Identifier of the current close (5.5).
	closeID uint8
	// Loops and misconfigured links seen on Echo magics (6.4).
	loops int
}

func newLCP(s *Link) *lcp {
	l := &lcp{s: s, mruCap: s.in.MRUCeiling, peerMRU: defaultMRU}
	l.a = s.automaton(l)
	l.localMRU = l.mruCap
	l.localMagic = randomMagic()
	switch s.cfg.Authentication {
	case "CHAP_THEN_PAP", "CHAP_ONLY":
		l.authWanted = protoCHAP
	case "PAP_ONLY":
		l.authWanted = protoPAP
	}
	return l
}

// txMagic is the Magic-Number we place in Echo packets and the
// offload's tx_magic: ours, or zero when the peer Configure-Rejected
// the option and we act as if the negotiation had succeeded without
// one (6.4; 5.8: zero until negotiated).
func (l *lcp) txMagic() uint32 {
	if l.magicRejected {
		return 0
	}
	return l.localMagic
}

// agreedLocalMRU is the MRU the peer acknowledged for us, the 1500
// default when the option was rejected (6.1).
func (l *lcp) agreedLocalMRU() uint16 {
	if l.mruRejected {
		return defaultMRU
	}
	return l.localMRU
}

// options is our Configure-Request's option list (5.1: options SHOULD
// NOT be included at their default values; 6.2: at most one
// Authentication-Protocol option). ACFC is asked for where the
// transport hands us either form of the frame (Inputs.ReceivesCompressed):
// 6.6, the option is sent to inform the peer that we can receive
// compressed Address and Control fields, and it binds nothing we send,
// which stays in full. PFC (6.5) is never asked for (ADR 0072 point 3).
func (l *lcp) options() []option {
	var opts []option
	if !l.mruRejected && l.localMRU != defaultMRU {
		opts = append(opts, option{typ: optMRU, data: be16(l.localMRU)})
	}
	if l.authWanted == protoCHAP {
		opts = append(opts, option{typ: optAuth, data: append(be16(protoCHAP), chapMD5)})
	} else if l.authWanted == protoPAP {
		opts = append(opts, option{typ: optAuth, data: be16(protoPAP)})
	}
	if !l.magicRejected {
		opts = append(opts, option{typ: optMagic, data: be32(l.localMagic)})
	}
	if l.s.in.ReceivesCompressed && !l.acfcRejected {
		opts = append(opts, option{typ: optACFC})
	}
	return opts
}

// receive classifies one LCP packet into the automaton's event and
// prepares the reply its action sends.
func (l *lcp) receive(p packet, now time.Time) {
	s := l.s
	switch p.code {
	case codeConfReq:
		opts, ok := parseOptions(p.data)
		if !ok {
			return // sec 6: the whole packet is silently discarded
		}
		l.lastReceived = p.encode()
		if l.firstReceived == nil {
			l.firstReceived = l.lastReceived
		}
		l.reply = l.answer(p.id, opts)
		if l.reply.code == codeConfAck {
			l.a.handle(evRCRPlus, now)
		} else {
			l.a.handle(evRCRMinus, now)
		}
	case codeConfAck:
		// 5.2: the Identifier and the options MUST match the last
		// request exactly; invalid packets are silently discarded.
		opts, ok := parseOptions(p.data)
		if !ok || p.id != l.reqID || !sameOptions(opts, l.reqOpts) {
			return
		}
		l.authAgreed = l.authWanted
		l.a.handle(evRCA, now)
	case codeConfNak:
		opts, ok := parseOptions(p.data)
		if !ok || p.id != l.reqID {
			return // 5.3: the Identifier MUST match
		}
		l.naked(opts)
		l.a.handle(evRCN, now)
	case codeConfRej:
		opts, ok := parseOptions(p.data)
		if !ok || p.id != l.reqID || !subsetOptions(opts, l.reqOpts) {
			return // 5.4: a proper subset of the last request, else discarded
		}
		if l.rejected(opts, now) {
			return
		}
		l.a.handle(evRCN, now)
	case codeTermReq:
		// 5.5: a Terminate-Ack MUST be transmitted with the request's
		// Identifier; then the session ends through the frontend's one
		// routine as the peer's own request, its transport's goodbye
		// following one Restart time later (3.7).
		l.termID = p.id
		l.a.handle(evRTR, now)
		s.host.Count("terminate-requests-received")
		s.host.PeerTerminated(now)
	case codeTermAck:
		l.a.handle(evRTA, now)
	case codeCodeRej:
		// 4.3 RXJ: a Code-Reject of a fundamental code (Configure and
		// Terminate, 1 to 6) is catastrophic (5.6 SHOULD drop the
		// connection); of any other code, permitted.
		if len(p.data) > 0 && p.data[0] >= codeConfReq && p.data[0] <= codeTermAck {
			s.closeCause, s.reason = journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "peer code-rejected a fundamental code"
			l.a.handle(evRXJMinus, now)
			return
		}
		l.a.handle(evRXJPlus, now)
	case codeProtoRej:
		// 5.7: received outside Opened, silently discarded. Of LCP
		// itself, catastrophic (4.3). Of IPCP or of the authentication
		// protocol, permitted for the automaton, but the session has
		// no network layer or no authenticator left: the link closes.
		if !l.a.opened() || len(p.data) < 2 {
			return
		}
		switch u16(p.data[0:2]) {
		case ProtoLCP:
			s.closeCause, s.reason = journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "peer protocol-rejected lcp"
			l.a.handle(evRXJMinus, now)
		case protoIPCP:
			// An IPv4-only peer (rfc7084 WLL-3 keeps the NCPs independent):
			// IPCP is finished (RXJ-, PP-41) and the link stays up when
			// IPv6CP carries it, else closes (ncpFinished).
			l.a.handle(evRXJPlus, now)
			s.host.Count("ipcp-rejected-by-peer")
			if s.ipcp.a.active() {
				s.ipcp.a.handle(evRXJMinus, now)
			} else {
				s.ncpFinished("ipcp", s.ipv6cp != nil && s.ipv6cp.a.active())
			}
		case protoIPV6CP:
			// An IPv4-only peer (bngblaster with ip6cp off): IPv6CP alone
			// is finished (RXJ-, PP-41; v0 defect 21 sent Terminate-Request).
			l.a.handle(evRXJPlus, now)
			s.host.Count("ipv6cp-rejected-by-peer")
			if s.ipv6cp != nil {
				s.ipv6cp.a.handle(evRXJMinus, now)
			}
		case protoPAP, protoCHAP:
			l.a.handle(evRXJPlus, now)
			s.host.Drop("refused: peer rejected a required protocol")
			s.Close(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "peer protocol-rejected a required protocol", now)
		default:
			l.a.handle(evRXJPlus, now)
		}
	case codeEchoReq:
		// 5.8: answered in Opened only, the Identifier and the Data
		// copied, our Magic-Number carried; 6.4: a received Magic equal
		// to ours is a looped-back link.
		if !l.a.opened() || len(p.data) < 4 {
			return
		}
		if l.looped(u32(p.data[0:4])) {
			return
		}
		l.echo = packet{code: codeEchoRep, id: p.id, data: append(be32(l.txMagic()), p.data[4:]...)}
		l.a.handle(evRXR, now)
	case codeEchoRep, codeDiscard:
		// 5.8, 5.9: nothing is sent in reply (the automaton's ser is
		// for the Echo-Request alone, 4.3 RXR); the magic is inspected
		// (6.4); outside Opened, silently discarded.
		if !l.a.opened() || len(p.data) < 4 || l.looped(u32(p.data[0:4])) {
			return
		}
		l.echo = packet{}
		l.a.handle(evRXR, now)
	default:
		// 5.6: an unknown Code MUST be reported with a Code-Reject whose
		// Identifier changes per send and whose copy of the rejected
		// packet is truncated to the peer's MRU.
		l.reject = packet{code: codeCodeRej, id: s.nextID(), data: truncate(p.encode(), int(l.peerMRU)-controlHeaderLen)}
		l.a.handle(evRUC, now)
	}
}

// looped inspects a received Magic-Number (6.4): our own value means
// a looped-back link, any value other than the peer's or zero a link
// misconfigured toward another peer; both are counted and the packet
// dropped, the recovery being unspecified by the section.
func (l *lcp) looped(magic uint32) bool {
	if magic == l.peerMagic {
		return false
	}
	if magic != 0 && magic == l.txMagic() {
		l.loops++
		l.s.host.Drop("echo magic is ours: looped link")
	} else {
		l.s.host.Drop("echo magic mismatch")
	}
	return true
}

// answer builds the reply to a peer's Configure-Request (5.2 to 5.4):
// a Configure-Reject with the options that are not negotiable, else a
// Configure-Nak with the options whose values are unacceptable, each
// modified to an acceptable value, else a Configure-Ack with the
// options unmodified. Reject takes precedence over Nak because an
// unrecognizable option makes the request unanswerable by Nak (5.3:
// a Nak is sent when every option is recognizable). After Max-Failure
// Naks the Naks become Rejects (4.6).
func (l *lcp) answer(id uint8, opts []option) packet {
	var rejects, naks []option
	for _, o := range opts {
		switch o.typ {
		case optMRU:
			if len(o.data) != 2 {
				// sec 6: an invalid Length draws a Nak with the desired
				// option.
				naks = append(naks, option{typ: optMRU, data: be16(l.mruCap)})
				continue
			}
			mru := u16(o.data)
			if mru > l.mruCap || mru < minMRU {
				// rfc2516 sec 7: MUST NOT be negotiated above 1492; rfc4638
				// 5.1 raises the cap when both sides said so.
				naks = append(naks, option{typ: optMRU, data: be16(l.mruCap)})
			}
		case optMagic:
			if len(o.data) != 4 {
				naks = append(naks, option{typ: optMagic, data: be32(l.newNakMagic())})
				continue
			}
			magic := u32(o.data)
			// 6.4: zero MUST be Nak'd; a Magic equal to our last
			// request's means a possible loop and MUST be Nak'd with a
			// different value; having requested Magic we never Reject
			// the peer's.
			if magic == 0 || magic == l.localMagic {
				naks = append(naks, option{typ: optMagic, data: be32(l.newNakMagic())})
			}
		case optACFC:
			// 6.6: the option tells us the peer can receive frames
			// without the Address and Control fields. Acknowledged where
			// the transport takes either form per packet; we send them
			// in full regardless (ADR 0072 point 3). Elsewhere it is not
			// negotiable (rfc2516 sec 7). The option has no Data: another
			// Length draws a Nak with the option as it should be (sec 6).
			if !l.s.in.ReceivesCompressed {
				rejects = append(rejects, o)
			} else if len(o.data) != 0 {
				naks = append(naks, option{typ: optACFC})
			}
		default:
			// Not negotiable here: PFC (ADR 0072 point 3: every
			// transport), ACCM, FCS-Alternatives (rfc2516 sec 7),
			// Quality-Protocol, the peer's Authentication-Protocol (we
			// are the authenticator only), and every unknown type (5.4).
			rejects = append(rejects, o)
		}
	}
	if len(rejects) > 0 {
		return packet{code: codeConfRej, id: id, data: encodeOptions(rejects)}
	}
	if len(naks) > 0 {
		if l.a.exhausted() {
			return packet{code: codeConfRej, id: id, data: encodeOptions(naks)}
		}
		return packet{code: codeConfNak, id: id, data: encodeOptions(naks)}
	}
	// Acceptable: record the peer's values the Ack agrees to.
	l.peerMRU, l.peerMagic = defaultMRU, 0
	for _, o := range opts {
		switch o.typ {
		case optMRU:
			l.peerMRU = u16(o.data)
		case optMagic:
			l.peerMagic = u32(o.data)
		}
	}
	return packet{code: codeConfAck, id: id, data: encodeOptions(opts)}
}

// adopt takes LCP from another end's record of this link instead of
// negotiating it (ADR 0077 point 7) and reports whether it did. The
// record's last Configure-Request sent stands for ours and its last
// received is the peer's (rfc2661 4.4.5: the final ones, which
// completed the negotiation). Both must be present and satisfy this
// link's configuration, which is what our own negotiation would have
// ended on:
//
//   - ours carries nothing but an MRU, an Authentication-Protocol, a
//     Magic-Number and ACFC, each well formed: the MRU (1500 when left
//     out, 6.1) within the transport's ceiling, the protocol one the
//     profile allows, none when it wants none, and a Magic-Number, not
//     zero. ACFC is neither required nor refused where the transport
//     receives compressed frames: point 7 judges the MRU, the
//     authentication and the Magic-Number, the option is one our own
//     request carries there, and with or without it the peer's frames
//     are received (6.6). A LAC on PPPoE never sent it (rfc2516 sec 7);
//   - the peer's is a request we would Configure-Ack as it stands
//     (answer), and carries a Magic-Number.
//
// An agreed PAP is adopted only together with its authentication: a
// PAP peer that was acknowledged does not send its request again, so
// our own Authentication phase would wait for nothing (point 7). On a
// refusal the layer is as it was and the link negotiates from the
// start.
func (l *lcp) adopt(p *Record) bool {
	sent, ok := requestOptions(p.LastSent)
	if !ok {
		return false
	}
	received, ok := requestOptions(p.LastReceived)
	if !ok {
		return false
	}
	mru, magic, auth := uint16(defaultMRU), uint32(0), uint16(0)
	for _, o := range sent {
		switch {
		case o.typ == optMRU && len(o.data) == 2:
			mru = u16(o.data)
		case o.typ == optMagic && len(o.data) == 4:
			magic = u32(o.data)
		case o.typ == optAuth && len(o.data) == 3 && u16(o.data[0:2]) == protoCHAP && o.data[2] == chapMD5:
			auth = protoCHAP
		case o.typ == optAuth && len(o.data) == 2 && u16(o.data) == protoPAP:
			auth = protoPAP
		case o.typ == optACFC && len(o.data) == 0 && l.s.in.ReceivesCompressed:
		default:
			return false
		}
	}
	if mru < minMRU || mru > l.mruCap || magic == 0 || !l.allows(auth) {
		return false
	}
	if auth == protoPAP && !l.s.proxyAuthentication(auth) {
		return false
	}
	// The peer's request is judged against the Magic-Number that would
	// be ours (6.4: equal values are a looped link).
	ours := l.localMagic
	l.localMagic = magic
	if l.answer(0, received).code != codeConfAck || l.peerMagic == 0 {
		l.localMagic, l.peerMRU, l.peerMagic = ours, defaultMRU, 0
		return false
	}
	l.localMRU, l.authWanted, l.authAgreed = mru, auth, auth
	l.reqOpts = sent
	l.firstReceived, l.lastSent, l.lastReceived = p.FirstReceived, p.LastSent, p.LastReceived
	l.a.state = stOpened
	return true
}

// requestOptions reads the options of a Configure-Request kept raw in
// a Record: the packet from its Code field, the options from its fifth
// octet (rfc1661 5.1).
func requestOptions(raw []byte) ([]option, bool) {
	p, ok := parseControl(raw, len(raw))
	if !ok || p.code != codeConfReq {
		return nil, false
	}
	return parseOptions(p.data)
}

// allows reports whether the profile's authentication leaf admits a
// link that agreed the protocol given, zero for none (6.2; rfc1334 sec
// 2 for the order the leaf's names spell).
func (l *lcp) allows(auth uint16) bool {
	switch l.s.cfg.Authentication {
	case "CHAP_THEN_PAP":
		return auth != 0
	case "CHAP_ONLY":
		return auth == protoCHAP
	case "PAP_ONLY":
		return auth == protoPAP
	}
	return auth == 0
}

// newNakMagic chooses the different Magic-Number a Nak carries (6.4)
// and remembers it for the loop test on the peer's next Nak.
func (l *lcp) newNakMagic() uint32 {
	l.lastNakMagic = randomMagic()
	return l.lastNakMagic
}

// naked applies a peer's Configure-Nak to our next request (5.3: the
// options MAY be modified as specified). A Nak of our MRU is adopted
// within the cap; a Nak of our Magic-Number draws a fresh random
// value, never the peer's suggestion (6.4: a new Magic-Number MUST be
// chosen when it equals our last Nak's, and a new one is chosen in
// either case so the peer never picks ours, research/pppoe.md); a Nak
// of the Authentication-Protocol proposing PAP is accepted when the
// profile allows the fallback (6.2 next most desirable; rfc1334 sec
// 2), any other proposal is not adopted and our choice repeats. A Nak
// of ACFC changes nothing: the option has no value to modify, and 5.3
// has a peer that will not take a boolean option use the
// Configure-Reject instead, so our request repeats with it until the
// peer does.
func (l *lcp) naked(opts []option) {
	for _, o := range opts {
		switch o.typ {
		case optMRU:
			if len(o.data) == 2 {
				if mru := u16(o.data); mru >= minMRU && mru <= l.mruCap {
					l.localMRU = mru
				}
			}
		case optMagic:
			l.localMagic = randomMagic()
		case optAuth:
			if len(o.data) >= 2 && u16(o.data[0:2]) == protoPAP && l.s.cfg.Authentication == "CHAP_THEN_PAP" {
				l.authWanted = protoPAP
			}
		}
	}
}

// rejected applies a peer's Configure-Reject (5.4: the next request
// MUST NOT include a rejected option). A rejected MRU leaves the 1500
// default; a rejected Magic-Number is treated as a successful
// negotiation without one (6.4); a rejected ACFC leaves the default,
// the peer sending the Address and Control fields in full (6.6), which
// the transport takes as well; a rejected Authentication-Protocol
// is a peer that will not authenticate, which is never admitted
// unless the profile says NONE (rule 8a), so the link closes instead
// of repeating a request the section forbids. Reports whether the
// link was closed.
func (l *lcp) rejected(opts []option, now time.Time) bool {
	for _, o := range opts {
		switch o.typ {
		case optMRU:
			l.mruRejected = true
		case optMagic:
			l.magicRejected = true
		case optACFC:
			l.acfcRejected = true
		case optAuth:
			l.s.host.Drop("refused: peer rejected authentication")
			l.s.Close(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "peer rejected the authentication protocol", now)
			return true
		}
	}
	return false
}

// act performs the automaton's actions on the wire and toward the
// session's phases (rfc1661 4.4).
func (l *lcp) act(a action) {
	s := l.s
	switch a {
	case actSCR:
		// 5.1: the Identifier changes whenever the options change or a
		// valid reply was received; every scr here follows one of those
		// or a timeout, where keeping it is a MAY not taken.
		l.reqID, l.reqOpts = s.nextID(), l.options()
		l.lastSent = packet{code: codeConfReq, id: l.reqID, data: encodeOptions(l.reqOpts)}.encode()
		s.send(ProtoLCP, l.lastSent)
	case actSCA:
		s.send(ProtoLCP, l.reply.encode())
	case actSCN:
		if l.reply.code == codeConfNak {
			l.a.nakSent()
		}
		s.send(ProtoLCP, l.reply.encode())
	case actSTR:
		if l.a.counter == l.a.maxTerminate-1 {
			l.closeID = s.nextID()
		}
		s.send(ProtoLCP, packet{code: codeTermReq, id: l.closeID}.encode())
	case actSTA:
		s.send(ProtoLCP, packet{code: codeTermAck, id: l.termID}.encode())
	case actSCJ:
		s.send(ProtoLCP, l.reject.encode())
	case actSER:
		if l.echo.code == codeEchoRep {
			s.send(ProtoLCP, l.echo.encode())
		}
	case actTLU:
		s.lcpUp()
	case actTLD:
		s.lcpDown()
	case actTLF:
		s.host.Finished()
	case actTLS:
	}
}

// protocolReject reports a packet of a protocol this session does not
// speak, in LCP Opened only (5.7, 3.6): the Rejected-Protocol and the
// packet truncated to the peer's MRU, a fresh Identifier per send.
func (l *lcp) protocolReject(protocol uint16, info []byte) {
	if !l.a.opened() {
		return
	}
	data := append(be16(protocol), truncate(info, int(l.peerMRU)-controlHeaderLen-2)...)
	l.s.send(ProtoLCP, packet{code: codeProtoRej, id: l.s.nextID(), data: data}.encode())
}

// truncate bounds a copied packet to what the peer's MRU admits (5.6,
// 5.7).
func truncate(b []byte, n int) []byte {
	if n < 0 {
		n = 0
	}
	if len(b) > n {
		return b[:n]
	}
	return b
}
