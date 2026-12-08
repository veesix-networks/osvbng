// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

func statsSession(id string, interval uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{
		Id: id, AcId: "ac-1", ClientMac: "02:00:00:00:00:07", Services: &upv1.ServiceBundle{StatsIntervalSeconds: interval}}}}
}

func statsReports(st *scriptedStream) []*upv1.SessionStatsReport {
	var out []*upv1.SessionStatsReport
	for _, m := range st.sentCopy() {
		if r := m.GetSessionStats(); r != nil {
			out = append(out, r)
		}
	}
	return out
}

// An L2tpSession is counted and reported like the other two subscriber
// kinds (reports.proto, SessionStatsReport; ADR 0073 point 9): its
// stats interval arms the push clock and the push carries the
// dataplane's counters for it. The install at the ICCN has no services
// and so no clock (ADR 0087 point 1); Commit's apply of the same
// entity brings the interval.
func TestAnL2tpSessionWithAStatsIntervalIsPushed(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.StatsTick = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 16)}
	go func() { _ = a.serve(st) }()
	session := func(services *upv1.ServiceBundle) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{
			Id: "lns-1", TunnelId: "t-1", AcId: "tg-1", LocalSessionId: 21, PeerSessionId: 31, Services: services}}}
	}
	key := [2]string{"l2tp_session", "lns-1"}
	armed := func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		_, ok := a.stats[key]
		return ok
	}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1, FullSync: true}}}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(1), Upserts: []*upv1.Entity{
		{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "t-1"}}}, session(nil)}}}}
	waitFor(t, "the session at the iccn", func() bool { return a.AppliedGeneration() == 1 })
	if !dp.Has("l2tp_session", "lns-1") || armed() {
		t.Fatalf("at the iccn: held %v, clock %v", dp.Has("l2tp_session", "lns-1"), armed())
	}

	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
		session(&upv1.ServiceBundle{StatsIntervalSeconds: 60})}}}}
	waitFor(t, "the session committed", func() bool { return a.AppliedGeneration() == 2 })
	if !armed() {
		t.Fatal("an l2tp session with a stats interval has no push clock")
	}
	dp.SetCounters("l2tp_session", "lns-1", &upv1.SessionCounters{Ipv4RxBytes: 100})
	a.mu.Lock()
	a.stats[key].nextAt = time.Now().Add(-time.Second)
	a.mu.Unlock()
	waitFor(t, "the push", func() bool { return len(statsReports(st)) == 1 })
	if r := statsReports(st)[0]; r.GetSessionId() != "lns-1" || r.GetCounters().GetIpv4RxBytes() != 100 || r.GetFinal() {
		t.Fatalf("the push %+v", r)
	}
}

