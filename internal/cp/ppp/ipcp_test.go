// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"net"
	"testing"
)

// networked brings a unit link to the Network-Layer phase with IPCP
// opened over 10.1.1.1 and the peer's 10.1.1.10, our Configure-Request
// sent.
func networked(t *testing.T, s *Link, core *recordingHost) {
	t.Helper()
	opened(t, s, core, 0xabcd)
	s.phase = phaseNetwork
	s.OpenIPCP(IPv4{Local: net.IPv4(10, 1, 1, 1).To4(), Peer: net.IPv4(10, 1, 1, 10)}, t0)
	if rs := core.take(t); len(rs) != 1 || rs[0].ppp != protoIPCP || rs[0].pkt.code != codeConfReq {
		t.Fatalf("ipcp open sent %+v", rs)
	}
}

// rfc1332 sec 2, PP-63: the IPCP Terminate-Request and Terminate-Ack
// codes work as in LCP: our Close sends a Terminate-Request and the
// peer's Terminate-Ack is taken. The frontend's test of the same name
// proves the rest on the wire.
func TestIpcpWaitsForAuthentication(t *testing.T) {
	s, core := unit(t, stdConfig())
	networked(t, s, core)
	s.ipcp.a.handle(evClose, t0)
	if rs := core.take(t); len(rs) != 1 || rs[0].ppp != protoIPCP || rs[0].pkt.code != codeTermReq {
		t.Fatalf("ipcp close sent %+v", rs)
	}
	s.Receive(append(be16(protoIPCP), packet{code: codeTermAck, id: 1}.encode()...), t0)
	if s.ipcp.a.state != stClosed {
		t.Fatalf("ipcp after the terminate-ack: %s", s.ipcp.a.state)
	}
}

// rfc1332 3.1, 3.2, rfc1877 1.2, 1.4, PP-64, PP-65, PP-67: IP-Addresses,
// IP-Compression-Protocol, both NBNS options and an unknown type are
// Configure-Rejected, only those and in the request's order.
func TestIpcpRejectsCompressionAndDeprecatedOptions(t *testing.T) {
	s, core := unit(t, stdConfig())
	s.phase = phaseNetwork
	s.ipcp.v4.Peer = net.IPv4(10, 1, 1, 10)
	s.ipcp.a.handle(evOpen, t0)
	s.ipcp.a.handle(evUp, t0)
	core.take(t)
	req := []option{{typ: ipcpAddresses, data: make([]byte, 8)}, {typ: ipcpAddress, data: s.ipcp.v4.Peer.To4()}, {typ: ipcpCompression, data: append(be16(0x002d), 15, 1)},
		{typ: ipcpPrimaryNBNS, data: zero4}, {typ: ipcpSecondNBNS, data: zero4}, {typ: 0x99, data: []byte{1}}}
	s.ipcp.receive(packet{code: codeConfReq, id: 1, data: encodeOptions(req)}, t0)
	rs := core.take(t)
	want := []option{req[0], req[2], req[3], req[4], req[5]}
	if len(rs) != 1 || rs[0].pkt.code != codeConfRej || !sameOptions(rs[0].opts, want) {
		t.Fatalf("reject %+v", rs)
	}
	// A malformed option list discards the packet.
	s.ipcp.receive(packet{code: codeConfReq, id: 2, data: []byte{3, 9}}, t0)
	if rs := core.take(t); len(rs) != 0 {
		t.Fatalf("malformed options answered %+v", rs)
	}
}

// rfc1332 3.3, rfc1661 5.2 to 5.4, PP-66: on our side a Nak of our own
// address repeats it, a Reject drops it from the next request, and the
// Ack of that request, with the peer's request acked, opens IPCP. The
// frontend's test of the same name proves the peer's side and the
// install.
func TestIpcpAddressNegotiation(t *testing.T) {
	s, core := unit(t, stdConfig())
	networked(t, s, core)
	s.ipcp.receive(packet{code: codeConfNak, id: s.ipcp.reqID, data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{10, 1, 1, 2}}})}, t0)
	rs := core.take(t)
	if a, _ := rs[0].option(ipcpAddress); len(rs) != 1 || rs[0].pkt.code != codeConfReq || !net.IP(a).Equal(net.IPv4(10, 1, 1, 1)) {
		t.Fatalf("after the nak %+v", rs)
	}
	s.ipcp.receive(packet{code: codeConfRej, id: s.ipcp.reqID, data: encodeOptions(s.ipcp.reqOpts)}, t0)
	if rs = core.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq || len(rs[0].opts) != 0 {
		t.Fatalf("after the reject %+v", rs)
	}
	s.ipcp.receive(packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{10, 1, 1, 10}}})}, t0)
	if rs = core.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("the peer's address %+v", rs)
	}
	s.ipcp.receive(packet{code: codeConfAck, id: s.ipcp.reqID}, t0)
	if !s.ipcp.a.opened() {
		t.Fatalf("ipcp %s", s.ipcp.a.state)
	}
}
