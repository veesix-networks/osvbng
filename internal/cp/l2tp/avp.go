// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"encoding/binary"
	"fmt"
)

// The AVP framing (rfc2661 4.1), the AVPs of 4.4 with their M values
// and lengths, the message types of 3.2 with the AVPs section 6
// requires in each, and what a received message's AVPs mean for it:
// accepted, ignored, or the end of its tunnel or call (4.1, 4.4.1,
// 7.1). The AVPs of every other RFC are not in the table here; they
// arrive as unrecognized AVPs, stay readable by vendor and type, and
// are built by their own files through the same constructors.

// messageType is the value of the Message Type AVP (3.2).
type messageType uint16

// The control message types of 3.2. 0, 5 and 13 are reserved there
// and are unknown types here.
const (
	msgSCCRQ   messageType = 1
	msgSCCRP   messageType = 2
	msgSCCCN   messageType = 3
	msgStopCCN messageType = 4
	msgHello   messageType = 6
	msgOCRQ    messageType = 7
	msgOCRP    messageType = 8
	msgOCCN    messageType = 9
	msgICRQ    messageType = 10
	msgICRP    messageType = 11
	msgICCN    messageType = 12
	msgCDN     messageType = 14
	msgWEN     messageType = 15
	msgSLI     messageType = 16
)

// messageSpec is one message of section 6: its name and "the
// following AVPs MUST be present", the Message Type aside.
type messageSpec struct {
	name     string
	required []attr
}

// messageSpecs holds every type this implementation knows (4.4.1), the
// outgoing call's three included: an OCRQ is refused by its state
// table, not as an unknown type.
var messageSpecs = map[messageType]messageSpec{
	msgSCCRQ:   {"SCCRQ", []attr{attrProtocolVersion, attrHostName, attrFramingCapabilities, attrAssignedTunnelID}}, // 6.1
	msgSCCRP:   {"SCCRP", []attr{attrProtocolVersion, attrFramingCapabilities, attrHostName, attrAssignedTunnelID}}, // 6.2
	msgSCCCN:   {"SCCCN", nil},                                                                                      // 6.3
	msgStopCCN: {"StopCCN", []attr{attrAssignedTunnelID, attrResultCode}},                                           // 6.4
	msgHello:   {"HELLO", nil},                                                                                      // 6.5
	msgICRQ:    {"ICRQ", []attr{attrAssignedSessionID, attrCallSerialNumber}},                                       // 6.6
	msgICRP:    {"ICRP", []attr{attrAssignedSessionID}},                                                             // 6.7
	msgICCN:    {"ICCN", []attr{attrTxConnectSpeed, attrFramingType}},                                               // 6.8
	msgOCRQ: {"OCRQ", []attr{attrAssignedSessionID, attrCallSerialNumber, attrMinimumBPS, attrMaximumBPS,
		attrBearerType, attrFramingType, attrCalledNumber}}, // 6.9
	msgOCRP: {"OCRP", []attr{attrAssignedSessionID}},                // 6.10
	msgOCCN: {"OCCN", []attr{attrTxConnectSpeed, attrFramingType}},  // 6.11
	msgCDN:  {"CDN", []attr{attrResultCode, attrAssignedSessionID}}, // 6.12
	msgWEN:  {"WEN", []attr{attrCallErrors}},                        // 6.13
	msgSLI:  {"SLI", []attr{attrACCM}},                              // 6.14
}

// String names a type for a log line and an Error Message.
func (t messageType) String() string {
	if spec, ok := messageSpecs[t]; ok {
		return spec.name
	}
	return fmt.Sprintf("message type %d", uint16(t))
}

// ofCall says whether a known type belongs to a session, not to the
// tunnel as a whole: the call management, error reporting and PPP
// session control groups of 3.2. It is what 4.1 turns on ("a message
// associated with a particular session" ends that session, one
// "associated with the overall tunnel" the tunnel), so it picks the
// CDN or the StopCCN for a verdictEnd. An unknown type is the
// tunnel's (4.4.1).
func (t messageType) ofCall() bool {
	_, known := messageSpecs[t]
	return known && t >= msgOCRQ
}

