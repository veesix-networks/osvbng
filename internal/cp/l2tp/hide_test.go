// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"testing"
)

// The secret and Random Vector of every hiding test. 4.3's first
// hash over Attribute 33 (Proxy Authen Response), this secret and
// this vector was computed apart from this package:
//
//	printf '\000\041tunnel-secret0123456789abcdef' | md5sum
const (
	hideSecret = "tunnel-secret"
	hideVector = "0123456789abcdef"
	hideB1Of33 = "ecc63ff70d80207ede4029d6ec7a5278"
)

// peerHide is rfc2661 4.3 as the text states it, written here for the
// peer's side: b1 = MD5(attribute + S + RV), c(1) = p1 xor b1, bi =
// MD5(S + c(i-1)), c(i) = pi xor bi, over a Hidden AVP Subformat the
// caller has laid out.
func peerHide(typ uint16, secret, rv string, subformat []byte) []byte {
	b := md5.Sum(append([]byte{byte(typ >> 8), byte(typ)}, secret+rv...))
	var out []byte
	for len(subformat) > 0 {
		n := min(16, len(subformat))
		c := make([]byte, n)
		for i := range c {
			c[i] = subformat[i] ^ b[i]
		}
		out = append(out, c...)
		subformat = subformat[n:]
		b = md5.Sum(append([]byte(secret), c...))
	}
	return out
}

// peerAVP frames one AVP by figure 4.1 with the flag bits given.
func peerAVP(flags uint16, typ uint16, value []byte) string {
	word := flags | uint16(6+len(value))
	return hex.EncodeToString(append([]byte{byte(word >> 8), byte(word), 0, 0, byte(typ >> 8), byte(typ)}, value...))
}

// L2TP-28, L2TP-29: rfc2661 4.3, the Hidden AVP Subformat and the MD5
// and XOR chain over 16 octet segments.
func TestHidingFollowsThe43ChainSegmentBySegment(t *testing.T) {
	secret, rv := []byte(hideSecret), []byte(hideVector)

	// Twenty octets: a subformat of 22, so a full first segment and a
	// second of 6.
	value := []byte("abcdefghijklmnopqrst")
	sub := append([]byte{0x00, 0x14}, value...)
	b1 := hx(t, hideB1Of33)
	c1 := make([]byte, 16)
	for i := range c1 {
		c1[i] = sub[i] ^ b1[i]
	}
	// "a second one-way MD5 hash is calculated over a stream of octets
	// consisting of the shared secret followed by the result of the
	// first XOR."
	b2 := md5.Sum(append([]byte(hideSecret), c1...))
	c2 := make([]byte, 6)
	for i := range c2 {
		c2[i] = sub[16+i] ^ b2[i]
	}
	want := append(append([]byte{}, c1...), c2...)

	got := hideValue(attrProxyAuthenResponse, secret, rv, value)
	if !bytes.Equal(got, want) {
		t.Fatalf("hidden\n %x\nwant\n %x", got, want)
	}
	// No Padding: the value grows by the Length of Original Value
	// field alone.
	if len(got) != len(value)+2 {
		t.Fatalf("hidden value of %d octets for %d", len(got), len(value))
	}
	clear, ok := unhideValue(attrProxyAuthenResponse, secret, rv, want)
	if !ok || !bytes.Equal(clear, value) {
		t.Fatalf("unhidden %q, %v", clear, ok)
	}

	// "If the Hidden AVP Subformat is less than 16 octets ... only the
	// actual octets present in the Subformat are modified, and the
	// length of the AVP is not altered."
	short := hideValue(attrProxyAuthenResponse, secret, rv, []byte("pw"))
	wantShort := []byte{0x00 ^ b1[0], 0x02 ^ b1[1], 'p' ^ b1[2], 'w' ^ b1[3]}
	if !bytes.Equal(short, wantShort) {
		t.Fatalf("short value hidden as %x, want %x", short, wantShort)
	}

	// Three segments, and a subformat of exactly 16 and of exactly 32
	// octets, against the chain as the text states it.
	for _, n := range []int{0, 14, 30, 40} {
		value := bytes.Repeat([]byte{0xa5}, n)
		sub := append([]byte{byte(n >> 8), byte(n)}, value...)
		want := peerHide(33, hideSecret, hideVector, sub)
		if got := hideValue(attrProxyAuthenResponse, secret, rv, value); !bytes.Equal(got, want) {
			t.Fatalf("%d octets hidden\n %x\nwant\n %x", n, got, want)
		}
		if clear, ok := unhideValue(attrProxyAuthenResponse, secret, rv, want); !ok || !bytes.Equal(clear, value) {
			t.Fatalf("%d octets unhidden as %x, %v", n, clear, ok)
		}
	}

	// The Attribute number is in the first hash: the same value under
	// another attribute hides to other octets.
	if other := hideValue(attrProxyAuthenName, secret, rv, value); bytes.Equal(other, want) {
		t.Fatal("the attribute number is not in the hash")
	}
}

