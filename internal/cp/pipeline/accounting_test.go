// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// fakeAcct is the provider as the core sees it: it plans what it is
// told to, records every send and lets a test answer with an
// acknowledgement.
type fakeAcct struct {
	mu       sync.Mutex
	enabled  bool
	interval uint32
	groups   []string
	calls    []string
	// applyCountAtStart is how many entities the store held when the
	// Start was called (ADR 0033 point 4: before the Apply).
	applyCountAtStart int
	store             *stubStore
	// lastInterim is the context the last Interim was handed.
	lastInterim *journalv1.SessionContext
	// lastStop is the context the last Stop was handed.
	lastStop *journalv1.SessionContext
}

func (f *fakeAcct) Plan(sc *journalv1.SessionContext, acceptInterval uint32) AccountingPlan {
	if !f.enabled {
		return AccountingPlan{}
	}
	interval := f.interval
	if interval == 0 {
		interval = acceptInterval
	}
	return AccountingPlan{Enabled: true, Interval: interval, NasPortID: sc.GetCircuit() + ":" + fmt.Sprint(sc.GetOuterVlan()), Authentic: journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL}
}

func (f *fakeAcct) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeAcct) Start(sc *journalv1.SessionContext) {
	f.mu.Lock()
	f.applyCountAtStart = len(f.store.entities)
	f.mu.Unlock()
	f.record("start:" + sc.GetAccountingSessionId())
}
func (f *fakeAcct) Interim(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	f.mu.Lock()
	f.lastInterim = sc
	f.mu.Unlock()
	f.record(fmt.Sprintf("interim:%s:%d", sc.GetAccountingSessionId(), total.GetIpv4RxBytes()))
}
func (f *fakeAcct) Stop(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	f.mu.Lock()
	f.lastStop = sc
	f.mu.Unlock()
	f.record(fmt.Sprintf("stop:%s:%d:%d", sc.GetAccountingSessionId(), total.GetIpv4RxBytes(), sc.GetTerminateCause()))
}
func (f *fakeAcct) On(group string)  { f.record("on:" + group) }
func (f *fakeAcct) Groups() []string { return f.groups }
func (f *fakeAcct) Drop(id string)   { f.record("drop:" + id) }

func (f *fakeAcct) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeAcct) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// acctRig is the rig with the provider bound and the deterministic
// jitter (the two random octets 0x8000: half of the 10 percent).
func acctRig(t *testing.T) (*rig, *fakeAcct) {
	t.Helper()
	r := newRig(t)
	acct := &fakeAcct{enabled: true, groups: []string{"g1"}, store: r.store}
	r.p.SetAccounting(acct)
	r.p.rand = func(n int) []byte { return []byte{0x80, 0x00, 1, 2, 3, 4, 5, 6}[:n] }
	return r, acct
}

// online admits and commits a session on ac-1 with the auth result
// given, returning its context.
func (r *rig) online(t *testing.T, acID, key string, res AuthResult) *journalv1.SessionContext {
	t.Helper()
	r.auth.res = res
	f := r.frame(acID)
	adm, err := f.Admit(key, "02:00:00:00:00:01", Evidence{CircuitID: "c1"}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	sc, _ := f.Context(key)
	return sc
}

func counters(rx uint64) *upv1.SessionCounters {
	return &upv1.SessionCounters{Ipv4RxBytes: rx, Ipv4RxPackets: rx / 10, Ipv4TxBytes: rx * 2, Ipv4TxPackets: rx / 5}
}

func (r *rig) report(member, id string, c *upv1.SessionCounters, final bool) {
	r.p.OnSessionStats(bus.Event{Key: member, Msg: &upv1.SessionStatsReport{SessionId: id, Counters: c, Final: final}})
}

// ADR 0033 points 2 to 5 and 10: the context captures the plan at
// Commit (START_PENDING, the Acct-Session-Id of the admission, the
// interval, the NAS-Port-Id, Acct-Authentic, the bound address, the
// arrival and the evidence), the Start's acknowledgement rewrites it
// STARTED, the routine rewrites it STOP_PENDING under the
// Acct-Session-Id with the cause and the instant, the active member's
// final report drives the Stop with its counters, and the Stop's
// acknowledgement deletes the record. A stale acknowledgement is
// counted; without a provider or an accounting group every session
// is NONE and the routine deletes the context as before.
func TestAccountingLifecycleOnTheSessionContext(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 300, Class: [][]byte{[]byte("c")}, AccountingUsername: "nemo"})
	id := SessionID(key1)
	if sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING || sc.GetAcctInterimIntervalSeconds() != 300 || sc.GetNasPortId() != "ac-1:100" ||
		sc.GetAcctAuthentic() != journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL || sc.GetIpv4Address() != "10.1.1.10" || sc.GetOuterVlan() != 100 || sc.GetAuthEvidence().GetCircuitId() != "c1" ||
		string(sc.GetClass()[0]) != "c" || sc.GetAccountingUsername() != "nemo" || !strings.HasPrefix(sc.GetAccountingSessionId(), id+"-") {
		t.Fatalf("context %+v", sc)
	}
	if acct.last() != "start:"+sc.GetAccountingSessionId() || acct.applyCountAtStart != 0 || len(r.store.entities) != 1 {
		t.Fatalf("start %q before %d applies, then %d", acct.last(), acct.applyCountAtStart, len(r.store.entities))
	}
	// The push is the profile's default stats-interval (60), under the
	// 300 s interim and the 600 s idle timeout (ADR 0044 point 4).
	if e := r.store.entities[0].GetIpoeSession(); e.GetServices().GetStatsIntervalSeconds() != 60 {
		t.Fatalf("entity %+v", e)
	}
	// A stale Start ack (another id) is counted; the right one moves
	// the record to STARTED.
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: "other"})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: "nobody", AcctSessionID: sc.GetAccountingSessionId()})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	if rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id]; rec.GetSessionContext().GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_STARTED {
		t.Fatalf("after the start ack: %v", rec)
	}
	if r.p.counted()["stale accounting ack"] != 2 {
		t.Fatalf("counters %v", r.p.counted())
	}
	r.report("up1", id, counters(1000), false)
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	live := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)
	pending := live[sc.GetAccountingSessionId()].GetSessionContext()
	if _, still := live[id]; still || pending.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING || pending.GetTerminateCause() != userRequest || pending.GetTerminatedAt().AsTime() != r.now {
		t.Fatalf("records after terminate: %v", live)
	}
	if acct.count("stop:") != 0 {
		t.Fatal("stop sent before the final report")
	}
	// A report for an unknown session, a non-final one and a final
	// from the wrong member are counted; the active member's final
	// report sends the Stop with the counters it carried.
	r.report("up1", "sess-nobody", counters(1), false)
	r.p.OnSessionStats(bus.Event{Key: "up1", Msg: &upv1.Apply{}})
	r.report("up1", id, counters(1500), false)
	r.report("up2", id, counters(1500), true)
	r.report("up1", id, counters(2000), true)
	if acct.last() != fmt.Sprintf("stop:%s:2000:1", sc.GetAccountingSessionId()) {
		t.Fatalf("stop %q", acct.last())
	}
	c := r.p.counted()
	if c["stats for a session not on record"] != 1 || c["stats for an ending ignored: not a final report the stop waits for"] != 2 || c["stops-from-final-report"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// The Stop from the final report disarms the bound: a server slower
	// than the bound to acknowledge it (tests/18 with FreeRADIUS
	// stalled, #299) drew a second Stop "without every final report".
	r.p.Tick(r.now.Add(11 * time.Second))
	if acct.count("stop:") != 1 || r.p.counted()["stops-from-baseline-bound-passed"] != 0 {
		t.Fatalf("a second stop at the bound: %v %v", acct.calls, r.p.counted())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, AcctSessionID: "other"})
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	if len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 || len(r.p.stopping) != 0 {
		t.Fatal("stop ack did not delete the record")
	}
	// NONE: no accounting group, the context is deleted at the
	// deletions and no report is awaited.
	acct.enabled = false
	sc = r.online(t, "ac-1", key1, AuthResult{})
	if sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED || acct.count("start:") != 1 {
		t.Fatalf("none: %+v %v", sc, acct.calls)
	}
	r.p.Terminate(key1, userRequest)
	if len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 || len(r.p.stopping) != 0 {
		t.Fatal("a NONE session left a record")
	}
	// Without a provider at all: the same.
	r.p.SetAccounting(nil)
	sc = r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	if sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED || r.p.Tick(r.now) != 0 {
		t.Fatalf("no provider: %+v", sc)
	}
	r.p.Terminate(key1, userRequest)
}

