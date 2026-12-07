// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"testing"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// rfc2865 7.1 and 7.2, the worked packets with the secret xyzzy5461:
// the codec rebuilds the Access-Requests byte for byte (the
// User-Password hiding of 5.2 and the CHAP-Password of 5.3 included)
// and accepts the Accepts by their Response Authenticators (sec 3).
func TestCodecRoundTripsTheRfc2865WorkedPackets(t *testing.T) {
	secret := []byte("xyzzy5461")
	req71 := mustHex(t, `01 00 00 38 0f 40 3f 94 73 97 80 57 bd 83 d5 cb 98 f4 22 7a 01 06 6e 65 6d 6f 02 12 0d be 70 8d
	 93 d4 13 ce 31 96 e4 3f 78 2a 0a ee 04 06 c0 a8 01 10 05 06 00 00 00 03`)
	p := &radius.Packet{Code: radius.CodeAccessRequest, Identifier: 0, Secret: secret}
	copy(p.Authenticator[:], req71[4:20])
	rfc2865.UserName_AddString(p, "nemo")
	rfc2865.UserPassword_AddString(p, "arctangent")
	rfc2865.NASIPAddress_Add(p, net.IPv4(192, 168, 1, 16))
	rfc2865.NASPort_Add(p, 3)
	if b, _ := p.Encode(); !bytes.Equal(b, req71) {
		t.Fatalf("7.1 request\n got %x\nwant %x", b, req71)
	}
	acc71 := mustHex(t, `02 00 00 26 86 fe 22 0e 76 24 ba 2a 10 05 f6 bf 9b 55 e0 b2 06 06 00 00 00 01 0f 06 00 00 00 00
	 0e 06 c0 a8 01 03`)
	if _, err := verify(acc71, req71, secret, false); err != nil {
		t.Fatalf("7.1 accept: %v", err)
	}
	req72 := mustHex(t, `01 01 00 47 2a ee 86 f0 8d 0d 55 96 9c a5 97 8e 0d 33 67 a2 01 08 66 6c 6f 70 73 79 03 13 16 e9
	 75 57 c3 16 18 58 95 f2 93 ff 63 44 07 72 75 04 06 c0 a8 01 10 05 06 00 00 00 14 06 06 00 00 00 02 07 06 00 00 00 01`)
	p = &radius.Packet{Code: radius.CodeAccessRequest, Identifier: 1, Secret: secret}
	copy(p.Authenticator[:], req72[4:20])
	rfc2865.UserName_AddString(p, "flopsy")
	rfc2865.CHAPPassword_Add(p, req72[30:47])
	rfc2865.NASIPAddress_Add(p, net.IPv4(192, 168, 1, 16))
	rfc2865.NASPort_Add(p, 20)
	rfc2865.ServiceType_Add(p, rfc2865.ServiceType_Value_FramedUser)
	rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_PPP)
	if b, _ := p.Encode(); !bytes.Equal(b, req72) {
		t.Fatalf("7.2 request\n got %x\nwant %x", b, req72)
	}
	acc72 := mustHex(t, `02 01 00 38 15 ef bc 7d ab 26 cf a3 dc 34 d9 c0 3c 86 01 a4 06 06 00 00 00 02 07 06 00 00 00 01
	 08 06 ff ff ff fe 0a 06 00 00 00 02 0d 06 00 00 00 01 0c 06 00 00 05 dc`)
	reply, err := verify(acc72, req72, secret, false)
	if err != nil {
		t.Fatalf("7.2 accept: %v", err)
	}
	if ip := rfc2865.FramedIPAddress_Get(reply); !ip.Equal(net.IPv4(255, 255, 255, 254)) {
		t.Fatalf("7.2 Framed-IP-Address %v", ip)
	}
}

