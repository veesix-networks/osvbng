// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// Messages as a peer sends them, AVP by AVP (rfc2661 4.1: flags and
// Length, Vendor ID, Attribute Type, value).
const (
	// 6.1: Message Type 1, Protocol Version 1.0, Host Name "lns1",
	// Framing Capabilities A and S, Assigned Tunnel ID 100.
	peerSCCRQ = "8008 0000 0000 0001" +
		"8008 0000 0002 0100" +
		"800a 0000 0007 6c6e7331" +
		"800a 0000 0003 0000 0003" +
		"8008 0000 0009 0064"

	// 6.6: Message Type 10, Assigned Session ID 5, Call Serial Number 1.
	peerICRQ = "8008 0000 0000 000a" +
		"8008 0000 000e 0005" +
		"800a 0000 000f 0000 0001"

	// 6.8: Message Type 12, (Tx) Connect Speed 1000000000, Framing Type
	// S.
	peerICCN = "8008 0000 0000 000c" +
		"800a 0000 0018 3b9a ca00" +
		"800a 0000 0013 0000 0001"
)

// body marshals a message with no header fields set and returns its
// AVPs.
func body(t *testing.T, m message, secret []byte) []byte {
	t.Helper()
	b, err := m.marshal(header{}, secret)
	if err != nil {
		t.Fatalf("marshal %s: %v", m.typ, err)
	}
	return b[12:]
}

// wireAVP is one AVP read off the wire by the test's own reading of
// figure 4.1, for checks on what the encoder wrote.
type wireAVP struct {
	word   uint16
	vendor uint16
	typ    uint16
	value  []byte
}

func walk(t *testing.T, b []byte) []wireAVP {
	t.Helper()
	var out []wireAVP
	for len(b) > 0 {
		if len(b) < 6 {
			t.Fatalf("%d octets left, not an AVP header", len(b))
		}
		word := uint16(b[0])<<8 | uint16(b[1])
		length := int(word & 0x03ff)
		if length < 6 || length > len(b) {
			t.Fatalf("AVP Length %d with %d octets left", length, len(b))
		}
		out = append(out, wireAVP{
			word:   word,
			vendor: uint16(b[2])<<8 | uint16(b[3]),
			typ:    uint16(b[4])<<8 | uint16(b[5]),
			value:  b[6:length],
		})
		b = b[length:]
	}
	return out
}

// L2TP-18: rfc2661 3.2, the control message types and their values; 0,
// 5 and 13 are reserved.
func TestEveryMessageTypeOf32HasItsValue(t *testing.T) {
	want := map[messageType]string{
		1: "SCCRQ", 2: "SCCRP", 3: "SCCCN", 4: "StopCCN", 6: "HELLO",
		7: "OCRQ", 8: "OCRP", 9: "OCCN", 10: "ICRQ", 11: "ICRP", 12: "ICCN", 14: "CDN",
		15: "WEN", 16: "SLI",
	}
	named := map[messageType]messageType{
		1: msgSCCRQ, 2: msgSCCRP, 3: msgSCCCN, 4: msgStopCCN, 6: msgHello,
		7: msgOCRQ, 8: msgOCRP, 9: msgOCCN, 10: msgICRQ, 11: msgICRP, 12: msgICCN, 14: msgCDN,
		15: msgWEN, 16: msgSLI,
	}
	if len(messageSpecs) != len(want) {
		t.Fatalf("%d message types known, 3.2 defines %d", len(messageSpecs), len(want))
	}
	for value, name := range want {
		if named[value] != value {
			t.Errorf("%s is %d, 3.2 gives %d", name, named[value], value)
		}
		if got := value.String(); got != name {
			t.Errorf("type %d is named %q, want %q", value, got, name)
		}
	}
	for _, reserved := range []messageType{0, 5, 13, 17} {
		if _, known := messageSpecs[reserved]; known {
			t.Errorf("type %d is known, 3.2 does not define it", reserved)
		}
		if got := reserved.String(); !strings.HasPrefix(got, "message type ") {
			t.Errorf("type %d is named %q", reserved, got)
		}
	}

	// 3.2's groups: control connection management is the tunnel's,
	// call management, error reporting and PPP session control are a
	// session's.
	for value := range want {
		if got, want := value.ofCall(), value >= 7; got != want {
			t.Errorf("%s ofCall %v, want %v", value, got, want)
		}
	}
}