// RAS-1 (research/radius-at-scale.md): a final report finds the stop
// that waits for it by its session, whatever the number of stops
// pending, each Stop carrying its own session's counters; the index is
// empty again once every Stop is acknowledged. RAS-2: a subscriber
// that ended, came back and ended again before the first Stop was
// acknowledged has two stops pending, and each final report goes to
// one that still waits for it, the older first.
func TestAFinalReportFindsItsStopAmongManyAndAmongItsSubscribersOwn(t *testing.T) {
	r, acct := acctRig(t)
	const n = 100
	key := func(i int) string { return fmt.Sprintf("ac-1/02:00:00:00:00:%02x", i) }
	acctIDs := map[int]string{}
	for i := 2; i < 2+n; i++ {
		acctIDs[i] = r.onlineAs(t, i, "u").GetAccountingSessionId()
	}
	for i := 2; i < 2+n; i++ {
		if err := r.p.Terminate(key(i), userRequest); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.p.stopping) != n || len(r.p.stopBySession) != n {
		t.Fatalf("%d stops pending, %d sessions indexed, want %d of each", len(r.p.stopping), len(r.p.stopBySession), n)
	}
	// The final reports arrive in the reverse of the order of the endings.
	for i := 1 + n; i >= 2; i-- {
		r.report("up1", SessionID(key(i)), counters(uint64(1000*i)), true)
		if want := fmt.Sprintf("stop:%s:%d:", acctIDs[i], 1000*i); !strings.HasPrefix(acct.last(), want) {
			t.Fatalf("subscriber %d: stop %q, want %q", i, acct.last(), want)
		}
	}
	if c := r.p.counted(); c["stops-from-final-report"] != n {
		t.Fatalf("counters %v", c)
	}
	for i := 2; i < 2+n; i++ {
		r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key(i), AcctSessionID: acctIDs[i]})
	}
	if len(r.p.stopping) != 0 || len(r.p.stopBySession) != 0 {
		t.Fatalf("after every ack: %d stops pending, %d sessions indexed", len(r.p.stopping), len(r.p.stopBySession))
	}

	// One subscriber, two endings, neither Stop acknowledged.
	var ended [2]string
	for round := range ended {
		r.p.rand = func(n int) []byte { return []byte{0x80, 0x00, 9, 9, 9, 9, 9, byte(round)}[:n] }
		ended[round] = r.onlineAs(t, 2, "u").GetAccountingSessionId()
		if err := r.p.Terminate(key(2), userRequest); err != nil {
			t.Fatal(err)
		}
	}
	id := SessionID(key(2))
	if ended[0] == ended[1] || len(r.p.stopping) != 2 || len(r.p.stopBySession[id]) != 2 {
		t.Fatalf("two endings of one subscriber: ids %v, %d stops pending, %d indexed", ended, len(r.p.stopping), len(r.p.stopBySession[id]))
	}
	for round, rx := range []uint64{100, 200} {
		r.report("up1", id, counters(rx), true)
		if want := fmt.Sprintf("stop:%s:%d:", ended[round], rx); !strings.HasPrefix(acct.last(), want) {
			t.Fatalf("final report %d: stop %q, want %q", round+1, acct.last(), want)
		}
	}
	// A third final report, with both Stops gone, sends the older
	// one again with the newer counters (completeStop).
	r.report("up1", id, counters(300), true)
	if want := fmt.Sprintf("stop:%s:300:", ended[0]); !strings.HasPrefix(acct.last(), want) {
		t.Fatalf("a final report after both stops went: stop %q, want %q", acct.last(), want)
	}
	// The first Stop's acknowledgement leaves the second indexed alone.
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key(2), AcctSessionID: ended[0]})
	if len(r.p.stopBySession[id]) != 1 || r.p.stopBySession[id][0] != r.p.stopping[ended[1]] {
		t.Fatalf("after the first ack: %d indexed, %d pending", len(r.p.stopBySession[id]), len(r.p.stopping))
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key(2), AcctSessionID: ended[1]})
	if len(r.p.stopping) != 0 || len(r.p.stopBySession) != 0 {
		t.Fatalf("after both acks: %d stops pending, %d sessions indexed", len(r.p.stopping), len(r.p.stopBySession))
	}
}

// ADR 0033 point 5: a final report that does not arrive within the
// bound sends the Stop from the baseline with a counter; a Lost
// Service ending (the UP lost its state) and a session whose active
// member is not associated send it at once; the stop entry outlives
// a second send until the acknowledgement.
func TestStopFromTheBaselineAfterTenSeconds(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.report("up1", SessionID(key1), counters(700), false)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(600)})
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	r.p.Tick(r.now.Add(9 * time.Second))
	if acct.count("stop:") != 0 {
		t.Fatal("stop before the bound")
	}
	r.p.Tick(r.now.Add(10 * time.Second))
	if acct.last() != fmt.Sprintf("stop:%s:700:1", sc.GetAccountingSessionId()) || r.p.counted()["stops-from-baseline-bound-passed"] != 1 {
		t.Fatalf("stop %q counters %v", acct.last(), r.p.counted())
	}
	r.p.Tick(r.now.Add(20 * time.Second))
	if acct.count("stop:") != 1 {
		t.Fatal("the bound fired twice")
	}
	// A late final report after the bound still completes with the
	// newer counters; the provider collapses the two.
	r.report("up1", SessionID(key1), counters(800), true)
	if acct.count("stop:") != 2 {
		t.Fatal("late final report ignored")
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})

	// Lost Service on a session the user plane still holds (an LNS
	// closing the call, an upstream lease ending): the member reports,
	// so the Stop waits for its final report and goes once, with those
	// counters (rfc2866 5.1; osvbng #664: sent at once on the cause,
	// it was followed by a second Stop a millisecond later).
	sc = r.online(t, "ac-1", key1, AuthResult{})
	stops := acct.count("stop:")
	if err := r.p.Terminate(key1, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
		t.Fatal(err)
	}
	if acct.count("stop:") != stops {
		t.Fatalf("a lost service stop went before the member's final report: %q", acct.last())
	}
	r.report("up1", SessionID(key1), counters(90), true)
	if acct.count("stop:") != stops+1 || acct.last() != fmt.Sprintf("stop:%s:90:3", sc.GetAccountingSessionId()) {
		t.Fatalf("lost service stop on a held session %q, %d stops", acct.last(), acct.count("stop:")-stops)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})

	// Lost Service because the server dropped the entity (a UP's state
	// loss): no report can come, so at once, from the baseline (the
	// floor the server holds when nothing newer arrived).
	sc = r.online(t, "ac-1", key1, AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(50)})
	delete(r.store.has, SessionID(key1))
	r.p.OnSessionsDropped(bus.Event{Msg: &eventsv1.SessionsDropped{Reason: "up state lost", EntityIds: []string{SessionID(key1)}}})
	if acct.last() != fmt.Sprintf("stop:%s:50:3", sc.GetAccountingSessionId()) || r.p.counted()["stops-from-baseline-no-report"] != 1 {
		t.Fatalf("lost service stop %q", acct.last())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})

	// The active member away: nothing can report, at once.
	sc = r.online(t, "ac-1", key1, AuthResult{})
	r.store.away = "up1"
	r.p.Terminate(key1, userRequest)
	if acct.last() != fmt.Sprintf("stop:%s:0:1", sc.GetAccountingSessionId()) {
		t.Fatalf("away stop %q", acct.last())
	}
	r.store.away = ""
	// A circuit removed under its session: placed nowhere, no member
	// to wait for.
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	sc = r.online(t, "ac-1", key1, AuthResult{})
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=ac-1]"))
	}); err != nil {
		t.Fatal(err)
	}
	r.p.Terminate(key1, userRequest)
	if acct.last() != fmt.Sprintf("stop:%s:0:1", sc.GetAccountingSessionId()) {
		t.Fatalf("unplaced stop %q", acct.last())
	}
}

// RS-12, ADR 0033 points 3 and 5: a restart hands the provider every
// START_PENDING session's Start again and every STOP_PENDING
// context's Stop from its baseline, resumed rather than withdrawn; a
// STARTED session is left to its next interim.
func TestRestoreResumesStopPending(t *testing.T) {
	r, _ := acctRig(t)
	pendingStart := r.online(t, "ac-1", key1, AuthResult{})
	started := r.online(t, "ac-1", "ac-1/02:00:00:00:00:02", AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: started.GetSubscriberKey(), AcctSessionID: started.GetAccountingSessionId()})
	ended := r.online(t, "ac-1", "ac-1/02:00:00:00:00:03", AuthResult{})
	r.report("up1", SessionID(ended.GetSubscriberKey()), counters(300), false)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: ended.GetSubscriberKey(), AcctSessionID: ended.GetAccountingSessionId(), Total: counters(300)})
	r.p.Terminate(ended.GetSubscriberKey(), userRequest)
	for _, e := range r.store.entities {
		r.store.has[e.GetIpoeSession().GetId()] = true
	}

	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	acct2 := &fakeAcct{enabled: true, store: r2.store}
	r2.store.has = r.store.has
	r2.p.SetAccounting(acct2)
	sessions, withdrawn, err := r2.p.Restore()
	if err != nil || sessions != 2 || withdrawn != 0 {
		t.Fatalf("restore %d %d %v", sessions, withdrawn, err)
	}
	if acct2.count("start:") != 1 || acct2.last() != fmt.Sprintf("stop:%s:300:1", ended.GetAccountingSessionId()) || acct2.calls[0] != "start:"+pendingStart.GetAccountingSessionId() {
		t.Fatalf("resumed calls %v", acct2.calls)
	}
	if len(r2.p.stopping) != 1 {
		t.Fatal("stop pending not indexed")
	}
	r2.p.Tick(r2.now.Add(11 * time.Second))
	if acct2.count("stop:") != 1 {
		t.Fatal("a resumed stop fired again on the bound")
	}
	r2.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: ended.GetSubscriberKey(), AcctSessionID: ended.GetAccountingSessionId()})
	if len(r2.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 2 {
		t.Fatal("stop record not deleted after the restart")
	}
	// A deleted STOP_PENDING record replayed as deleted leaves nothing.
	r3 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r3.store.has = r.store.has
	if _, _, err := r3.p.Restore(); err != nil || len(r3.p.stopping) != 0 {
		t.Fatalf("third restore %v %d", err, len(r3.p.stopping))
	}
}