// attr is an Attribute Type under Vendor ID 0, "IETF adopted
// attribute values" (4.1).
type attr uint16

// The AVPs of rfc2661 4.4. 20 is not assigned there.
const (
	attrMessageType            attr = 0  // 4.4.1
	attrResultCode             attr = 1  // 4.4.2
	attrProtocolVersion        attr = 2  // 4.4.3
	attrFramingCapabilities    attr = 3  // 4.4.3
	attrBearerCapabilities     attr = 4  // 4.4.3
	attrTieBreaker             attr = 5  // 4.4.3
	attrFirmwareRevision       attr = 6  // 4.4.3
	attrHostName               attr = 7  // 4.4.3
	attrVendorName             attr = 8  // 4.4.3
	attrAssignedTunnelID       attr = 9  // 4.4.3
	attrReceiveWindowSize      attr = 10 // 4.4.3
	attrChallenge              attr = 11 // 4.4.3
	attrQ931CauseCode          attr = 12 // 4.4.4
	attrChallengeResponse      attr = 13 // 4.4.3
	attrAssignedSessionID      attr = 14 // 4.4.4
	attrCallSerialNumber       attr = 15 // 4.4.4
	attrMinimumBPS             attr = 16 // 4.4.4
	attrMaximumBPS             attr = 17 // 4.4.4
	attrBearerType             attr = 18 // 4.4.4
	attrFramingType            attr = 19 // 4.4.4
	attrCalledNumber           attr = 21 // 4.4.4
	attrCallingNumber          attr = 22 // 4.4.4
	attrSubAddress             attr = 23 // 4.4.4
	attrTxConnectSpeed         attr = 24 // 4.4.4
	attrPhysicalChannelID      attr = 25 // 4.4.4
	attrInitialReceivedConfreq attr = 26 // 4.4.5
	attrLastSentConfreq        attr = 27 // 4.4.5
	attrLastReceivedConfreq    attr = 28 // 4.4.5
	attrProxyAuthenType        attr = 29 // 4.4.5
	attrProxyAuthenName        attr = 30 // 4.4.5
	attrProxyAuthenChallenge   attr = 31 // 4.4.5
	attrProxyAuthenID          attr = 32 // 4.4.5
	attrProxyAuthenResponse    attr = 33 // 4.4.5
	attrCallErrors             attr = 34 // 4.4.6
	attrACCM                   attr = 35 // 4.4.6
	attrRandomVector           attr = 36 // 4.4.1
	attrPrivateGroupID         attr = 37 // 4.4.4
	attrRxConnectSpeed         attr = 38 // 4.4.4
	attrSequencingRequired     attr = 39 // 4.4.4
)

const (
	// Values the AVPs of 4.4.3 and 4.4.4 carry.

	// Protocol Version: "Ver ... containing the value 1. Rev ...
	// containing 0", read as one 16 bit number.
	protocolVersion uint16 = 0x0100

	// Framing Capabilities and Framing Type: the mask's last two
	// bits, A then S. The bearer masks have no names here: we send
	// neither bit and act on none received.
	framingSync  uint32 = 0x1
	framingAsync uint32 = 0x2
)

const (
	// The AVP header of 4.1: the flags and the 10 bit Length in one
	// word, the Vendor ID and the Attribute Type.
	avpM          = 0x8000
	avpH          = 0x4000
	avpReserved   = 0x3c00
	avpLengthMask = 0x03ff
	avpHeaderLen  = 6

	// 4.1: the Length field permits "a maximum of 1023 octets of data
	// in a single AVP", its header included.
	avpMaxValueLen = avpLengthMask - avpHeaderLen
)

// avpSpec is what 4.4 states for one AVP: its name, the M bit it is
// sent with ("The M-bit for this AVP MUST be set to" 1 or 0) and the
// bounds of its Attribute Value before hiding, which is its Length
// less the 6 octets of header.
type avpSpec struct {
	name     string
	m        bool
	min, max int
}

