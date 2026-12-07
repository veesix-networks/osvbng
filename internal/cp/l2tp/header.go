// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package l2tp is the L2TPv2 component of the control plane (rfc2661):
// the LAC a PPPoE session is handed off to and the LNS a tunnel group
// terminates, with the control channel, the tunnel and call state
// tables and the wire codec they share. The design is
// context/design/l2tp.md; ADR 0071 is why it is one component, a
// tunnel group a circuit and the LAC a pipeline handoff.
//
// The codec files (header.go, avp.go, hide.go, auth.go, result.go)
// know nothing of state: they build and parse one control message and
// say what is wrong with a received one. Every rule cites its section
// (rule 3).
package l2tp

import "encoding/binary"

const (
	// The flag bits and the version of the first two octets of the
	// header (rfc2661 3.1, figure 3.1). Every other bit of the word is
	// reserved.
	headerT   = 0x8000
	headerL   = 0x4000
	headerS   = 0x0800
	headerO   = 0x0200
	headerP   = 0x0100
	headerVer = 0x000f

	// 3.1: "Ver MUST be 2".
	headerVersion = 2

	// A control header is always this long: Length, Ns and Nr "are
	// required to be present on all control messages" and the Offset
	// Size never is (3.1).
	headerLen = 12
)

// header is the control message header of rfc2661 3.1 less what is
// constant on a control message. The tunnel and session ids are the
// recipient's ("that of the intended recipient, not the sender"), so
// a caller writes the ids the peer assigned, and zero until the peer
// has assigned them (4.4.3 Assigned Tunnel ID, 4.4.4 Assigned Session
// ID).
type header struct {
	tunnelID  uint16
	sessionID uint16
	ns        uint16
	nr        uint16
}

// marshal builds the control message that carries avps, the AVPs
// already framed; none makes the ZLB of 5.8, a header alone. T, L and
// S are set, O and P and every reserved bit are clear and Ver is 2
// (3.1: each a MUST for a control message), and every field is in
// network order (3.0). message.marshal is what bounds the AVPs so the
// 16 bit Length holds the total.
func (h header) marshal(avps []byte) []byte {
	b := make([]byte, headerLen, headerLen+len(avps))
	binary.BigEndian.PutUint16(b[0:], headerT|headerL|headerS|headerVersion)
	binary.BigEndian.PutUint16(b[2:], uint16(headerLen+len(avps)))
	binary.BigEndian.PutUint16(b[4:], h.tunnelID)
	binary.BigEndian.PutUint16(b[6:], h.sessionID)
	binary.BigEndian.PutUint16(b[8:], h.ns)
	binary.BigEndian.PutUint16(b[10:], h.nr)
	return append(b, avps...)
}

// headerDrop is why a received datagram is not a control message we
// take. 7.1: "A control message with a malformed header should be
// discarded"; it is never answered. The value is the reason a caller
// counts the drop under.
type headerDrop string

const (
	headerOK        headerDrop = ""
	dropShort       headerDrop = "short"
	dropVersion     headerDrop = "version"
	dropNotControl  headerDrop = "not-control"
	dropNoLength    headerDrop = "length-bit-clear"
	dropNoSequence  headerDrop = "sequence-bit-clear"
	dropOffset      headerDrop = "offset-bit-set"
	dropPriority    headerDrop = "priority-bit-set"
	dropLengthWrong headerDrop = "length-mismatch"
)

// parseHeader reads a datagram as a control message and returns its
// header and its AVPs, which are empty for a ZLB. Anything but
// headerOK is a discard (design reading 21). The reserved bits are
// not looked at (3.1: "ignored on incoming messages").
func parseHeader(b []byte) (header, []byte, headerDrop) {
	// A control header has no optional field left out, so a shorter
	// datagram cannot hold one.
	if len(b) < headerLen {
		return header{}, nil, dropShort
	}
	flags := binary.BigEndian.Uint16(b[0:])
	switch {
	// 3.1: "Packets received with an unknown Ver field MUST be
	// discarded", L2F's 1 included (8.1). First, because the bits of
	// another version are not ours to read.
	case flags&headerVer != headerVersion:
		return header{}, nil, dropVersion
	// 3.1: T is "0 for a data message". The UP forwards data and
	// redirects control, so one here is not for this parser.
	case flags&headerT == 0:
		return header{}, nil, dropNotControl
	// 3.1: the L bit "MUST be set to 1 for control messages".
	case flags&headerL == 0:
		return header{}, nil, dropNoLength
	// 3.1: "The S bit MUST be set to 1 for control messages."
	case flags&headerS == 0:
		return header{}, nil, dropNoSequence
	// 3.1: the O bit "MUST be set to 0 (zero) for control messages".
	case flags&headerO != 0:
		return header{}, nil, dropOffset
	// 3.1: "The P bit MUST be set to 0 for all control messages."
	case flags&headerP != 0:
		return header{}, nil, dropPriority
	// 3.1: Length is "the total length of the message in octets". The
	// datagram is one message, so the two are equal or the header is
	// malformed (reading 21).
	case int(binary.BigEndian.Uint16(b[2:])) != len(b):
		return header{}, nil, dropLengthWrong
	}
	h := header{
		tunnelID:  binary.BigEndian.Uint16(b[4:]),
		sessionID: binary.BigEndian.Uint16(b[6:]),
		ns:        binary.BigEndian.Uint16(b[8:]),
		nr:        binary.BigEndian.Uint16(b[10:]),
	}
	return h, b[headerLen:], headerOK
}
