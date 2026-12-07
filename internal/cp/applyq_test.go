// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"fmt"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func live(gen uint64, ups []string, dels []string) *upv1.Apply {
	a := &upv1.Apply{Generation: &upv1.Generation{Value: gen}}
	for _, id := range ups {
		a.Upserts = append(a.Upserts, session(id))
	}
	for _, id := range dels {
		a.Deletions = append(a.Deletions, &upv1.Deletion{EntityType: "ipoe_session", EntityId: id})
	}
	return a
}

func ids(a *upv1.Apply) (ups, dels string) {
	for _, e := range a.GetUpserts() {
		ups += e.GetIpoeSession().GetId() + " "
	}
	for _, d := range a.GetDeletions() {
		dels += d.GetEntityId() + " "
	}
	return ups, dels
}

// ADR 0010: consecutive Applies merge into one batch while applying the
// batch (its upserts, then its deletions) leaves what applying them one
// by one would; an Apply with upserts never follows a deletion inside a
// batch. The batch carries the last merged generation.
func TestApplyQueueMergesInOrder(t *testing.T) {
	q := newApplyQueue()
	q.push(live(1, []string{"a"}, nil))
	q.push(live(2, []string{"b"}, []string{"x"}))
	q.push(live(3, nil, []string{"y"}))
	q.push(live(4, []string{"c"}, nil))
	b := q.next()
	if ups, dels := ids(b); ups != "a b " || dels != "x y " || b.GetGeneration().GetValue() != 3 {
		t.Fatalf("first batch %q %q gen %d", ups, dels, b.GetGeneration().GetValue())
	}
	b = q.next()
	if ups, dels := ids(b); ups != "c " || dels != "" || b.GetGeneration().GetValue() != 4 {
		t.Fatalf("second batch %q %q", ups, dels)
	}
	if q.next() != nil || q.queued != 0 {
		t.Fatalf("queue not empty: %d queued", q.queued)
	}
}

// At most applyWindow batches are unacknowledged; an ack makes room and
// wakes the stream loop.
func TestApplyQueueWindow(t *testing.T) {
	q := newApplyQueue()
	for i := range applyWindow + 1 {
		q.push(live(uint64(i+1), []string{fmt.Sprint(i)}, nil))
		// A deletion between them keeps each its own batch.
		q.push(live(uint64(i+1), nil, []string{fmt.Sprint(i)}))
	}
	for range applyWindow {
		if q.next() == nil {
			t.Fatal("window refused a batch with room")
		}
	}
	if q.next() != nil {
		t.Fatal("a batch past the window")
	}
	<-q.kick
	q.acked()
	select {
	case <-q.kick:
	default:
		t.Fatal("an ack did not wake the loop")
	}
	if q.next() == nil {
		t.Fatal("no batch after the ack")
	}
	q.inflight = 0
	q.acked()
	if q.inflight != 0 {
		t.Fatalf("inflight %d after an ack with none in flight", q.inflight)
	}
}

// An Apply over applyBatchMax entities goes as several batches, its
// upserts before its deletions, and the queue refuses past its bound.
func TestApplyQueueSplitsAndBounds(t *testing.T) {
	q := newApplyQueue()
	var ups, dels []string
	for i := range applyBatchMax + 1 {
		ups = append(ups, fmt.Sprint("u", i))
		dels = append(dels, fmt.Sprint("d", i))
	}
	if !q.push(live(7, ups, dels)) || len(q.pending) != 4 {
		t.Fatalf("split into %d", len(q.pending))
	}
	var got string
	for b := q.next(); b != nil; b = q.next() {
		got += fmt.Sprintf("%d/%d ", len(b.GetUpserts()), len(b.GetDeletions()))
	}
	if got != "1000/0 1/0 0/1000 0/1 " {
		t.Fatalf("batches %s", got)
	}
	q.queued = applyQueueMax
	if q.push(live(8, []string{"z"}, nil)) {
		t.Fatal("pushed past the bound")
	}
}
