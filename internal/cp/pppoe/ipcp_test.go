// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"testing"
	"time"
)

var zero4 = []byte{0, 0, 0, 0}

// rfc1332 sec 2, 2.1, PP-62, PP-63: our IPCP Configure-Request leaves
// only after the Authentication phase completed and carries our
// IP-Address; a peer that never answers it is given Max-Configure
// requests and the link then closes; the IPCP Terminate-Request and
// Terminate-Ack codes work as in LCP, a Terminate-Request closing the
// link since no network layer is left.
func TestIpcpWaitsForAuthentication(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	challenge := c.open()[1]
	for _, r := range l.inj.take(t) {
		if r.ppp == protoIPCP {
			t.Fatal("ipcp before authentication")
		}
	}
	rs := c.chapResponse(challenge, "alice", "secret")
	if len(rs) != 2 || rs[1].ppp != protoIPCP || rs[1].pkt.code != codeConfReq {
		t.Fatalf("after success %+v", rs)
	}
	if a, _ := rs[1].option(ipcpAddress); !net.IP(a).Equal(net.IPv4(10, 1, 1, 1)) || len(rs[1].opts) != 1 {
		t.Fatalf("our request %+v", rs[1].opts)
	}
	for i := 1; i < 10; i++ {
		l.fe.Tick(t0.Add(time.Duration(3*i) * time.Second))
		if out := l.inj.take(t); len(out) != 1 || out[0].ppp != protoIPCP || out[0].pkt.code != codeConfReq {
			t.Fatalf("ipcp retransmit %d: %+v", i, out)
		}
	}
	l.fe.Tick(t0.Add(30 * time.Second))
	out := l.inj.take(t)
	if len(out) != 1 || out[0].ppp != protoLCP || out[0].pkt.code != codeTermReq || l.fe.counted()["refused: ipcp finished"] != 1 {
		t.Fatalf("after max-configure: %+v", out)
	}
	// The peer's IPCP Terminate-Request on an open IPCP: acked, and
	// one Restart time later IPCP is finished and the link closes.
	d := newClient(t, l, "ac-none", 2)
	establish(t, d)
	rs = d.ppp(protoIPCP, packet{code: codeTermReq, id: 5})
	if len(rs) != 1 || rs[0].ppp != protoIPCP || rs[0].pkt.code != codeTermAck || rs[0].pkt.id != 5 {
		t.Fatalf("ipcp terminate-ack %s", describe(rs))
	}
	l.fe.Tick(t0.Add(3 * time.Second))
	if rs = l.inj.take(t); len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermReq {
		t.Fatalf("link not closed after ipcp finished: %s", describe(rs))
	}
	// A peer that Protocol-Rejects our IPCP before it opened (rfc1661
	// 5.7, 4.3 RXJ-): IPCP is finished within the frame, the address
	// offered for it goes back to the pool and, no other NCP carrying
	// the link, it closes.
	e := newClient(t, l, "ac-none", 3)
	e.open()
	rs = e.ppp(protoLCP, packet{code: codeProtoRej, id: 9, data: append(be16(protoIPCP), 1, 1, 0, 4)})
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermReq || l.fe.counted()["ipcp-rejected-by-peer"] != 1 {
		t.Fatalf("after the protocol-reject of ipcp: %s %v", describe(rs), l.fe.counted())
	}
}

// rfc1877 1.1, 1.3, PP-67: a 0.0.0.0 Primary or Secondary DNS request
// is Nak'd with the pool's server; a pool with one server answers the
// secondary with a Reject; a pool without any Rejects both (rule 8a:
// no invented resolvers, v0 defect 9); a request for the right server
// is acked and a malformed one Nak'd.
func TestDnsOptionsFromThePoolOrRejected(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-onedns", 1)
	rs := c.open()
	c.ppp(protoIPCP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: zero4}, {typ: ipcpPrimaryDNS, data: zero4}, {typ: ipcpSecondDNS, data: zero4}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfRej || len(rs[0].opts) != 1 || rs[0].opts[0].typ != ipcpSecondDNS {
		t.Fatalf("one dns: %+v", rs)
	}
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: zero4}, {typ: ipcpPrimaryDNS, data: []byte{1}}})})
	if d1, _ := rs[0].option(ipcpPrimaryDNS); rs[0].pkt.code != codeConfNak || !net.IP(d1).Equal(net.IPv4(9, 9, 9, 9)) {
		t.Fatalf("primary dns nak %+v", rs)
	}
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: rs[0].pkt.data})
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ack %+v", rs)
	}
	d := newClient(t, l, "ac-nodns", 2)
	rs = d.open()
	d.ppp(protoIPCP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	rs = d.ppp(protoIPCP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipcpPrimaryDNS, data: zero4}, {typ: ipcpSecondDNS, data: zero4}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfRej || len(rs[0].opts) != 2 {
		t.Fatalf("no dns: %+v", rs)
	}
}

