// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// TR-459 4.5.46 at the server (ADR 0033 point 6): every
// SessionStatsReport a UP sends is published on the bus keyed by the
// reporting UP, as it arrived; a StatsQuery from the pipeline reaches
// the UP's stream; one for a UP that is not associated, or whose query
// channel is full, is an error.
func TestSessionEventsAndStatsReportsArePublished(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	reports := make(chan bus.Event, 1)
	b.Subscribe(bus.TopicSessionStats, func(ev bus.Event) { reports <- ev })
	s.Bus = b
	if err := s.QueryStats("up-1", []string{"sess-1"}); err == nil {
		t.Fatal("query to a UP that is not associated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	st := &recordingStream{ctx: ctx, cancel: cancel, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256)}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1, Capabilities: advertising()}}}
	go func() { s.Associate(st); close(st.done) }()
	for synced := false; !synced; {
		select {
		case m := <-st.out:
			synced = m.GetSyncEnd() != nil
		case <-time.After(30 * time.Second): // the epoch's fsync first, on a loaded disk
			t.Fatal("full sync never finished")
		}
	}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_SessionStats{SessionStats: &upv1.SessionStatsReport{
		SessionId: "sess-1", Counters: &upv1.SessionCounters{Ipv4RxBytes: 100, Ipv6TxBytes: 7}, Final: true}}}
	select {
	case ev := <-reports:
		r, _ := ev.Msg.(*upv1.SessionStatsReport)
		if ev.Key != "up-1" || r.GetSessionId() != "sess-1" || !r.GetFinal() || r.GetCounters().GetIpv4RxBytes() != 100 {
			t.Fatalf("report %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stats report not published")
	}
	if err := s.QueryStats("up-1", []string{"sess-1", "sess-2"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-st.out:
			if q := m.GetStatsQuery(); q != nil {
				if len(q.GetSessionIds()) != 2 || q.GetSessionIds()[1] != "sess-2" {
					t.Fatalf("query %+v", q)
				}
				goto full
			}
		case <-deadline:
			t.Fatal("stats query not sent")
		}
	}
full:
	// The stream loop is held by a full out channel (filled here, the
	// test stops reading it): queries pile up to the channel's depth
	// and the next is refused. The loop may take one more before it
	// blocks, so the queue is topped up until it stays full.
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	for len(st.out) < cap(st.out) {
		st.out <- &upv1.CpMessage{}
	}
	for len(a.queries) < cap(a.queries) {
		for len(a.queries) < cap(a.queries) {
			a.queries <- &upv1.StatsQuery{}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := s.QueryStats("up-1", nil); err == nil {
		t.Fatal("a full query channel accepted")
	}
	// Without a bus the report is logged and dropped.
	s.Bus = nil
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_SessionStats{SessionStats: &upv1.SessionStatsReport{SessionId: "sess-9"}}}
	st.stop()

	// A query whose send fails ends the association like any other
	// failed send.
	ctx2, cancel2 := context.WithCancel(context.Background())
	st2 := &recordingStream{ctx: ctx2, cancel: cancel2, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256), failQuery: true}
	st2.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1, Capabilities: advertising()}}}
	errs := make(chan error, 1)
	go func() { errs <- s.Associate(st2); close(st2.done) }()
	for synced := false; !synced; {
		select {
		case m := <-st2.out:
			synced = m.GetSyncEnd() != nil
		case <-time.After(30 * time.Second): // the epoch's fsync first, on a loaded disk
			t.Fatal("full sync never finished")
		}
	}
	if err := s.QueryStats("up-1", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		if err == nil || err.Error() != "stream gone" {
			t.Fatalf("associate ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the failed query send did not end the association")
	}
	cancel2()
}
