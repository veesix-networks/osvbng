// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"encoding/hex"
	"net"
	"time"
)

// The IPv6 Control Protocol layer (rfc5072 sec 3, 4.1, 5; research/
// pppoe.md PP-89 to PP-97): LCP's mechanism under Protocol 0x8057 with
// codes 1 to 7 and one option, the Interface-Identifier, over the same
// automaton. Ours is the low 64 bits of the link-local the frontend
// opens the layer with (IPv6.LinkLocal): for PPPoE the modified EUI-64
// of the group's virtual MAC (4.1 case 1: ff:fe inserted, the u bit
// inverted), so our link-local on the PPP link is the group's
// link-local that bng_srg defends and sources the RA from (ADR 0041
// amendment point 4); the peer's, once
// acknowledged, forms its link-local (sec 5), the entity's next hop.
// A peer that asks us to change ours is answered by repeating it
// (rfc1661 5.3 makes the Nak's modification a MAY; ours is not
// negotiable, v0 defect 18); a peer that Configure-Rejects it, or that
// never offers an identifier of its own, leaves the link without a
// router address or a next hop, so the IPv6 half is closed and the
// session stays IPv4-only.

const (
	// rfc5072 4.1: type 1, length 10 (the 8-octet identifier).
	ipv6cpInterfaceID = 1
	ipv6cpIDLen       = 8
)

type ipv6cp struct {
	s *Link // the link this layer belongs to
	a automaton

	local      [ipv6cpIDLen]byte
	peer       [ipv6cpIDLen]byte
	peerSet    bool
	suggestion [ipv6cpIDLen]byte
	// appended: the option was appended once to a Configure-Nak for a
	// peer that omitted it (4.1); a second omission means the peer's
	// implementation does not support it and it MUST NOT be Nak'd with
	// it again.
	appended bool
	// localRejected: the peer Configure-Rejected our identifier, so the
	// next request MUST NOT carry it (4.1); the family is refused.
	localRejected bool

	reqID   uint8
	reqOpts []option
	reply   packet
	termID  uint8
	reject  packet
	// downTold: the host heard This-Layer-Down ahead of the automaton,
	// for a renegotiation whose install runs before the ack (receive);
	// the tld of that same event is then not told again.
	downTold bool
}

// newIPv6CP builds the layer with our identifier from the group's
// link-local and the suggestion a zero or colliding peer identifier is
// Nak'd with: the Accept's Framed-Interface-Id when present (rfc3162
// 2.2, PP-107), else the EUI-64 of the peer's MAC with the u bit zero
// (4.1: "MUST be set to zero regardless of its source" unless an EUI
// derived value is given for the peer's exclusive use; reproducible
// across the peer's restarts, v0 defect 20), else, for a peer with no
// MAC, a random one with the u bit zero and not zero (4.1 item 3: no
// good source of uniqueness, so a random number; ADR 0087 point 5).
// Whichever it is, it is made different from ours when the two
// coincide.
func newIPv6CP(s *Link, v6 IPv6) *ipv6cp {
	i := &ipv6cp{s: s}
	i.a = s.automaton(i)
	copy(i.local[:], v6.LinkLocal.To16()[8:])
	switch {
	case len(v6.InterfaceID) == ipv6cpIDLen:
		copy(i.suggestion[:], v6.InterfaceID)
	case len(v6.PeerMAC) == 6:
		mac := v6.PeerMAC
		i.suggestion = [ipv6cpIDLen]byte{mac[0] &^ 0x02, mac[1], mac[2], 0xff, 0xfe, mac[3], mac[4], mac[5]}
	default:
		for i.suggestion == [ipv6cpIDLen]byte{} {
			copy(i.suggestion[:], randomBytes(ipv6cpIDLen))
			i.suggestion[0] &^= 0x02
		}
	}
	if i.suggestion == i.local {
		i.suggestion[7] ^= 1
	}
	return i
}

// peerLinkLocal is fe80:: plus the peer's identifier (rfc5072 sec 5),
// nil until the peer's identifier is acknowledged.
func (i *ipv6cp) peerLinkLocal() net.IP {
	if !i.peerSet {
		return nil
	}
	ip := make(net.IP, 16)
	ip[0], ip[1] = 0xfe, 0x80
	copy(ip[8:], i.peer[:])
	return ip
}