// rfc1332 3.3, PP-66: an IP-Address of 0.0.0.0 or of any value but the
// bound address is Nak'd with the bound address, a malformed one too;
// a request without the option has it appended to the Nak; the bound
// address is acked and the session installed before the ack leaves; a
// Nak of our own address repeats it, a Reject drops it; a pool the
// profile does not name refuses the session after the credential was
// accepted, with Terminate-Request.
func TestIpcpAddressNegotiation(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	rs := c.open()
	ours := rs[1]
	bound := net.IPv4(10, 1, 1, 10).To4()
	for _, data := range [][]byte{zero4, {10, 1, 1, 11}, {1, 2, 3}} {
		rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: data}})})
		if a, _ := rs[0].option(ipcpAddress); len(rs) != 1 || rs[0].pkt.code != codeConfNak || !net.IP(a).Equal(bound) {
			t.Fatalf("address %x: %+v", data, rs)
		}
	}
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident()})
	if a, _ := rs[0].option(ipcpAddress); rs[0].pkt.code != codeConfNak || !net.IP(a).Equal(bound) {
		t.Fatalf("appended address %+v", rs)
	}
	if len(l.store.entities) != 0 {
		t.Fatal("installed before the ack")
	}
	rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: bound}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || len(l.store.entities) != 1 {
		t.Fatalf("ack %+v entities %d", rs, len(l.store.entities))
	}
	// Our side: an invalid Ack, Nak or Reject is discarded (rfc1661 5.2
	// to 5.4); a Nak repeats, a Reject drops, an Ack opens.
	c.ppp(protoIPCP, packet{code: codeConfAck, id: ours.pkt.id + 1, data: ours.pkt.data})
	c.ppp(protoIPCP, packet{code: codeConfNak, id: ours.pkt.id + 1, data: ours.pkt.data})
	c.ppp(protoIPCP, packet{code: codeConfRej, id: ours.pkt.id, data: encodeOptions([]option{{typ: ipcpPrimaryDNS, data: zero4}})})
	l.inj.none(t)
	rs = c.ppp(protoIPCP, packet{code: codeConfNak, id: ours.pkt.id, data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{10, 1, 1, 2}}})})
	if a, _ := rs[0].option(ipcpAddress); len(rs) != 1 || rs[0].pkt.code != codeConfReq || !net.IP(a).Equal(net.IPv4(10, 1, 1, 1)) {
		t.Fatalf("after the nak %+v", rs)
	}
	rs = c.ppp(protoIPCP, packet{code: codeConfRej, id: rs[0].pkt.id, data: rs[0].pkt.data})
	if len(rs) != 1 || rs[0].pkt.code != codeConfReq || len(rs[0].opts) != 0 {
		t.Fatalf("after the reject %+v", rs)
	}
	// The Ack opens IPCP (the engine's test of the same name reads
	// the state); on the wire nothing more is sent.
	if rs = c.ppp(protoIPCP, packet{code: codeConfAck, id: rs[0].pkt.id}); len(rs) != 0 {
		t.Fatalf("after the ack %s", describe(rs))
	}
	// An install the journal refuses sends no ack; the peer retries.
	d := newClient(t, l, "ac-none", 2)
	rs = d.open()
	d.ppp(protoIPCP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	l.store.err = errInject
	if rs = d.ppp(protoIPCP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{10, 1, 1, 11}}})}); len(rs) != 0 {
		t.Fatalf("ack with a refused install %+v", rs)
	}
	l.store.err = nil
	if rs = d.ppp(protoIPCP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{10, 1, 1, 11}}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("retry %s", describe(rs))
	}
	// No pool: refused after the credential, with Terminate-Request.
	e := newClient(t, l, "ac-nopool", 3)
	rs = e.open()
	if len(rs) != 2 || rs[0].pkt.code != codeConfAck || rs[1].ppp != protoLCP || rs[1].pkt.code != codeTermReq || l.fe.counted()["refused: address"] != 1 {
		t.Fatalf("no pool %+v", rs)
	}
}