// L2TP-19, L2TP-20: rfc2661 4.1, the AVP header: M, H, four reserved
// bits sent as zero, a 10 bit Length that counts the whole AVP from 6
// to 1023, the Vendor ID and the Attribute Type.
func TestAnAvpIsFramedWithMHLengthVendorAndType(t *testing.T) {
	got := appendAVP(nil, avp{vendor: 0, typ: attrHostName, m: true}, false, []byte("lac1"))
	if want := hx(t, "800a 0000 0007 6c616331"); !bytes.Equal(got, want) {
		t.Fatalf("M set, in clear: %x, want %x", got, want)
	}
	got = appendAVP(nil, avp{vendor: 9, typ: 258}, true, []byte{0xaa})
	if want := hx(t, "4007 0009 0102 aa"); !bytes.Equal(got, want) {
		t.Fatalf("M clear, hidden, a vendor's: %x, want %x", got, want)
	}

	// "The minimum Length of an AVP is 6. If the length is 6, then the
	// Attribute Value field is absent."
	got = appendAVP(nil, avpOctets(attrSequencingRequired, nil), false, nil)
	if want := hx(t, "8006 0000 0027"); !bytes.Equal(got, want) {
		t.Fatalf("no value: %x, want %x", got, want)
	}

	// The longest AVP the 10 bit Length holds, 1023 octets, is built
	// and read back; one octet more is refused.
	longest := bytes.Repeat([]byte{0x5a}, 1017)
	b := body(t, message{typ: msgHello, avps: []avp{{vendor: 9, typ: 1, value: longest}}}, nil)
	avps := walk(t, b)
	if len(avps) != 2 || avps[1].word != 0x03ff || !bytes.Equal(avps[1].value, longest) {
		t.Fatalf("the 1023 octet AVP was written with word %#04x", avps[1].word)
	}
	m, v, _ := parseMessage(b, nil)
	if got, ok := m.value(9, 1); v != verdictAccept || !ok || !bytes.Equal(got, longest) {
		t.Fatalf("the 1023 octet AVP read back: verdict %d, %d octets", v, len(got))
	}
	tooLong := message{typ: msgHello, avps: []avp{{vendor: 9, typ: 1, value: append(longest, 0)}}}
	if _, err := tooLong.marshal(header{}, nil); err == nil {
		t.Fatal("an AVP of 1024 octets was built")
	}

	// A received AVP is read by the same fields.
	a, reserved, rest, ok := nextAVP(hx(t, "c00a 0001 0203 01020304 ff"))
	if !ok || reserved || !a.m || !a.hide || a.vendor != 1 || a.typ != 0x0203 ||
		!bytes.Equal(a.value, []byte{1, 2, 3, 4}) || !bytes.Equal(rest, []byte{0xff}) {
		t.Fatalf("read %+v reserved %v rest %x ok %v", a, reserved, rest, ok)
	}
}

// L2TP-20: rfc2661 4.1, "An AVP received with a reserved bit set to 1
// MUST be treated as an unrecognized AVP."
func TestAnAvpWithAReservedBitSetIsUnrecognized(t *testing.T) {
	// A Firmware Revision, an AVP we know, with each reserved bit in
	// turn and M clear: ignored as an unrecognized AVP is, and not
	// read as a Firmware Revision.
	for _, word := range []string{"2008", "1008", "0808", "0408"} {
		m, v, _ := parseMessage(hx(t, peerSCCRQ+word+" 0000 0006 0102"), nil)
		if v != verdictAccept {
			t.Fatalf("flags %s: verdict %d", word, v)
		}
		if _, ok := m.value(0, attrFirmwareRevision); ok {
			t.Fatalf("flags %s: the AVP was read as one we recognize", word)
		}
		if len(m.dropped) != 1 || m.dropped[0].typ != attrFirmwareRevision {
			t.Fatalf("flags %s: dropped %+v", word, m.dropped)
		}
	}

	// With M set it ends the tunnel as an unknown mandatory AVP does
	// (code table row S12).
	_, v, r := parseMessage(hx(t, peerSCCRQ+"8408 0000 0006 0102"), nil)
	if v != verdictEnd || r != general(8, "vendor 0 attribute 6") {
		t.Fatalf("verdict %d, result %+v", v, r)
	}
}

// L2TP-21, L2TP-22, L2TP-23: rfc2661 4.1, "If the M bit is not set, an
// unrecognized AVP MUST be ignored. The control message must then
// continue to be processed as if the AVP had not been present."
func TestAnUnknownAvpWithMClearIsIgnored(t *testing.T) {
	// Attribute 98 is not rfc2661's; vendor 9 attribute 1 is a
	// vendor's own.
	wire := peerSCCRQ +
		"0008 0000 0062 0001" +
		"000a 0009 0001 deadbeef"
	m, v, r := parseMessage(hx(t, wire), nil)
	if v != verdictAccept || r != (result{}) {
		t.Fatalf("verdict %d, result %+v", v, r)
	}
	if len(m.dropped) != 0 {
		t.Fatalf("a well formed unknown AVP is not a dropped one: %+v", m.dropped)
	}
	if id, ok := m.u16(attrAssignedTunnelID); !ok || id != 100 {
		t.Fatalf("the message's own AVPs: Assigned Tunnel ID %d, %v", id, ok)
	}
	if name, ok := m.value(0, attrHostName); !ok || string(name) != "lns1" {
		t.Fatalf("the message's own AVPs: Host Name %q, %v", name, ok)
	}

	// The AVP stays readable by vendor and type for the file of the
	// RFC that defines it.
	if got, ok := m.value(0, 98); !ok || !bytes.Equal(got, []byte{0, 1}) {
		t.Fatalf("attribute 98: %x, %v", got, ok)
	}
	if got, ok := m.value(9, 1); !ok || !bytes.Equal(got, hx(t, "deadbeef")) {
		t.Fatalf("vendor 9 attribute 1: %x, %v", got, ok)
	}
	// Vendor 9's attribute 7 is not the IETF's Host Name.
	if _, ok := m.value(9, attrHostName); ok {
		t.Fatal("an AVP was found under the wrong vendor")
	}
}

