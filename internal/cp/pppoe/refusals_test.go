// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// Rule 8a and ADR 0016's Redis stance: a refusal is counted and
// nothing is answered. A PADR on a circuit whose delivery the running
// tree no longer completes, a PADS the CPRi refuses (first or
// repeated), a session frame with another session id, and a PADR, a
// PADT or a session frame with Redis away each leave a counter and no
// frame; the client retransmits.
func TestRefusalsAreCountedNotAnswered(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	l.inj.err = errInject
	c.padr()
	l.inj.err = nil
	if l.session(c.key) != nil {
		t.Fatal("a session without its pads")
	}
	rs := c.padr()
	c.id = rs[0].fr.SessionID
	l.inj.err = errInject
	c.padr()
	l.inj.err = nil
	c.id++
	c.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(c.magic)})
	l.inj.none(t)
	c.id--
	// The circuit's unnumbered interface loses its address between
	// the PADO and the PADR.
	if err := commit(t, l.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "unnumbered-interface": "ci-lo2"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	d := newClient(t, l, "ac-1", 2)
	d.cookie = c.cookie
	copy(d.mac, c.mac)
	d.padr()
	l.inj.none(t)
	// Redis away: nothing runs under a key (the PADI needs none).
	e := newClient(t, l, "ac-none", 3)
	e.cookie, _ = e.padi()[0].fr.Tag(tagACCookie)
	l.redisSrv.Close()
	e.padr()
	e.padt()
	e.ppp(protoLCP, packet{code: codeEchoReq, id: 1})
	l.inj.none(t)
	n := l.fe.counted()
	if n["inject-failures"] != 2 || n["dropped: frame for an unknown session"] != 1 || n["refused: unnumbered interface ci-lo2 has no ipv4-address"] != 1 || n["refused: lock"] != 3 {
		t.Fatalf("counters %v", n)
	}
}