// L2TP-28, L2TP-29: rfc2661 4.3, "Padding does NOT alter the value
// placed in the Length of Original Attribute Value field, but does
// alter the length of the resultant AVP".
func TestAHiddenValueWithPaddingIsUnhiddenToItsOriginalLength(t *testing.T) {
	secret, rv := []byte(hideSecret), []byte(hideVector)

	// 4.3's example: a value of 4 octets with 12 of Padding, "the AVP
	// length will be 6 + 4 + 2 + 12 = 24 octets".
	sub := append([]byte{0x00, 0x04, 'u', 's', 'e', 'r'}, bytes.Repeat([]byte{0xee}, 12)...)
	hidden := peerHide(30, hideSecret, hideVector, sub)
	if len(hidden)+6 != 24 {
		t.Fatalf("the example's AVP is %d octets", len(hidden)+6)
	}
	clear, ok := unhideValue(attrProxyAuthenName, secret, rv, hidden)
	if !ok || string(clear) != "user" {
		t.Fatalf("unhidden %q, %v", clear, ok)
	}

	// The same AVP in a peer's ICCN.
	wire := peerICCN + peerAVP(0x8000, 36, rv) + peerAVP(0x4000, 30, hidden)
	m, v, r := parseMessage(hx(t, wire), secret)
	if v != verdictAccept {
		t.Fatalf("verdict %d, result %+v", v, r)
	}
	if name, ok := m.value(0, attrProxyAuthenName); !ok || string(name) != "user" {
		t.Fatalf("Proxy Authen Name %q, %v", name, ok)
	}

	// A value that cannot hold the subformat, or whose Length of
	// Original Value is more than it holds, is not unhidden. With M
	// clear the AVP is ignored (7.1), with M set the call ends with
	// "Length is wrong".
	tooLong := peerHide(30, hideSecret, hideVector, []byte{0x00, 0x05, 'u', 's', 'e', 'r'})
	for name, hidden := range map[string][]byte{
		"one octet": {0x7f},
		"Length of Original Value 5 over 4 octets": tooLong,
	} {
		if _, ok := unhideValue(attrProxyAuthenName, secret, rv, hidden); ok {
			t.Errorf("%s was unhidden", name)
		}
		m, v, _ := parseMessage(hx(t, peerICCN+peerAVP(0x8000, 36, rv)+peerAVP(0x4000, 30, hidden)), secret)
		if v != verdictAccept || len(m.dropped) != 1 {
			t.Errorf("%s with M clear: verdict %d, dropped %d", name, v, len(m.dropped))
		}
		_, v, r := parseMessage(hx(t, peerICCN+peerAVP(0x8000, 36, rv)+peerAVP(0xc000, 30, hidden)), secret)
		if v != verdictEnd || r != general(2, "") {
			t.Errorf("%s with M set: verdict %d, result %+v", name, v, r)
		}
	}

	// An AVP of fixed Length is held to it after unhiding: a hidden
	// Assigned Session ID whose original value is 3 octets.
	bad := peerHide(14, hideSecret, hideVector, []byte{0x00, 0x03, 1, 2, 3})
	_, v, r = parseMessage(hx(t, "8008 0000 0000 000b"+peerAVP(0x8000, 36, rv)+peerAVP(0xc000, 14, bad)), secret)
	if v != verdictEnd || r != general(2, "") {
		t.Fatalf("a hidden AVP of the wrong length: verdict %d, result %+v", v, r)
	}
}