// L2TP-21, L2TP-22, L2TP-42: rfc2661 4.1, an unrecognized AVP with M
// set ends the session of "a message associated with a particular
// session" and the tunnel of one "associated with the overall tunnel";
// 4.4.2, with error 8 "The Error Message SHOULD contain the attribute
// of the offending AVP".
func TestAnUnknownAvpWithMSetEndsTheSessionOrTheTunnelWithError8NamingIt(t *testing.T) {
	const unknown = "8008 0000 0062 0001"

	// In a tunnel's message: the result goes out in a StopCCN.
	m, v, r := parseMessage(hx(t, peerSCCRQ+unknown), nil)
	if v != verdictEnd {
		t.Fatalf("SCCRQ: verdict %d", v)
	}
	if r.code != 2 || !r.hasErr || r.err != 8 || r.message != "vendor 0 attribute 98" {
		t.Fatalf("SCCRQ: result %+v", r)
	}
	if m.typ != msgSCCRQ || m.typ.ofCall() {
		t.Fatalf("SCCRQ: read as %s, ofCall %v", m.typ, m.typ.ofCall())
	}
	// The peer's Assigned Tunnel ID is still there to address the
	// StopCCN with.
	if id, ok := m.u16(attrAssignedTunnelID); !ok || id != 100 {
		t.Fatalf("SCCRQ: Assigned Tunnel ID %d, %v", id, ok)
	}

	// In a session's message: the result goes out in a CDN.
	m, v, r = parseMessage(hx(t, peerICRQ+unknown), nil)
	if v != verdictEnd || r != general(8, "vendor 0 attribute 98") {
		t.Fatalf("ICRQ: verdict %d, result %+v", v, r)
	}
	if m.typ != msgICRQ || !m.typ.ofCall() {
		t.Fatalf("ICRQ: read as %s, ofCall %v", m.typ, m.typ.ofCall())
	}
	if id, ok := m.u16(attrAssignedSessionID); !ok || id != 5 {
		t.Fatalf("ICRQ: Assigned Session ID %d, %v", id, ok)
	}

	// A vendor's AVP is named with its vendor. The first problem is
	// the one reported.
	_, v, r = parseMessage(hx(t, peerICRQ+"8008 0009 0001 0001"+unknown), nil)
	if v != verdictEnd || r != general(8, "vendor 9 attribute 1") {
		t.Fatalf("vendor AVP: verdict %d, result %+v", v, r)
	}
}