// TR-459 4.5.46, R-95 to R-101 (ADR 0033 point 6): a session entity
// with a stats interval is reported on that period from the
// dataplane's counters, a StatsQuery is answered for the sessions it
// names (every session when it names none), the final report leaves
// before the deletion, a dataplane without counters for a session
// reports nothing, and an entity without an interval or a deleted one
// has no clock.
func TestStatsPushQueryAndFinalReport(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.StatsTick = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 16)}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1, FullSync: true}}}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(1), Upserts: []*upv1.Entity{
		statsSession("sess-1", 60), statsSession("sess-2", 0),
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "sess-3", AcId: "ac-1", Services: &upv1.ServiceBundle{StatsIntervalSeconds: 30}}}},
	}}}}
	waitFor(t, "entities applied", func() bool { return a.AppliedGeneration() == 1 })
	a.mu.Lock()
	_, one := a.stats[[2]string{"pppoe_session", "sess-1"}]
	_, two := a.stats[[2]string{"pppoe_session", "sess-2"}]
	three := a.stats[[2]string{"ipoe_session", "sess-3"}]
	a.mu.Unlock()
	if !one || two || three == nil || three.interval != 30*time.Second {
		t.Fatalf("clocks: %v %v %+v", one, two, three)
	}
	// Nothing pushed before the period; the dataplane counts sess-1
	// only, so a query for everything reports one session.
	// Every report names the dataplane life its counters come from
	// (ADR 0046 point 4).
	dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{Ipv4RxBytes: 100})
	a.mu.Lock()
	a.dpEpoch = 3
	a.mu.Unlock()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_StatsQuery{StatsQuery: &upv1.StatsQuery{}}}
	waitFor(t, "query answered", func() bool { return len(statsReports(st)) == 1 })
	if r := statsReports(st)[0]; r.GetSessionId() != "sess-1" || r.GetCounters().GetIpv4RxBytes() != 100 || r.GetFinal() || r.GetUpLocalTimeNs() == 0 || r.GetDataplaneEpoch() != 3 {
		t.Fatalf("query report %+v", r)
	}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_StatsQuery{StatsQuery: &upv1.StatsQuery{SessionIds: []string{"sess-3", "sess-9"}}}}
	// The audit's report is the barrier: the query before it was
	// handled when it is sent.
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{}}}
	waitFor(t, "audit answered", func() bool {
		for _, m := range st.sentCopy() {
			if m.GetAuditReport() != nil {
				return true
			}
		}
		return false
	})
	if len(statsReports(st)) != 1 {
		t.Fatal("a query for sessions without counters reported")
	}
	// The push: the clock brought due fires on the next tick.
	a.mu.Lock()
	a.stats[[2]string{"pppoe_session", "sess-1"}].nextAt = time.Now().Add(-time.Second)
	a.mu.Unlock()
	waitFor(t, "push", func() bool { return len(statsReports(st)) == 2 })
	a.mu.Lock()
	next := a.stats[[2]string{"pppoe_session", "sess-1"}].nextAt
	a.mu.Unlock()
	if next.Before(time.Now().Add(59 * time.Second)) {
		t.Fatal("push did not rearm the clock")
	}
	// A re-apply with the same interval keeps the clock; a new interval
	// rearms it; zero drops it.
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{statsSession("sess-1", 60)}}}}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(3), Upserts: []*upv1.Entity{
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "sess-3", AcId: "ac-1"}}}}}}}
	waitFor(t, "generation 3", func() bool { return a.AppliedGeneration() == 3 })
	a.mu.Lock()
	kept := a.stats[[2]string{"pppoe_session", "sess-1"}].nextAt.Equal(next)
	_, threeStill := a.stats[[2]string{"ipoe_session", "sess-3"}]
	a.mu.Unlock()
	if !kept || threeStill {
		t.Fatalf("re-apply: kept %v, sess-3 clock %v", kept, threeStill)
	}
	// The deletion: the final report leaves first, then the clock goes.
	dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{Ipv4RxBytes: 250})
	readsBeforeDeletion := dp.CounterReads()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(4), Deletions: []*upv1.Deletion{{EntityType: "pppoe_session", EntityId: "sess-1"}, {EntityType: "pppoe_session", EntityId: "sess-2"}}}}}
	waitFor(t, "deleted", func() bool { return !dp.Has("pppoe_session", "sess-1") })
	reports := statsReports(st)
	last := reports[len(reports)-1]
	if len(reports) != 3 || !last.GetFinal() || last.GetCounters().GetIpv4RxBytes() != 250 {
		t.Fatalf("final report: %+v", reports)
	}
	// The batch's two finals came from one read of the dataplane (ADR
	// 0097), and the read came before the deletion: after it the
	// dataplane counts nothing for the session.
	if got := dp.CounterReads(); got != readsBeforeDeletion+1 {
		t.Fatalf("%d reads of the dataplane for a batch of two deletions", got-readsBeforeDeletion)
	}
	if len(dp.SessionCounters([][2]string{{"pppoe_session", "sess-1"}})) != 0 {
		t.Fatal("counters after the deletion")
	}
	a.mu.Lock()
	n := len(a.stats)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d clocks after the deletions", n)
	}
	close(st.msgs)
	<-done
}