// ADR 0033 point 6, RAD-55, RAD-56: the interim runs on the core's
// timer from the record's interval, the first at the interval plus a
// uniform offset of up to 10 percent, then every interval, from the
// counters the core holds; a START_PENDING session gets none; a
// missed push draws a StatsQuery to the active member; the
// acknowledgement moves the floor and the next total never reports
// below it.
func TestInterimFromTheCoresTimer(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id := SessionID(key1)
	// Jitter: the two random octets 0x8000 of 0x10000 times 6 s is 3 s.
	r.p.Tick(r.now.Add(62 * time.Second))
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.p.Tick(r.now.Add(62 * time.Second))
	if acct.count("interim:") != 0 {
		t.Fatalf("interim before its instant or while start pending: %v", acct.calls)
	}
	// Due with no report from the member yet: the query goes and the
	// interim waits once (3 s) for its answer, then goes with what the
	// core holds.
	r.p.Tick(r.now.Add(64 * time.Second))
	if acct.count("interim:") != 0 || len(r.store.queries) != 1 || r.store.queries[0] != "up1:"+id {
		t.Fatalf("deferred interim %v queries %v", acct.calls, r.store.queries)
	}
	r.p.Tick(r.now.Add(66 * time.Second))
	if acct.count("interim:") != 0 {
		t.Fatal("interim before the deferral passed")
	}
	r.p.Tick(r.now.Add(67 * time.Second))
	if acct.last() != fmt.Sprintf("interim:%s:0", sc.GetAccountingSessionId()) || len(r.store.queries) != 2 {
		t.Fatalf("first interim %q queries %v", acct.last(), r.store.queries)
	}
	t0 := r.now
	r.now = t0.Add(100 * time.Second)
	r.report("up1", id, counters(900), false)
	r.p.Tick(t0.Add(126 * time.Second))
	r.p.Tick(t0.Add(127 * time.Second))
	r.p.Tick(t0.Add(128 * time.Second))
	if acct.count("interim:") != 2 || acct.last() != fmt.Sprintf("interim:%s:900", sc.GetAccountingSessionId()) || len(r.store.queries) != 2 {
		t.Fatalf("second interim %v queries %v", acct.calls, r.store.queries)
	}
	r.now = t0
	// The floor: an acknowledged total above what the member reports
	// (a report that went backwards without a reset) is never under-
	// reported.
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(5000)})
	if rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id]; rec.GetSessionContext().GetAccountingFloor().GetIpv4RxBytes() != 5000 {
		t.Fatalf("floor %v", rec.GetSessionContext().GetAccountingFloor())
	}
	// The member's report is minutes old: the interim waits interimDefer
	// for an answer that does not come, then goes with what the core
	// holds and queries again.
	r.store.queryErr = errors.New("away")
	r.p.Tick(r.now.Add(10 * time.Minute))
	if acct.count("interim:") != 2 || r.p.counted()["stats-query-failures"] != 1 {
		t.Fatalf("stale interim went at once: %v counters %v", acct.calls, r.p.counted())
	}
	r.p.Tick(r.now.Add(10*time.Minute + 3*time.Second))
	if acct.last() != fmt.Sprintf("interim:%s:5000", sc.GetAccountingSessionId()) || r.p.counted()["stats-query-failures"] != 2 {
		t.Fatalf("floored interim %q counters %v", acct.last(), r.p.counted())
	}
	// A CP that slept past several intervals catches up from now.
	r.p.Tick(r.now.Add(11*time.Minute + 3*time.Second))
	r.p.Tick(r.now.Add(11*time.Minute + 6*time.Second))
	if acct.count("interim:") != 4 {
		t.Fatalf("catch up: %v", acct.calls)
	}
	// Restored clocks: a restart rearms the next interim an interval
	// after the last acknowledgement (TestRestoreKeepsTheInterimCadence).
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.store.has = map[string]bool{id: true}
	r2.p.SetAccounting(&fakeAcct{enabled: true, store: r2.store})
	r2.p.Restore()
	if s := r2.p.sessions[id]; s == nil || s.acct.nextInterimAt.Before(r2.now.Add(60*time.Second)) {
		t.Fatal("restored session's interim not rearmed")
	}
}

// ADR 0033 point 6 (tests/06 under load, #299): the agent's report
// before the install's change reaches the CP at the apply, before any
// forwarding, and the agent arms the push clock at the apply, after
// the interim's at Commit; an interim whose jitter was shorter than
// that skew found the install report and went a full interval stale,
// output zero. A contributor's report older than half the push period
// is unsettled: the active member is queried and the interim waits for
// the answer, or interimDefer; a fresher report goes at once.
func TestInterimWaitsForAReportFresherThanHalfThePushPeriod(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id, acctID := SessionID(key1), sc.GetAccountingSessionId()
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: acctID})
	t0 := r.now
	r.report("up1", id, counters(1), false)
	r.p.Tick(t0.Add(63 * time.Second))
	if acct.count("interim:") != 0 || len(r.store.queries) != 1 || r.store.queries[0] != "up1:"+id {
		t.Fatalf("interim over the install report: %v queries %v", acct.calls, r.store.queries)
	}
	r.now = t0.Add(63500 * time.Millisecond)
	r.report("up1", id, counters(900), false)
	r.p.Tick(t0.Add(64 * time.Second))
	if acct.last() != fmt.Sprintf("interim:%s:900", acctID) || len(r.store.queries) != 1 {
		t.Fatalf("interim after the answer %q queries %v", acct.last(), r.store.queries)
	}
	r.now = t0.Add(110 * time.Second)
	r.report("up1", id, counters(1500), false)
	r.p.Tick(t0.Add(123 * time.Second))
	if acct.last() != fmt.Sprintf("interim:%s:1500", acctID) || len(r.store.queries) != 1 {
		t.Fatalf("interim over a fresh push %q queries %v", acct.last(), r.store.queries)
	}
}

// ADR 0033 point 6 as ADR 0044 point 4 amends it (OS-6): the entity's
// stats period is the smallest of the profile's stats-interval, the
// interim interval and the idle timeout; a session with neither of the
// last two pushes on the profile's cadence, and a profile the view does
// not hold falls back on the schema's default rather than on no push.
func TestStatsIntervalFoldsIntoThePush(t *testing.T) {
	cases := []struct {
		stats, interim, idle, want uint32
	}{{60, 0, 0, 60}, {10, 0, 0, 10}, {60, 30, 0, 30}, {60, 0, 20, 20}, {60, 600, 300, 60}, {120, 90, 100, 90}, {0, 0, 0, 60}, {0, 0, 40, 40}}
	for _, c := range cases {
		sc := &journalv1.SessionContext{AcctInterimIntervalSeconds: c.interim, IdleTimeoutSeconds: c.idle}
		if got := services(sc, serviceProfile{statsInterval: c.stats}, 0).GetStatsIntervalSeconds(); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
	// The install reads the profile's leaf from the running tree,
	// default materialised: the test document sets none, so every
	// entity carries 60 (basic has an idle timeout of 600 above it).
	r := newRig(t)
	f := r.frame("ac-1")
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{}, noFill); err != nil {
		t.Fatal(err)
	}
	if got := r.store.entities[0].GetIpoeSession().GetServices().GetStatsIntervalSeconds(); got != 60 {
		t.Fatalf("stats interval %d, want the profile's default 60", got)
	}
}

