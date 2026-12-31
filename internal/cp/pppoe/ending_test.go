// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

const (
	lostCarrier    = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	lostService    = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE
	sessionTimeout = journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT
	userRequest    = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
)

func record(key, acID, mac string, id uint32) *journalv1.SessionContext {
	return &journalv1.SessionContext{SubscriberKey: key, Circuit: acID, MacAddress: mac, AccessProtocol: "PPPOE",
		Evidence: &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{SessionId: id, PeerMru: 1400, LocalMagic: 7, PeerMagic: 9, EchoIntervalSeconds: 30, EchoMisses: 3}}}
}

// ADR 0032 point 2, rfc2516 5.5, rfc1661 3.7, 5.5, PP-14, PP-36, PP-51:
// the goodbye by cause, from the record alone: Lost Carrier and Lost
// Service send the PADT at once (PPP cannot be used); a server-side
// cause sends Terminate-Request, again after one Restart time, then
// the PADT; a Terminate-Request the peer sent and we acked is followed
// by the PADT one Restart time later; a PADT received draws nothing; a
// record without the pppoe arm is counted; a circuit no longer
// configured uses the rfc1661 4.6 defaults.
func TestEndingSendsTheGoodbyePerCause(t *testing.T) {
	l := rig(t)
	sc := record("ac-1/02:00:00:00:00:01", "ac-1", "02:00:00:00:00:01", 77)
	for _, cause := range []journalv1.TerminateCause{lostCarrier, lostService} {
		l.fe.Ending(sc, cause)
		rs := l.inj.one(t)
		if rs.fr.Code != codePADT || rs.fr.SessionID != 77 || rs.protocol != cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY || rs.up != "up1" || rs.mac != "02:00:00:00:00:01" {
			t.Fatalf("%v: %+v", cause, rs)
		}
	}
	l.fe.Ending(sc, sessionTimeout)
	rs := l.inj.one(t)
	if rs.ppp != protoLCP || rs.pkt.code != codeTermReq || rs.fr.SessionID != 77 {
		t.Fatalf("session timeout: %+v", rs)
	}
	termID := rs.pkt.id
	l.fe.Tick(t0.Add(2 * time.Second))
	l.inj.none(t)
	l.fe.Tick(t0.Add(3 * time.Second))
	if rs = l.inj.one(t); rs.pkt.code != codeTermReq || rs.pkt.id != termID {
		t.Fatalf("second terminate-request: %+v", rs)
	}
	l.fe.Tick(t0.Add(6 * time.Second))
	if rs = l.inj.one(t); rs.fr.Code != codePADT {
		t.Fatalf("padt after max-terminate: %+v", rs)
	}
	// The peer's Terminate-Request was acked: PADT after one Restart
	// time, and the client's own PADT in that window suppresses it.
	l.fe.clmu.Lock()
	l.fe.acked[sc.SubscriberKey] = true
	l.fe.clmu.Unlock()
	l.fe.Ending(sc, userRequest)
	l.inj.none(t)
	l.fe.Tick(t0.Add(9 * time.Second))
	if rs = l.inj.one(t); rs.fr.Code != codePADT {
		t.Fatalf("padt after the terminate-ack: %+v", rs)
	}
	l.fe.clmu.Lock()
	l.fe.silent[sc.SubscriberKey] = true
	l.fe.clmu.Unlock()
	l.fe.Ending(sc, userRequest)
	l.fe.Tick(t0.Add(20 * time.Second))
	l.inj.none(t)
	// A group circuit's goodbye goes to the active member.
	l.fe.Ending(record("ac-g/02:00:00:00:00:02", "ac-g", "02:00:00:00:00:02", 5), lostCarrier)
	if rs = l.inj.one(t); rs.up != "up1" {
		t.Fatalf("goodbye to %s", rs.up)
	}
	// A circuit that is gone: the defaults, and nowhere to inject to
	// (the pipeline knows no placement for it), which is counted; an
	// inject the CPRi refuses is counted the same way.
	l.fe.Ending(record("ac-gone/02:00:00:00:00:03", "ac-gone", "02:00:00:00:00:03", 6), sessionTimeout)
	l.inj.none(t)
	l.fe.clmu.Lock()
	c := l.fe.closing["ac-gone/02:00:00:00:00:03"]
	l.fe.clmu.Unlock()
	if c == nil || c.restart != defaultRestart || c.left != defaultMaxTerminate-1 {
		t.Fatalf("closing %+v", c)
	}
	l.inj.err = errInject
	l.fe.Tick(t0.Add(30 * time.Second))
	l.fe.Tick(t0.Add(33 * time.Second))
	l.fe.Ending(sc, lostCarrier)
	l.inj.err = nil
	if n := l.fe.counted(); n["inject-failures"] != 4 {
		t.Fatalf("inject failures: %v", n)
	}
	l.fe.Ending(&journalv1.SessionContext{SubscriberKey: "k", AccessProtocol: "PPPOE"}, lostCarrier)
	if n := l.fe.counted(); n["ending without pppoe evidence"] != 1 || n["goodbye-none"] != 1 || n["goodbye-padts-after-ack"] != 1 || n["goodbye-terminate-requests"] != 2 {
		t.Fatalf("counters %v", n)
	}
}