// rfc2865 sec 3 and 5: a reply shorter than 20 octets, one shorter
// than its Length, one with an attribute length outside 2..remaining
// is discarded as malformed; octets beyond Length are padding and the
// authenticators run over Length octets only.
func TestLengthAndPaddingRules(t *testing.T) {
	secret := []byte("xyzzy5461")
	req := mustHex(t, `01 00 00 38 0f 40 3f 94 73 97 80 57 bd 83 d5 cb 98 f4 22 7a 01 06 6e 65 6d 6f 02 12 0d be 70 8d
	 93 d4 13 ce 31 96 e4 3f 78 2a 0a ee 04 06 c0 a8 01 10 05 06 00 00 00 03`)
	acc := mustHex(t, `02 00 00 26 86 fe 22 0e 76 24 ba 2a 10 05 f6 bf 9b 55 e0 b2 06 06 00 00 00 01 0f 06 00 00 00 00
	 0e 06 c0 a8 01 03`)
	padded := append(append([]byte(nil), acc...), 0xde, 0xad)
	if _, err := verify(padded, req, secret, false); err != nil {
		t.Fatalf("padding beyond Length refused: %v", err)
	}
	cases := map[string][]byte{
		"short":            acc[:19],
		"shorter than len": acc[:30],
		"bad attr length":  append(append([]byte(nil), acc[:20]...), 0x06, 0x01, 0, 0, 0, 1),
	}
	for name, b := range cases {
		if _, err := verify(b, req, secret, false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	stripped := append([]byte(nil), acc[:20]...)
	stripped[3] = 20
	if _, err := verify(stripped, req, secret, false); !errors.Is(err, errNotAuthentic) {
		t.Errorf("attributes stripped but accepted: %v", err)
	}
}

// rfc2865 sec 3: every packet draws its own random Identifier and
// Request Authenticator from the codec.
func TestRandomAuthenticatorAndIdentifierPerPacket(t *testing.T) {
	a, b := radius.New(radius.CodeAccessRequest, []byte("s")), radius.New(radius.CodeAccessRequest, []byte("s"))
	if a.Authenticator == b.Authenticator {
		t.Fatal("two packets share an authenticator")
	}
	if a.Authenticator == [16]byte{} {
		t.Fatal("zero authenticator")
	}
}

// rfc2869 5.14: Message-Authenticator is HMAC-MD5 over the whole
// request with the attribute zeroed and the secret as the key, placed
// last; a reply's is checked with the request's authenticator in the
// field, and one that does not verify is discarded.
func TestMessageAuthenticatorComputedAndVerified(t *testing.T) {
	secret := []byte("testing123")
	p := radius.New(radius.CodeAccessRequest, secret)
	rfc2865.UserName_AddString(p, "nemo")
	wire, err := sign(p)
	if err != nil {
		t.Fatal(err)
	}
	ma, at := messageAuthenticator(wire)
	if at != len(wire)-16 || len(ma) != 16 {
		t.Fatalf("message-authenticator at %d of %d", at, len(wire))
	}
	zeroed := append([]byte(nil), wire...)
	for i := range 16 {
		zeroed[at+i] = 0
	}
	if want := hmacMD5(secret, zeroed); !bytes.Equal(ma, want) {
		t.Fatalf("message-authenticator %x, want %x", ma, want)
	}
	// A FreeRADIUS style reply: MA first, computed over the request's
	// authenticator, then the Response Authenticator.
	req, _ := radius.Parse(wire, secret)
	reply := answer(radius.CodeAccessAccept)(req, wire)
	b, _ := reply.Encode()
	if _, err := verify(b, wire, secret, true); err != nil {
		t.Fatalf("a good reply refused: %v", err)
	}
	// Any attribute changed after the signature: the Response
	// Authenticator fails first; the signature alone fails when the
	// Response Authenticator is recomputed around a changed MA.
	tampered := append([]byte(nil), b...)
	tampered[len(tampered)-1] ^= 1
	if _, err := verify(tampered, wire, secret, true); !errors.Is(err, errNotAuthentic) {
		t.Fatalf("tampered reply: %v", err)
	}
	reply2 := req.Response(radius.CodeAccessAccept)
	rfc2869.MessageAuthenticator_Add(reply2, make([]byte, 16))
	b2, _ := reply2.Encode()
	if _, err := verify(b2, wire, secret, true); !errors.Is(err, errBadMessageAuth) {
		t.Fatalf("wrong message-authenticator: %v", err)
	}
	if _, err := verify(b2, wire, secret, false); !errors.Is(err, errBadMessageAuth) {
		t.Fatalf("a present but wrong message-authenticator must fail even when not required: %v", err)
	}
	// Another secret: the Response Authenticator fails.
	if _, err := verify(b, wire, []byte("other"), true); !errors.Is(err, errNotAuthentic) {
		t.Fatalf("other secret: %v", err)
	}
}

// require-message-authenticator (research/radius.md Decisions 4): an
// Access-Accept without the attribute is discarded under the default
// and accepted when the operator set the leaf false; an Accounting-
// Response never carries one and is never refused for it (rfc2869
// 5.14 scopes it to Access packets).
func TestStrippedMessageAuthenticatorIsRefusedByDefault(t *testing.T) {
	secret := []byte("testing123")
	p := radius.New(radius.CodeAccessRequest, secret)
	wire, _ := sign(p)
	req, _ := radius.Parse(wire, secret)
	bare, _ := req.Response(radius.CodeAccessAccept).Encode()
	if _, err := verify(bare, wire, secret, true); !errors.Is(err, errNoMessageAuth) {
		t.Fatalf("stripped: %v", err)
	}
	if _, err := verify(bare, wire, secret, false); err != nil {
		t.Fatalf("stripped under require false: %v", err)
	}
	acct := radius.New(radius.CodeAccountingRequest, secret)
	rfc2866.AcctStatusType_Add(acct, rfc2866.AcctStatusType_Value_Start)
	acctWire, _ := acct.Encode()
	acctReq, _ := radius.Parse(acctWire, secret)
	resp, _ := acctReq.Response(radius.CodeAccountingResponse).Encode()
	if _, err := verify(resp, acctWire, secret, true); err != nil {
		t.Fatalf("accounting response refused: %v", err)
	}
}

// rfc2865 sec 3: a reply whose Identifier is not the request's, or
// whose Response Authenticator does not verify, is silently
// discarded; the transport counts each (rfc2865 1.2).
func TestMismatchedAuthenticatorOrIdentifierIsDropped(t *testing.T) {
	secret := []byte("testing123")
	p := radius.New(radius.CodeAccessRequest, secret)
	wire, _ := sign(p)
	req, _ := radius.Parse(wire, secret)
	good, _ := answer(radius.CodeAccessAccept)(req, wire).Encode()
	other := append([]byte(nil), good...)
	other[1] ^= 0xff
	if _, err := verify(other, wire, secret, true); !errors.Is(err, errIdentifierMismatch) {
		t.Fatalf("identifier: %v", err)
	}
	if discardCounter(errIdentifierMismatch) != "malformed" || discardCounter(errNotAuthentic) != "invalid-authenticator" || discardCounter(errNoMessageAuth) != "invalid-authenticator" {
		t.Fatal("discard counters")
	}
}

// rfc2866 sec 3: the accounting Request Authenticator is MD5 over the
// packet with sixteen zero octets in the field, then the secret; the
// codec computes it and the server verifies it.
// rfc2865 sec 3: a packet above 4096 octets cannot be encoded; the
// signature reports the codec's refusal.
func TestOversizedPacketIsRefused(t *testing.T) {
	p := radius.New(radius.CodeAccessRequest, []byte("s"))
	for range 20 {
		rfc2865.Class_Add(p, bytes.Repeat([]byte{1}, 250))
	}
	if _, err := sign(p); err == nil {
		t.Fatal("a 5000 octet packet signed")
	}
}

func TestAccountingRequestAuthenticator(t *testing.T) {
	secret := []byte("testing123")
	p := radius.New(radius.CodeAccountingRequest, secret)
	rfc2866.AcctStatusType_Add(p, rfc2866.AcctStatusType_Value_Start)
	rfc2866.AcctSessionID_AddString(p, "s1")
	wire, err := finish(p)
	if err != nil {
		t.Fatal(err)
	}
	if !radius.IsAuthenticRequest(wire, secret) || radius.IsAuthenticRequest(wire, []byte("other")) {
		t.Fatal("accounting authenticator")
	}
	if _, at := messageAuthenticator(wire); at >= 0 {
		t.Fatal("an accounting request carries no message-authenticator")
	}
}

func hmacMD5(key, b []byte) []byte {
	mac := hmac.New(md5.New, key)
	mac.Write(b)
	return mac.Sum(nil)
}
