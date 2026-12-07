// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"errors"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// takeover is a new leader: a second bed that restores the tunnel
// from the last record the first one wrote. The peer's sequence
// numbers carry over.
func takeover(t *testing.T, old *bed, established ...restoredCall) *bed {
	t.Helper()
	b := newBed(t)
	b.cfg.profile = old.cfg.profile
	b.cfg.secret = old.cfg.secret
	b.clock = old.clock.Add(5 * time.Second)
	b.peerNs, b.peerNr = old.peerNs, old.peerNr
	b.tun = restoreTunnel(b.cfg, b, old.records[len(old.records)-1], established, b.clock)
	if b.tun != nil {
		b.drain()
	}
	return b
}

// ADR 0070 points 5 and 6: an established tunnel resumes from its
// record with its Ns, Nr and queue, its timers re-armed, and a Hello
// at once.
func TestAnEstablishedTunnelResumesFromItsRecordWithAHello(t *testing.T) {
	old := newBed(t)
	old.cfg.secret = []byte("s3cret")
	old.open()
	challenge := old.one(msgSCCRQ).value(attrChallenge)
	old.peer(0, msgSCCRP, sccrpAVPs(avpOctets(attrChallengeResponse, response(2, "s3cret", challenge)))...)
	old.ack()
	old.connect("a", 0x7001)
	// A message the old leader recorded and the peer never
	// acknowledged.
	old.call("pending")
	old.take()
	pending := old.local("pending")

	b := takeover(t, old, restoredCall{key: "a", localSessionID: old.local("a"), peerSessionID: 0x7001, callSerialNumber: 0})
	got := b.take()
	// The record's queue first, then the Hello; the CDN of the
	// withdrawn call waits for the window.
	if names(got) != "[ICRQ]" {
		t.Fatalf("the restore sent %s, want the queued ICRQ first under a fresh slow start", names(got))
	}
	if got[0].h.tunnelID != lnsTunnelID || got[0].h.ns != 4 {
		t.Errorf("the queued message left with %+v", got[0].h)
	}
	b.ack()
	hello := b.one(msgHello)
	if hello.h.ns != 5 || hello.h.nr != b.peerNs || hello.h.tunnelID != lnsTunnelID {
		t.Errorf("the Hello's header is %+v, want the record's Ns and Nr", hello.h)
	}
	b.state(tunnelEstablished)
	s := b.tun.snapshot()
	if s.localTunnelID != 0x0102 || s.peerTunnelID != lnsTunnelID || s.peerPort != lnsPort || s.peerHostName != "lns.example" ||
		!s.authenticated || !s.establishedAt.Equal(old.clock) || s.sessions != 1 || s.resynchronised {
		t.Errorf("the restored snapshot is %+v", s)
	}
	if b.counts["tunnels-restored"] != 1 || b.counts["hellos-sent"] != 1 {
		t.Errorf("counters %v", b.counts)
	}
	// The tunnel id is in use again and the session ids are known.
	if until, held := b.cfg.ids.held[0x0102]; !held || !until.IsZero() {
		t.Error("the restored tunnel id is not claimed")
	}
	// The call in its exchange was withdrawn: its owner is told, and
	// no CDN is sent for a call whose peer id the record does not hold
	// (row S35).
	if b.failed["pending"] != failWithdrawn || len(b.failed) != 1 {
		t.Errorf("failed %v", b.failed)
	}
	if until := b.tun.sessions.held[pending]; !until.Equal(b.clock.Add(47 * time.Second)) {
		t.Errorf("the withdrawn call's id is held until %s", until)
	}
	// The established call is the tunnel's again.
	b.peer(old.local("a"), msgCDN, cdnAVPs(result{code: 3}, 0x7001)...)
	if b.down["a"].cause != journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET {
		t.Errorf("the restored call ended with %+v", b.down["a"])
	}
	// The timers run: the next Hello is one interval after the last
	// message of the peer, and the empty tunnel's idle-timeout runs.
	b.ack()
	b.take()
	b.advance(60 * time.Second)
	b.one(msgHello)
}