// rfc1661 3.7, 5.5, rfc2516 5.5, PP-36, PP-51, PP-20: the peer's
// Terminate-Request draws a Terminate-Ack with its Identifier, the
// session ends through the routine at once (the entity withdrawn, the
// lease released), and the PADT follows one Restart time later; a
// server-initiated ending with a live peer sends Terminate-Request and
// the peer's Terminate-Ack brings the PADT at once; the session id is
// quarantined for the pair.
func TestTerminateSequenceAndPadtAfterOneRestartTime(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	establish(t, c)
	rs := c.ppp(protoLCP, packet{code: codeTermReq, id: 0x42})
	if len(rs) != 1 || rs[0].pkt.code != codeTermAck || rs[0].pkt.id != 0x42 {
		t.Fatalf("terminate-ack %+v", rs)
	}
	if l.session(c.key) != nil || len(l.store.deletions) != 1 || len(l.fe.closing) != 1 {
		t.Fatal("session not ended at the terminate-request")
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("lease held after the terminate-request")
	}
	l.fe.Tick(t0.Add(2900 * time.Millisecond))
	l.inj.none(t)
	l.fe.Tick(t0.Add(3 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != c.id {
		t.Fatalf("padt %+v", rs)
	}
	if _, q := l.fe.quarantine[pair("ac-none", c.mac.String(), c.id)]; !q {
		t.Fatal("id not quarantined")
	}
	// Server-initiated with a live peer: the session timeout.
	d := newClient(t, l, "ac-timed", 2)
	establish(t, d)
	l.p.Tick(time.Now().Add(101 * time.Second))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq {
		t.Fatalf("session timeout %+v", rs)
	}
	rs = d.ppp(protoLCP, packet{code: codeTermAck, id: rs[0].pkt.id})
	if len(rs) != 1 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != d.id {
		t.Fatalf("padt after the terminate-ack %+v", rs)
	}
	if n := l.fe.counted(); n["terminate-requests-received"] != 1 || n["goodbye-padts-after-ack"] != 1 || n["goodbye-terminate-requests"] != 1 || n["padt-sent"] != 2 {
		t.Fatalf("counters %v", n)
	}
	// Anything else for a closing session, and a frame for no session
	// at all, is dropped.
	e := newClient(t, l, "ac-timed", 3)
	establish(t, e)
	l.p.Tick(time.Now().Add(101 * time.Second))
	l.inj.take(t)
	e.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(e.magic)})
	e.ppp(protoIPCP, packet{code: codeTermAck, id: 1})
	l.punt("ac-timed", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, e.mac, BuildSession(e.id, 0xff03, nil))
	e.id++
	e.ppp(protoLCP, packet{code: codeTermAck, id: 1})
	l.inj.none(t)
}

// ADR 0032 points 1 and 6, PP-19, PP-80, PP-87: the entity is built
// from the record alone: the common fields, the wire session id, the
// peer's MRU as the PPP MTU, the offload enabled with the profile's
// interval and misses and both magics; echo-interval 0 installs it
// disabled (point 8, PP-81).
func TestEntityCarriesTheOffloadWithBothMagics(t *testing.T) {
	f := New(nil, nil, nil)
	sc := record("ac-1/02:00:00:00:00:01", "ac-1", "02:00:00:00:00:01", 77)
	common := pipeline.EntityCommon{ID: "sess-1", Circuit: "ac-1", ClientMAC: "02:00:00:00:00:01",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", VrfId: "blue"}, Services: &upv1.ServiceBundle{Urpf: upv1.ServiceBundle_URPF_STRICT}}
	want := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{
		Id: "sess-1", AcId: "ac-1", PppoeSessionId: 77, ClientMac: "02:00:00:00:00:01", PppMtu: 1400,
		Addressing: common.Addressing, Services: common.Services,
		LcpEchoOffload: &upv1.LcpEchoOffload{Enabled: true, IntervalSeconds: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}}}
	if got := f.Entity(sc, common); !proto.Equal(got, want) {
		t.Fatalf("entity %+v, want %+v", got, want)
	}
	sc.GetPppoe().EchoIntervalSeconds = 0
	sc.GetPppoe().LocalMagic = 0
	off := f.Entity(sc, common).GetPppoeSession().GetLcpEchoOffload()
	if off.GetEnabled() || off.GetIntervalSeconds() != 0 || off.GetTxMagic() != 0 || off.GetRxMagic() != 9 {
		t.Fatalf("disabled offload %+v", off)
	}
}

// TR-459 R-28, ADR 0032 point 8, PP-81, PP-83: echo-interval 0 installs
// the offload disabled; the UP then punts the peer's echoes and the CP
// answers them with the session's magic, as long as the session lives.
func TestEchoIntervalZeroDisablesTheOffloadAndTheCpAnswers(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-noecho", 1)
	establish(t, c)
	off := l.store.last(t).GetLcpEchoOffload()
	if off.GetEnabled() || off.GetIntervalSeconds() != 0 || off.GetMaxMissed() != 3 || off.GetRxMagic() != c.magic {
		t.Fatalf("offload %+v", off)
	}
	rs := c.ppp(protoLCP, packet{code: codeEchoReq, id: 3, data: append(be32(c.magic), 'h', 'i')})
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || rs[0].pkt.id != 3 || u32(rs[0].pkt.data) != off.GetTxMagic() || string(rs[0].pkt.data[4:]) != "hi" {
		t.Fatalf("echo reply %+v", rs)
	}
}

