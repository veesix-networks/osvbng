// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"bytes"
	"testing"
	"time"
)

// rfc1994 4.1, rfc1661 3.5 note, PP-34, PP-74: the Challenge is
// repeated on the Restart timer with a new Identifier and a new Value
// each time until a Response arrives or Max-Configure sends are out,
// then the link closes; PAP, which the peer repeats itself, is bounded
// the same way; a Response to an earlier Challenge's Identifier is
// invalid and discarded.
func TestChallengeRetryOnTheRestartTimer(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	rs := c.open()
	first := rs[1]
	if first.ppp != protoCHAP || first.pkt.code != chapChallenge {
		t.Fatalf("open %+v", rs)
	}
	l.fe.Tick(t0.Add(2 * time.Second))
	l.inj.none(t)
	l.fe.Tick(t0.Add(3 * time.Second))
	second := l.inj.one(t)
	if second.pkt.code != chapChallenge || second.pkt.id == first.pkt.id || bytes.Equal(second.pkt.data, first.pkt.data) {
		t.Fatalf("retry %+v", second.pkt)
	}
	if rs := c.chapResponse(first, "alice", "secret"); len(rs) != 0 {
		t.Fatalf("stale response answered: %+v", rs)
	}
	for i := 2; i < 10; i++ {
		l.fe.Tick(t0.Add(time.Duration(3*i) * time.Second))
		if rs := l.inj.take(t); len(rs) != 1 || rs[0].pkt.code != chapChallenge {
			t.Fatalf("send %d: %+v", i+1, rs)
		}
	}
	l.fe.Tick(t0.Add(30 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermReq {
		t.Fatalf("after max-configure challenges: %+v", rs)
	}
	if n := l.fe.counted(); n["refused: authentication timed out"] != 1 {
		t.Fatalf("counters %v", n)
	}
	// PAP: the bound alone.
	p := newClient(t, l, "ac-pap", 2)
	p.open()
	l.fe.Tick(t0.Add(29 * time.Second))
	l.inj.none(t)
	l.fe.Tick(t0.Add(31 * time.Second))
	if rs := l.inj.take(t); len(rs) < 1 || rs[0].pkt.code != codeTermReq {
		t.Fatalf("pap bound: %+v", rs)
	}
}

// rfc1334 2.2.1, 2.2.2, PP-69, PP-70: an Authenticate-Request with a
// recognizable and acceptable Peer-ID and Password draws an
// Authenticate-Ack with its Identifier and the link moves on; any
// other draws an Authenticate-Nak and the link is terminated; a
// malformed request or any other PAP code is discarded.
func TestPapRequestAckNak(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-pap", 1)
	c.open()
	c.ppp(protoPAP, packet{code: papAck, id: 1, data: []byte{0}})
	c.ppp(protoPAP, packet{code: papRequest, id: 2, data: []byte{9, 'a'}})
	c.ppp(protoPAP, packet{code: papRequest, id: 3, data: []byte{1, 'a', 9}})
	c.ppp(protoPAP, packet{code: papRequest, id: 4})
	l.inj.none(t)
	rs := c.papRequest("alice", "secret")
	if len(rs) != 2 || rs[0].ppp != protoPAP || rs[0].pkt.code != papAck || rs[0].pkt.id != c.nextID || rs[1].ppp != protoIPCP {
		t.Fatalf("ack %+v", rs)
	}
	if s := l.session(c.key); !s.link.InNetwork() || s.adm.Username != "alice" {
		t.Fatalf("session %+v", s)
	}
	d := newClient(t, l, "ac-pap", 2)
	d.open()
	rs = d.papRequest("alice", "wrong")
	if len(rs) != 2 || rs[0].pkt.code != papNak || rs[1].ppp != protoLCP || rs[1].pkt.code != codeTermReq {
		t.Fatalf("nak %+v", rs)
	}
	e := newClient(t, l, "ac-pap", 3)
	e.open()
	if rs = e.papRequest("nobody", "x"); len(rs) != 2 || rs[0].pkt.code != papNak {
		t.Fatalf("unknown user %+v", rs)
	}
	if n := l.fe.counted()["refused: authenticate"]; n != 2 {
		t.Fatalf("refused %d", n)
	}
}

// rfc1994 4.1, 4.2, 2.3, sec 3, PP-72, PP-73, PP-75, PP-76, PP-77: the
// Challenge carries a 16 octet random Value and the AC-Name; a
// Response whose Value is the MD5 over the Identifier, the secret and
// the Value draws Success with the Response's Identifier, any other
// Failure and the link is terminated; a user without a password
// cannot be verified and is refused; a Response with another
// Identifier, a malformed one or any other CHAP code is discarded.
func TestChapChallengeResponseSuccessFailure(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	challenge := c.open()[1]
	if n := int(challenge.pkt.data[0]); n != 16 || string(challenge.pkt.data[1+n:]) != "osvbng-lab" {
		t.Fatalf("challenge %x", challenge.pkt.data)
	}
	c.ppp(protoCHAP, packet{code: chapChallenge, id: challenge.pkt.id, data: challenge.pkt.data})
	c.ppp(protoCHAP, packet{code: chapResponse, id: challenge.pkt.id + 1, data: []byte{1, 0}})
	c.ppp(protoCHAP, packet{code: chapResponse, id: challenge.pkt.id, data: []byte{9, 0}})
	c.ppp(protoCHAP, packet{code: chapResponse, id: challenge.pkt.id})
	l.inj.none(t)
	rs := c.chapResponse(challenge, "alice", "secret")
	if len(rs) != 2 || rs[0].pkt.code != chapSuccess || rs[0].pkt.id != challenge.pkt.id || rs[1].ppp != protoIPCP {
		t.Fatalf("success %+v", rs)
	}
	d := newClient(t, l, "ac-chap", 2)
	rs = d.chapResponse(d.open()[1], "alice", "wrong")
	if len(rs) != 2 || rs[0].pkt.code != chapFailure || rs[1].pkt.code != codeTermReq {
		t.Fatalf("failure %+v", rs)
	}
	e := newClient(t, l, "ac-chap", 3)
	if rs = e.chapResponse(e.open()[1], "line-7", "anything"); len(rs) != 2 || rs[0].pkt.code != chapFailure {
		t.Fatalf("passwordless user under chap %+v", rs)
	}
}

// rfc1334 2.2.1 note, rfc1994 4.1 note, PP-69, PP-75: a repeated
// Authenticate-Request or Response after the phase completed draws the
// same reply code, in the Network-Layer phase and after the install,
// and never re-runs the Authenticate stage; a refused one repeats its
// refusal while the link closes (v0 defect 14).
func TestRepeatedResponseReturnsTheSameCode(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	challenge := c.open()[1]
	rs := c.chapResponse(challenge, "alice", "secret")
	ipcpReq := rs[1]
	if rs = c.chapResponse(challenge, "alice", "secret"); len(rs) != 1 || rs[0].pkt.code != chapSuccess {
		t.Fatalf("repeated response %+v", rs)
	}
	if rs = c.chapResponse(challenge, "alice", "wrong"); len(rs) != 1 || rs[0].pkt.code != chapSuccess {
		t.Fatalf("repeated response with another value %+v", rs)
	}
	c.ipcp(ipcpReq)
	if rs = c.chapResponse(challenge, "alice", "secret"); len(rs) != 1 || rs[0].pkt.code != chapSuccess {
		t.Fatalf("repeated response after the install %+v", rs)
	}
	if l.fe.counted()["sessions-installed"] != 1 {
		t.Fatal("the authenticate stage re-ran")
	}
	p := newClient(t, l, "ac-pap", 2)
	p.open()
	p.papRequest("alice", "secret")
	if rs = p.papRequest("alice", "secret"); len(rs) != 1 || rs[0].pkt.code != papAck {
		t.Fatalf("repeated pap request %+v", rs)
	}
	// After a Nak the link is in Link Termination (rfc1661 3.7): a
	// repeated request is silently discarded there (rfc1334 2.2.1).
	q := newClient(t, l, "ac-pap", 3)
	q.open()
	q.papRequest("alice", "wrong")
	if rs = q.papRequest("alice", "secret"); len(rs) != 0 {
		t.Fatalf("pap request in termination answered %s", describe(rs))
	}
}

// rfc1334 2.2.1 note, rfc1994 4.2 and Security Considerations, rfc1661
// 3.5, 4.3 Close note, PP-71, PP-79: a refused credential is followed
// by LCP termination, Terminate-Request up to Max-Terminate at the
// Restart timer and then the PADT, the refusal kept until the link
// ends; nothing of the attempt remains.
func TestAuthenticationFailureTerminatesTheLink(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 1)
	challenge := c.open()[1]
	rs := c.chapResponse(challenge, "alice", "wrong")
	if len(rs) != 2 || rs[1].pkt.code != codeTermReq {
		t.Fatalf("failure %+v", rs)
	}
	termID := rs[1].pkt.id
	l.fe.Tick(t0.Add(3 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq || rs[0].pkt.id != termID {
		t.Fatalf("second terminate-request %+v", rs)
	}
	l.fe.Tick(t0.Add(6 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != c.id {
		t.Fatalf("padt %+v", rs)
	}
	if l.session(c.key) != nil || len(l.store.entities) != 0 {
		t.Fatal("state survived the refusal")
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("lease held for a refused peer")
	}
	// A Terminate-Ack to the first request ends the sequence at once:
	// the session is gone, the automaton's Terminate-Ack is answered
	// from the closing set with the PADT.
	d := newClient(t, l, "ac-chap", 2)
	rs = d.chapResponse(d.open()[1], "alice", "wrong")
	l.now = t0.Add(10 * time.Second)
	rs = d.ppp(protoLCP, packet{code: codeTermAck, id: rs[1].pkt.id})
	if len(rs) != 1 || rs[0].fr.Code != codePADT {
		t.Fatalf("padt after the terminate-ack %s", describe(rs))
	}
}
