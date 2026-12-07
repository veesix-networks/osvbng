// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"

	"layeh.com/radius"
	"layeh.com/radius/rfc2869"
)

// The codec boundary (ADR 0033 point 1): layeh.com/radius encodes and
// parses packets with rfc2865 sec 3's Length rules, computes the
// Response and accounting Request Authenticators (rfc2865 sec 3,
// rfc2866 sec 3), hides User-Password (rfc2865 5.2) and draws the
// random Identifier and Authenticator (rfc2865 sec 3). What it does
// not do is here: Message-Authenticator (rfc2869 5.14) and the
// verification of a reply.

const messageAuthenticatorLen = 16

// sign appends Message-Authenticator and encodes the packet (rfc2869
// 5.14): the attribute is sixteen zero octets while HMAC-MD5 under the
// secret runs over the whole packet, then carries the result. It is
// the last attribute so its value sits at the end of the wire bytes.
// The Request Authenticator stays the random value the packet was
// built with (rfc2865 sec 3, rfc5997 sec 3).
func sign(p *radius.Packet) ([]byte, error) {
	p.Attributes.Del(rfc2869.MessageAuthenticator_Type)
	if err := rfc2869.MessageAuthenticator_Add(p, make([]byte, messageAuthenticatorLen)); err != nil { // covskip: a 16 octet attribute never fails the length check
		return nil, err
	}
	b, err := p.Encode()
	if err != nil {
		return nil, err
	}
	mac := hmac.New(md5.New, p.Secret)
	mac.Write(b)
	copy(b[len(b)-messageAuthenticatorLen:], mac.Sum(nil))
	return b, nil
}

var (
	errNotAuthentic       = errors.New("response authenticator does not verify")
	errBadMessageAuth     = errors.New("message-authenticator does not verify")
	errNoMessageAuth      = errors.New("no message-authenticator in the reply")
	errUnexpectedCode     = errors.New("unexpected reply code")
	errIdentifierMismatch = errors.New("identifier does not match the request")
)

// verify checks a reply against the request it answers: the
// Identifier (rfc2865 sec 3), the Response Authenticator (rfc2865
// sec 3, rfc2866 4.2, rfc5997 sec 3: MD5 over the reply with the
// request's authenticator in place), and Message-Authenticator when
// the reply carries one (rfc2869 5.14: HMAC-MD5 with the request's
// authenticator in the field and the attribute zeroed), required on
// an Access-Request's reply when the group says so (CVE-2024-3596;
// research/radius.md Decisions 4). A failed check is a silently
// discarded packet with its counter (rfc2865 1.2).
func verify(reply, request, secret []byte, requireMA bool) (*radius.Packet, error) {
	if len(reply) < 20 || reply[1] != request[1] {
		return nil, errIdentifierMismatch
	}
	p, err := radius.Parse(reply, secret)
	if err != nil {
		return nil, fmt.Errorf("malformed reply: %w", err)
	}
	// Parse accepts what lies beyond Length as padding (rfc2865 sec
	// 3); the authenticators run over Length octets only.
	wire := reply[:binary.BigEndian.Uint16(reply[2:4])]
	if !radius.IsAuthenticResponse(wire, request, secret) {
		return nil, errNotAuthentic
	}
	ma, at := messageAuthenticator(wire)
	switch {
	case at < 0 && requireMA && radius.Code(reply[0]) != radius.CodeAccountingResponse:
		return nil, errNoMessageAuth
	case at < 0:
		return p, nil
	}
	signed := append([]byte(nil), wire...)
	copy(signed[4:20], request[4:20])
	for i := range messageAuthenticatorLen {
		signed[at+i] = 0
	}
	mac := hmac.New(md5.New, secret)
	mac.Write(signed)
	if subtle.ConstantTimeCompare(mac.Sum(nil), ma) != 1 {
		return nil, errBadMessageAuth
	}
	return p, nil
}

// messageAuthenticator finds the attribute's value in wire bytes:
// the value and its offset, or -1.
func messageAuthenticator(wire []byte) ([]byte, int) {
	for at := 20; at+2 <= len(wire); {
		length := int(wire[at+1])
		if length < 2 || at+length > len(wire) { // covskip: Parse refused the packet already on an attribute length outside 2..remaining
			return nil, -1
		}
		if wire[at] == byte(rfc2869.MessageAuthenticator_Type) && length == 2+messageAuthenticatorLen {
			return wire[at+2 : at+length], at + 2
		}
		at += length
	}
	return nil, -1
}