// every44 is every AVP of rfc2661 4.4 as this package builds it and as
// 4.4 writes it: the flags and Length word, Vendor ID 0, the Attribute
// Type and the value.
func every44(t *testing.T) []struct {
	name string
	typ  attr
	a    avp
	wire string
} {
	text := func(s string) string { return hex.EncodeToString([]byte(s)) }
	sixteen := "000102030405060708090a0b0c0d0e0f"
	return []struct {
		name string
		typ  attr
		a    avp
		wire string
	}{
		// 4.4.1. The Message Type AVP is written by marshal itself and
		// checked apart.
		{"Random Vector", 36, avpOctets(attrRandomVector, hx(t, sixteen)), "8016 0000 0024" + sixteen},
		// 4.4.2: Length 8, 10, or 10 plus the Error Message.
		{"Result Code", 1, avpResult(result{code: 1}), "8008 0000 0001 0001"},
		{"Result Code with an Error Code", 1, avpResult(result{code: 2, hasErr: true, err: 4}), "800a 0000 0001 0002 0004"},
		{"Result Code with an Error Message", 1, avpResult(result{code: 2, hasErr: true, err: 6, message: "why"}), "800d 0000 0001 0002 0006" + text("why")},
		// 4.4.3.
		{"Protocol Version", 2, avpU16(attrProtocolVersion, protocolVersion), "8008 0000 0002 0100"},
		{"Framing Capabilities", 3, avpU32(attrFramingCapabilities, framingAsync|framingSync), "800a 0000 0003 0000 0003"},
		{"Bearer Capabilities", 4, avpU32(attrBearerCapabilities, 0), "800a 0000 0004 0000 0000"},
		{"Tie Breaker", 5, avpOctets(attrTieBreaker, hx(t, "0102030405060708")), "000e 0000 0005 0102030405060708"},
		{"Firmware Revision", 6, avpU16(attrFirmwareRevision, 0x0102), "0008 0000 0006 0102"},
		{"Host Name", 7, avpOctets(attrHostName, []byte("lac1")), "800a 0000 0007" + text("lac1")},
		{"Vendor Name", 8, avpOctets(attrVendorName, []byte("veesix ::networks")), "0017 0000 0008" + text("veesix ::networks")},
		{"Assigned Tunnel ID", 9, avpU16(attrAssignedTunnelID, 0x1234), "8008 0000 0009 1234"},
		{"Receive Window Size", 10, avpU16(attrReceiveWindowSize, 4), "8008 0000 000a 0004"},
		{"Challenge", 11, avpOctets(attrChallenge, hx(t, sixteen)), "8016 0000 000b" + sixteen},
		{"Challenge Response", 13, avpOctets(attrChallengeResponse, hx(t, sixteen)), "8016 0000 000d" + sixteen},
		// 4.4.4.
		{"Q.931 Cause Code", 12, avpOctets(attrQ931CauseCode, hx(t, "0010 45")), "8009 0000 000c 0010 45"},
		{"Assigned Session ID", 14, avpU16(attrAssignedSessionID, 0x4321), "8008 0000 000e 4321"},
		{"Call Serial Number", 15, avpU32(attrCallSerialNumber, 1), "800a 0000 000f 0000 0001"},
		{"Minimum BPS", 16, avpU32(attrMinimumBPS, 9600), "800a 0000 0010 0000 2580"},
		{"Maximum BPS", 17, avpU32(attrMaximumBPS, 64000), "800a 0000 0011 0000 fa00"},
		{"Bearer Type", 18, avpU32(attrBearerType, 0), "800a 0000 0012 0000 0000"},
		{"Framing Type", 19, avpU32(attrFramingType, framingSync), "800a 0000 0013 0000 0001"},
		{"Called Number", 21, avpOctets(attrCalledNumber, []byte("5551000")), "800d 0000 0015" + text("5551000")},
		{"Calling Number", 22, avpOctets(attrCallingNumber, []byte("5552000")), "800d 0000 0016" + text("5552000")},
		{"Sub-Address", 23, avpOctets(attrSubAddress, []byte("12")), "8008 0000 0017" + text("12")},
		{"Tx Connect Speed", 24, avpU32(attrTxConnectSpeed, 1000000000), "800a 0000 0018 3b9a ca00"},
		{"Rx Connect Speed", 38, avpU32(attrRxConnectSpeed, 100000000), "000a 0000 0026 05f5 e100"},
		{"Physical Channel ID", 25, avpU32(attrPhysicalChannelID, 7), "000a 0000 0019 0000 0007"},
		{"Private Group ID", 37, avpOctets(attrPrivateGroupID, []byte("abc")), "0009 0000 0025" + text("abc")},
		{"Sequencing Required", 39, avpOctets(attrSequencingRequired, nil), "8006 0000 0027"},
		// 4.4.5. The three CONFREQ bodies start at the first option:
		// here MRU 1492.
		{"Initial Received LCP CONFREQ", 26, avpOctets(attrInitialReceivedConfreq, hx(t, "010405d4")), "000a 0000 001a 010405d4"},
		{"Last Sent LCP CONFREQ", 27, avpOctets(attrLastSentConfreq, hx(t, "010405d4")), "000a 0000 001b 010405d4"},
		{"Last Received LCP CONFREQ", 28, avpOctets(attrLastReceivedConfreq, hx(t, "010405d4")), "000a 0000 001c 010405d4"},
		{"Proxy Authen Type", 29, avpU16(attrProxyAuthenType, 2), "0008 0000 001d 0002"},
		{"Proxy Authen Name", 30, avpOctets(attrProxyAuthenName, []byte("user")), "000a 0000 001e" + text("user")},
		{"Proxy Authen Challenge", 31, avpOctets(attrProxyAuthenChallenge, hx(t, sixteen)), "0016 0000 001f" + sixteen},
		{"Proxy Authen ID", 32, avpU16(attrProxyAuthenID, 7), "0008 0000 0020 0007"},
		{"Proxy Authen Response", 33, avpOctets(attrProxyAuthenResponse, hx(t, sixteen)), "0016 0000 0021" + sixteen},
		// 4.4.6. Call Errors: the reserved field and six counters,
		// Length 32. ACCM: the reserved field and two masks, Length 16.
		{"Call Errors", 34, avpOctets(attrCallErrors, hx(t, "0000 00000001 00000002 00000003 00000004 00000005 00000006")),
			"8020 0000 0022 0000 00000001 00000002 00000003 00000004 00000005 00000006"},
		{"ACCM", 35, avpOctets(attrACCM, hx(t, "0000 ffffffff ffffffff")), "8010 0000 0023 0000 ffffffff ffffffff"},
	}
}