// avpSpecs is the table both directions are driven by, so an AVP has
// one row for its encoder and its decoder. A Length 4.4 gives as "6
// plus the length of" a string is a value of any length the AVP can
// hold; where the text asks for "at least 1 octet" or "one or more"
// the floor is 1. Proxy Authen ID is given no Length in 4.4.5; its
// value is the 2 octets of its figure.
var avpSpecs = map[attr]avpSpec{
	attrMessageType:            {"Message Type", true, 2, 2},
	attrResultCode:             {"Result Code", true, 2, avpMaxValueLen},
	attrProtocolVersion:        {"Protocol Version", true, 2, 2},
	attrFramingCapabilities:    {"Framing Capabilities", true, 4, 4},
	attrBearerCapabilities:     {"Bearer Capabilities", true, 4, 4},
	attrTieBreaker:             {"Tie Breaker", false, 8, 8},
	attrFirmwareRevision:       {"Firmware Revision", false, 2, 2},
	attrHostName:               {"Host Name", true, 1, avpMaxValueLen},
	attrVendorName:             {"Vendor Name", false, 0, avpMaxValueLen},
	attrAssignedTunnelID:       {"Assigned Tunnel ID", true, 2, 2},
	attrReceiveWindowSize:      {"Receive Window Size", true, 2, 2},
	attrChallenge:              {"Challenge", true, 1, avpMaxValueLen},
	attrQ931CauseCode:          {"Q.931 Cause Code", true, 3, avpMaxValueLen},
	attrChallengeResponse:      {"Challenge Response", true, 16, 16},
	attrAssignedSessionID:      {"Assigned Session ID", true, 2, 2},
	attrCallSerialNumber:       {"Call Serial Number", true, 4, 4},
	attrMinimumBPS:             {"Minimum BPS", true, 4, 4},
	attrMaximumBPS:             {"Maximum BPS", true, 4, 4},
	attrBearerType:             {"Bearer Type", true, 4, 4},
	attrFramingType:            {"Framing Type", true, 4, 4},
	attrCalledNumber:           {"Called Number", true, 0, avpMaxValueLen},
	attrCallingNumber:          {"Calling Number", true, 0, avpMaxValueLen},
	attrSubAddress:             {"Sub-Address", true, 0, avpMaxValueLen},
	attrTxConnectSpeed:         {"(Tx) Connect Speed", true, 4, 4},
	attrPhysicalChannelID:      {"Physical Channel ID", false, 4, 4},
	attrInitialReceivedConfreq: {"Initial Received LCP CONFREQ", false, 0, avpMaxValueLen},
	attrLastSentConfreq:        {"Last Sent LCP CONFREQ", false, 0, avpMaxValueLen},
	attrLastReceivedConfreq:    {"Last Received LCP CONFREQ", false, 0, avpMaxValueLen},
	attrProxyAuthenType:        {"Proxy Authen Type", false, 2, 2},
	attrProxyAuthenName:        {"Proxy Authen Name", false, 0, avpMaxValueLen},
	attrProxyAuthenChallenge:   {"Proxy Authen Challenge", false, 1, avpMaxValueLen},
	attrProxyAuthenID:          {"Proxy Authen ID", false, 2, 2},
	attrProxyAuthenResponse:    {"Proxy Authen Response", false, 0, avpMaxValueLen},
	attrCallErrors:             {"Call Errors", true, 26, 26},
	attrACCM:                   {"ACCM", true, 10, 10},
	attrRandomVector:           {"Random Vector", true, 0, avpMaxValueLen},
	attrPrivateGroupID:         {"Private Group ID", false, 0, avpMaxValueLen},
	attrRxConnectSpeed:         {"Rx Connect Speed", false, 4, 4},
	attrSequencingRequired:     {"Sequencing Required", true, 0, 0},
}

// holds says whether a value of n octets is one the AVP may have.
func (s avpSpec) holds(t attr, n int) bool {
	// 4.4.2: the Result Code AVP's Length is 8, 10, or 10 plus the
	// Error Message, so the Error Code is two octets or absent.
	if t == attrResultCode && n == 3 {
		return false
	}
	return n >= s.min && n <= s.max
}

