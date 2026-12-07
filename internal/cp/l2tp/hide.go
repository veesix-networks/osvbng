// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"crypto/md5"
	"encoding/binary"
)

// AVP hiding (rfc2661 4.3). The secret is the tunnel's one shared
// secret, the same as tunnel authentication's (4.3, 5.1.1). Which AVPs
// are hidden is the caller's (design reading 11); message.marshal
// places the Random Vector and parseMessage finds it.

const (
	// The Random Vector we send: 4.4.1 recommends "at least 16
	// octets".
	randomVectorLen = 16

	// The Length of Original Value field of the Hidden AVP Subformat
	// (4.3).
	hiddenLengthSize = 2
)

// hideValue returns the Attribute Value of the hidden AVP for a
// cleartext value: the Hidden AVP Subformat, then the chain. No
// Padding is added (4.3: the subformat "MAY be padded").
func hideValue(t attr, secret, rv, value []byte) []byte {
	sub := make([]byte, hiddenLengthSize, hiddenLengthSize+len(value))
	binary.BigEndian.PutUint16(sub, uint16(len(value)))
	sub = append(sub, value...)
	return hideChain(t, secret, rv, sub, true)
}

// unhideValue reverses hideValue for a received hidden value and cuts
// any Padding off at the Length of Original Value. It fails when the
// value cannot hold the subformat or the length it states, which is
// also what a wrong secret most often looks like.
func unhideValue(t attr, secret, rv, hidden []byte) ([]byte, bool) {
	if len(hidden) < hiddenLengthSize {
		return nil, false
	}
	sub := hideChain(t, secret, rv, hidden, false)
	n := int(binary.BigEndian.Uint16(sub))
	if n > len(sub)-hiddenLengthSize {
		return nil, false
	}
	return sub[hiddenLengthSize : hiddenLengthSize+n], true
}

// hideChain is the MD5 and XOR chain of 4.3 over 16 octet segments:
//
//	b1 = MD5(attribute + S + RV)   c(1) = p1 xor b1
//	bi = MD5(S + c(i-1))           c(i) = pi xor bi
//
// The next hash is always over the ciphertext segment, which is the
// output when hiding and the input when unhiding. A last segment
// under 16 octets takes as many octets of its hash as it has ("only
// the actual octets present in the Subformat are modified").
func hideChain(t attr, secret, rv, in []byte, hiding bool) []byte {
	out := make([]byte, len(in))
	var number [2]byte
	binary.BigEndian.PutUint16(number[:], uint16(t))
	h := md5.New()
	h.Write(number[:])
	h.Write(secret)
	h.Write(rv)
	for off := 0; off < len(in); off += md5.Size {
		b := h.Sum(nil)
		end := min(off+md5.Size, len(in))
		for i := off; i < end; i++ {
			out[i] = in[i] ^ b[i-off]
		}
		c := in[off:end]
		if hiding {
			c = out[off:end]
		}
		h.Reset()
		h.Write(secret)
		h.Write(c)
	}
	return out
}