func (i *ipv6cp) localHex() string { return hex.EncodeToString(i.local[:]) }
func (i *ipv6cp) peerHex() string  { return hex.EncodeToString(i.peer[:]) }

// options is our Configure-Request: exactly one Interface-Identifier
// option (4.1), none after the peer rejected it.
func (i *ipv6cp) options() []option {
	if i.localRejected {
		return nil
	}
	return []option{{typ: ipv6cpInterfaceID, data: i.local[:]}}
}

// receive classifies one IPv6CP packet into the automaton's event
// (rfc5072 sec 3: codes 1 to 7, the rest Code-Rejected).
func (i *ipv6cp) receive(p packet, now time.Time) {
	s := i.s
	switch p.code {
	case codeConfReq:
		opts, ok := parseOptions(p.data)
		if !ok {
			return
		}
		var refuse string
		i.reply, refuse = i.answer(p.id, opts)
		if refuse != "" {
			s.host.IPv6Refused(refuse)
			i.a.handle(evClose, now)
			return
		}
		if i.reply.code != codeConfAck {
			i.a.handle(evRCRMinus, now)
			return
		}
		// The link's IPv6 is programmed before our Configure-Ack leaves
		// (TR-459 4.5.18 step 11; PP-106): the SLAAC prefix bound, the
		// entity installed or re-asserted with the peer's link-local and
		// the link's RA. A Commit the journal refuses answers nothing
		// and the peer's retransmit tries again, as IPCP does.
		//
		// A good Configure-Request in Opened renegotiates: tld, then a
		// new request and the ack (rfc1661 4.3 RCR+, Opened). The
		// layer's arms go at tld (IPv6CPDown), so the host is told
		// first here and the install below programs the link again
		// before our ack leaves; run by the automaton's tld after the
		// install, it took the arms the install had just made (osvbng
		// #601). The tld of this event is therefore not told again
		// (downTold), and a retransmission after an install that failed
		// finds the layer down and installs.
		renegotiate := i.a.opened()
		if renegotiate {
			s.host.IPv6CPDown()
		}
		if !s.host.InstallIPv6() {
			return
		}
		i.downTold = renegotiate
		i.a.handle(evRCRPlus, now)
		i.downTold = false
	case codeConfAck:
		opts, ok := parseOptions(p.data)
		if !ok || p.id != i.reqID || !sameOptions(opts, i.reqOpts) {
			return
		}
		i.a.handle(evRCA, now)
	case codeConfNak:
		// 4.1: a suggestion for our identifier. Ours is the group's and
		// not negotiable: the next request repeats it (rfc1661 5.3).
		if _, ok := parseOptions(p.data); !ok || p.id != i.reqID {
			return
		}
		i.a.handle(evRCN, now)
	case codeConfRej:
		opts, ok := parseOptions(p.data)
		if !ok || p.id != i.reqID || !subsetOptions(opts, i.reqOpts) {
			return
		}
		for _, o := range opts {
			if o.typ == ipv6cpInterfaceID {
				// 4.1: the next request MUST NOT contain the option. A
				// link whose router has no negotiated identifier has no
				// link-local to advertise from: the family is refused.
				i.localRejected = true
				s.host.Drop("refused ipv6: identifier rejected by the peer")
				i.a.handle(evClose, now)
				return
			}
		}
		i.a.handle(evRCN, now)
	case codeTermReq:
		i.termID = p.id
		i.a.handle(evRTR, now)
	case codeTermAck:
		i.a.handle(evRTA, now)
	case codeCodeRej:
		if len(p.data) > 0 && p.data[0] >= codeConfReq && p.data[0] <= codeTermAck {
			i.a.handle(evRXJMinus, now)
			return
		}
		i.a.handle(evRXJPlus, now)
	default:
		i.reject = packet{code: codeCodeRej, id: s.nextID(), data: truncate(p.encode(), int(s.lcp.peerMRU)-controlHeaderLen)}
		i.a.handle(evRUC, now)
	}
}