// L2TP-24, L2TP-27, L2TP-30, L2TP-32 to L2TP-36, L2TP-44, L2TP-45,
// L2TP-47, L2TP-53 to L2TP-57, L2TP-61, L2TP-65, L2TP-72, L2TP-74,
// L2TP-81, L2TP-93, L2TP-94, L2TP-133, L2TP-153 and every other AVP
// row of rfc2661 4.4: each AVP is built with the M bit and the Length
// 4.4 states for it, H clear, reserved bits zero and Vendor ID 0, and
// what 4.4 writes is read back as the same value.
func TestEveryAvpOf44EncodesWithItsMBitAndLength(t *testing.T) {
	rows := every44(t)
	seen := map[attr]bool{attrMessageType: true}
	for _, row := range rows {
		seen[row.typ] = true
		want := hx(t, row.wire)
		if row.a.typ != row.typ || row.a.vendor != 0 {
			t.Errorf("%s: built as vendor %d attribute %d, 4.4 gives attribute %d", row.name, row.a.vendor, row.a.typ, row.typ)
		}
		got := body(t, message{typ: msgHello, avps: []avp{row.a}}, nil)[8:]
		if !bytes.Equal(got, want) {
			t.Errorf("%s: built\n %x\nwant\n %x", row.name, got, want)
		}

		// The peer's octets are read back as the value, as an AVP the
		// decoder knows: the attribute keeps its type and is not
		// dropped.
		m, _, _ := parseMessage(append(hx(t, "8008 0000 0000 0006"), want...), nil)
		value, ok := m.value(0, row.typ)
		if !ok || !bytes.Equal(value, want[6:]) || len(m.dropped) != 0 {
			t.Errorf("%s: read back as %x, %v, dropped %d", row.name, value, ok, len(m.dropped))
		}
		// The M bit of the row is the M bit of the table the decoder
		// answers by.
		if spec, known := avpSpecs[row.typ]; !known || spec.m != (want[0]&0x80 != 0) {
			t.Errorf("%s: the table has M %v, 4.4 gives %v", row.name, spec.m, want[0]&0x80 != 0)
		}
	}
	// 4.4 defines 39 AVPs, attributes 0 to 39 without 20, and the
	// table has a row for each and no other.
	if len(avpSpecs) != 39 || len(seen) != 39 {
		t.Fatalf("%d AVPs in the table and %d in this test, 4.4 defines 39", len(avpSpecs), len(seen))
	}
	for typ := range avpSpecs {
		if !seen[typ] {
			t.Errorf("attribute %d is in the table and not in this test", typ)
		}
	}
	if _, known := avpSpecs[20]; known {
		t.Error("attribute 20 is in the table, 4.4 does not define it")
	}

	// A fixed Length is the only one built or taken: one octet more
	// or less is refused on the way out and is a wrong length on the
	// way in.
	for typ, spec := range avpSpecs {
		for _, n := range []int{spec.min - 1, spec.max + 1} {
			if n < 0 || n > 1017 {
				continue
			}
			bad := message{typ: msgHello, avps: []avp{avpOctets(typ, make([]byte, n))}}
			if _, err := bad.marshal(header{}, nil); err == nil {
				t.Errorf("%s was built with a value of %d octets", spec.name, n)
			}
		}
	}
}

// L2TP-32, L2TP-34: rfc2661 4.4.1, "The Message Type AVP MUST be the
// first AVP in a message"; "The M-bit MUST be set to 1 for all message
// types defined in this document. This AVP may not be hidden (the
// H-bit MUST be 0). The Length of this AVP is 8."
func TestTheMessageTypeAvpIsFirstWithMSetAndHClear(t *testing.T) {
	for typ := range messageSpecs {
		// Every other AVP is asked to be hidden and the tunnel has a
		// secret: the Message Type still leads in clear.
		name := avpOctets(attrProxyAuthenName, []byte("user"))
		name.hide = true
		b := body(t, message{typ: typ, avps: []avp{name}}, []byte("tunnel-secret"))
		first := walk(t, b)[0]
		want := []byte{byte(typ >> 8), byte(typ)}
		if first.word != 0x8008 || first.vendor != 0 || first.typ != 0 || !bytes.Equal(first.value, want) {
			t.Errorf("%s: first AVP %+v", typ, first)
		}
	}

	// Parse reads the type from the first AVP.
	m, v, _ := parseMessage(hx(t, peerICCN), nil)
	if v != verdictAccept || m.typ != msgICCN {
		t.Fatalf("ICCN: verdict %d, type %s", v, m.typ)
	}
	// A type we know is taken with M clear too: the M bit here speaks
	// only of an unknown type.
	m, v, _ = parseMessage(hx(t, "0008 0000 0000 0006"), nil)
	if v != verdictAccept || m.typ != msgHello {
		t.Fatalf("HELLO with M clear: verdict %d, type %s", v, m.typ)
	}

	// A message whose first AVP is not a Message Type in clear has no
	// Message Type: row S14 of the code table.
	missing := general(6, "missing Message Type")
	for name, wire := range map[string]string{
		"another AVP first":   "8008 0000 0002 0100" + peerSCCRQ,
		"a vendor's type 0":   "8008 0009 0000 0001",
		"hidden":              "c008 0000 0000 0001",
		"a reserved bit set":  "8408 0000 0000 0001",
		"hidden with M clear": "4008 0000 0000 0001",
	} {
		m, v, r := parseMessage(hx(t, wire), []byte("tunnel-secret"))
		if v != verdictEnd || r != missing || m.typ != 0 {
			t.Errorf("%s: verdict %d, result %+v, type %d", name, v, r, m.typ)
		}
	}
	// "The Length of this AVP is 8": another is a wrong length, row
	// S13, and so is a first AVP whose framing is broken.
	for name, wire := range map[string]string{
		"Length 7":                   "8007 0000 0000 01",
		"Length 10":                  "800a 0000 0000 0001 0000",
		"Length past the message":    "8008 0000 0000 00",
		"Length under 6":             "8005 0000 0000 0001",
		"fewer octets than a header": "8008 0000",
	} {
		_, v, r := parseMessage(hx(t, wire), nil)
		if v != verdictEnd || r != general(2, "") {
			t.Errorf("%s: verdict %d, result %+v", name, v, r)
		}
	}
}