// RS-3, RS-7, ADR 0032 point 1, PP-87: a CP restarted over the journal
// restores the session from its record and re-asserts nothing; the
// frontend rebuilds its state from the record at the first frame,
// answers an Echo-Request with the record's magic, a repeated CHAP
// Response with the same code, acks and ends on a Terminate-Request,
// and ends on a PADT; the entity it builds from the record equals the
// one installed. A frame with another session id, and one for a
// session the record does not hold, is dropped.
func TestRestoredContextRebuildsTheEntityFromTheRecord(t *testing.T) {
	first := rig(t)
	c := newClient(t, first, "ac-chap", 1)
	challenge := c.open()[1]
	rs := c.chapResponse(challenge, "alice", "secret")
	c.ipcp(rs[1])
	installed := first.store.last(t)
	sc, _ := first.context(t, c.key)

	second := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	if len(second.store.deletions) != 0 {
		t.Fatal("restore withdrew the installed session")
	}
	rebuilt := second.fe.Entity(sc, pipeline.EntityCommon{ID: installed.GetId(), Circuit: "ac-chap", ClientMAC: c.mac.String(), Addressing: installed.GetAddressing(), Services: installed.GetServices(), SrgID: installed.GetSrgId()})
	if !proto.Equal(rebuilt.GetPppoeSession(), installed) {
		t.Fatalf("rebuilt %+v, installed %+v", rebuilt, installed)
	}
	c.l = second
	c.id++
	c.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(c.magic)})
	second.inj.none(t)
	c.id--
	rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(c.magic)})
	if len(rs) != 1 || rs[0].pkt.code != codeEchoRep || u32(rs[0].pkt.data) != installed.GetLcpEchoOffload().GetTxMagic() {
		t.Fatalf("echo after the restart %+v", rs)
	}
	s := second.session(c.key)
	// LCP Opened is the Echo-Reply above (rfc1661 5.8: Opened only).
	if s == nil || !s.installed || !s.link.InNetwork() || s.link.PeerMRU() != 1492 || s.link.State().AuthenticationOutcome != "ACCEPTED" {
		t.Fatalf("rebuilt session %+v", s)
	}
	if rs = c.chapResponse(challenge, "alice", "secret"); len(rs) != 0 {
		t.Fatalf("stale challenge id answered after the restart: %+v", rs)
	}
	if n := second.fe.counted(); n["sessions-rebuilt"] != 1 || n["dropped: frame for an unknown session"] != 1 {
		t.Fatalf("counters %v", n)
	}
	// A record whose circuit the running tree no longer completes
	// cannot be rebuilt: counted, the frame dropped.
	fifth := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	if err := commit(t, first.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-chap", "unnumbered-interface": "ci-lo2"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	c.l = fifth
	c.ppp(protoLCP, packet{code: codeEchoReq, id: 2, data: be32(c.magic)})
	fifth.inj.none(t)
	if n := fifth.fe.counted()["refused: unnumbered interface ci-lo2 has no ipv4-address"]; n != 1 {
		t.Fatalf("rebuild refusal not counted: %v", fifth.fe.counted())
	}
	if err := commit(t, first.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-chap", "unnumbered-interface": "ci-lo0"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	c.l = second
	rs = c.ppp(protoLCP, packet{code: codeTermReq, id: 7})
	if len(rs) != 1 || rs[0].pkt.code != codeTermAck || len(second.store.deletions) != 1 {
		t.Fatalf("terminate after the restart %+v", rs)
	}
	second.fe.Tick(t0.Add(3 * time.Second))
	if rs = second.inj.take(t); len(rs) != 1 || rs[0].fr.Code != codePADT {
		t.Fatalf("padt after the restart %+v", rs)
	}
	// Another session, ended by a PADT after a restart, with nothing
	// in memory: the record is enough.
	d := newClient(t, second, "ac-chap", 2)
	rs = d.chapResponse(d.open()[1], "alice", "secret")
	d.ipcp(rs[1])
	third := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	d.l = third
	d.padt()
	third.inj.none(t)
	if _, ok := third.context(t, d.key); ok || third.fe.counted()["padt-received"] != 1 {
		t.Fatal("padt after the restart did not end the session")
	}
	// A PAP session rebuilt answers a repeated request with its code.
	p := newClient(t, third, "ac-pap", 3)
	p.open()
	rs = p.papRequest("alice", "secret")
	p.ipcp(rs[1])
	fourth := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	p.l = fourth
	if rs = p.papRequest("alice", "secret"); len(rs) != 1 || rs[0].pkt.code != papAck {
		t.Fatalf("repeated pap request after the restart %+v", rs)
	}
}