// ADR 0033 point 7 (rule 10): the first report from the active member
// makes it the contributor from zero; a backup's report is last seen
// only; a switchover queries the old active and folds its answer (or
// its last push after the bound) into the baseline with the new
// member's counters as its base; a counter reset on the contributor
// folds what it forwarded before; the total never goes below the
// floor; a member folded once and active again contributes only what
// it forwarded since; a Stop after a switchover is the sum of both
// members' forwarding.
func TestBaselineFoldsAcrossSwitchoverAndReset(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, store: r.store}
	r.p.SetAccounting(acct)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	key := "ac-g/02:00:00:00:00:09"
	adm, err := f.Admit(key, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 9)}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := func() *journalv1.SessionContext { c, _ := f.Context(key); return c }
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId()})
	r.report("up2", id, counters(5), false)
	if sc().GetAccountingMember() != "" || r.p.counted()["stats-from-backup-kept"] != 1 {
		t.Fatalf("backup report attributed: %+v", sc())
	}
	r.report("up1", id, counters(100), false)
	if sc().GetAccountingMember() != "up1" || sc().GetAccountingMemberBase() != nil {
		t.Fatalf("first report: %+v", sc())
	}
	tot := func() uint64 {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		s := r.p.sessions[id]
		return total(s.sc, s.acct.last[s.sc.GetAccountingMember()]).GetIpv4RxBytes()
	}
	if tot() != 100 {
		t.Fatalf("total %d", tot())
	}
	// Switchover: up2 active; its first report starts the fold with a
	// query to up1.
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.report("up2", id, counters(8), false)
	if r.store.queries[0] != "up1:"+id || sc().GetAccountingMember() != "up1" {
		t.Fatalf("fold start: queries %v member %s", r.store.queries, sc().GetAccountingMember())
	}
	r.report("up2", id, counters(9), false)
	if len(r.store.queries) != 1 {
		t.Fatal("a second query during the fold")
	}
	// The fold: up1's 150 join the baseline; up2's base is what it
	// last reported as backup (5), so the 8 and 9 it forwarded since
	// the switchover count.
	r.report("up1", id, counters(150), false)
	if sc().GetAccountingMember() != "up2" || sc().GetAccountingBaseline().GetIpv4RxBytes() != 150 || sc().GetAccountingMemberBase().GetIpv4RxBytes() != 5 {
		t.Fatalf("after the fold: %+v", sc())
	}
	r.report("up2", id, counters(29), false)
	if tot() != 174 {
		t.Fatalf("total after switchover %d", tot())
	}
	// A reset on the contributor: what it forwarded before is folded.
	r.report("up2", id, counters(3), false)
	if sc().GetAccountingBaseline().GetIpv4RxBytes() != 174 || sc().GetAccountingMemberBase() != nil || r.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("after the reset: %+v", sc())
	}
	r.report("up2", id, counters(10), false)
	if tot() != 184 {
		t.Fatalf("total after reset %d", tot())
	}
	// Back to up1, which answers nothing: the bound folds from the
	// last push; up1 then contributes only what it forwarded since.
	// up1 forwarded 5 more after the fold's snapshot (the announce
	// gap) and pushed them as backup; the switch back takes the mark
	// of its fold-out (150) as its base, so they count.
	r.report("up1", id, counters(155), false)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1"}}]}}}`)
	r.store.queryErr = errors.New("away")
	r.report("up1", id, counters(160), false)
	if r.p.counted()["stats-query-failures"] != 1 {
		t.Fatalf("counters %v", r.p.counted())
	}
	r.p.Tick(r.now.Add(4 * time.Second))
	if sc().GetAccountingMember() != "up2" {
		t.Fatal("folded before the bound")
	}
	// up1's base is its last report before it became active again
	// (150), so the 10 it forwarded since the switch back count and
	// its first stint is never counted twice.
	r.p.Tick(r.now.Add(5 * time.Second))
	if sc().GetAccountingMember() != "up1" || sc().GetAccountingBaseline().GetIpv4RxBytes() != 184 || sc().GetAccountingMemberBase().GetIpv4RxBytes() != 150 ||
		sc().GetAccountingPreviousMember() != "up2" || sc().GetAccountingPreviousMark().GetIpv4RxBytes() != 10 || r.p.counted()["baseline-folds-without-answer"] != 1 {
		t.Fatalf("after the bound: %+v", sc())
	}
	r.report("up1", id, counters(161), false)
	if tot() != 195 {
		t.Fatalf("total after switch back %d", tot())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId(), Total: counters(500)})
	if tot() != 500 {
		t.Fatalf("total under the floor %d", tot())
	}
	// The Stop after a switchover whose fold never ran (up2 active
	// again, no report from it as the active before the ending): the
	// Stop waits for both members' final reports and folds up1's
	// final, never its last push (vbng #192), so it is both members'
	// forwarding: 184 folded, up1's 170 less its base 150, up2's 40
	// less the mark 10 of its fold-out, under the floor of 500.
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.store.queryErr = nil
	acctID := sc().GetAccountingSessionId()
	r.p.Terminate(key, userRequest)
	r.report("up2", id, counters(40), true)
	if acct.count("stop:") != 0 || r.p.counted()["stops-waiting-final-report"] != 1 {
		t.Fatalf("stop before the contributor's final report: %v %v", acct.calls, r.p.counted())
	}
	r.report("up1", id, counters(170), true)
	if acct.last() != fmt.Sprintf("stop:%s:500:1", acctID) {
		t.Fatalf("stop %q", acct.last())
	}
	st := r.p.stopping[acctID]
	if st.sc.GetAccountingMember() != "up2" || st.sc.GetAccountingBaseline().GetIpv4RxBytes() != 204 || st.sc.GetAccountingMemberBase().GetIpv4RxBytes() != 10 {
		t.Fatalf("the stop's fold: %+v", st.sc)
	}
}

func (r *rig) reportEpoch(member, id string, c *upv1.SessionCounters, final bool, epoch uint64) {
	r.p.OnSessionStats(bus.Event{Key: member, Msg: &upv1.SessionStatsReport{SessionId: id, Counters: c, Final: final, DataplaneEpoch: epoch}})
}

// restarted is a second CP over the first's journal and datastore with
// the provider bound and the rig's jitter, every entity of the first
// still held, restored.
func (r *rig) restarted(t *testing.T) (*rig, *fakeAcct) {
	t.Helper()
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.redis = r.redis
	r2.store.has = map[string]bool{}
	for id := range r.store.has {
		r2.store.has[id] = true
	}
	for _, e := range r.store.entities {
		r2.store.has[e.GetIpoeSession().GetId()] = true
	}
	acct := &fakeAcct{enabled: true, store: r2.store}
	r2.p.SetAccounting(acct)
	r2.p.rand = r.p.rand
	r2.now = r.now
	if _, _, err := r2.p.Restore(); err != nil {
		t.Fatal(err)
	}
	return r2, acct
}

func (r *rig) totalOf(id string) uint64 {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	s := r.p.sessions[id]
	return total(s.sc, s.acct.last[s.sc.GetAccountingMember()]).GetIpv4RxBytes()
}

// RSV-16, ADR 0046 point 4 (amends ADR 0033 point 7): a report from
// the contributor under a dataplane epoch other than the recorded one
// is a counter reset, folded whether or not the CP saw the previous
// report. The CP restarted while the active member's VPP restarted:
// with no previous report in memory the fold takes the member's
// counters at the last acknowledged interim from the record, so only
// what it forwarded between that interim and the reset is lost, and
// the total never falls below the floor. A context whose epoch was
// never recorded (a UP before the field) keeps the counter heuristic
// and learns the epoch from the next report.
func TestResetByEpochFoldsWithoutThePreviousReport(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id := SessionID(key1)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.reportEpoch("up1", id, counters(100), false, 1)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(100)})
	if rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext(); rec.GetAccountingMemberDataplaneEpoch() != 1 {
		t.Fatalf("recorded epoch %d", rec.GetAccountingMemberDataplaneEpoch())
	}
	legacyKey := "ac-1/02:00:00:00:00:02"
	legacy := r.online(t, "ac-1", legacyKey, AuthResult{AcctInterimInterval: 60})
	legacyID := SessionID(legacyKey)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: legacyKey, AcctSessionID: legacy.GetAccountingSessionId()})
	r.report("up1", legacyID, counters(100), false)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: legacyKey, AcctSessionID: legacy.GetAccountingSessionId(), Total: counters(100)})
	// 30 more forwarded after the interim, never acknowledged: lost
	// with the CP.
	r.reportEpoch("up1", id, counters(130), false, 1)

	r2, _ := r.restarted(t)
	r2.reportEpoch("up1", id, counters(20), false, 2)
	rec := r2.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	if rec.GetAccountingBaseline().GetIpv4RxBytes() != 100 || rec.GetAccountingMemberBase() != nil || rec.GetAccountingMemberDataplaneEpoch() != 2 || r2.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("the fold from the record: %+v %v", rec, r2.p.counted())
	}
	if got := r2.totalOf(id); got != 120 {
		t.Fatalf("total after the fold %d", got)
	}
	r2.reportEpoch("up1", id, counters(45), false, 2)
	if got := r2.totalOf(id); got != 145 || r2.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("total in the new life %d", got)
	}
	// The context from before the field: the restarted CP has no
	// previous report, so the record's mark at the last interim stands
	// for it and the report below it is a reset (the counters decide,
	// as before the epoch), folded from the record like the first.
	r2.reportEpoch("up1", legacyID, counters(20), false, 2)
	if got := r2.totalOf(legacyID); got != 120 || r2.p.counted()["counter-resets-folded"] != 2 {
		t.Fatalf("legacy context %d %v", got, r2.p.counted())
	}
	r2.reportEpoch("up1", legacyID, counters(150), false, 2)
	r2.reportEpoch("up1", legacyID, counters(160), false, 3)
	if got := r2.totalOf(legacyID); got != 410 || r2.p.counted()["counter-resets-folded"] != 3 {
		t.Fatalf("legacy context after it learnt the epoch %d", got)
	}
	// The record's own account is the floor's: a total the server
	// acknowledged above what the member contributed (an earlier reset
	// missed) is where the totals carry on from.
	r2.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(500)})
	r3, acct3 := r2.restarted(t)
	r3.reportEpoch("up1", id, counters(5), false, 3)
	if got := r3.totalOf(id); got != 505 {
		t.Fatalf("total after a fold under a raised floor %d", got)
	}
	// The final report of a new life folds into the Stop as well.
	r3.p.Terminate(key1, userRequest)
	r3.reportEpoch("up1", id, counters(7), true, 4)
	if acct3.last() != fmt.Sprintf("stop:%s:512:1", sc.GetAccountingSessionId()) || r3.p.counted()["counter-resets-folded"] != 2 {
		t.Fatalf("stop %q %v", acct3.last(), r3.p.counted())
	}
}