// L2TP-33: rfc2661 4.4.1, "if the M-bit is set within the Message Type
// AVP and the Message Type is unknown to the implementation, the
// tunnel MUST be cleared. If the M-bit is not set, then the
// implementation may ignore an unknown message type."
func TestAnUnknownMessageTypeClearsTheTunnelOnlyWithMSet(t *testing.T) {
	// Type 20 is rfc4951's Failover Session Query (design reading
	// 13); 0, 5 and 13 are 3.2's reserved values. A following AVP,
	// here one with M set that we do not know, is not looked at.
	for _, typ := range []string{"0014", "0000", "0005", "000d"} {
		rest := "8008 0000 0062 0001"

		m, v, r := parseMessage(hx(t, "8008 0000 0000 "+typ+rest), nil)
		if v != verdictEnd {
			t.Fatalf("type %s with M set: verdict %d", typ, v)
		}
		if r.code != 2 || r.err != 6 || !strings.HasPrefix(r.message, "unknown message type ") {
			t.Fatalf("type %s with M set: result %+v", typ, r)
		}
		// The tunnel is what ends, whatever the type would have been.
		if m.typ.ofCall() {
			t.Fatalf("type %s is taken for a session's message", typ)
		}

		m, v, r = parseMessage(hx(t, "0008 0000 0000 "+typ+rest), nil)
		if v != verdictIgnore || r != (result{}) || len(m.avps) != 0 {
			t.Fatalf("type %s with M clear: verdict %d, result %+v, %d AVPs", typ, v, r, len(m.avps))
		}
	}
	_, _, r := parseMessage(hx(t, "8008 0000 0000 0014"), nil)
	if r != general(6, "unknown message type 20") {
		t.Fatalf("the Error Message names the type: %+v", r)
	}
}

