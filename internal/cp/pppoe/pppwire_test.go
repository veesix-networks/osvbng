// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import "encoding/binary"

// The PPP wire as the test client speaks it. The engine's own codec
// is internal/cp/ppp's and unexported (ADR 0072): the frontend's tests
// stand on the peer's side of the link and build and read control
// packets from the RFCs' numbers, not from the code under test.

const (
	// PPP Protocol field values (rfc1661 sec 2; rfc1332 sec 2;
	// rfc5072 sec 2, 3; rfc1334 2.2; rfc1994 sec 4).
	protoIP     = 0x0021
	protoIP6    = 0x0057
	protoIPCP   = 0x8021
	protoIPV6CP = 0x8057
	protoLCP    = 0xc021
	protoPAP    = 0xc023
	protoCHAP   = 0xc223

	// Control packet codes (rfc1661 sec 5).
	codeConfReq  = 1
	codeConfAck  = 2
	codeConfNak  = 3
	codeConfRej  = 4
	codeTermReq  = 5
	codeTermAck  = 6
	codeCodeRej  = 7
	codeProtoRej = 8
	codeEchoReq  = 9
	codeEchoRep  = 10

	// LCP options (rfc1661 sec 6).
	optMRU   = 1
	optAuth  = 3
	optMagic = 5

	// rfc1661 6.1: the default MRU; rfc1994 sec 3: CHAP with MD5.
	defaultMRU = 1500
	chapMD5    = 5

	// PAP and CHAP codes (rfc1334 2.2; rfc1994 sec 4).
	papRequest    = 1
	papAck        = 2
	papNak        = 3
	chapChallenge = 1
	chapResponse  = 2
	chapSuccess   = 3
	chapFailure   = 4
	// The Challenge Value the AC sends is 16 octets (rfc1994 2.3
	// leaves the length open; research/pppoe.md).
	challengeLen = 16

	// IPCP options (rfc1332 sec 3; rfc1877 sec 1).
	ipcpAddresses   = 1
	ipcpCompression = 2
	ipcpAddress     = 3
	ipcpPrimaryDNS  = 129
	ipcpPrimaryNBNS = 130
	ipcpSecondDNS   = 131
	ipcpSecondNBNS  = 132

	// The IPv6CP Interface-Identifier option (rfc5072 4.1).
	ipv6cpInterfaceID = 1
)

// packet is one control packet: Code, Identifier and the data the
// Length bounds (rfc1661 sec 5).
type packet struct {
	code uint8
	id   uint8
	data []byte
}

func (p packet) encode() []byte {
	out := []byte{p.code, p.id, 0, 0}
	binary.BigEndian.PutUint16(out[2:4], uint16(4+len(p.data)))
	return append(out, p.data...)
}

// parseControl reads a control packet the AC sent.
func parseControl(info []byte) (packet, bool) {
	if len(info) < 4 {
		return packet{}, false
	}
	n := int(binary.BigEndian.Uint16(info[2:4]))
	if n < 4 || n > len(info) {
		return packet{}, false
	}
	return packet{code: info[0], id: info[1], data: info[4:n]}, true
}

// option is one Configuration Option (rfc1661 sec 6).
type option struct {
	typ  uint8
	data []byte
}

func parseOptions(data []byte) []option {
	var opts []option
	for len(data) >= 2 {
		n := int(data[1])
		if n < 2 || n > len(data) {
			break
		}
		opts = append(opts, option{typ: data[0], data: data[2:n]})
		data = data[n:]
	}
	return opts
}

func encodeOptions(opts []option) []byte {
	var out []byte
	for _, o := range opts {
		out = append(out, o.typ, uint8(2+len(o.data)))
		out = append(out, o.data...)
	}
	return out
}
