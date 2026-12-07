// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"testing"
)

// L2TP-62, L2TP-63: rfc2661 4.4.3, the Challenge Response is the
// "CHAP-style [RFC1994] response to the challenge" and "For purposes
// of the ID value in the CHAP response calculation, the value of the
// Message Type AVP for this message is used (e.g. 2 for an SCCRP, and
// 3 for an SCCCN)"; 5.1.1, a response that does not match disallows
// the tunnel.
func TestChallengeResponseUsesTheMessageTypeAsTheChapId(t *testing.T) {
	secret := []byte("tunnel-secret")
	challenge := hx(t, "0102030405060708090a0b0c0d0e0f10")

	// rfc1994 4.1: MD5 over the Identifier, the secret and the
	// Challenge Value. Both digests were computed apart from this
	// package:
	//
	//	printf '\002tunnel-secret\001...\020' | md5sum
	//	printf '\003tunnel-secret\001...\020' | md5sum
	inSCCRP := hx(t, "bf0d06e751acde7564c67bbd960e516b")
	inSCCCN := hx(t, "496a337a9b76268a38c929b88e43922e")

	if got := challengeResponse(msgSCCRP, secret, challenge); !bytes.Equal(got, inSCCRP) {
		t.Fatalf("response carried in an SCCRP %x, want %x", got, inSCCRP)
	}
	if got := challengeResponse(msgSCCCN, secret, challenge); !bytes.Equal(got, inSCCCN) {
		t.Fatalf("response carried in an SCCCN %x, want %x", got, inSCCCN)
	}
	// 4.4.3: "The Response is a 16 octet value".
	if len(challengeResponse(msgSCCRP, secret, challenge)) != 16 {
		t.Fatal("the response is not 16 octets")
	}

	if !challengeResponseMatches(msgSCCRP, secret, challenge, inSCCRP) {
		t.Fatal("the peer's SCCRP response was refused")
	}
	if !challengeResponseMatches(msgSCCCN, secret, challenge, inSCCCN) {
		t.Fatal("the peer's SCCCN response was refused")
	}
	refused := map[string]bool{
		"the response of the other message": challengeResponseMatches(msgSCCCN, secret, challenge, inSCCRP),
		"another secret":                    challengeResponseMatches(msgSCCRP, []byte("other"), challenge, inSCCRP),
		"another challenge":                 challengeResponseMatches(msgSCCRP, secret, challenge[:15], inSCCRP),
		"a response cut short":              challengeResponseMatches(msgSCCRP, secret, challenge, inSCCRP[:15]),
		"no response":                       challengeResponseMatches(msgSCCRP, secret, challenge, nil),
		"a response with one octet changed": challengeResponseMatches(msgSCCRP, secret, challenge, append([]byte{inSCCRP[0] ^ 1}, inSCCRP[1:]...)),
	}
	for name, matched := range refused {
		if matched {
			t.Errorf("%s was accepted", name)
		}
	}
}

// The Challenge, the Random Vector and the Tie Breaker are random
// octets of the length asked for, new each time.
func TestRandomOctetsAreOfTheLengthAskedAndNewEachTime(t *testing.T) {
	a, b := randomOctets(challengeLen), randomOctets(challengeLen)
	if len(a) != 16 || len(b) != 16 {
		t.Fatalf("a Challenge of %d and of %d octets, the design gives 16", len(a), len(b))
	}
	if bytes.Equal(a, b) {
		t.Fatal("two challenges are the same")
	}
	if len(randomOctets(8)) != 8 {
		t.Fatal("a Tie Breaker is 8 octets")
	}
}