// RSV-16, ADR 0046 point 4: a base taken in an earlier dataplane life
// of the member it is given to is no base. The backup restarts after
// its last report and becomes the active: its counters in the new life
// overtake its old base, and the fold gives it none. The old active,
// folded out with a mark, restarts as backup and becomes the active
// again: the mark's epoch is not its life, and the switch back gives
// it no base either. Without the epochs both totals would lose the old
// base.
func TestFoldDropsABaseFromAnEarlierLife(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, store: r.store}
	r.p.SetAccounting(acct)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	key := "ac-g/02:00:00:00:00:09"
	adm, err := f.Admit(key, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 9)}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := func() *journalv1.SessionContext { c, _ := f.Context(key); return c }
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId()})
	r.reportEpoch("up2", id, counters(5), false, 1)
	r.reportEpoch("up1", id, counters(100), false, 1)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.reportEpoch("up2", id, counters(80), false, 2)
	r.reportEpoch("up1", id, counters(150), false, 1)
	if sc().GetAccountingMember() != "up2" || sc().GetAccountingMemberBase() != nil || sc().GetAccountingMemberDataplaneEpoch() != 2 ||
		sc().GetAccountingPreviousMarkDataplaneEpoch() != 1 || r.totalOf(id) != 230 {
		t.Fatalf("fold onto a restarted backup: %+v total %d", sc(), r.totalOf(id))
	}
	r.reportEpoch("up1", id, counters(400), false, 2)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1"}}]}}}`)
	r.reportEpoch("up1", id, counters(410), false, 2)
	r.reportEpoch("up2", id, counters(90), false, 2)
	if sc().GetAccountingMember() != "up1" || sc().GetAccountingMemberBase() != nil || r.totalOf(id) != 650 {
		t.Fatalf("switch back onto a restarted member: %+v total %d", sc(), r.totalOf(id))
	}
}

// RSV-16, ADR 0046 point 4, found by tests/20: a CoA reinstalled the
// session (its counters restart in the same dataplane life) and the CP
// restarted before the next push, so the report from before the change
// was gone with its memory. The report below the record's mark at the
// last acknowledged interim is a reset all the same: the total carries
// on from the floor, losing only what passed between that interim and
// the reinstall, instead of standing at the floor until the new
// counters overtook it.
func TestAReinstallBeforeACpRestartIsFoldedFromTheRecord(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id := SessionID(key1)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.reportEpoch("up1", id, counters(1000), false, 1)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(1000)})
	r.reportEpoch("up1", id, counters(1100), false, 1)

	r2, _ := r.restarted(t)
	r2.reportEpoch("up1", id, counters(30), false, 1)
	if got := r2.totalOf(id); got != 1030 || r2.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("total after the reinstall and the restart %d %v", got, r2.p.counted())
	}
	r2.reportEpoch("up1", id, counters(80), false, 1)
	if got := r2.totalOf(id); got != 1080 || r2.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("total in the same installation %d", got)
	}
}

// RSV-16, ADR 0046 point 4, found by tests/20's wiped active: the
// contributor loses its mirror as R-174 moves the group, so it comes
// back in a new life counting its lives from one again (the epoch it
// reported before), reports first as a backup and then answers the
// fold's query from that life. Its last report from the old life is
// folded at its first report from the new one, whichever branch takes
// that report, and the fold then adds only what it counted since.
func TestAWipedContributorIsFoldedFromItsLastLife(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, store: r.store}
	r.p.SetAccounting(acct)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	key := "ac-g/02:00:00:00:00:09"
	adm, err := f.Admit(key, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 9)}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := func() *journalv1.SessionContext { c, _ := f.Context(key); return c }
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId()})
	r.reportEpoch("up2", id, counters(5), false, 1)
	r.reportEpoch("up1", id, counters(100), false, 1)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	// up1's new life, as the backup, the same epoch.
	r.reportEpoch("up1", id, counters(0), false, 1)
	if r.totalOf(id) != 100 || r.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("the wiped contributor's first report: total %d %v", r.totalOf(id), r.p.counted())
	}
	r.reportEpoch("up2", id, counters(25), false, 1)
	r.reportEpoch("up1", id, counters(10), false, 1)
	if sc().GetAccountingMember() != "up2" || r.totalOf(id) != 130 {
		t.Fatalf("folded from the old life: %+v total %d", sc(), r.totalOf(id))
	}
}

// RSV-16, ADR 0046 point 4: a young session whose counters in its new
// dataplane life overtake its old ones within one push is a reset the
// counters cannot see; the epoch folds it.
func TestResetByEpochWhenTheNewCountersOvertakeTheOld(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id := SessionID(key1)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.reportEpoch("up1", id, counters(10), false, 1)
	r.reportEpoch("up1", id, counters(50), false, 2)
	if got := r.totalOf(id); got != 60 || r.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("overtaking reset %d %v", got, r.p.counted())
	}
	// Within one life the counters only grow: no fold.
	r.reportEpoch("up1", id, counters(70), false, 2)
	if got := r.totalOf(id); got != 80 || r.p.counted()["counter-resets-folded"] != 1 {
		t.Fatalf("same life %d", got)
	}
}

// RSV-17, ADR 0046 point 5 (amends ADR 0033 point 6, rfc2869 2.1): the
// acknowledged Start and each acknowledged interim record their
// instant; a restore schedules the next interim an interval after it,
// and one already overdue at the rig's uniform offset into the first
// 10 percent of the interval (3 s of 60), never at once for all and
// never a full interval late. A context without the instant takes a
// full interval plus the offset from the restore, as before.
// tests/50-cp-pair's leader cut: the CP that takes a session over holds
// the record's floor, the last acknowledgement its journal has, and no
// report yet. The CP before it may have sent a later interim whose
// acknowledgement never reached the journal (3,630 packets sent, 1,863
// replicated), so an interim from the floor would go backwards
// (rfc2869 2.1). With an interim already acknowledged and no report,
// the interim is skipped and counted; the next carries the report.
func TestInterimWithoutAReportAfterATakeoverIsSkipped(t *testing.T) {
	r, _ := acctRig(t)
	t0 := r.now
	sc := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	id := SessionID(key1)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.now = t0.Add(30 * time.Second)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId(), Total: counters(1000)})

	r.now = t0.Add(80 * time.Second)
	r2, acct := r.restarted(t)
	r2.p.Tick(t0.Add(90 * time.Second))
	r2.p.Tick(t0.Add(93 * time.Second))
	if acct.count("interim:") != 0 || r2.p.counted()["interims-skipped-without-a-report"] != 1 {
		t.Fatalf("an interim from the floor with no report: %v counters %v", acct.calls, r2.p.counted())
	}
	if len(r2.store.queries) == 0 || r2.store.queries[0] != "up1:"+id {
		t.Fatalf("the member was not queried: %v", r2.store.queries)
	}
	r2.now = t0.Add(145 * time.Second)
	r2.report("up1", id, counters(3000), false)
	r2.p.Tick(t0.Add(150 * time.Second))
	if acct.last() != fmt.Sprintf("interim:%s:3000", sc.GetAccountingSessionId()) {
		t.Fatalf("the next interim %v", acct.calls)
	}

	// A restored CP whose ticks stall past an interval while the interim
	// is held skips it the same way, and the next falls an interval from
	// the skip, not in the past.
	late := t0.Add(20 * time.Minute)
	r2.now = late
	r3, acct3 := r2.restarted(t)
	r3.p.Tick(late.Add(4 * time.Second))
	stalled := late.Add(2 * time.Minute)
	r3.p.Tick(stalled)
	if acct3.count("interim:") != 0 {
		t.Fatalf("an overdue interim from the floor: %v", acct3.calls)
	}
	if next := r3.p.sessions[id].acct.nextInterimAt; !next.Equal(stalled.Add(60 * time.Second)) {
		t.Fatalf("the next interim at %v after the stall, want an interval after it", next.Sub(stalled))
	}
}

func TestRestoreKeepsTheInterimCadence(t *testing.T) {
	r, _ := acctRig(t)
	t0 := r.now
	onTime := r.online(t, "ac-1", key1, AuthResult{AcctInterimInterval: 60})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: onTime.GetAccountingSessionId()})
	r.now = t0.Add(30 * time.Second)
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key1, AcctSessionID: onTime.GetAccountingSessionId(), Total: counters(1)})
	overdueKey, pendingKey := "ac-1/02:00:00:00:00:02", "ac-1/02:00:00:00:00:03"
	r.now = t0
	overdue := r.online(t, "ac-1", overdueKey, AuthResult{AcctInterimInterval: 60})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: overdueKey, AcctSessionID: overdue.GetAccountingSessionId()})
	r.online(t, "ac-1", pendingKey, AuthResult{AcctInterimInterval: 60})
	if rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key1)].GetSessionContext(); !rec.GetLastInterimAt().AsTime().Equal(t0.Add(30 * time.Second)) {
		t.Fatalf("last interim at %v", rec.GetLastInterimAt())
	}

	r.now = t0.Add(80 * time.Second)
	r2, _ := r.restarted(t)
	next := func(key string) time.Time { return r2.p.sessions[SessionID(key)].acct.nextInterimAt }
	if !next(key1).Equal(t0.Add(90 * time.Second)) {
		t.Fatalf("on time %v", next(key1).Sub(t0))
	}
	if !next(overdueKey).Equal(r2.now.Add(3 * time.Second)) {
		t.Fatalf("overdue %v", next(overdueKey).Sub(r2.now))
	}
	if !next(pendingKey).Equal(r2.now.Add(63 * time.Second)) {
		t.Fatalf("without the instant %v", next(pendingKey).Sub(r2.now))
	}
}