// avp is one Attribute Value Pair (4.1) with its value in clear.
type avp struct {
	vendor uint16
	typ    attr
	m      bool
	// hide, on an AVP to send, asks for it to be hidden when the
	// tunnel has a secret (4.3: "The H bit MUST only be set if a
	// shared secret exists"); with no secret it is written in clear,
	// and whether it may be sent at all then is the caller's (ADR
	// 0077 point 5). On a received AVP it says the value arrived
	// hidden.
	hide  bool
	value []byte
}

// avpOctets is an AVP whose value is a string of octets, or absent for
// nil (Sequencing Required). The M bit is the one 4.4 gives the
// attribute; an attribute of another RFC is not in the table and gets
// M clear, which is the rule for every one of them (4.2: a new AVP's
// M bit must be something that can be left off; the note's choice is
// never to set it).
func avpOctets(t attr, value []byte) avp {
	return avp{typ: t, m: avpSpecs[t].m, value: value}
}

// avpU16 is an AVP whose value is one 2 octet unsigned integer.
func avpU16(t attr, v uint16) avp {
	return avpOctets(t, binary.BigEndian.AppendUint16(nil, v))
}

// avpU32 is an AVP whose value is one 4 octet unsigned integer or
// mask.
func avpU32(t attr, v uint32) avp {
	return avpOctets(t, binary.BigEndian.AppendUint32(nil, v))
}

// appendAVP frames one AVP (4.1): the reserved bits zero ("Reserved
// bits MUST be set to 0"), the Length the whole AVP, network order.
func appendAVP(b []byte, a avp, hidden bool, value []byte) []byte {
	word := uint16(avpHeaderLen + len(value))
	if a.m {
		word |= avpM
	}
	if hidden {
		word |= avpH
	}
	b = binary.BigEndian.AppendUint16(b, word)
	b = binary.BigEndian.AppendUint16(b, a.vendor)
	b = binary.BigEndian.AppendUint16(b, uint16(a.typ))
	return append(b, value...)
}

// message is one control message past its header: the type and the
// AVPs after the Message Type AVP, in wire order.
type message struct {
	typ  messageType
	avps []avp
	// dropped, on a received message, holds the AVPs with M clear
	// that were malformed or unreadable and left out of avps. 7.1:
	// such an AVP "should be ignored (with the exception of logging a
	// local error message) and the message accepted"; the log line is
	// the caller's.
	dropped []avp
	// raw, on a received message, is its AVPs as they arrived, a slice
	// of the datagram: what an LNS call keeps of its ICRQ and ICCN (ADR
	// 0128), copied out by whoever keeps it.
	raw []byte
}

// marshal builds the whole control message. The Message Type AVP is
// written first with M set and H clear (4.4.1: it "MUST be the first
// AVP in a message"; "The M-bit MUST be set to 1 for all message
// types defined in this document"). One Random Vector AVP of 16
// random octets is written before the first AVP that is hidden and
// serves every later one (4.3: it "MUST precede the first AVP having
// an H bit of 1"; "The same random vector may be used for more than
// one hidden AVP in the same message").
//
// An error is a message that would be malformed on the wire (7.1:
// the receive rules "MUST NOT be considered a license to send
// malformed AVPs"): an AVP of 4.4 whose value is outside its lengths,
// a value the 10 bit Length cannot hold, a message the 16 bit Length
// cannot hold.
func (m message) marshal(h header, secret []byte) ([]byte, error) {
	b := appendAVP(nil, avp{m: true}, false, binary.BigEndian.AppendUint16(nil, uint16(m.typ)))
	var rv []byte
	for _, a := range m.avps {
		if spec, ok := avpSpecs[a.typ]; ok && a.vendor == 0 && !spec.holds(a.typ, len(a.value)) {
			return nil, fmt.Errorf("l2tp: %s AVP with a value of %d octets", spec.name, len(a.value))
		}
		value := a.value
		hidden := a.hide && len(secret) > 0
		if hidden {
			if rv == nil {
				rv = randomOctets(randomVectorLen)
				b = appendAVP(b, avpOctets(attrRandomVector, rv), false, rv)
			}
			value = hideValue(a.typ, secret, rv, a.value)
		}
		if len(value) > avpMaxValueLen {
			return nil, fmt.Errorf("l2tp: AVP %d of vendor %d with a value of %d octets", a.typ, a.vendor, len(value))
		}
		b = appendAVP(b, a, hidden, value)
	}
	if headerLen+len(b) > 0xffff {
		return nil, fmt.Errorf("l2tp: %s of %d octets", m.typ, headerLen+len(b))
	}
	return h.marshal(b), nil
}