// Row S35: a call the record holds the peer's id of is withdrawn with
// a CDN, result 4; one whose ICRQ never left, with nothing.
func TestARestoreWithdrawsTheCallsStillInTheirExchange(t *testing.T) {
	old := newBed(t)
	old.establish()
	old.connect("up", 0x7001)
	old.call("kept")
	old.call("answered")
	old.ack()
	kept, answered := old.local("kept"), old.local("answered")
	// Both ICCNs leave and the last record lists both calls. Then the
	// LNS acknowledges them and the owners are told, and the old
	// leader dies having written the session context of "kept" alone.
	old.peer(kept, msgICRP, avpU16(attrAssignedSessionID, 0x7003))
	old.peerBehind(answered, msgICRP, avpU16(attrAssignedSessionID, 0x7002))
	rec := old.records[len(old.records)-1]
	if len(rec.GetCalls()) != 2 || len(rec.GetQueue()) != 2 {
		t.Fatalf("the record lists %d calls and %d messages", len(rec.GetCalls()), len(rec.GetQueue()))
	}
	old.ack()
	if len(old.up) != 3 {
		t.Fatalf("established %v", old.up)
	}

	b := takeover(t, old,
		restoredCall{key: "up", localSessionID: old.local("up"), peerSessionID: 0x7001},
		restoredCall{key: "kept", localSessionID: kept, peerSessionID: 0x7003, callSerialNumber: 1},
	)
	// The record's queue leaves first. The peer has had all of it
	// from the old leader and says so, which lets the Hello and the
	// CDN out.
	if got := b.take(); names(got) != "[ICCN]" {
		t.Fatalf("the restore sent %s first", names(got))
	}
	b.ack()
	got := b.take()
	if names(got) != "[HELLO CDN]" {
		t.Fatalf("after the peer's acknowledgement the restore sent %s", names(got))
	}
	cdn := got[1]
	// 4.4.2 CDN result 4: "lack of appropriate facilities being
	// available (temporary condition)".
	wantResult(t, cdn, result{code: 4})
	wantU16(t, cdn, attrAssignedSessionID, answered)
	if cdn.h.sessionID != 0x7002 {
		t.Errorf("the CDN's session id is %#x, want the peer's", cdn.h.sessionID)
	}
	if b.failed["answered"] != failWithdrawn || len(b.failed) != 1 {
		t.Errorf("failed %v, want the one call without a context", b.failed)
	}
	if b.tun.calls["kept"].state != callEstablished || b.tun.snapshot().sessions != 2 {
		t.Error("a call with a session context was not kept")
	}
	// The record written next lists no call.
	if calls := b.records[len(b.records)-1].GetCalls(); len(calls) != 0 {
		t.Errorf("the record still lists %v", calls)
	}
}

// A restored tunnel with no call left follows the idle rule.
func TestARestoredTunnelWithNoCallIsClosedByTheIdleRule(t *testing.T) {
	old := newBed(t)
	old.cfg.profile.idleTimeout = 0
	old.open()
	old.call("waiting")
	old.peer(0, msgSCCRP, sccrpAVPs()...)
	old.ack()
	// The record's queue holds the SCCCN and the ICRQ, which the peer
	// had from the old leader: its one acknowledgement covers both
	// before this leader has sent the second again.
	b := takeover(t, old)
	b.ack()
	got := b.take()
	if names(got) != "[SCCCN HELLO StopCCN]" {
		t.Errorf("the restore sent %s", names(got))
	}
	if b.failed["waiting"] != failWithdrawn {
		t.Errorf("failed %v", b.failed)
	}
	b.state(tunnelStopped)
}

// ADR 0070 point 6: the peer's first message after the restore moves
// the tunnel forward once, and the record and the counters say so.
func TestARestoredTunnelResynchronisesOnceAndSaysSo(t *testing.T) {
	old := newBed(t)
	old.establish()
	old.settle()
	b := takeover(t, old)
	b.one(msgHello)
	// The peer has seen three messages the record does not hold, and
	// sent two.
	b.peerNr += 3
	b.peerNs += 2
	b.peer(0, msgHello)
	if s := b.tun.snapshot(); !s.resynchronised {
		t.Error("the snapshot does not say the right was used")
	}
	if b.counts["tunnels-resynchronised"] != 1 {
		t.Errorf("tunnels-resynchronised %d", b.counts["tunnels-resynchronised"])
	}
	b.advance(zlbDelay)
	rec := b.records[len(b.records)-1]
	if !rec.GetResynchronised() || rec.GetNs() != uint32(b.peerNr) || rec.GetNr() != uint32(b.peerNs) {
		t.Errorf("the record is ns=%d nr=%d resynchronised=%t", rec.GetNs(), rec.GetNr(), rec.GetResynchronised())
	}
	// A second takeover does not count it again.
	again := takeover(t, b)
	again.ack()
	if again.counts["tunnels-resynchronised"] != 0 || !again.tun.snapshot().resynchronised {
		t.Errorf("the second restore counted %d", again.counts["tunnels-resynchronised"])
	}
}