// proxyICCN is an ICCN with the proxy authentication AVPs asked to be
// hidden, as lac.go builds one under avp-hiding PROXY_AUTHENTICATION
// (design reading 11).
func proxyICCN() message {
	name := avpOctets(attrProxyAuthenName, []byte("user"))
	name.hide = true
	response := avpOctets(attrProxyAuthenResponse, []byte("a password longer than one segment"))
	response.hide = true
	return message{typ: msgICCN, avps: []avp{
		avpU32(attrTxConnectSpeed, 1000000000),
		avpU32(attrFramingType, framingSync),
		avpU16(attrProxyAuthenType, 3),
		name,
		avpU16(attrProxyAuthenID, 1),
		response,
	}}
}

// L2TP-27, L2TP-30, L2TP-35: rfc2661 4.3, a Random Vector AVP "MUST
// precede the first AVP having an H bit of 1"; "The same random vector
// may be used for more than one hidden AVP in the same message";
// 4.4.1, its M bit is set and it is never hidden.
func TestOneRandomVectorPrecedesTheFirstHiddenAvp(t *testing.T) {
	avps := walk(t, body(t, proxyICCN(), []byte(hideSecret)))

	// Message Type, Tx Connect Speed, Framing Type, Proxy Authen Type,
	// then the vector before the first hidden AVP.
	var order []uint16
	for _, a := range avps {
		order = append(order, a.typ)
	}
	if want := []uint16{0, 24, 19, 29, 36, 30, 32, 33}; len(order) != len(want) {
		t.Fatalf("AVP order %v, want %v", order, want)
	} else {
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("AVP order %v, want %v", order, want)
			}
		}
	}
	vector := avps[4]
	// 16 random octets, M set, H clear: Length 22.
	if vector.word != 0x8016 || vector.vendor != 0 {
		t.Fatalf("Random Vector AVP %+v", vector)
	}

	// Both hidden AVPs are hidden with that one vector.
	name, response := avps[5], avps[7]
	if name.word&0x4000 == 0 || response.word&0x4000 == 0 {
		t.Fatalf("H is clear on a hidden AVP: %#04x, %#04x", name.word, response.word)
	}
	if want := peerHide(30, hideSecret, string(vector.value), append([]byte{0, 4}, "user"...)); !bytes.Equal(name.value, want) {
		t.Fatalf("Proxy Authen Name hidden as %x, want %x", name.value, want)
	}
	if want := peerHide(33, hideSecret, string(vector.value), append([]byte{0, 34}, "a password longer than one segment"...)); !bytes.Equal(response.value, want) {
		t.Fatalf("Proxy Authen Response hidden as %x, want %x", response.value, want)
	}

	// Each message draws its own vector.
	again := walk(t, body(t, proxyICCN(), []byte(hideSecret)))
	if bytes.Equal(again[4].value, vector.value) {
		t.Fatal("two messages carry the same Random Vector")
	}

	// A message that hides nothing carries no vector.
	for _, a := range walk(t, body(t, message{typ: msgICCN, avps: proxyICCN().avps[:3]}, []byte(hideSecret))) {
		if a.typ == 36 {
			t.Fatal("a Random Vector in a message with no hidden AVP")
		}
	}

	// The far end reads the message back with the secret.
	m, v, r := parseMessage(body(t, proxyICCN(), []byte(hideSecret)), []byte(hideSecret))
	if v != verdictAccept {
		t.Fatalf("verdict %d, result %+v", v, r)
	}
	if got, _ := m.value(0, attrProxyAuthenResponse); string(got) != "a password longer than one segment" {
		t.Fatalf("Proxy Authen Response read back as %q", got)
	}
}

// L2TP-26: rfc2661 4.3, "The H bit MUST only be set if a shared secret
// exists between the LAC and LNS."
func TestHBitIsSetOnlyWhenTheTunnelHasASecret(t *testing.T) {
	// No secret: the AVPs asked to be hidden go in clear, no H bit and
	// no Random Vector.
	for _, secret := range [][]byte{nil, {}} {
		for _, a := range walk(t, body(t, proxyICCN(), secret)) {
			if a.word&0x4000 != 0 {
				t.Fatalf("H is set on attribute %d with no secret", a.typ)
			}
			if a.typ == 36 {
				t.Fatal("a Random Vector with no secret")
			}
			if a.typ == 30 && string(a.value) != "user" {
				t.Fatalf("Proxy Authen Name %q", a.value)
			}
		}
	}

	// A secret: H is set on the AVPs asked for and on no other.
	for _, a := range walk(t, body(t, proxyICCN(), []byte(hideSecret))) {
		if asked := a.typ == 30 || a.typ == 33; (a.word&0x4000 != 0) != asked {
			t.Fatalf("attribute %d: flags %#04x", a.typ, a.word)
		}
	}
}

