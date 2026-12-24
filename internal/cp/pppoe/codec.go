// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"encoding/binary"
	"fmt"
	"net"
)

// The PPPoE wire format (rfc2516 sec 4, 5, 6 and Appendix A; rfc4638
// sec 4) around the PPP frame of a session (rfc1662 3.1 for what a
// PPPoE frame does not carry); the PPP frame itself, from its Protocol
// field, is internal/cp/ppp's (ADR 0072 point 2).
// Parse reads a punted frame, which starts at the Ethernet header per
// the CPRi contract; Build renders the PPPoE payload the UP frames
// (the CP is L2-ignorant: the UP adds the MACs, the tags and the
// ethertype from the CpFrame's protocol). Every rule cites its section
// (rule 3); the choices the specs leave open are research/pppoe.md's.

const (
	etherDiscovery = 0x8863 // rfc2516 sec 4, 5
	etherSession   = 0x8864 // rfc2516 sec 4, 6
	// VER and TYPE, both 0x1 for this version (rfc2516 sec 4).
	verType = 0x11

	codePADI    = 0x09 // 5.1
	codePADO    = 0x07 // 5.2
	codePADR    = 0x19 // 5.3
	codePADS    = 0x65 // 5.4
	codePADT    = 0xa7 // 5.5
	codeSession = 0x00 // sec 6

	// SESSION_ID 0xffff is reserved and MUST NOT be used (sec 4).
	sessionIDReserved = 0xffff
	// A PADI including the PPPoE header MUST NOT exceed 1484 octets
	// (5.1).
	maxPADI = 1484
	// The PPPoE header: VER/TYPE, CODE, SESSION_ID, LENGTH (sec 4).
	headerLen = 6

	// Tags (Appendix A; rfc4638 sec 4 for PPP-Max-Payload).
	tagEndOfList        = 0x0000
	tagServiceName      = 0x0101
	tagACName           = 0x0102
	tagHostUniq         = 0x0103
	tagACCookie         = 0x0104
	tagVendorSpecific   = 0x0105
	tagRelaySessionID   = 0x0110
	tagPPPMaxPayload    = 0x0120
	tagServiceNameError = 0x0201

	// The DSL Forum vendor id and its sub-options in the
	// Vendor-Specific tag (rfc2516 App A 0x0105; rfc4679 3.3.1, 3.3.2).
	vendorDSLForum = 3561
	subCircuitID   = 1
	subRemoteID    = 2

	// rfc2516 sec 7: the MRU a PPPoE link may hold unless rfc4638
	// raised it, the engine's MRU ceiling for a session (ADR 0072 point
	// 3).
	pppoeMRU = 1492
)

// Tag is one discovery TLV (rfc2516 sec 5).
type Tag struct {
	Type  uint16
	Value []byte
}

// Frame is a punted PPPoE frame taken apart: the host's MAC (the
// SOURCE_ADDR, which every reply is unicast to, sec 4), the stage, the
// CODE and SESSION_ID, and the payload bounded by LENGTH (sec 4). A
// discovery frame carries its tags in order; a session frame carries
// a PPP frame that begins with the Protocol field (sec 6).
type Frame struct {
	SrcMAC    net.HardwareAddr
	Discovery bool
	Code      uint8
	SessionID uint16
	Payload   []byte
	Tags      []Tag
	// Size is the PPPoE packet size including its header, what the
	// 1484 octet bound of 5.1 is measured on.
	Size int
}

// Tag returns the first tag of a type and whether one was present.
func (f *Frame) Tag(typ uint16) ([]byte, bool) {
	for _, t := range f.Tags {
		if t.Type == typ {
			return t.Value, true
		}
	}
	return nil, false
}

// count returns how many tags of a type the frame carries.
func (f *Frame) count(typ uint16) int {
	n := 0
	for _, t := range f.Tags {
		if t.Type == typ {
			n++
		}
	}
	return n
}

// Parse walks an Ethernet frame to a PPPoE frame. Frames that are not
// PPPoE of this version return an error; the caller counts and drops,
// it never guesses (sec 4: VER and TYPE MUST be 0x1; sec 8: the
// ethertypes and VER identify the protocol).
func Parse(frame []byte) (*Frame, error) {
	if len(frame) < 14 {
		return nil, fmt.Errorf("short frame: %d bytes", len(frame))
	}
	off := 12
	for i := 0; i < 2; i++ {
		et := binary.BigEndian.Uint16(frame[off : off+2])
		if et != 0x8100 && et != 0x88a8 && et != 0x9100 && et != 0x9200 {
			break
		}
		if len(frame) < off+4 {
			return nil, fmt.Errorf("truncated vlan tag")
		}
		off += 4
	}
	if len(frame) < off+2+headerLen {
		return nil, fmt.Errorf("truncated pppoe header")
	}
	et := binary.BigEndian.Uint16(frame[off : off+2])
	if et != etherDiscovery && et != etherSession {
		return nil, fmt.Errorf("not pppoe: ethertype %#04x", et)
	}
	p := frame[off+2:]
	if p[0] != verType {
		return nil, fmt.Errorf("not pppoe version 1 type 1: %#02x", p[0])
	}
	length := int(binary.BigEndian.Uint16(p[4:6]))
	if len(p) < headerLen+length {
		return nil, fmt.Errorf("pppoe length %d exceeds the frame", length)
	}
	f := &Frame{
		SrcMAC:    net.HardwareAddr(append([]byte{}, frame[6:12]...)),
		Discovery: et == etherDiscovery,
		Code:      p[1],
		SessionID: binary.BigEndian.Uint16(p[2:4]),
		Payload:   p[headerLen : headerLen+length],
		Size:      headerLen + length,
	}
	if f.Discovery {
		if f.Code == codeSession {
			return nil, fmt.Errorf("discovery frame with the session code")
		}
		tags, err := parseTags(f.Payload)
		if err != nil {
			return nil, err
		}
		f.Tags = tags
	} else if f.Code != codeSession {
		// sec 6: the CODE MUST be 0x00 in the session stage.
		return nil, fmt.Errorf("session frame with code %#02x", f.Code)
	}
	return f, nil
}

