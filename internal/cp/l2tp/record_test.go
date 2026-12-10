// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	// The journal is the old leader's: its message and call records
	// are there for the new one (ADR 0103).
	b.kept = replayed{messages: maps.Clone(old.kept.messages), calls: maps.Clone(old.kept.calls)}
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

// ADR 0103: a message is written once and a call once per change,
// whatever the tunnel already holds, and the tunnel's record holds
// neither. 200 calls placed on an established tunnel whose peer takes
// four at a time queue 200 ICRQs: 200 message records and 200 call
// records, where the record of ADR 0070 was written 200 times with a
// queue and a call list that grew to 200.
func TestAMessageAndACallAreWrittenOnceWhateverTheTunnelHolds(t *testing.T) {
	b := newBed(t)
	b.establish()
	messages, calls := b.writes[journalv1.Kind_KIND_L2TP_MESSAGE], b.writes[journalv1.Kind_KIND_L2TP_CALL]
	const n = 200
	for i := range n {
		b.call(fmt.Sprintf("k%03d", i))
	}
	if got := b.writes[journalv1.Kind_KIND_L2TP_MESSAGE] - messages; got != n {
		t.Errorf("%d message records for %d ICRQs", got, n)
	}
	if got := b.writes[journalv1.Kind_KIND_L2TP_CALL] - calls; got != n {
		t.Errorf("%d call records for %d calls", got, n)
	}
	// What a restore would read is still the whole of it (the bed makes
	// every tunnel record whole as assemble does).
	last := b.records[len(b.records)-1]
	if len(last.GetQueue()) != n || len(last.GetCalls()) != n {
		t.Errorf("a restore would read a queue of %d and %d calls, want %d of each", len(last.GetQueue()), len(last.GetCalls()), n)
	}
	// An established call leaves the journal, and its ICRQ and its
	// ICCN with the peer's acknowledgements, at the tunnel's next
	// write: an acknowledgement alone writes nothing, as it wrote no
	// record before.
	one := newBed(t)
	one.establish()
	one.connect("a", 0x7001)
	one.call("b")
	if _, held := one.kept.calls[callKey(one.cfg.id, "a")]; held || len(one.kept.calls) != 1 || len(one.kept.messages) != 1 {
		t.Errorf("a's record held %t, %d call and %d message records, want b's call and its ICRQ alone", held, len(one.kept.calls), len(one.kept.messages))
	}
	// The tunnel ends: nothing of it is left.
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	b.advance(time.Duration(retransmissionCycle(b.cfg.profile)) + time.Second)
	b.drain()
	if !b.tun.gone || len(b.kept.messages) != 0 || len(b.kept.calls) != 0 {
		t.Errorf("gone %t, %d message and %d call records left behind a tunnel that ended", b.tun.gone, len(b.kept.messages), len(b.kept.calls))
	}
}

// listJournal is a journal that lists what it is told.
type listJournal struct {
	appended []*journalv1.Record
	deleted  []string
}

func (j *listJournal) Append(rec *journalv1.Record) (uint64, error) {
	j.appended = append(j.appended, rec)
	return 0, nil
}

func (j *listJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	j.deleted = append(j.deleted, kind.String()+" "+key)
	return 0, nil
}