// vbng #192, RAD-54 and RAD-55: suite 13 saw an interim after a
// switchover carry the old active's last push (609 packets twice)
// because the interim timer and the members' push clocks ran a second
// apart: the new active's first push started the fold and the interim
// fell due before the old active answered the query. An interim due
// while the contributor is not the active member waits, whether the
// fold has not started (the active is queried at once) or is in
// flight (its own bound ends the wait), and the next tick after the
// fold carries both members' forwarding. The log's instants and counts
// are replayed with the rig's 3 s jitter: the Start at t0, up1's push
// at 62, the interims at 63 and 123, the switchover at 64.65.
func TestInterimDueDuringASwitchoverWaitsForTheFold(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, interval: 60, store: r.store}
	r.p.SetAccounting(acct)
	r.p.rand = func(n int) []byte { return []byte{0x80, 0x00, 1, 2, 3, 4, 5, 6}[:n] }
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	key := "ac-g/02:00:00:00:00:09"
	adm, err := f.Admit(key, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 9)}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc, _ := f.Context(key)
	acctID := sc.GetAccountingSessionId()
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: acctID})
	t0 := r.now
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }
	interim := func(total uint64) string { return fmt.Sprintf("interim:%s:%d", acctID, total) }
	r.now = at(62)
	r.report("up2", id, counters(0), false)
	r.report("up1", id, counters(609), false)
	r.p.Tick(at(63))
	if acct.last() != interim(609) {
		t.Fatalf("first interim %q", acct.last())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key, AcctSessionID: acctID, Total: counters(609)})
	r.now = at(64.65)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	// up2's push at 122 is its first as the active: the fold starts
	// with the query to up1. The interim due at 123 finds the fold in
	// flight and waits; up1's answer folds and the tick at 124 carries
	// up1's 625 and up2's 580.
	r.now = at(122)
	r.report("up2", id, counters(580), false)
	if len(r.store.queries) != 1 || r.store.queries[0] != "up1:"+id {
		t.Fatalf("fold start queries %v", r.store.queries)
	}
	r.p.Tick(at(123))
	if acct.count("interim:") != 1 {
		t.Fatalf("an interim crossed the fold: %v", acct.calls)
	}
	r.now = at(123.5)
	r.report("up1", id, counters(625), false)
	r.p.Tick(at(124))
	if acct.last() != interim(1205) || len(r.store.queries) != 1 {
		t.Fatalf("interim after the fold %q queries %v", acct.last(), r.store.queries)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key, AcctSessionID: acctID, Total: counters(1205)})
	// The switch back at 170 with no report from up1 as the active
	// when the interim falls due at 183: the tick queries up1 and
	// waits; up1's answer starts the fold with the query to up2, and
	// the interim still waits; up2's answer folds and the next tick
	// carries up2's 1066 and up1's 700 less the mark of its fold-out.
	r.now = at(170)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1"}}]}}}`)
	r.p.Tick(at(183))
	if acct.count("interim:") != 2 || len(r.store.queries) != 2 || r.store.queries[1] != "up1:"+id {
		t.Fatalf("held interim: %v queries %v", acct.calls, r.store.queries)
	}
	r.now = at(183.3)
	r.report("up1", id, counters(700), false)
	r.p.Tick(at(184))
	if acct.count("interim:") != 2 || len(r.store.queries) != 3 || r.store.queries[2] != "up2:"+id {
		t.Fatalf("an interim crossed the fold of the switch back: %v queries %v", acct.calls, r.store.queries)
	}
	r.now = at(184.3)
	r.report("up2", id, counters(1066), false)
	r.p.Tick(at(185))
	if acct.last() != interim(1766) {
		t.Fatalf("interim after the switch back %q", acct.last())
	}
	// The cadence is kept across a wait: the next interim is due at
	// 243, not 60 s after the held one went (up1's push at 242 keeps
	// the interim settled).
	r.now = at(242)
	r.report("up1", id, counters(700), false)
	r.p.Tick(at(242))
	r.p.Tick(at(243))
	if acct.count("interim:") != 4 || acct.last() != interim(1766) {
		t.Fatalf("cadence: %v", acct.calls)
	}
	// A new active that answers nothing: the wait ends with
	// interimDefer and the interim goes with what the core holds.
	r.now = at(250)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.store.queryErr = errors.New("away")
	r.p.Tick(at(303))
	r.p.Tick(at(305))
	if acct.count("interim:") != 4 || r.p.counted()["stats-query-failures"] != 1 {
		t.Fatalf("held interim with the active away: %v %v", acct.calls, r.p.counted())
	}
	r.p.Tick(at(306))
	if acct.count("interim:") != 5 || acct.last() != interim(1766) {
		t.Fatalf("interim after the wait's bound: %v", acct.calls)
	}
	// A fold in flight past interimDefer holds the interim until the
	// fold's own bound folds from the last push: up2 reports as the
	// active at 364, the old active answers nothing, the fold's bound
	// at 369 folds up1's 700 and the interim goes in the same tick
	// with up2's 1300 less the mark 1066 of its fold-out.
	r.p.Tick(at(363))
	r.now = at(364)
	r.report("up2", id, counters(1300), false)
	r.p.Tick(at(366))
	r.p.Tick(at(368))
	if acct.count("interim:") != 5 {
		t.Fatalf("an interim crossed a fold in flight past the wait: %v", acct.calls)
	}
	r.p.Tick(at(369))
	if acct.count("interim:") != 6 || acct.last() != interim(2000) || r.p.counted()["baseline-folds-without-answer"] != 1 {
		t.Fatalf("interim at the fold's bound: %v %v", acct.calls, r.p.counted())
	}
}

// vbng #192, RAD-54 and RAD-79: suite 13's Stop after a switch back
// was 1314 packets for 1796 forwarded because the fold at the ending
// took up2's last push, 48 s stale, and up2's own final report was
// ignored as not the active member's. Every member reports final at
// the deletion; a Stop after a switchover whose fold has not run waits
// for the old contributor's final too and folds it: the Stop is both
// members' forwarding added. The log's counts are replayed on three
// sessions: the finals in either order, the contributor away at the
// ending (its last push stands, no wait), and the contributor's final
// never arriving (the deadline folds its last push).
func TestStopAfterASwitchBackTakesTheContributorsFinalReport(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, interval: 60, store: r.store}
	r.p.SetAccounting(acct)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	keys := []string{"ac-g/02:00:00:00:00:11", "ac-g/02:00:00:00:00:12", "ac-g/02:00:00:00:00:13"}
	ids := map[string]string{}
	for i, key := range keys {
		adm, err := f.Admit(key, key[5:], Evidence{}, Credentials{})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, byte(11+i))}, pppoeFill); err != nil {
			t.Fatal(err)
		}
		sc, _ := f.Context(key)
		ids[key] = sc.GetAccountingSessionId()
		r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc.GetAccountingSessionId()})
	}
	t0 := r.now
	// up1 forwards 609 by the first push; the switchover at 64.65;
	// up2's first push as the active at 122 folds up1's answer of 625
	// (its forwarding up to the switch); up2 then forwards on.
	r.now = t0.Add(62 * time.Second)
	for _, key := range keys {
		r.report("up2", SessionID(key), counters(0), false)
		r.report("up1", SessionID(key), counters(609), false)
	}
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.now = t0.Add(122 * time.Second)
	for _, key := range keys {
		r.report("up2", SessionID(key), counters(580), false)
		r.report("up1", SessionID(key), counters(625), false)
		sc, _ := f.Context(key)
		if sc.GetAccountingMember() != "up2" || sc.GetAccountingBaseline().GetIpv4RxBytes() != 625 || sc.GetAccountingPreviousMark().GetIpv4RxBytes() != 625 {
			t.Fatalf("after the fold: %+v", sc)
		}
	}
	// The switch back at 170; the endings at 180, before up1 reported
	// as the active.
	r.now = t0.Add(170 * time.Second)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1"}}]}}}`)
	r.now = t0.Add(180 * time.Second)
	stop := func(key string, total uint64) string { return fmt.Sprintf("stop:%s:%d:1", ids[key], total) }

	// Both finals, the contributor's first: 625 folded at the switch,
	// up2's 1066 less its base, up1's 730 less the mark of its
	// fold-out, 1796 in all.
	r.p.Terminate(keys[0], userRequest)
	r.report("up2", SessionID(keys[0]), counters(1066), true)
	if acct.count("stop:") != 0 {
		t.Fatalf("stop before the active member's final: %v", acct.calls)
	}
	r.report("up1", SessionID(keys[0]), counters(730), true)
	if acct.last() != stop(keys[0], 1796) {
		t.Fatalf("stop %q", acct.last())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: keys[0], AcctSessionID: ids[keys[0]]})
	// The contributor away at the ending: only the active member's
	// final is waited for and the contributor's last push stands.
	r.store.away = "up2"
	r.p.Terminate(keys[1], userRequest)
	r.report("up2", SessionID(keys[1]), counters(1066), true)
	if r.p.counted()["stats for an ending ignored: not a final report the stop waits for"] != 1 {
		t.Fatalf("an away member's final taken: %v", r.p.counted())
	}
	r.report("up1", SessionID(keys[1]), counters(730), true)
	if acct.last() != stop(keys[1], 1310) {
		t.Fatalf("stop with the contributor away %q", acct.last())
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: keys[1], AcctSessionID: ids[keys[1]]})
	r.store.away = ""
	// The contributor's final never arrives: the deadline folds its
	// last push and sends; the active member's final came first and
	// is not sent twice.
	r.p.Terminate(keys[2], userRequest)
	r.report("up1", SessionID(keys[2]), counters(730), true)
	r.p.Tick(t0.Add(189 * time.Second))
	if acct.count("stop:") != 2 {
		t.Fatalf("stop before the deadline: %v", acct.calls)
	}
	r.p.Tick(t0.Add(190 * time.Second))
	if acct.last() != stop(keys[2], 1310) || acct.count("stop:") != 3 || r.p.counted()["stops-from-baseline-bound-passed"] != 1 {
		t.Fatalf("stop at the deadline %v %v", acct.calls, r.p.counted())
	}
	// up2's late final after the deadline is not the source's: ignored.
	r.report("up2", SessionID(keys[2]), counters(1066), true)
	if acct.count("stop:") != 3 {
		t.Fatalf("a late final from the folded member sent a stop: %v", acct.calls)
	}
}