// A stream that fails on a report ends the association like any
// other failed send, on the push, the query and the final report.
func TestStatsSendFailuresEndTheAssociation(t *testing.T) {
	for name, script := range map[string][]*upv1.CpMessage{
		"query": {{Kind: &upv1.CpMessage_StatsQuery{StatsQuery: &upv1.StatsQuery{}}}},
		"final": {{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Deletions: []*upv1.Deletion{{EntityType: "pppoe_session", EntityId: "sess-1"}}}}}},
	} {
		dp := NewMock()
		dp.ApplyEntity("pppoe_session", "sess-1", statsSession("sess-1", 60))
		dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{})
		a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
		a.mu.Lock()
		a.known[[2]string{"pppoe_session", "sess-1"}] = true
		a.mu.Unlock()
		full := append([]*upv1.CpMessage{{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1}}}}, script...)
		// Hello and the Welcome's status are the first two sends.
		st, err := runScript(t, a, 3, full)
		if name == "final" {
			// The final report's failure is swallowed (the deletion goes
			// on); the stream ends at EOF.
			if err == nil || len(statsReports(st)) != 1 {
				t.Fatalf("%s: %v, %d reports", name, err, len(statsReports(st)))
			}
			continue
		}
		if err != errStreamGone {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The push's failure.
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.StatsTick = 5 * time.Millisecond
	dp.ApplyEntity("pppoe_session", "sess-1", statsSession("sess-1", 60))
	dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{})
	a.mu.Lock()
	a.stats[[2]string{"pppoe_session", "sess-1"}] = &statsClock{interval: time.Minute, nextAt: time.Now().Add(-time.Second)}
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 1), failAt: 2}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	select {
	case err := <-done:
		if err != errStreamGone {
			t.Fatalf("push failure: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not end on the failed push")
	}
	if contract.StatsInterval(statsSession("x", 7)) != 7 || contract.StatsInterval(&upv1.Entity{}) != 0 {
		t.Fatal("contract.StatsInterval")
	}
}

// RSV-16 at the agent (ADR 0046 point 4): an apply that changes a
// session it holds (a CoA's MSS clamp, which both plugins realize as a
// delete and an add, restarting the counters) is preceded by a report
// of its counters, so the CP folds the reset from the exact count at
// the change; a re-assert of the same entity, and the first install,
// send nothing. Found by tests/20.
func TestAChangeIsReportedBeforeItIsApplied(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 16)}
	go func() { _ = a.serve(st) }()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1, FullSync: true}}}
	dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{Ipv4RxPackets: 7})
	apply := func(g uint64, e *upv1.Entity) {
		st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(g), Upserts: []*upv1.Entity{e}}}}
		waitFor(t, "applied", func() bool { return a.AppliedGeneration() == g })
	}
	apply(1, statsSession("sess-1", 60))
	apply(2, statsSession("sess-1", 60))
	if n := len(statsReports(st)); n != 0 {
		t.Fatalf("an install or a re-assert reported %d", n)
	}
	changed := statsSession("sess-1", 60)
	changed.GetPppoeSession().Services.MssClamp = &upv1.MssClamp{Enabled: true, Ipv4Mss: 1300}
	apply(3, changed)
	r := statsReports(st)
	if len(r) != 1 || r[0].GetSessionId() != "sess-1" || r[0].GetCounters().GetIpv4RxPackets() != 7 || r[0].GetFinal() {
		t.Fatalf("reports before the change %+v", r)
	}
	apply(4, changed)
	if n := len(statsReports(st)); n != 1 {
		t.Fatalf("a re-assert of the changed entity reported again: %d", n)
	}
}

// The report before a change rides a stream that may be ending: its
// failure is the loop's to learn from Recv, and the apply goes ahead.
func TestAReportBeforeAChangeOnAnEndingStreamIsDropped(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	if err := dp.ApplyEntity("pppoe_session", "sess-1", statsSession("sess-1", 60)); err != nil {
		t.Fatal(err)
	}
	a.armStats("pppoe_session", "sess-1", statsSession("sess-1", 60))
	dp.SetCounters("pppoe_session", "sess-1", &upv1.SessionCounters{Ipv4RxPackets: 7})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage), failAt: 1}
	changed := statsSession("sess-1", 60)
	changed.GetPppoeSession().Services.MssClamp = &upv1.MssClamp{Enabled: true, Ipv4Mss: 1300}
	a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{changed}}, false, nil)
	if r := statsReports(st); len(r) != 1 || r[0].GetCounters().GetIpv4RxPackets() != 7 {
		t.Fatalf("the report was not attempted once: %+v", r)
	}
	if !dp.Entity("pppoe_session", "sess-1").GetPppoeSession().GetServices().GetMssClamp().GetEnabled() {
		t.Fatal("the change was not applied after its report failed")
	}
}