// ADR 0103, the restore: a tunnel record is made whole from its
// message and call records, oldest message first across the wrap of
// the sequence space; Ns is read forward from a message that was
// written ahead of the tunnel record a crash lost; what no tunnel
// record names is removed; and a record of before, which holds its
// queue and calls inside it, is written again in the shape since.
func TestARestoreMakesEachTunnelRecordWholeFromItsMessagesAndCalls(t *testing.T) {
	message := func(id string, ns uint16) *journalv1.L2TpMessageRecord {
		return &journalv1.L2TpMessageRecord{TunnelId: id, Ns: uint32(ns), Message: []byte{byte(ns >> 8), byte(ns)}}
	}
	call := func(id, key string) *journalv1.L2TpCallRecord {
		return &journalv1.L2TpCallRecord{TunnelId: id, Call: &journalv1.L2TpTunnelRecord_Call{Key: key, LocalSessionId: 7}}
	}
	// Ns 2 of the record: the messages 65534, 65535, 0, 1 are queued and
	// 2 was written with the record that counted it lost.
	wrapped := &journalv1.L2TpTunnelRecord{Id: "t-wrapped", Ns: 2}
	old := &journalv1.L2TpTunnelRecord{Id: "t-old", Ns: 9, Queue: [][]byte{{7}, {8}}, Calls: []*journalv1.L2TpTunnelRecord_Call{{Key: "inside"}}}
	idle := &journalv1.L2TpTunnelRecord{Id: "t-idle", Ns: 40}
	r := replayed{
		tunnels:  map[string]*journalv1.L2TpTunnelRecord{"t-wrapped": wrapped, "t-old": old, "t-idle": idle},
		messages: map[string]*journalv1.L2TpMessageRecord{},
		calls: map[string]*journalv1.L2TpCallRecord{
			callKey("t-wrapped", "a"): call("t-wrapped", "a"),
			callKey("t-gone", "b"):    call("t-gone", "b"),
			callKey("t-old", "stale"): call("t-old", "stale"),
		},
	}
	for _, ns := range []uint16{0, 65535, 2, 65534, 1} {
		r.messages[messageKey("t-wrapped", ns)] = message("t-wrapped", ns)
	}
	r.messages[messageKey("t-gone", 5)] = message("t-gone", 5)
	j := &listJournal{}
	if err := assemble(j, slog.New(slog.DiscardHandler), r); err != nil {
		t.Fatal(err)
	}

	var order []uint16
	for _, m := range wrapped.GetQueue() {
		order = append(order, uint16(m[0])<<8|uint16(m[1]))
	}
	if !slices.Equal(order, []uint16{65534, 65535, 0, 1, 2}) || wrapped.GetNs() != 3 {
		t.Errorf("the queue is %v with Ns %d, want 65534 to 2 in order and Ns 3", order, wrapped.GetNs())
	}
	if len(wrapped.GetCalls()) != 1 || wrapped.GetCalls()[0].GetKey() != "a" {
		t.Errorf("the calls are %v, want a", wrapped.GetCalls())
	}
	if len(idle.GetQueue()) != 0 || idle.GetNs() != 40 {
		t.Errorf("a tunnel with nothing queued reads %d messages and Ns %d", len(idle.GetQueue()), idle.GetNs())
	}
	slices.Sort(j.deleted)
	want := []string{
		"KIND_L2TP_CALL " + callKey("t-gone", "b"),
		"KIND_L2TP_CALL " + callKey("t-old", "stale"),
		"KIND_L2TP_MESSAGE " + messageKey("t-gone", 5),
	}
	if !slices.Equal(j.deleted, want) {
		t.Errorf("deleted %v, want %v", j.deleted, want)
	}
	// The record of before: its two messages at Ns 7 and 8, its call,
	// then the record without them, in that order; the restore still
	// reads both from the record it was handed.
	var wrote []string
	for _, rec := range j.appended {
		wrote = append(wrote, rec.GetKind().String()+" "+rec.GetKey())
	}
	wantWrote := []string{
		"KIND_L2TP_MESSAGE " + messageKey("t-old", 7),
		"KIND_L2TP_MESSAGE " + messageKey("t-old", 8),
		"KIND_L2TP_CALL " + callKey("t-old", "inside"),
		"KIND_L2TP_TUNNEL t-old",
	}
	if !slices.Equal(wrote, wantWrote) {
		t.Errorf("wrote %v, want %v", wrote, wantWrote)
	}
	if slim := j.appended[len(j.appended)-1].GetL2TpTunnel(); len(slim.GetQueue()) != 0 || len(slim.GetCalls()) != 0 || slim.GetNs() != 9 {
		t.Errorf("the record written again holds a queue of %d and %d calls", len(slim.GetQueue()), len(slim.GetCalls()))
	}
	if len(old.GetQueue()) != 2 || len(old.GetCalls()) != 1 {
		t.Errorf("the restore reads a queue of %d and %d calls from the record of before", len(old.GetQueue()), len(old.GetCalls()))
	}
}

// memJournal is a journal in memory: the newest record of each key by
// kind, replayed in the order written.
type memJournal struct {
	log []*journalv1.Record
}

func (j *memJournal) Append(rec *journalv1.Record) (uint64, error) {
	j.log = append(j.log, rec)
	return 0, nil
}

func (j *memJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	j.log = append(j.log, &journalv1.Record{Kind: kind, Key: key, Deleted: true})
	return 0, nil
}

func (j *memJournal) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	for _, rec := range j.log {
		if rec.GetKind() == kind {
			if err := fn(rec); err != nil {
				return err
			}
		}
	}
	return nil
}

