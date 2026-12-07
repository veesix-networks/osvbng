// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"net"
	"time"
)

// The IP Control Protocol layer (rfc1332 sec 2, 3; rfc1877 sec 1): the
// LCP mechanism with codes 1 to 7 and its own options, over the same
// automaton. The peer's address is the binding the Address stage holds
// for the session, answered by Configure-Nak to a 0.0.0.0 or a wrong
// IP-Address and appended when the option is absent (3.3); the DNS
// servers are the pool's or the user's (rfc1877 1.1, 1.3), Rejected
// when the profile has none (rule 8a: no invented resolvers, v0
// defect 9); IP-Addresses (3.1), IP-Compression-Protocol (3.2) and the
// NBNS options (rfc1877 1.2, 1.4) are Rejected. Our Configure-Request
// carries our IP-Address, which the peer learns as its next hop (for
// PPPoE the circuit's unnumbered address, research/pppoe.md, IPCP
// addressing).

const (
	ipcpAddresses   = 1   // rfc1332 3.1, deprecated
	ipcpCompression = 2   // rfc1332 3.2
	ipcpAddress     = 3   // rfc1332 3.3
	ipcpPrimaryDNS  = 129 // rfc1877 1.1
	ipcpPrimaryNBNS = 130 // rfc1877 1.2
	ipcpSecondDNS   = 131 // rfc1877 1.3
	ipcpSecondNBNS  = 132 // rfc1877 1.4
)

type ipcp struct {
	s *Link // the link this layer belongs to
	a automaton

	// The addresses IPCP was opened with (Link.OpenIPCP).
	v4 IPv4
	// Our IP-Address option: dropped from the request when the peer
	// Configure-Rejects it (rfc1661 5.4).
	localRejected bool
	reqID         uint8
	reqOpts       []option
	reply         packet
	termID        uint8
	reject        packet
}

func newIPCP(s *Link) *ipcp {
	i := &ipcp{s: s}
	i.a = s.automaton(i)
	return i
}

func (i *ipcp) options() []option {
	if i.localRejected {
		return nil
	}
	return []option{{typ: ipcpAddress, data: i.v4.Local}}
}

// dns is the server the pool or the user supplies for a DNS option,
// nil when there is none.
func (i *ipcp) dns(n int) net.IP {
	if n < len(i.v4.DNS) {
		return i.v4.DNS[n].To4()
	}
	return nil
}

// receive classifies one IPCP packet into the automaton's event
// (rfc1332 sec 2: codes 1 to 7, the rest Code-Rejected).
func (i *ipcp) receive(p packet, now time.Time) {
	s := i.s
	switch p.code {
	case codeConfReq:
		opts, ok := parseOptions(p.data)
		if !ok {
			return
		}
		i.reply = i.answer(p.id, opts)
		if i.reply.code != codeConfAck {
			i.a.handle(evRCRMinus, now)
			return
		}
		// The entity is installed before our Configure-Ack leaves
		// (TR-459 4.5.2.2: the session is programmed before the IPCP
		// ack), or re-asserted with the IPv4 arm when IPv6CP installed
		// it first (PP-106); a Commit the journal refuses answers
		// nothing and moves nothing, so the peer's retransmit tries the
		// install again.
		if !s.host.InstallIPv4() {
			return
		}
		i.a.handle(evRCRPlus, now)
	case codeConfAck:
		opts, ok := parseOptions(p.data)
		if !ok || p.id != i.reqID || !sameOptions(opts, i.reqOpts) {
			return
		}
		i.a.handle(evRCA, now)
	case codeConfNak:
		// A Nak of our IP-Address proposes another address for our
		// end; ours is the circuit's and is not negotiable, so the next
		// request repeats it (rfc1661 5.3: modified as specified is a
		// MAY).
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
			if o.typ == ipcpAddress {
				i.localRejected = true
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

// answer builds the reply to the peer's Configure-Request (rfc1332
// 3.3, rfc1877 1.1 and 1.3; the Nak and Reject rules of rfc1661 5.3,
// 5.4). An IP-Address of 0.0.0.0 or of any value but the bound
// address is Nak'd with the bound address; a request without the
// option has it appended to the Nak (3.3 SHOULD: the UP's host route
// needs the peer to hold the address we routed), unless Max-Failure
// stopped the appending (rfc1661 4.6).
func (i *ipcp) answer(id uint8, opts []option) packet {
	var rejects, naks []option
	sawAddress := false
	for _, o := range opts {
		switch o.typ {
		case ipcpAddress:
			sawAddress = true
			if len(o.data) != 4 || !net.IP(o.data).Equal(i.v4.Peer) {
				naks = append(naks, option{typ: ipcpAddress, data: i.v4.Peer.To4()})
			}
		case ipcpPrimaryDNS, ipcpSecondDNS:
			n := 0
			if o.typ == ipcpSecondDNS {
				n = 1
			}
			server := i.dns(n)
			if server == nil {
				rejects = append(rejects, o)
				continue
			}
			if len(o.data) != 4 || !net.IP(o.data).Equal(server) {
				naks = append(naks, option{typ: o.typ, data: server})
			}
		default:
			rejects = append(rejects, o)
		}
	}
	if !sawAddress && !i.a.exhausted() {
		naks = append(naks, option{typ: ipcpAddress, data: i.v4.Peer.To4()})
	}
	if len(rejects) > 0 {
		return packet{code: codeConfRej, id: id, data: encodeOptions(rejects)}
	}
	if len(naks) > 0 {
		if i.a.exhausted() {
			return packet{code: codeConfRej, id: id, data: encodeOptions(naks)}
		}
		return packet{code: codeConfNak, id: id, data: encodeOptions(naks)}
	}
	return packet{code: codeConfAck, id: id, data: encodeOptions(opts)}
}

func (i *ipcp) act(a action) {
	s := i.s
	switch a {
	case actSCR:
		i.reqID, i.reqOpts = s.nextID(), i.options()
		s.send(protoIPCP, packet{code: codeConfReq, id: i.reqID, data: encodeOptions(i.reqOpts)}.encode())
	case actSCA:
		s.send(protoIPCP, i.reply.encode())
	case actSCN:
		if i.reply.code == codeConfNak {
			i.a.nakSent()
		}
		s.send(protoIPCP, i.reply.encode())
	case actSTR:
		s.send(protoIPCP, packet{code: codeTermReq, id: s.nextID()}.encode())
	case actSTA:
		s.send(protoIPCP, packet{code: codeTermAck, id: i.termID}.encode())
	case actSCJ:
		s.send(protoIPCP, i.reject.encode())
	case actTLF:
		// IPCP finished without the network layer (the peer closed it,
		// or never answered within Max-Configure): the link closes when
		// no other NCP is open or opening (rfc1661 3.7 note: one NCP
		// closing is not by itself a reason; a session whose IPv6CP
		// carries it stays IPv6-only).
		s.host.IPCPFinished()
		s.ncpFinished("ipcp", s.ipv6cp != nil && s.ipv6cp.a.active())
	case actTLU, actTLD, actTLS, actSER:
	}
}