// L2TP-31: rfc2661 4.3, "On receipt, the random vector is taken from
// the last Random Vector AVP encountered in the message prior to the
// AVP to be unhidden."
func TestUnhidingUsesTheLastRandomVectorBeforeTheAvp(t *testing.T) {
	secret := []byte(hideSecret)
	const second = "a second random vector"
	name := peerHide(30, hideSecret, hideVector, append([]byte{0, 4}, "user"...))
	response := peerHide(33, hideSecret, second, append([]byte{0, 6}, "secret"...))

	// Two vectors, each before the AVP it hides.
	wire := peerICCN +
		peerAVP(0x8000, 36, []byte(hideVector)) + peerAVP(0x4000, 30, name) +
		peerAVP(0x8000, 36, []byte(second)) + peerAVP(0x4000, 33, response)
	m, v, r := parseMessage(hx(t, wire), secret)
	if v != verdictAccept || len(m.dropped) != 0 {
		t.Fatalf("verdict %d, result %+v, dropped %d", v, r, len(m.dropped))
	}
	if got, ok := m.value(0, attrProxyAuthenName); !ok || string(got) != "user" {
		t.Fatalf("Proxy Authen Name %q, %v", got, ok)
	}
	if got, ok := m.value(0, attrProxyAuthenResponse); !ok || string(got) != "secret" {
		t.Fatalf("Proxy Authen Response %q, %v", got, ok)
	}
	for _, a := range m.avps {
		if hidden := a.typ == attrProxyAuthenName || a.typ == attrProxyAuthenResponse; a.hide != hidden {
			t.Fatalf("attribute %d: arrived hidden %v", a.typ, a.hide)
		}
	}

	// The response hidden with the first vector and read with the
	// second, the last before it, does not come out as it went in.
	stale := peerHide(33, hideSecret, hideVector, append([]byte{0, 6}, "secret"...))
	m, _, _ = parseMessage(hx(t, peerICCN+
		peerAVP(0x8000, 36, []byte(hideVector))+
		peerAVP(0x8000, 36, []byte(second))+peerAVP(0x4000, 33, stale)), secret)
	if got, _ := m.value(0, attrProxyAuthenResponse); string(got) == "secret" {
		t.Fatal("an earlier Random Vector was used")
	}

	// A hidden AVP with no Random Vector before it, or on a tunnel
	// with no secret, cannot be read: it is an AVP we do not recognize
	// (4.1), ignored with M clear and the end of the call with M set.
	unreadable := []struct {
		name   string
		wire   string
		secret []byte
	}{
		{"no vector before it", peerICCN + peerAVP(0x4000, 30, name) + peerAVP(0x8000, 36, []byte(hideVector)), secret},
		{"no secret", peerICCN + peerAVP(0x8000, 36, []byte(hideVector)) + peerAVP(0x4000, 30, name), nil},
	}
	for _, c := range unreadable {
		m, v, _ := parseMessage(hx(t, c.wire), c.secret)
		if v != verdictAccept || len(m.dropped) != 1 || m.dropped[0].typ != attrProxyAuthenName {
			t.Errorf("%s, M clear: verdict %d, dropped %+v", c.name, v, m.dropped)
		}
		if _, ok := m.value(0, attrProxyAuthenName); ok {
			t.Errorf("%s: the hidden octets were handed on as a value", c.name)
		}
	}
	_, v, r = parseMessage(hx(t, peerICCN+peerAVP(0xc000, 14, []byte{1, 2, 3, 4})), nil)
	if v != verdictEnd || r != general(8, "vendor 0 attribute 14") {
		t.Fatalf("hidden with M set and no secret: verdict %d, result %+v", v, r)
	}
}