// nextAVP takes one AVP off the front of b. reserved says a reserved
// bit was set. It fails when the Length is under the minimum of 6
// (4.1) or runs past the message.
func nextAVP(b []byte) (a avp, reserved bool, rest []byte, ok bool) {
	if len(b) < avpHeaderLen {
		return avp{}, false, nil, false
	}
	word := binary.BigEndian.Uint16(b[0:])
	length := int(word & avpLengthMask)
	if length < avpHeaderLen || length > len(b) {
		return avp{}, false, nil, false
	}
	a = avp{
		vendor: binary.BigEndian.Uint16(b[2:]),
		typ:    attr(binary.BigEndian.Uint16(b[4:])),
		m:      word&avpM != 0,
		hide:   word&avpH != 0,
		value:  b[avpHeaderLen:length],
	}
	return a, word&avpReserved != 0, b[length:], true
}

// verdict is what a received message's AVPs mean for it.
type verdict uint8

const (
	// verdictAccept: the message is processed. Its dropped AVPs, if
	// any, are logged.
	verdictAccept verdict = iota
	// verdictIgnore: an unknown message type with M clear (4.4.1:
	// "the implementation may ignore an unknown message type"). The
	// channel acknowledges it and nothing else is done.
	verdictIgnore
	// verdictEnd: the tunnel or the call the message belongs to ends,
	// with the result returned beside it in a StopCCN or a CDN
	// (messageType.ofCall says which).
	verdictEnd
)

// parseMessage reads the AVPs of a control message, the part after
// its header, which the caller has found not to be a ZLB. secret is
// the tunnel's, empty for none. With verdictEnd the result is the
// first problem met and the message still holds every AVP that could
// be read, so the caller can find whom to answer (the Assigned Tunnel
// ID or Assigned Session ID of a first message); with the other two
// the result is the zero value.
func parseMessage(b []byte, secret []byte) (message, verdict, result) {
	var m message
	first, reserved, rest, ok := nextAVP(b)
	if !ok {
		return m, verdictEnd, resultLengthWrong
	}
	// 4.4.1: "The Message Type AVP MUST be the first AVP in a
	// message"; it "may not be hidden". A first AVP that is another,
	// or one a reserved bit makes unrecognized (4.1), leaves the
	// message without its required Message Type (7.1, code table row
	// S14).
	if first.vendor != 0 || first.typ != attrMessageType || first.hide || reserved {
		return m, verdictEnd, resultMissingAvp(attrMessageType)
	}
	// 4.4.1: "The Length of this AVP is 8." (row S13)
	if !avpSpecs[attrMessageType].holds(attrMessageType, len(first.value)) {
		return m, verdictEnd, resultLengthWrong
	}
	m.typ = messageType(binary.BigEndian.Uint16(first.value))
	spec, known := messageSpecs[m.typ]
	if !known {
		// 4.4.1: "if the M-bit is set within the Message Type AVP and
		// the Message Type is unknown to the implementation, the
		// tunnel MUST be cleared. If the M-bit is not set, then the
		// implementation may ignore an unknown message type." (row
		// S15)
		if first.m {
			return m, verdictEnd, resultUnknownMessageType(m.typ)
		}
		return m, verdictIgnore, result{}
	}

	var end result
	ended := false
	note := func(r result) {
		if !ended {
			end, ended = r, true
		}
	}
	var rv []byte
	haveRV := false
	for len(rest) > 0 {
		var a avp
		a, reserved, rest, ok = nextAVP(rest)
		if !ok {
			// 7.1: an "unrecoverable malformed control message". With
			// the Length broken the AVP's end is not known, so nothing
			// after it can be read and its M bit cannot make the rest
			// of the message acceptable (row S13).
			note(resultLengthWrong)
			break
		}
		if bad, r := checkAVP(&a, reserved, secret, rv, haveRV); bad {
			// 4.1 for an unrecognized AVP and 7.1 for a malformed one
			// turn on the AVP's own M bit: set ends the session or the
			// tunnel, clear ignores the AVP and accepts the message.
			if a.m {
				note(r)
			} else {
				m.dropped = append(m.dropped, a)
			}
			continue
		}
		// 4.3: "the random vector is taken from the last Random Vector
		// AVP encountered in the message prior to the AVP to be
		// unhidden."
		if a.vendor == 0 && a.typ == attrRandomVector {
			rv, haveRV = a.value, true
		}
		m.avps = append(m.avps, a)
	}
	// 7.1: "a message that is missing a required AVP" is malformed
	// (row S14). An AVP dropped above is missing here.
	for _, t := range spec.required {
		if _, ok := m.value(0, t); !ok {
			note(resultMissingAvp(t))
		}
	}
	if ended {
		return m, verdictEnd, end
	}
	m.raw = b
	return m, verdictAccept, result{}
}