// answer builds the reply to the peer's Configure-Request (rfc5072 4.1's
// four responses; the Nak and Reject rules of rfc1661 5.3, 5.4): a
// non-zero identifier different from ours is Acked and becomes the
// peer's; zero, or equal to ours, is Nak'd with the suggestion; both
// zero would draw a Configure-Reject with zero (ours is never zero);
// an invalid length draws a Nak with the suggestion (rfc1661 sec 6);
// any other option is Rejected (4: the only option); a request without
// the option is Nak'd once with it appended, and refused on the next
// omission (the peer does not support it). After Max-Failure the Naks
// become Rejects (rfc1661 4.6).
func (i *ipv6cp) answer(id uint8, opts []option) (packet, string) {
	var rejects, naks []option
	saw := false
	var zero [ipv6cpIDLen]byte
	for _, o := range opts {
		switch o.typ {
		case ipv6cpInterfaceID:
			saw = true
			if len(o.data) != ipv6cpIDLen {
				naks = append(naks, option{typ: ipv6cpInterfaceID, data: i.suggestion[:]})
				continue
			}
			var got [ipv6cpIDLen]byte
			copy(got[:], o.data)
			switch {
			case got == zero && i.local == zero: // covskip: ours is the group's modified EUI-64 with ff:fe inside, never zero; the 4.1 both-zero Reject is kept for the table's completeness
				rejects = append(rejects, option{typ: ipv6cpInterfaceID, data: zero[:]})
			case got == zero, got == i.local:
				naks = append(naks, option{typ: ipv6cpInterfaceID, data: i.suggestion[:]})
			default:
				i.peer, i.peerSet = got, true
			}
		default:
			rejects = append(rejects, o)
		}
	}
	if !saw {
		switch {
		case i.appended:
			return packet{}, "peer has no interface identifier"
		case !i.a.exhausted():
			i.appended = true
			naks = append(naks, option{typ: ipv6cpInterfaceID, data: i.suggestion[:]})
		}
	}
	if len(rejects) > 0 {
		return packet{code: codeConfRej, id: id, data: encodeOptions(rejects)}, ""
	}
	if len(naks) > 0 {
		if i.a.exhausted() {
			return packet{code: codeConfRej, id: id, data: encodeOptions(naks)}, ""
		}
		return packet{code: codeConfNak, id: id, data: encodeOptions(naks)}, ""
	}
	if !saw {
		// The peer's request without the option after the appended Nak
		// was not sent (Max-Failure reached): nothing to route to.
		return packet{}, "peer has no interface identifier"
	}
	return packet{code: codeConfAck, id: id, data: encodeOptions(opts)}, ""
}

func (i *ipv6cp) act(a action) {
	s := i.s
	switch a {
	case actSCR:
		i.reqID, i.reqOpts = s.nextID(), i.options()
		s.send(protoIPV6CP, packet{code: codeConfReq, id: i.reqID, data: encodeOptions(i.reqOpts)}.encode())
	case actSCA:
		s.send(protoIPV6CP, i.reply.encode())
	case actSCN:
		if i.reply.code == codeConfNak {
			i.a.nakSent()
		}
		s.send(protoIPV6CP, i.reply.encode())
	case actSTR:
		s.send(protoIPV6CP, packet{code: codeTermReq, id: s.nextID()}.encode())
	case actSTA:
		s.send(protoIPV6CP, packet{code: codeTermAck, id: i.termID}.encode())
	case actSCJ:
		s.send(protoIPV6CP, i.reject.encode())
	case actTLU:
		s.host.Count("ipv6cp-opened")
	case actTLD:
		// This-Layer-Down (rfc1661 4.4): the peer closed IPv6CP or LCP
		// is renegotiating. Every IPv6 arm of the session goes, the
		// SLAAC prefix and what the in-band DHCPv6 bound (v0 defect 32
		// left the routes in place; vbng #601), and the session is
		// re-asserted with what it still holds.
		if !i.downTold {
			s.host.IPv6CPDown()
		}
	case actTLF:
		// A layer that finishes while the link stays on IPCP holds no
		// IPv6 arm: one that LCP's renegotiation took down left its
		// arms for an ending that never came (the tld outside the
		// Network phase releases nothing), and when the peer does not
		// open IPv6CP again they are released here (vbng #601). A layer
		// whose arms already went, or that never opened, makes the
		// host's call nothing. A link that closes with it keeps them for
		// the accounting Stop, as at any ending.
		if s.ipcp.a.active() {
			s.host.IPv6CPDown()
		}
		s.ncpFinished("ipv6cp", s.ipcp.a.active())
	case actTLS, actSER:
	}
}