// parseTags reads the TLVs of a discovery payload (sec 5): an
// End-Of-List tag ends the parse (App A 0x0000: its length MUST be
// zero), a tag that extends beyond the payload is a malformed packet,
// and an unknown TAG_TYPE is kept so the caller can ignore it (sec 5
// MUST be ignored) while still echoing what the spec says to echo.
func parseTags(payload []byte) ([]Tag, error) {
	var tags []Tag
	for len(payload) > 0 {
		if len(payload) < 4 {
			return nil, fmt.Errorf("truncated tag header")
		}
		typ := binary.BigEndian.Uint16(payload[0:2])
		n := int(binary.BigEndian.Uint16(payload[2:4]))
		if typ == tagEndOfList {
			if n != 0 {
				return nil, fmt.Errorf("end-of-list tag with length %d", n)
			}
			break
		}
		if len(payload) < 4+n {
			return nil, fmt.Errorf("tag %#04x length %d exceeds the payload", typ, n)
		}
		tags = append(tags, Tag{Type: typ, Value: payload[4 : 4+n]})
		payload = payload[4+n:]
	}
	return tags, nil
}

// vendorEvidence reads the DSL Forum sub-options of a Vendor-Specific
// tag: the first four octets are the vendor id, high octet zero (App A
// 0x0105); any other vendor is ignored, the MAY of the section
// (research/pppoe.md, PP-27). The sub-options are type, length, value
// (rfc4679 3.3.1, 3.3.2); a truncated one ends the walk.
func vendorEvidence(value []byte) (circuitID, remoteID string) {
	if len(value) < 4 || binary.BigEndian.Uint32(value[0:4]) != vendorDSLForum {
		return "", ""
	}
	rest := value[4:]
	for len(rest) >= 2 {
		code, n := rest[0], int(rest[1])
		if len(rest) < 2+n {
			break
		}
		switch code {
		case subCircuitID:
			circuitID = string(rest[2 : 2+n])
		case subRemoteID:
			remoteID = string(rest[2 : 2+n])
		}
		rest = rest[2+n:]
	}
	return circuitID, remoteID
}

// BuildDiscovery renders a discovery payload: the PPPoE header with
// the code and session id, then the tags in the order given (sec 4,
// 5). No End-Of-List tag: it is not required (App A 0x0000).
func BuildDiscovery(code uint8, sessionID uint16, tags []Tag) []byte {
	n := headerLen
	for _, t := range tags {
		n += 4 + len(t.Value)
	}
	out := make([]byte, headerLen, n)
	out[0] = verType
	out[1] = code
	binary.BigEndian.PutUint16(out[2:4], sessionID)
	binary.BigEndian.PutUint16(out[4:6], uint16(n-headerLen))
	for _, t := range tags {
		out = binary.BigEndian.AppendUint16(out, t.Type)
		out = binary.BigEndian.AppendUint16(out, uint16(len(t.Value)))
		out = append(out, t.Value...)
	}
	return out
}

// BuildSession renders a session payload: the PPPoE header with CODE
// 0x00 and the session id, then the PPP frame, which begins with the
// two-octet Protocol field (sec 6; rfc1661 6.5: PFC is never
// negotiated here, so the field is always two octets) and carries no
// Address or Control field (rfc1662 3.1; research/pppoe.md, v0 defect
// 17: a PPPoE frame never has them, whatever L2TP peers do).
func BuildSession(sessionID uint16, protocol uint16, info []byte) []byte {
	out := make([]byte, headerLen+2, headerLen+2+len(info))
	out[0] = verType
	out[1] = codeSession
	binary.BigEndian.PutUint16(out[2:4], sessionID)
	binary.BigEndian.PutUint16(out[4:6], uint16(2+len(info)))
	binary.BigEndian.PutUint16(out[6:8], protocol)
	return append(out, info...)
}

// u16 and u32 are big-endian tag and cookie values (rfc2516 App A;
// rfc4638 sec 4).
func u16(b []byte) uint16  { return binary.BigEndian.Uint16(b) }
func u32(b []byte) uint32  { return binary.BigEndian.Uint32(b) }
func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