// ADR 0033 point 8, RAD-45: Accounting-On goes to every accounting
// group once per CP state epoch: the first timer tick of a generation
// asks for it, the acknowledgement writes the journal metadata, and
// later ticks and generations within the epoch send none; a fresh
// journal (a new epoch) sends it again.
func TestAccountingOnOncePerEpoch(t *testing.T) {
	r, acct := acctRig(t)
	r.p.Tick(r.now)
	r.p.Tick(r.now)
	if acct.count("on:") != 1 || acct.last() != "on:g1" {
		t.Fatalf("on calls %v", acct.calls)
	}
	commit(t, r.ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "extra"}}]}}}`)
	r.p.Tick(r.now)
	if acct.count("on:") != 2 {
		t.Fatalf("unacknowledged on not repeated at the next generation: %v", acct.calls)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckOn, Group: "g1"})
	commit(t, r.ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "extra2"}}]}}}`)
	r.p.Tick(r.now)
	if acct.count("on:") != 2 {
		t.Fatalf("on repeated after its ack: %v", acct.calls)
	}
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	acct2 := &fakeAcct{enabled: true, groups: []string{"g1", "g2"}, store: r2.store}
	r2.p.SetAccounting(acct2)
	r2.p.Tick(r2.now)
	if acct2.count("on:") != 1 || acct2.last() != "on:g2" {
		t.Fatalf("same journal: %v", acct2.calls)
	}
	r3 := newRig(t)
	acct3 := &fakeAcct{enabled: true, groups: []string{"g1"}, store: r3.store}
	r3.p.SetAccounting(acct3)
	r3.p.Tick(r3.now)
	if acct3.count("on:") != 1 {
		t.Fatalf("fresh journal: %v", acct3.calls)
	}
}

// ADR 0033 point 9, RAD-33: a session whose packets have not moved for
// its idle timeout ends through the routine with Idle Timeout; moving
// packets rearm it; the RADIUS Idle-Timeout and Session-Timeout sit
// ahead of the profile's.
func TestIdleTimeoutEndsTheSessionThroughTheRoutine(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{IdleTimeout: 120, SessionTimeout: 500})
	id := SessionID(key1)
	// The push is the profile's default cadence (60), below the idle
	// timeout, so the idle verdict is judged from a report every minute.
	if sc.GetIdleTimeoutSeconds() != 120 || sc.GetSessionTimeoutAt().AsTime() != r.now.Add(500*time.Second) || r.store.entities[0].GetIpoeSession().GetServices().GetStatsIntervalSeconds() != 60 {
		t.Fatalf("timeouts %+v", sc)
	}
	t0 := r.now
	// Packets moved at t0; the same count at t0+100 leaves the mark at
	// t0, so the session is idle 119 s at t0+119 and 120 s at t0+120.
	r.report("up1", id, counters(100), false)
	r.now = t0.Add(100 * time.Second)
	r.report("up1", id, counters(100), false)
	if n := r.p.Tick(t0.Add(119 * time.Second)); n != 0 {
		t.Fatal("ended within the idle timeout")
	}
	r.now = t0.Add(119 * time.Second)
	r.report("up1", id, counters(200), false)
	if n := r.p.Tick(t0.Add(238 * time.Second)); n != 0 {
		t.Fatal("ended after packets moved")
	}
	if n := r.p.Tick(t0.Add(239 * time.Second)); n != 1 || r.fe.endings[len(r.fe.endings)-1].cause != journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT {
		t.Fatalf("idle ending %d %v", n, r.fe.endings)
	}
	r.now = t0
	// ADR 0036 point 7: a session its active member has never reported
	// on is never idled out, however long ago it was installed, and the
	// withheld verdict is counted; the first report starts the clock.
	sc = r.online(t, "ac-1", key1, AuthResult{IdleTimeout: 120})
	if n := r.p.Tick(t0.Add(time.Hour)); n != 0 {
		t.Fatal("ended without a report from the active member")
	}
	if r.p.counted()["idle-verdicts-withheld"] == 0 {
		t.Fatal("the withheld verdict is not counted")
	}
	r.now = t0.Add(time.Hour)
	r.report("up1", id, counters(100), false)
	if n := r.p.Tick(t0.Add(time.Hour + 119*time.Second)); n != 0 {
		t.Fatal("ended within the idle timeout of the first report")
	}
	if n := r.p.Tick(t0.Add(time.Hour + 120*time.Second)); n != 1 {
		t.Fatalf("idle ending after the first report: %d", n)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.now = t0
	// The profile's idle-timeout (600 on homes) applies when RADIUS gave
	// none; a session with no idle timeout never ends for silence.
	sc = r.online(t, "ac-1", key1, AuthResult{})
	if sc.GetIdleTimeoutSeconds() != 600 {
		t.Fatalf("profile idle %d", sc.GetIdleTimeoutSeconds())
	}
	r.p.Terminate(key1, userRequest)
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	commit(t, r.ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic", "idle-timeout": 0}}]}}}`)
	r.online(t, "ac-1", key1, AuthResult{})
	if n := r.p.Tick(r.now.Add(24 * time.Hour)); n != 0 {
		t.Fatal("a session without an idle timeout ended")
	}
}

// RAD-82, ADR 0033 amendment of 2026-11-15: a switchover away from a
// member with no association (stopped dead, promoted away from) folds
// its last push at once, counted apart, with no StatsQuery and no
// bound to wait out; the new active's report that started it is kept
// as its first contribution over the base it reported as a backup.
func TestFoldAtOnceWhenTheOldActiveHasNoAssociation(t *testing.T) {
	r, fe := pppoeRig(t)
	acct := &fakeAcct{enabled: true, store: r.store}
	r.p.SetAccounting(acct)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	key := "ac-g/02:00:00:00:00:0a"
	adm, err := f.Admit(key, "02:00:00:00:00:0a", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10)}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := func() *journalv1.SessionContext { c, _ := f.Context(key); return c }
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId()})
	r.report("up2", id, counters(5), false)
	r.report("up1", id, counters(100), false)
	if sc().GetAccountingMember() != "up1" {
		t.Fatalf("first report: %+v", sc())
	}
	// up1 dies: its association is gone and the CP promotes up2. up2's
	// first report as the active folds at once from up1's last push
	// (100): up1 contributes 100, up2's base is its last backup report.
	r.store.away = "up1"
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	r.report("up2", id, counters(8), false)
	if len(r.store.queries) != 0 {
		t.Fatalf("a member with no association was queried: %v", r.store.queries)
	}
	c := sc()
	if c.GetAccountingMember() != "up2" || c.GetAccountingBaseline().GetIpv4RxBytes() != 100 || c.GetAccountingMemberBase().GetIpv4RxBytes() != 5 ||
		c.GetAccountingPreviousMember() != "up1" || c.GetAccountingPreviousMark().GetIpv4RxBytes() != 100 {
		t.Fatalf("after the fold: %+v", c)
	}
	counted := r.p.counted()
	if counted["baseline-folds-no-association"] != 1 || counted["baseline-folds-without-answer"] != 0 || counted["stats-query-failures"] != 0 {
		t.Fatalf("counters %v", counted)
	}
	r.p.mu.Lock()
	s := r.p.sessions[id]
	tot := total(s.sc, s.acct.last["up2"]).GetIpv4RxBytes()
	foldFrom := s.acct.foldFrom
	r.p.mu.Unlock()
	if tot != 103 || foldFrom != "" {
		t.Fatalf("total %d after the fold, fold from %q", tot, foldFrom)
	}
	// The bound passing changes nothing more.
	r.p.Tick(r.now.Add(6 * time.Second))
	if r.p.counted()["baseline-folds-without-answer"] != 0 {
		t.Fatal("the bound folded a second time")
	}
}