// A peer that does not answer the Hello is cleared as always.
func TestARestoredTunnelWhosePeerIsGoneIsCleared(t *testing.T) {
	old := newBed(t)
	old.establish()
	old.connect("a", 0x7001)
	b := takeover(t, old, restoredCall{key: "a", localSessionID: old.local("a"), peerSessionID: 0x7001})
	b.advance(47 * time.Second)
	if !b.tun.gone || b.down["a"].cause != lostService || b.ended[0] != failExhausted {
		t.Errorf("gone %t, a ended %+v, ended %v", b.tun.gone, b.down["a"], b.ended)
	}
}

// ADR 0070 point 5: "A tunnel still in SCCRQ, SCCRP or SCCCN ... is
// withdrawn, never resumed ... and the entity is deleted." The
// originator's record holds no peer id, so nothing is sent (row S34).
func TestATunnelInItsExchangeIsWithdrawnAtARestore(t *testing.T) {
	old := newBed(t)
	old.open()
	old.call("w1")
	old.call("w2")
	// The record that lists the waiting calls.
	old.advance(time.Second)
	old.do(item{kind: itemRelease, key: "nobody"})
	if err := old.tun.write(old.tun.ch.state()); err != nil {
		t.Fatal(err)
	}
	b := takeover(t, old)
	if b.tun != nil {
		t.Fatal("a tunnel in its exchange was resumed")
	}
	if len(b.sent) != 0 || len(b.removed) != 1 || len(b.deleted) != 1 {
		t.Errorf("sent %d, entity deletions %d, record deletions %d", len(b.sent), len(b.removed), len(b.deleted))
	}
	if b.failed["w1"] != failWithdrawn || b.failed["w2"] != failWithdrawn {
		t.Errorf("failed %v", b.failed)
	}
	if until := b.cfg.ids.held[0x0102]; !until.Equal(b.clock.Add(47 * time.Second)) {
		t.Errorf("the withdrawn tunnel's id is held until %s", until)
	}
}

// A record in the retention after a StopCCN is deleted with its
// entity: its sessions were told when it stopped.
func TestARecordInItsRetentionIsDeletedAtARestore(t *testing.T) {
	old := newBed(t)
	old.establish()
	old.connect("a", 0x7001)
	old.do(item{kind: itemClear, reply: make(chan int, 1)})
	b := takeover(t, old)
	if b.tun != nil || len(b.sent) != 0 || len(b.removed) != 1 || len(b.deleted) != 1 || len(b.failed) != 0 {
		t.Errorf("resumed %t, sent %d, entity deletions %d, record deletions %d, failed %v", b.tun != nil, len(b.sent), len(b.removed), len(b.deleted), b.failed)
	}
}

// A journal that fails at the restore: the Hello cannot leave, the
// tunnel closes, and the withdrawn calls' owners are still told.
func TestAFailedWriteAtARestoreStillTellsEveryOwner(t *testing.T) {
	old := newBed(t)
	old.establish()
	old.connect("up", 0x7001)
	old.call("answered")
	old.peer(old.local("answered"), msgICRP, avpU16(attrAssignedSessionID, 0x7002))

	b := newBed(t)
	b.appendErr = errors.New("journal closed")
	b.tun = restoreTunnel(b.cfg, b, old.records[len(old.records)-1],
		[]restoredCall{{key: "up", localSessionID: old.local("up"), peerSessionID: 0x7001}}, b.clock)
	b.drain()
	if len(b.sent) != 0 || !b.tun.gone {
		t.Errorf("sent %d, gone %t", len(b.sent), b.tun.gone)
	}
	if b.failed["answered"] != failWithdrawn || b.down["up"].cause != lostService || b.ended[0] != failLocal {
		t.Errorf("failed %v, ended %v, tunnel ended %v", b.failed, b.down, b.ended)
	}
}