// ADR 0103 and ADR 0098 point 7, the way back to data format 1: every
// tunnel record holds its queue and its calls inside it again, no
// message or call record is left, and a control plane of this format
// that meets the result reads the same tunnel and writes it forward.
func TestTheWayBackToFormat1FoldsMessagesAndCallsIntoTheirTunnelRecords(t *testing.T) {
	j := &memJournal{}
	put := func(kind journalv1.Kind, key string, rec *journalv1.Record) {
		rec.Kind, rec.Key = kind, key
		j.Append(rec)
	}
	put(journalv1.Kind_KIND_L2TP_TUNNEL, "t-busy", &journalv1.Record{Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{Id: "t-busy", Ns: 5, Nr: 9}}})
	put(journalv1.Kind_KIND_L2TP_TUNNEL, "t-idle", &journalv1.Record{Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{Id: "t-idle", Ns: 2}}})
	for _, ns := range []uint16{4, 3} {
		put(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey("t-busy", ns), &journalv1.Record{Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-busy", Ns: uint32(ns), Message: []byte{byte(ns)}}}})
	}
	put(journalv1.Kind_KIND_L2TP_CALL, callKey("t-busy", "a"), &journalv1.Record{Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: "t-busy", Call: &journalv1.L2TpTunnelRecord_Call{Key: "a", LocalSessionId: 7, IcrqSent: true}}}})
	// A message a tunnel's end left behind.
	put(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey("t-gone", 1), &journalv1.Record{Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-gone", Ns: 1}}})
	written := len(j.log)

	if err := ToFormat1(j, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	r, err := replay(j)
	if err != nil {
		t.Fatal(err)
	}
	busy := r.tunnels["t-busy"]
	if len(r.messages) != 0 || len(r.calls) != 0 {
		t.Errorf("%d message and %d call records left in format 1", len(r.messages), len(r.calls))
	}
	if q := busy.GetQueue(); len(q) != 2 || q[0][0] != 3 || q[1][0] != 4 || busy.GetNs() != 5 || busy.GetNr() != 9 {
		t.Errorf("the busy tunnel reads queue %v, Ns %d, Nr %d", q, busy.GetNs(), busy.GetNr())
	}
	if c := busy.GetCalls(); len(c) != 1 || c[0].GetKey() != "a" || c[0].GetLocalSessionId() != 7 || !c[0].GetIcrqSent() {
		t.Errorf("the busy tunnel's calls read %v", c)
	}
	// The tunnel with nothing queued was not written again.
	for _, rec := range j.log[written:] {
		if rec.GetKey() == "t-idle" {
			t.Error("a tunnel with nothing beside its record was written again")
		}
	}

	// Forward again: this format's restore reads the record of before
	// and writes it in its own shape.
	if err := assemble(j, slog.New(slog.DiscardHandler), r); err != nil {
		t.Fatal(err)
	}
	again, err := replay(j)
	if err != nil {
		t.Fatal(err)
	}
	if rec := again.tunnels["t-busy"]; len(rec.GetQueue()) != 0 || len(rec.GetCalls()) != 0 || len(again.messages) != 2 || len(again.calls) != 1 {
		t.Errorf("forward again: the record holds %d messages and %d calls inside it, with %d message and %d call records beside it",
			len(rec.GetQueue()), len(rec.GetCalls()), len(again.messages), len(again.calls))
	}

	// A journal that cannot be read or written converts nothing.
	boom := errors.New("journal closed")
	if err := ToFormat1(failingJournal{memJournal: j, replay: boom}, slog.New(slog.DiscardHandler)); !errors.Is(err, boom) {
		t.Errorf("a journal that cannot be replayed: %v", err)
	}
	if err := ToFormat1(failingJournal{memJournal: j, write: boom}, slog.New(slog.DiscardHandler)); !errors.Is(err, boom) {
		t.Errorf("a journal that cannot be written: %v", err)
	}
}

// failingJournal fails its replays or its writes.
type failingJournal struct {
	*memJournal
	replay, write error
}

func (j failingJournal) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	if j.replay != nil {
		return j.replay
	}
	return j.memJournal.Replay(kind, fn)
}

func (j failingJournal) Append(rec *journalv1.Record) (uint64, error) {
	if j.write != nil {
		return 0, j.write
	}
	return j.memJournal.Append(rec)
}

func (j failingJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if j.write != nil {
		return 0, j.write
	}
	return j.memJournal.Delete(kind, key)
}