// The idle walk reads the contributors' associations between two walks
// of the sessions, with no lock held. A session whose contributor
// changed in that gap has no answer for its new one: its verdict waits
// a tick, never read as a contributor without an association (which
// would hold the verdict until the next report) nor as one with.
func TestIdleVerdictWaitsATickWhenTheContributorMovedDuringTheWalk(t *testing.T) {
	r, _ := acctRig(t)
	r.online(t, "ac-1", key1, AuthResult{IdleTimeout: 120})
	id := SessionID(key1)
	t0 := r.now
	r.report("up1", id, counters(100), false)
	withheld := r.p.counted()["idle-verdicts-withheld"]
	r.store.onAssociated = func(string) {
		r.store.onAssociated = nil
		r.p.mu.Lock()
		r.p.sessions[id].sc.AccountingMember = "up2"
		r.p.mu.Unlock()
	}
	if n := r.p.Tick(t0.Add(time.Hour)); n != 0 {
		t.Fatal("idled out on an association read for another contributor")
	}
	if r.p.counted()["idle-verdicts-withheld"] != withheld {
		t.Fatal("the wait was counted as a verdict withheld")
	}
	if n := r.p.Tick(t0.Add(time.Hour + time.Second)); n != 1 {
		t.Fatalf("the next tick gave %d idle endings, want the one", n)
	}
}

// RAD-85, ADR 0033 amendment of 2026-11-15: the idle verdict is withheld
// while the contributor has no association, since a watermark nobody
// moves is a dead member's last report, not the subscriber's silence
// (R-174 keeps the group's sessions); the member's return alone does
// not resume it (tests/30 saw a session idled out the second its
// member re-associated after an outage longer than the timeout), its
// next report does, and restarts the clock.
func TestIdleVerdictWithheldWhileTheContributorHasNoAssociation(t *testing.T) {
	r, _ := acctRig(t)
	r.online(t, "ac-1", key1, AuthResult{IdleTimeout: 120})
	id := SessionID(key1)
	t0 := r.now
	r.report("up1", id, counters(100), false)
	r.store.away = "up1"
	if n := r.p.Tick(t0.Add(time.Hour)); n != 0 {
		t.Fatal("idled out on a dead contributor's watermark")
	}
	if r.p.counted()["idle-verdicts-withheld"] == 0 {
		t.Fatal("the withheld verdict is not counted")
	}
	r.store.away = ""
	if n := r.p.Tick(t0.Add(time.Hour + time.Second)); n != 0 {
		t.Fatal("idled out at the member's return, before its first report")
	}
	// The first report after the gap restarts the clock, moved or not.
	r.now = t0.Add(time.Hour + 2*time.Second)
	r.report("up1", id, counters(100), false)
	if n := r.p.Tick(r.now.Add(119 * time.Second)); n != 0 {
		t.Fatal("idled out within the timeout of the first report after the gap")
	}
	if n := r.p.Tick(r.now.Add(120 * time.Second)); n != 1 || r.fe.endings[len(r.fe.endings)-1].cause != journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT {
		t.Fatalf("idle ending after the first report: %d %v", n, r.fe.endings)
	}
}

// RAD-50, ADR 0032 point 3: every timer-driven ending carries its
// trigger's cause through the routine: Idle Timeout, Session Timeout,
// Lost Carrier for a lease expiry; a refused idle ending is logged and
// retried.
func TestTerminateCausePerTrigger(t *testing.T) {
	r, _ := acctRig(t)
	r.online(t, "ac-1", key1, AuthResult{IdleTimeout: 60})
	// The idle verdict waits for the active member's first report.
	r.report("up1", SessionID(key1), counters(0), false)
	r.online(t, "ac-timed", "ac-timed/cc", AuthResult{})
	r.alloc.expired = []Expired{{Key: "ac-1/dd", Arm: ArmIPv4, WasBound: true}}
	r.online(t, "ac-1", "ac-1/dd", AuthResult{})
	r.redisAway()
	if n := r.p.Tick(r.now.Add(200 * time.Second)); n != 0 {
		t.Fatalf("%d endings with the lock away", n)
	}
	r.redisBack()
	if n := r.p.Tick(r.now.Add(200 * time.Second)); n != 3 {
		t.Fatalf("%d endings", n)
	}
	causes := map[string]journalv1.TerminateCause{}
	for _, e := range r.fe.endings {
		causes[e.key] = e.cause
	}
	if causes[key1] != journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT || causes["ac-timed/cc"] != journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT || causes["ac-1/dd"] != journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER {
		t.Fatalf("causes %v", causes)
	}
}

// #347 (rfc2866 4.1, ADR 0040 point 2; design/pppoe-and-radius.md
// "Accounting on the session context" point 2): a dual-stack client's
// two RELEASEs arrive in either order; the first narrows the session
// and the second ends it, so the Stop names the addresses of the
// family released last and none of the one released before, which the
// user no longer holds.
func TestStopCarriesTheFamilyBoundAtTheEnding(t *testing.T) {
	na := &Lease6{Address: net.ParseIP("2001:db8:1::10"), Bound: true}
	pd := &Lease6{Prefix: &net.IPNet{IP: net.ParseIP("2001:db8:100::"), Mask: net.CIDRMask(56, 128)}, Bound: true}
	for _, tc := range []struct {
		name               string
		left               Binding
		v4, v6, delegation string
	}{
		{"ipv4 released first", Binding{NA: na, PD: pd}, "", "2001:db8:1::10", "2001:db8:100::/56"},
		{"ipv6 released first", Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, "10.1.1.10", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, acct := acctRig(t)
			f := r.frame("ac-1")
			adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NA: na, PD: pd}, noFill); err != nil {
				t.Fatal(err)
			}
			r.alloc.bound[key1] = tc.left
			if ended, err := f.Reinstall(key1, userRequest); err != nil || ended {
				t.Fatalf("first release %v %v", ended, err)
			}
			// The member away sends the Stop at once from the baseline.
			r.store.away = "up1"
			delete(r.alloc.bound, key1)
			if ended, err := f.Reinstall(key1, userRequest); err != nil || !ended {
				t.Fatalf("second release %v %v", ended, err)
			}
			sc := acct.lastStop
			if sc == nil || sc.GetTerminateCause() != userRequest {
				t.Fatalf("stop %+v", sc)
			}
			if sc.GetIpv4Address() != tc.v4 || sc.GetIpv6Address() != tc.v6 || sc.GetDelegatedPrefix() != tc.delegation {
				t.Fatalf("stop addresses %q %q %q", sc.GetIpv4Address(), sc.GetIpv6Address(), sc.GetDelegatedPrefix())
			}
		})
	}
}

// A refused record write on the stop path is logged and the ending
// goes on: the Stop is still handed over from what the core holds.
func TestStopPendingRecordRefusalIsLogged(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{})
	r.p.j = failingJournal{errors.New("disk full")}
	r.p.Terminate(key1, userRequest)
	r.report("up1", SessionID(key1), counters(1), true)
	if acct.count("stop:") != 1 {
		t.Fatalf("stop not sent: %v", acct.calls)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.p.AccountingAcked(AccountingAck{Kind: AckOn, Group: "g1"})
	r.p.j = r.j
	// A rewrite the journal refuses is logged too.
	sc = r.online(t, "ac-1", key1, AuthResult{})
	r.p.j = failingJournal{errors.New("disk full")}
	r.report("up1", SessionID(key1), counters(1), false)
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	r.p.j = r.j
	// The Accounting-On check with a journal that cannot be read sends
	// nothing.
	r.p.j = failingJournal{errors.New("disk full")}
	before := acct.count("on:")
	commit(t, r.ds, `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "x"}}]}}}`)
	r.p.Tick(r.now)
	if acct.count("on:") != before {
		t.Fatal("on sent with the metadata unreadable")
	}
}

// Counter arithmetic: addition, saturating subtraction, the per-field
// maximum, the reset detection and the packet sum over both families.
func TestCounterArithmetic(t *testing.T) {
	a := &upv1.SessionCounters{Ipv4RxPackets: 1, Ipv4RxBytes: 2, Ipv4TxPackets: 3, Ipv4TxBytes: 4, Ipv6RxPackets: 5, Ipv6RxBytes: 6, Ipv6TxPackets: 7, Ipv6TxBytes: 8}
	b := &upv1.SessionCounters{Ipv4RxPackets: 10, Ipv4RxBytes: 20, Ipv4TxPackets: 30, Ipv4TxBytes: 40, Ipv6RxPackets: 50, Ipv6RxBytes: 60, Ipv6TxPackets: 70, Ipv6TxBytes: 80}
	sum := addCounters(a, b)
	if sum.GetIpv4RxPackets() != 11 || sum.GetIpv6TxBytes() != 88 {
		t.Fatalf("add %v", sum)
	}
	if d := subCounters(a, b); d.GetIpv4RxPackets() != 0 || d.GetIpv6TxBytes() != 0 {
		t.Fatalf("saturating sub %v", d)
	}
	if d := subCounters(b, a); d.GetIpv4RxPackets() != 9 || d.GetIpv6TxBytes() != 72 {
		t.Fatalf("sub %v", d)
	}
	if m := maxCounters(a, b); m.GetIpv4RxBytes() != 20 || m.GetIpv6RxPackets() != 50 {
		t.Fatalf("max %v", m)
	}
	if !below(a, b) || below(b, a) || below(nil, nil) {
		t.Fatal("below")
	}
	if packets(a) != 16 {
		t.Fatalf("packets %d", packets(a))
	}
}