// Rule 8a under NONE: a circuit whose subscriber profile is unset
// refuses the admission after LCP opened, and the link closes with
// Terminate-Request; the peer never saw a credential asked for.
func TestNoneProfileAdmissionRefusedClosesTheLink(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-nosub", 1)
	rs := c.open()
	if len(rs) != 2 || rs[0].pkt.code != codeConfAck || rs[1].ppp != protoLCP || rs[1].pkt.code != codeTermReq {
		t.Fatalf("open %s", describe(rs))
	}
	if n := l.fe.counted(); n["refused: authenticate"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// An ending the timer decides runs the one routine outside the
// session's mutex: an admitted peer whose IPCP never answers is given
// Max-Configure requests, the link closes with Max-Terminate
// Terminate-Requests, then the PADT, the lease released; a routine the
// journal refuses is logged. Run drives the timer until its context
// ends, and a session frame for a session in memory under another id
// is dropped.
func TestTimerDrivenEndingsRunTheRoutine(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	rs := c.chapResponse(c.open()[1], "alice", "secret")
	if len(rs) != 2 || rs[1].ppp != protoIPCP {
		t.Fatalf("after success %s", describe(rs))
	}
	if _, held := l.alloc.Lookup(c.key); !held {
		t.Fatal("no lease after the authenticate stage")
	}
	for i := 1; i <= 10; i++ {
		l.fe.Tick(t0.Add(time.Duration(3*i) * time.Second))
	}
	rs = l.inj.take(t)
	if len(rs) != 10 || rs[9].ppp != protoLCP || rs[9].pkt.code != codeTermReq {
		t.Fatalf("ipcp abandon %s", describe(rs))
	}
	l.inj.err = errInject
	l.fe.Tick(t0.Add(33 * time.Second))
	l.inj.err = nil
	l.store.err = errInject
	l.fe.Tick(t0.Add(36 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADT || l.session(c.key) != nil {
		t.Fatalf("padt %s", describe(rs))
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("lease held after the ending")
	}
	if n := l.fe.counted(); n["inject-failures"] != 1 {
		t.Fatalf("counters %v", n)
	}
	l.store.err = nil
	// A PADT whose ending the journal refuses is logged.
	d := newClient(t, l, "ac-none", 2)
	establish(t, d)
	l.store.err = errInject
	d.padt()
	l.store.err = nil
	if l.session(d.key) != nil {
		t.Fatal("session survived the padt")
	}
	// Run ticks until the context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	l.fe.Run(ctx)
	_ = cpriv1.Protocol_PROTOCOL_PPPOE_SESSION
}

// goodbyes counts what a client was told of its session's end: the LCP
// Terminate-Requests and the PADTs among the frames.
func goodbyes(rs []*reply) (termReqs, padts int) {
	for _, r := range rs {
		switch {
		case r.protocol == cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY && r.fr.Code == codePADT:
			padts++
		case r.ppp == protoLCP && r.pkt.code == codeTermReq:
			termReqs++
		}
	}
	return termReqs, padts
}

// A Commit the store's Apply refuses leaves the session with the core
// (its context on record), so its ending's goodbye is Ending's alone
// and the client is told once, whatever ends it before the peer's
// retransmit installs it: a PADT draws nothing, not even PPP
// termination (rfc2516 5.5 MUST NOT, PP-13); the peer's
// Terminate-Request draws the Terminate-Ack and the PADT one Restart
// time later, no Terminate-Request of ours (rfc1661 3.7, PP-36); an
// IPCP the peer abandons closes the link with Max-Terminate
// Terminate-Requests and one PADT (rfc1661 5.5, 4.6; rfc2516 5.5).
// The retransmit after a refusal installs the session, counted once.
func TestInstallRefusedByTheStoreIsToldGoodbyeOnce(t *testing.T) {
	l := rig(t)
	zero := []byte{0, 0, 0, 0}
	// refusedV4 takes a client to the IPCP install and refuses its
	// Apply; the final Configure-Request is returned for a retransmit.
	refusedV4 := func(c *client, failures uint64) packet {
		t.Helper()
		rs := c.open()
		c.ppp(protoIPCP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
		rs = c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: zero}})})
		if len(rs) != 1 || rs[0].pkt.code != codeConfNak {
			t.Fatalf("ipcp nak %s", describe(rs))
		}
		req := packet{code: codeConfReq, id: c.ident(), data: rs[0].pkt.data}
		l.store.err = errInject
		rs = c.ppp(protoIPCP, req)
		l.store.err = nil
		if len(rs) != 0 || l.fe.counted()["install-failures"] != failures {
			t.Fatalf("ipcp install with the apply refused: %s %v", describe(rs), l.fe.counted())
		}
		if _, held := l.context(t, c.key); !held {
			t.Fatal("no context on record after the refused apply")
		}
		return req
	}

	// The peer's PADT: nothing.
	a := newClient(t, l, "ac-none", 1)
	refusedV4(a, 1)
	a.padt()
	for i := 1; i <= 4; i++ {
		l.fe.Tick(t0.Add(time.Duration(3*i) * time.Second))
	}
	if rs := l.inj.take(t); len(rs) != 0 || l.session(a.key) != nil {
		t.Fatalf("after the padt: %s", describe(rs))
	}
	if _, held := l.context(t, a.key); held {
		t.Fatal("context on record after the padt")
	}

	// The peer's Terminate-Request, on the IPv6CP install path: the
	// Terminate-Ack, then the PADT one Restart time later.
	b := newClient(t, l, "ac-v6", 2)
	_, ours := openDual(t, b)
	b.ppp(protoIPV6CP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	l.store.err = errInject
	rs := b.ppp(protoIPV6CP, packet{code: codeConfReq, id: b.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})})
	l.store.err = nil
	if len(rs) != 0 || l.fe.counted()["install-failures"] != 2 {
		t.Fatalf("ipv6cp install with the apply refused: %s %v", describe(rs), l.fe.counted())
	}
	rs = b.ppp(protoLCP, packet{code: codeTermReq, id: 0x42})
	if len(rs) != 1 || rs[0].pkt.code != codeTermAck || rs[0].pkt.id != 0x42 {
		t.Fatalf("terminate-ack %s", describe(rs))
	}
	l.fe.Tick(t0.Add(2900 * time.Millisecond))
	l.inj.none(t)
	for i := 1; i <= 4; i++ {
		l.fe.Tick(t0.Add(time.Duration(3*i) * time.Second))
	}
	rs = l.inj.take(t)
	if termReqs, padts := goodbyes(rs); len(rs) != 1 || termReqs != 0 || padts != 1 || rs[0].fr.SessionID != b.id {
		t.Fatalf("after the terminate-request: %s", describe(rs))
	}

	// The timer: the peer never asks again, IPCP gives up and LCP
	// closes the link (restart-timer 1, max-terminate 2).
	c := newClient(t, l, "ac-fast", 3)
	refusedV4(c, 3)
	for i := 1; i <= 12; i++ {
		l.fe.Tick(t0.Add(time.Duration(i) * time.Second))
	}
	rs = l.inj.take(t)
	if termReqs, padts := goodbyes(rs); termReqs != 2 || padts != 1 || rs[len(rs)-1].fr.Code != codePADT || l.session(c.key) != nil {
		t.Fatalf("after the timer's ending: %s", describe(rs))
	}

	// The retransmit installs the session the core already holds.
	d := newClient(t, l, "ac-none", 4)
	req := refusedV4(d, 4)
	rs = d.ppp(protoIPCP, req)
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || !l.store.HasEntity("", pipeline.SessionID(d.key)) {
		t.Fatalf("retransmit %s", describe(rs))
	}
	if n := l.fe.counted(); n["sessions-installed"] != 4 || n["goodbye-none"] != 1 || n["goodbye-padts-after-ack"] != 1 || n["goodbye-terminate-requests"] != 0 || n["padt-sent"] != 2 {
		t.Fatalf("counters %v", n)
	}
}
