// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"log/slog"
	"testing"
)

func TestQueueFloorIsOne(t *testing.T) {
	if b := NewLocal(slog.Default(), 0); b.queue != 1 {
		t.Fatalf("queue %d", b.queue)
	}
	if b := NewLocal(slog.Default(), -5); b.queue != 1 {
		t.Fatalf("queue %d", b.queue)
	}
}

// Unsubscribing removes exactly that subscription from its list, the
// all-topics list or the topic's, and leaves the others delivering.
func TestUnsubscribeRemovesOnlyItself(t *testing.T) {
	b := NewLocal(slog.Default(), 8)
	defer b.Close()
	all := b.SubscribeAll(func(Event) {})
	keep := make(chan Event, 4)
	kept := b.Subscribe("t", func(ev Event) { keep <- ev })
	gone := b.Subscribe("t", func(Event) { t.Error("unsubscribed handler ran") })

	gone.Unsubscribe()
	gone.Unsubscribe() // idempotent
	all.Unsubscribe()
	b.mu.Lock()
	nAll, nTopic := len(b.all), len(b.byTopic["t"])
	b.mu.Unlock()
	if nAll != 0 || nTopic != 1 {
		t.Fatalf("after unsubscribe: all=%d topic=%d", nAll, nTopic)
	}

	b.Publish(Event{Topic: "t", Key: "k"})
	if ev := <-keep; ev.Key != "k" {
		t.Fatalf("kept subscriber got %+v", ev)
	}
	kept.Unsubscribe()
}
