// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"log/slog"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestDeliveryInPublishOrder(t *testing.T) {
	b := NewLocal(slog.Default(), 64)
	defer b.Close()
	var mu sync.Mutex
	var got []int64
	b.Subscribe("t", func(ev Event) {
		mu.Lock()
		got = append(got, ev.Msg.(*wrapperspb.Int64Value).Value)
		mu.Unlock()
	})
	for i := int64(0); i < 20; i++ {
		b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(i)})
	}
	waitFor(t, "20 events", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 20 })
	mu.Lock()
	defer mu.Unlock()
	for i, v := range got {
		if v != int64(i) {
			t.Fatalf("out of order at %d: %v", i, got)
		}
	}
	if b.Stats().Published != 20 || b.Stats().Dropped != 0 {
		t.Fatalf("stats %+v", b.Stats())
	}
}

// A subscriber that never drains must not block the publisher, and
// the loss must be counted. Only the blocked subscriber exists here so
// the drop count is attributable: one event is held by its handler,
// two sit in its queue, the rest are dropped; scheduling decides
// whether the handler has taken the first event yet, hence the bound.
func TestSlowSubscriberDropsWithoutBlocking(t *testing.T) {
	b := NewLocal(slog.Default(), 2)
	block := make(chan struct{})
	b.Subscribe("t", func(Event) { <-block })
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(int64(i))})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("publisher blocked on a slow subscriber")
	}
	if d := b.Stats().Dropped; d < 7 || d > 8 {
		t.Fatalf("dropped %d, want 7 or 8", d)
	}
	close(block)
	b.Close()
}

// A topic given a deeper queue buffers a wave the default would drop;
// other topics keep the default.
func TestQueueForDeepensOneTopic(t *testing.T) {
	b := NewLocal(slog.Default(), 2)
	defer b.Close()
	b.QueueFor("wave", 10)
	block := make(chan struct{})
	defer close(block)
	b.Subscribe("wave", func(Event) { <-block })
	b.Subscribe("t", func(Event) { <-block })
	for i := 0; i < 10; i++ {
		b.Publish(Event{Topic: "wave", Msg: wrapperspb.Int64(int64(i))})
	}
	if d := b.Stats().Dropped; d != 0 {
		t.Fatalf("the deep topic dropped %d of a wave its queue holds", d)
	}
	for i := 0; i < 10; i++ {
		b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(int64(i))})
	}
	if d := b.Stats().Dropped; d < 7 {
		t.Fatalf("the default topic dropped %d, want at least 7", d)
	}
}

// A blocked subscriber loses only its own events: a healthy one on the
// same topic, with a queue large enough for the burst, receives all.
func TestSlowSubscriberDoesNotStarveOthers(t *testing.T) {
	b := NewLocal(slog.Default(), 64)
	block := make(chan struct{})
	b.Subscribe("t", func(Event) { <-block })
	var mu sync.Mutex
	got := 0
	b.Subscribe("t", func(Event) { mu.Lock(); got++; mu.Unlock() })
	for i := 0; i < 10; i++ {
		b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(int64(i))})
	}
	waitFor(t, "healthy subscriber to receive all", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return got == 10
	})
	close(block)
	b.Close()
}

func TestTopicIsolationAndSubscribeAll(t *testing.T) {
	b := NewLocal(slog.Default(), 8)
	defer b.Close()
	var mu sync.Mutex
	counts := map[string]int{}
	inc := func(k string) { mu.Lock(); counts[k]++; mu.Unlock() }
	b.Subscribe("a", func(Event) { inc("a") })
	b.SubscribeAll(func(ev Event) { inc("all:" + ev.Topic) })
	b.Publish(Event{Topic: "a", Msg: wrapperspb.Int64(1)})
	b.Publish(Event{Topic: "b", Msg: wrapperspb.Int64(2)})
	waitFor(t, "deliveries", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return counts["a"] == 1 && counts["all:a"] == 1 && counts["all:b"] == 1
	})
	if b.Stats().Subscriptions != 2 {
		t.Fatalf("subscriptions %d", b.Stats().Subscriptions)
	}
}

func TestUnsubscribeStopsDelivery(t *testing.T) {
	b := NewLocal(slog.Default(), 8)
	defer b.Close()
	var n sync.WaitGroup
	n.Add(1)
	var mu sync.Mutex
	seen := 0
	s := b.Subscribe("t", func(Event) { mu.Lock(); seen++; mu.Unlock(); n.Done() })
	b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(1)})
	n.Wait()
	s.Unsubscribe()
	s.Unsubscribe() // idempotent
	b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(2)})
	time.Sleep(10 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if seen != 1 {
		t.Fatalf("seen %d after unsubscribe", seen)
	}
	if b.Stats().Subscriptions != 0 {
		t.Fatal("subscription still registered")
	}
}

func TestCloseJoinsAndRefusesPublish(t *testing.T) {
	b := NewLocal(slog.Default(), 8)
	b.Subscribe("t", func(Event) {})
	b.Close()
	b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(1)})
	if b.Stats().Published != 0 {
		t.Fatal("publish after close counted")
	}
	s := b.Subscribe("t", func(Event) {})
	s.Unsubscribe()
}

func TestPublishStampsTime(t *testing.T) {
	b := NewLocal(slog.Default(), 8)
	defer b.Close()
	got := make(chan Event, 1)
	b.Subscribe("t", func(ev Event) { got <- ev })
	b.Publish(Event{Topic: "t", Msg: wrapperspb.Int64(1)})
	ev := <-got
	if ev.At.IsZero() {
		t.Fatal("At not stamped")
	}
}