// L2TP-152, L2TP-153: rfc2661 7.1, "if a malformed AVP is received
// with the M-bit set, the session or tunnel should be terminated with
// a proper Result or Error Code sent. If the M-bit is not set, the AVP
// should be ignored (with the exception of logging a local error
// message) and the message accepted." and "This MUST NOT be considered
// a license to send malformed AVPs".
func TestAMalformedAvpIsHandledByItsMBit(t *testing.T) {
	// 7.1's own example: "the Rx Connect Speed AVP, attribute 38, is
	// received with a length of 8 rather than 10 and the BPS given in
	// 2 octets rather than 4."
	m, v, r := parseMessage(hx(t, peerICCN+"0008 0000 0026 2580"), nil)
	if v != verdictAccept || r != (result{}) {
		t.Fatalf("Rx Connect Speed of Length 8: verdict %d, result %+v", v, r)
	}
	if _, ok := m.value(0, attrRxConnectSpeed); ok {
		t.Fatal("the malformed AVP is still in the message")
	}
	if len(m.dropped) != 1 || m.dropped[0].typ != attrRxConnectSpeed || !bytes.Equal(m.dropped[0].value, []byte{0x25, 0x80}) {
		t.Fatalf("the malformed AVP is not there to be logged: %+v", m.dropped)
	}
	if speed, ok := m.u32(attrTxConnectSpeed); !ok || speed != 1000000000 {
		t.Fatalf("the rest of the message: Tx Connect Speed %d, %v", speed, ok)
	}

	lengthWrong, outOfRange := general(2, ""), general(3, "")
	ends := []struct {
		name string
		wire string
		want result
	}{
		// The M bit received decides, not the one 4.4 gives the AVP.
		{"Rx Connect Speed of Length 8 sent with M set", peerICCN + "8008 0000 0026 2580", lengthWrong},
		{"Tx Connect Speed of Length 8", "8008 0000 0000 000c" + "8008 0000 0018 2580" + "800a 0000 0013 0000 0001", lengthWrong},
		{"Host Name of Length 6", peerSCCRQ + "8006 0000 0007", lengthWrong},
		{"Sequencing Required with a value", peerICCN + "8007 0000 0027 01", lengthWrong},
		// 4.4.2: Length 8, 10, or 10 plus the message; 9 is none.
		{"Result Code of Length 9", "8008 0000 0000 0004" + "8008 0000 0009 0064" + "8009 0000 0001 0001 00", lengthWrong},
		// Design reading 22: a Receive Window Size of 0.
		{"Receive Window Size 0", peerSCCRQ + "8008 0000 000a 0000", outOfRange},
		// A Length that loses the AVP's end is not recoverable by any
		// M bit: M is clear on all three.
		{"Length under 6", peerSCCRQ + "0005 0000 0026 00", lengthWrong},
		{"Length past the message", peerSCCRQ + "000c 0000 0026 0000", lengthWrong},
		{"fewer octets than a header", peerSCCRQ + "0008 00", lengthWrong},
	}
	for _, c := range ends {
		_, v, r := parseMessage(hx(t, c.wire), nil)
		if v != verdictEnd || r != c.want {
			t.Errorf("%s: verdict %d, result %+v", c.name, v, r)
		}
	}

	// The same malformed values with M clear are ignored and the
	// message accepted.
	for name, wire := range map[string]string{
		"Receive Window Size 0":   peerSCCRQ + "0008 0000 000a 0000",
		"Firmware Revision short": peerSCCRQ + "0007 0000 0006 01",
	} {
		m, v, _ := parseMessage(hx(t, wire), nil)
		if v != verdictAccept || len(m.dropped) != 1 {
			t.Errorf("%s with M clear: verdict %d, dropped %d", name, v, len(m.dropped))
		}
	}

	// The first problem is the one sent, and the AVPs after it are
	// still read: the peer's Assigned Tunnel ID follows the bad AVP
	// here.
	m, v, r = parseMessage(hx(t, "8008 0000 0000 0001"+
		"8009 0000 0002 010000"+
		"8008 0000 000a 0000"+
		"800a 0000 0007 6c6e7331"+
		"800a 0000 0003 0000 0003"+
		"8008 0000 0009 0064"), nil)
	if v != verdictEnd || r != lengthWrong {
		t.Fatalf("two problems: verdict %d, result %+v", v, r)
	}
	if id, ok := m.u16(attrAssignedTunnelID); !ok || id != 100 {
		t.Fatalf("the AVPs after the bad one: Assigned Tunnel ID %d, %v", id, ok)
	}

	// L2TP-153: nothing malformed leaves. A value outside the AVP's
	// lengths, a Result Code with half an Error Code and a message the
	// 16 bit Length cannot hold are refused.
	big := make([]avp, 65)
	for i := range big {
		big[i] = avp{vendor: 9, typ: 1, value: make([]byte, 1017)}
	}
	for name, bad := range map[string]message{
		"Host Name with no octets":       {typ: msgSCCRQ, avps: []avp{avpOctets(attrHostName, nil)}},
		"Assigned Tunnel ID of 4 octets": {typ: msgSCCRQ, avps: []avp{avpU32(attrAssignedTunnelID, 1)}},
		"Result Code of 3 octets":        {typ: msgCDN, avps: []avp{avpOctets(attrResultCode, []byte{0, 1, 0})}},
		"a message over 65535 octets":    {typ: msgICCN, avps: big},
	} {
		if b, err := bad.marshal(header{}, nil); err == nil {
			t.Errorf("%s was built: %d octets", name, len(b))
		}
	}
	// A vendor's attribute that shares a number with one of 4.4's is
	// not held to its lengths.
	if _, err := (message{typ: msgHello, avps: []avp{{vendor: 9, typ: attrAssignedTunnelID, value: []byte{1}}}}).marshal(header{}, nil); err != nil {
		t.Fatalf("a vendor's AVP was refused: %v", err)
	}
}

