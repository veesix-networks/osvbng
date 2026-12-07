// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"crypto/rand"
	"encoding/binary"
)

// The PPP encapsulation from the Protocol field onward (rfc1661 sec 2)
// and the control packet and option codecs LCP, the authentication
// protocols and the NCPs share (rfc1661 sec 5, 6; rfc1332 sec 2, 3;
// rfc1334 2.2; rfc1994 sec 4). Nothing here knows what carries the
// frame (ADR 0072 point 2): a frontend strips and adds its own
// encapsulation. Every rule cites its section (rule 3).

const (
	// PPP Protocol field values (rfc1661 sec 2; rfc1332 sec 2, 2.1;
	// rfc1334 2.2; rfc1994 sec 4). The two a frontend names are
	// exported: LCP for the goodbye it sends for a link it no longer
	// holds, IPv6 for the datagram it answers in-band.
	protoIP     = 0x0021
	ProtoIPv6   = 0x0057 // rfc5072 sec 2
	protoIPCP   = 0x8021
	protoIPV6CP = 0x8057 // rfc5072 sec 3
	ProtoLCP    = 0xc021
	protoPAP    = 0xc023
	protoCHAP   = 0xc223

	// The control packet header shared by LCP, IPCP, PAP and CHAP:
	// Code, Identifier, Length (rfc1661 sec 5; rfc1332 sec 2; rfc1334
	// 2.2; rfc1994 sec 4).
	controlHeaderLen = 4
)

// split reads the Protocol field of a PPP frame (rfc1661 sec 2): two
// octets whose least significant bit is 1 in the low octet and 0 in
// the high octet; anything else MUST be treated as an unrecognized
// Protocol, which the caller Protocol-Rejects in LCP Opened (5.7).
//
// compressed is a link that receives rfc1662 3.2's forms per packet
// (Inputs.ReceivesCompressed): an odd first octet is then the whole
// field in its one octet form (rfc1661 6.5: the two forms are clearly
// distinguishable, and the value is the same with a zero octet
// prepended). We never negotiate PFC, so a peer that sends the form
// does so without agreement; it is read anyway so that such a peer is
// not black-holed (design/l2tp.md reading 10, ADR 0079 point 4). On
// any other link the form is an unrecognized Protocol as before.
func split(frame []byte, compressed bool) (protocol uint16, info []byte, ok bool) {
	if compressed && len(frame) > 0 && frame[0]&1 == 1 {
		return uint16(frame[0]), frame[1:], true
	}
	if len(frame) < 2 {
		return 0, nil, false
	}
	protocol = binary.BigEndian.Uint16(frame[0:2])
	if frame[0]&1 != 0 || frame[1]&1 != 1 {
		return protocol, frame[2:], false
	}
	return protocol, frame[2:], true
}

// packet is one control packet of LCP, IPCP, PAP or CHAP: the shared
// header and the data the Length bounds (rfc1661 sec 5).
type packet struct {
	code uint8
	id   uint8
	data []byte
}

// parseControl reads a control packet: a Length below the header or
// beyond the Information field is invalid and the packet is silently
// discarded without affecting the automaton; octets beyond the Length
// are padding and ignored (rfc1661 sec 5 Length; rfc1334 2.2; rfc1994
// sec 4). A Length above the local MRU is the same discard (sec 5:
// the Length MUST NOT exceed the MRU of the link).
func parseControl(info []byte, mru int) (packet, bool) {
	if len(info) < controlHeaderLen {
		return packet{}, false
	}
	n := int(binary.BigEndian.Uint16(info[2:4]))
	if n < controlHeaderLen || n > len(info) || n > mru {
		return packet{}, false
	}
	return packet{code: info[0], id: info[1], data: info[controlHeaderLen:n]}, true
}

// encode renders a control packet with its Length (rfc1661 sec 5).
func (p packet) encode() []byte {
	out := make([]byte, controlHeaderLen, controlHeaderLen+len(p.data))
	out[0] = p.code
	out[1] = p.id
	binary.BigEndian.PutUint16(out[2:4], uint16(controlHeaderLen+len(p.data)))
	return append(out, p.data...)
}

// TerminateRequest is an LCP Terminate-Request with the Identifier
// given (rfc1661 5.5), for a frontend closing a link it holds no Link
// for: the goodbye of a session that ended from its record.
func TerminateRequest(id uint8) []byte {
	return packet{code: codeTermReq, id: id}.encode()
}

// IsTerminateAck reports whether a PPP frame is an LCP Terminate-Ack
// within the MRU given (rfc1661 5.5), the peer's answer to
// TerminateRequest.
func IsTerminateAck(frame []byte, mru int) bool {
	// rfc1661 6.5: the Protocol field of an LCP packet is never
	// compressed, on any link.
	protocol, info, ok := split(frame, false)
	if !ok || protocol != ProtoLCP {
		return false
	}
	p, ok := parseControl(info, mru)
	return ok && p.code == codeTermAck
}

// option is one Configuration Option: Type, Length, Data (rfc1661 sec
// 6; rfc1332 sec 3).
type option struct {
	typ  uint8
	data []byte
}

// parseOptions reads a Configure packet's options. An option whose
// Length extends beyond the Information field, or is below the two
// header octets, discards the whole packet silently without affecting
// the automaton (rfc1661 sec 6 Data).
func parseOptions(data []byte) ([]option, bool) {
	var opts []option
	for len(data) > 0 {
		if len(data) < 2 {
			return nil, false
		}
		n := int(data[1])
		if n < 2 || n > len(data) {
			return nil, false
		}
		opts = append(opts, option{typ: data[0], data: data[2:n]})
		data = data[n:]
	}
	return opts, true
}

// encodeOptions renders options in the order given, unmodified (5.2:
// an Ack MUST NOT reorder or modify; 5.3, 5.4: a Nak or Reject keeps
// the request's order).
func encodeOptions(opts []option) []byte {
	var out []byte
	for _, o := range opts {
		out = append(out, o.typ, uint8(2+len(o.data)))
		out = append(out, o.data...)
	}
	return out
}

// sameOptions reports whether two option lists are identical in order
// and content (5.2: a Configure-Ack's options MUST exactly match the
// last request's).
func sameOptions(a, b []option) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].typ != b[i].typ || string(a[i].data) != string(b[i].data) {
			return false
		}
	}
	return true
}

// subsetOptions reports whether every option of sub appears in all
// with the same content (5.4: a Configure-Reject's options MUST be a
// proper subset of the last request's).
func subsetOptions(sub, all []option) bool {
	for _, s := range sub {
		found := false
		for _, o := range all {
			if o.typ == s.typ && string(o.data) == string(s.data) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// u16 and u32 are big-endian option values (rfc1661 6.1 MRU, 6.4
// Magic-Number).
func u16(b []byte) uint16  { return binary.BigEndian.Uint16(b) }
func u32(b []byte) uint32  { return binary.BigEndian.Uint32(b) }
func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// randomMagic is a Magic-Number chosen as randomly as possible before
// it is requested (rfc1661 6.4), never zero (6.4: zero is illegal).
func randomMagic() uint32 {
	for {
		if v := binary.BigEndian.Uint32(randomBytes(4)); v != 0 {
			return v
		}
	}
}

// randomBytes reads the kernel's random source; it never fails on the
// platforms this runs on (crypto/rand documents the panic).
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
