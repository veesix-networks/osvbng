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

// The peer's side of every codec test is octets written out from the
// figures and numbers of rfc2661, never the output of the encoder
// under test.

// hx is wire octets written as hex, spaces between fields.
func hx(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

// A ZLB as a peer sends it (3.1, figure 3.1): T, L and S set, Ver 2,
// Length 12, Tunnel ID 0x0102, Session ID 0x0304, Ns 0x0506, Nr
// 0x0708.
const peerZLB = "c802 000c 0102 0304 0506 0708"

// L2TP-3: rfc2661 3.0 and 6.0, "All values are placed into their
// respective fields and sent in network order (high order octets
// first)".
func TestEveryHeaderAndAvpFieldIsInNetworkOrder(t *testing.T) {
	m := message{typ: msgSCCRQ, avps: []avp{
		avpU16(attrAssignedTunnelID, 0x1122),
		avpU32(attrFramingCapabilities, 0x00000003),
	}}
	got, err := m.marshal(header{tunnelID: 0x0102, sessionID: 0x0304, ns: 0x0506, nr: 0x0708}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := hx(t, "c802 0026 0102 0304 0506 0708"+
		"8008 0000 0000 0001"+
		"8008 0000 0009 1122"+
		"800a 0000 0003 0000 0003")
	if !bytes.Equal(got, want) {
		t.Fatalf("built\n %x\nwant\n %x", got, want)
	}

	h, body, drop := parseHeader(want)
	if drop != headerOK {
		t.Fatalf("parse dropped the message: %q", drop)
	}
	if h != (header{tunnelID: 0x0102, sessionID: 0x0304, ns: 0x0506, nr: 0x0708}) {
		t.Fatalf("header read as %+v", h)
	}
	// The required AVPs of an SCCRQ are not all here, which does not
	// stop the ones present from being read.
	pm, _, _ := parseMessage(body, nil)
	if pm.typ != msgSCCRQ {
		t.Fatalf("message type read as %d", pm.typ)
	}
	if v, ok := pm.u16(attrAssignedTunnelID); !ok || v != 0x1122 {
		t.Fatalf("2 octet value read as %#x, %v", v, ok)
	}
	if v, ok := pm.u32(attrFramingCapabilities); !ok || v != 3 {
		t.Fatalf("4 octet value read as %#x, %v", v, ok)
	}
}

// L2TP-4, L2TP-5: rfc2661 3.1, one header format parsed by its bits,
// T "1 for a control message".
func TestControlHeaderIsParsedByItsBits(t *testing.T) {
	h, body, drop := parseHeader(hx(t, peerZLB))
	if drop != headerOK {
		t.Fatalf("a control header was dropped: %q", drop)
	}
	if h.tunnelID != 0x0102 || h.sessionID != 0x0304 || h.ns != 0x0506 || h.nr != 0x0708 {
		t.Fatalf("header read as %+v", h)
	}
	if len(body) != 0 {
		t.Fatalf("a ZLB has no AVPs, read %d octets", len(body))
	}

	built := header{}.marshal(nil)
	if built[0]&0x80 == 0 {
		t.Fatalf("T is clear on a control message built: %x", built)
	}

	// A data message: T clear, here with L and S set so that only the
	// T bit differs from a control header.
	if _, _, drop := parseHeader(hx(t, "4802 000c 0102 0304 0506 0708")); drop != dropNotControl {
		t.Fatalf("a data message was read as control: %q", drop)
	}
}

// L2TP-7: rfc2661 3.1, "All reserved bits MUST be set to 0 on outgoing
// messages and ignored on incoming messages."
func TestReservedHeaderBitsAreZeroOnBuildAndIgnoredOnParse(t *testing.T) {
	// Figure 3.1: the x bits are bits 2, 3, 5 and 8 to 11 of the first
	// word.
	const reserved = 0x34f0
	built := header{tunnelID: 0xffff, sessionID: 0xffff, ns: 0xffff, nr: 0xffff}.marshal(nil)
	if word := uint16(built[0])<<8 | uint16(built[1]); word&reserved != 0 {
		t.Fatalf("reserved bits set on build: %#04x", word)
	}

	h, _, drop := parseHeader(hx(t, "fcf2 000c 0102 0304 0506 0708"))
	if drop != headerOK {
		t.Fatalf("a header with reserved bits set was dropped: %q", drop)
	}
	if h.tunnelID != 0x0102 || h.nr != 0x0708 {
		t.Fatalf("header read as %+v", h)
	}
}

// L2TP-9, L2TP-17: rfc2661 3.1, "The O bit MUST be set to 0 (zero) for
// control messages", so no Offset Size field exists in one.
func TestControlHeaderNeverCarriesAnOffset(t *testing.T) {
	built := header{tunnelID: 1, sessionID: 2, ns: 3, nr: 4}.marshal(nil)
	if built[0]&0x02 != 0 {
		t.Fatalf("O is set on a control message built: %x", built)
	}
	if len(built) != 12 {
		t.Fatalf("a control header is 12 octets with no Offset Size, built %d", len(built))
	}

	// A peer's control message with O set and an Offset Size of 0.
	if _, _, drop := parseHeader(hx(t, "ca02 000e 0102 0304 0506 0708 0000")); drop != dropOffset {
		t.Fatalf("a control message with O set: %q", drop)
	}
}

// L2TP-10: rfc2661 3.1, "The P bit MUST be set to 0 for all control
// messages."
func TestControlHeaderHasThePriorityBitClear(t *testing.T) {
	built := header{tunnelID: 1, sessionID: 2, ns: 3, nr: 4}.marshal(nil)
	if built[0]&0x01 != 0 {
		t.Fatalf("P is set on a control message built: %x", built)
	}
	if _, _, drop := parseHeader(hx(t, "c902 000c 0102 0304 0506 0708")); drop != dropPriority {
		t.Fatalf("a control message with P set: %q", drop)
	}
}

// L2TP-104: rfc2661 3.1, the Tunnel ID and Session ID of a message are
// "that of the intended recipient, not the sender", at octets 4 and 6.
func TestControlHeaderCarriesThePeersTunnelAndSessionId(t *testing.T) {
	const peerTunnel, peerSession = 0xbeef, 0xcafe
	built := header{tunnelID: peerTunnel, sessionID: peerSession, ns: 1, nr: 2}.marshal(nil)
	if !bytes.Equal(built, hx(t, "c802 000c beef cafe 0001 0002")) {
		t.Fatalf("built %x", built)
	}

	// Before the peer has assigned them both are zero (4.4.3, 4.4.4).
	built = header{}.marshal(nil)
	if !bytes.Equal(built[4:8], []byte{0, 0, 0, 0}) {
		t.Fatalf("ids before assignment: %x", built[4:8])
	}
}

// L2TP-151: rfc2661 7.1, "A control message with a malformed header
// should be discarded." Each way a header can be malformed has its
// own reason, which is what the drop is counted under.
func TestAMalformedControlHeaderIsDiscardedAndCounted(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want headerDrop
	}{
		{"no datagram", "", dropShort},
		{"shorter than a control header", "c802 000b 0102 0304 0506 07", dropShort},
		{"L2F, Ver 1 (8.1)", "c801 000c 0102 0304 0506 0708", dropVersion},
		{"L2TPv3, Ver 3", "c803 000c 0102 0304 0506 0708", dropVersion},
		{"T clear", "4802 000c 0102 0304 0506 0708", dropNotControl},
		{"L clear", "8802 000c 0102 0304 0506 0708", dropNoLength},
		{"S clear", "c002 000c 0102 0304 0506 0708", dropNoSequence},
		{"O set", "ca02 000c 0102 0304 0506 0708", dropOffset},
		{"P set", "c902 000c 0102 0304 0506 0708", dropPriority},
		{"Length under the datagram", "c802 000c 0102 0304 0506 0708 00", dropLengthWrong},
		{"Length over the datagram", "c802 000d 0102 0304 0506 0708", dropLengthWrong},
		{"Length under the header", "c802 0006 0102 0304 0506 0708", dropLengthWrong},
	}
	counted := map[headerDrop]int{}
	for _, c := range cases {
		h, body, drop := parseHeader(hx(t, c.wire))
		if drop != c.want {
			t.Errorf("%s: dropped as %q, want %q", c.name, drop, c.want)
		}
		if h != (header{}) || body != nil {
			t.Errorf("%s: a discarded message still gave %+v and %x", c.name, h, body)
		}
		counted[drop]++
	}
	// Eight reasons, each distinct and none the accepted value.
	if len(counted) != 8 || counted[headerOK] != 0 {
		t.Fatalf("drops counted by reason: %v", counted)
	}
	if counted[dropShort] != 2 || counted[dropVersion] != 2 || counted[dropLengthWrong] != 3 {
		t.Fatalf("drops counted by reason: %v", counted)
	}
}