// rfc2661 7.1, "a message that is missing a required AVP" is
// malformed; code table row S14: result 2, error 6, the AVP named.
func TestAMessageWithoutARequiredAvpEndsWithError6NamingIt(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want string
		call bool
	}{
		{"SCCRQ without Host Name (6.1)",
			"8008 0000 0000 0001" + "8008 0000 0002 0100" + "800a 0000 0003 0000 0003" + "8008 0000 0009 0064",
			"missing Host Name", false},
		{"SCCRP with nothing (6.2)", "8008 0000 0000 0002", "missing Protocol Version", false},
		{"StopCCN without Result Code (6.4)", "8008 0000 0000 0004" + "8008 0000 0009 0064", "missing Result Code", false},
		{"ICRQ without Call Serial Number (6.6)", "8008 0000 0000 000a" + "8008 0000 000e 0005", "missing Call Serial Number", true},
		{"ICCN without Framing Type (6.8)", "8008 0000 0000 000c" + "800a 0000 0018 3b9a ca00", "missing Framing Type", true},
		{"CDN without Assigned Session ID (6.12)", "8008 0000 0000 000e" + "8008 0000 0001 0003", "missing Assigned Session ID", true},
		{"WEN without Call Errors (6.13)", "8008 0000 0000 000f", "missing Call Errors", true},
		{"SLI without ACCM (6.14)", "8008 0000 0000 0010", "missing ACCM", true},
		// A required AVP that was malformed with M clear was ignored,
		// so it is missing.
		{"ICRP whose Assigned Session ID is malformed with M clear (6.7)", "8008 0000 0000 000b" + "0007 0000 000e 05", "missing Assigned Session ID", true},
	}
	for _, c := range cases {
		m, v, r := parseMessage(hx(t, c.wire), nil)
		if v != verdictEnd || r != general(6, c.want) {
			t.Errorf("%s: verdict %d, result %+v", c.name, v, r)
		}
		if m.typ.ofCall() != c.call {
			t.Errorf("%s: ofCall %v", c.name, m.typ.ofCall())
		}
	}

	// The messages that require the Message Type alone, and each
	// message with exactly what section 6 requires, are accepted.
	for name, wire := range map[string]string{
		"SCCCN (6.3)": "8008 0000 0000 0003",
		"HELLO (6.5)": "8008 0000 0000 0006",
		"SCCRQ (6.1)": peerSCCRQ,
		"ICRQ (6.6)":  peerICRQ,
		"ICCN (6.8)":  peerICCN,
		"OCRQ (6.9)": "8008 0000 0000 0007" + "8008 0000 000e 0005" + "800a 0000 000f 0000 0001" +
			"800a 0000 0010 0000 2580" + "800a 0000 0011 0000 fa00" + "800a 0000 0012 0000 0001" +
			"800a 0000 0013 0000 0001" + "8009 0000 0015 313233",
	} {
		if _, v, r := parseMessage(hx(t, wire), nil); v != verdictAccept {
			t.Errorf("%s: verdict %d, result %+v", name, v, r)
		}
	}
}

// The typed readers answer only for a value of their own size, so a
// caller cannot read a 4 octet mask as an id.
func TestTypedReadersAnswerOnlyForTheirSize(t *testing.T) {
	m, v, _ := parseMessage(hx(t, peerSCCRQ), nil)
	if v != verdictAccept {
		t.Fatalf("verdict %d", v)
	}
	if got, ok := m.u16(attrProtocolVersion); !ok || got != protocolVersion {
		t.Fatalf("Protocol Version %#04x, %v", got, ok)
	}
	if got, ok := m.u32(attrFramingCapabilities); !ok || got != framingSync|framingAsync {
		t.Fatalf("Framing Capabilities %#x, %v", got, ok)
	}
	if _, ok := m.u16(attrFramingCapabilities); ok {
		t.Fatal("a 4 octet value was read as 2")
	}
	if _, ok := m.u32(attrAssignedTunnelID); ok {
		t.Fatal("a 2 octet value was read as 4")
	}
	if _, ok := m.u16(attrReceiveWindowSize); ok {
		t.Fatal("an absent AVP was read")
	}
	if _, ok := m.u32(attrBearerCapabilities); ok {
		t.Fatal("an absent AVP was read")
	}
}

// L2TP-133: rfc2661 6.0, "Any 'reserved' or 'empty' fields MUST be
// sent as 0 values"; 3.1 and 4.1 for the reserved bits of the header
// and of every AVP.
func TestReservedBitsAreSentAsZero(t *testing.T) {
	var avps []avp
	for _, row := range every44(t) {
		a := row.a
		// Hiding sets H on what may be hidden and must leave the
		// reserved bits alone.
		a.hide = row.typ >= attrProxyAuthenType && row.typ <= attrProxyAuthenResponse
		avps = append(avps, a)
	}
	b, err := message{typ: msgICCN, avps: avps}.marshal(header{tunnelID: 0xffff, sessionID: 0xffff, ns: 0xffff, nr: 0xffff}, []byte("tunnel-secret"))
	if err != nil {
		t.Fatal(err)
	}
	// Figure 3.1's x bits.
	if word := uint16(b[0])<<8 | uint16(b[1]); word&0x34f0 != 0 {
		t.Fatalf("header reserved bits: %#04x", word)
	}
	hidden := 0
	for _, a := range walk(t, b[12:]) {
		// Figure 4.1's rsvd bits.
		if a.word&0x3c00 != 0 {
			t.Errorf("attribute %d: reserved bits in %#04x", a.typ, a.word)
		}
		if a.word&0x4000 != 0 {
			hidden++
		}
	}
	if hidden != 5 {
		t.Fatalf("%d AVPs hidden, the five proxy authentication AVPs were asked for", hidden)
	}
}