// checkAVP says whether a received AVP is one the message cannot take
// as it is, and with which result its M bit would end the tunnel or
// the call. A hidden value is replaced by its cleartext.
func checkAVP(a *avp, reserved bool, secret, rv []byte, haveRV bool) (bool, result) {
	// 4.1: "An AVP received with a reserved bit set to 1 MUST be
	// treated as an unrecognized AVP." (row S12)
	if reserved {
		return true, resultUnknownAvp(a.vendor, a.typ)
	}
	if a.hide {
		// 4.3: hiding needs the shared secret and a Random Vector
		// before the AVP. Without either the value cannot be read, so
		// the AVP is one we do not recognize and 4.1's rule applies.
		if len(secret) == 0 || !haveRV {
			return true, resultUnknownAvp(a.vendor, a.typ)
		}
		value, ok := unhideValue(a.typ, secret, rv, a.value)
		if !ok {
			return true, resultLengthWrong
		}
		a.value = value
	}
	spec, known := avpSpecs[a.typ]
	if a.vendor != 0 || !known {
		// 4.1: the unrecognized AVP. "If the M bit is not set, an
		// unrecognized AVP MUST be ignored"; it is kept for the file
		// that knows it. With M set it ends the session or the tunnel
		// (row S11).
		if a.m {
			return true, resultUnknownAvp(a.vendor, a.typ)
		}
		return false, result{}
	}
	// 7.1: "an AVP that is formatted incorrectly" (row S13, 4.4.2
	// "Length is wrong").
	if !spec.holds(a.typ, len(a.value)) {
		return true, resultLengthWrong
	}
	// A window of zero would never let us send (design reading 22;
	// row S13, 4.4.2 "One of the field values was out of range").
	if a.typ == attrReceiveWindowSize && binary.BigEndian.Uint16(a.value) == 0 {
		return true, resultValueOutOfRange
	}
	return false, result{}
}

// value is the value of the first AVP of a vendor and type in a
// received message. It reads the AVPs of 4.4 and equally the ones
// this file does not know, which is how the files of the other RFCs
// decode theirs.
func (m *message) value(vendor uint16, t attr) ([]byte, bool) {
	for _, a := range m.avps {
		if a.vendor == vendor && a.typ == t {
			return a.value, true
		}
	}
	return nil, false
}

// u16 reads an AVP of 4.4 whose value is one 2 octet integer.
func (m *message) u16(t attr) (uint16, bool) {
	v, ok := m.value(0, t)
	if !ok || len(v) != 2 {
		return 0, false
	}
	return binary.BigEndian.Uint16(v), true
}

// u32 reads an AVP of 4.4 whose value is one 4 octet integer or mask.
func (m *message) u32(t attr) (uint32, bool) {
	v, ok := m.value(0, t)
	if !ok || len(v) != 4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(v), true
}
