// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
)

// Tunnel authentication (rfc2661 5.1.1, 4.4.3). What a secret present
// or absent means for a tunnel is the state machine's (design, "The
// control channel"); this file is the computation.

// The Challenge we send: 16 random octets (design, "The control
// channel"; 4.4.3 asks for "one or more octets of random data").
const challengeLen = 16

// randomOctets is the source of every random value the protocol asks
// for: the Challenge, the Random Vector of 4.3 and the Tie Breaker.
func randomOctets(n int) []byte {
	b := make([]byte, n)
	// crypto/rand.Read never returns an error; it ends the process
	// when the system has no randomness.
	rand.Read(b)
	return b
}

// challengeResponse is the 16 octet Challenge Response to a challenge
// (4.4.3): the "CHAP-style [RFC1994] response", MD5 over the
// Identifier, the secret and the Challenge Value (rfc1994 4.1). The
// Identifier is "the value of the Message Type AVP for this message",
// the message that carries the response: 2 for an SCCRP, 3 for an
// SCCCN.
func challengeResponse(carriedIn messageType, secret, challenge []byte) []byte {
	h := md5.New()
	h.Write([]byte{byte(carriedIn)})
	h.Write(secret)
	h.Write(challenge)
	return h.Sum(nil)
}

// challengeResponseMatches is the check of 5.1.1: "If the expected
// response and response received from a peer does not match,
// establishment of the tunnel MUST be disallowed." The comparison
// takes the same time whatever differs.
func challengeResponseMatches(carriedIn messageType, secret, challenge, response []byte) bool {
	return subtle.ConstantTimeCompare(challengeResponse(carriedIn, secret, challenge), response) == 1
}
