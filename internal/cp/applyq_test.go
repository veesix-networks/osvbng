// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"fmt"
	"log/slog"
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

// A mass release reaches the queue as each session's narrow and its
// deletion, interleaved with every other session's. A narrowing Apply
// merges behind session deletions (it claims nothing they free), so
// the wave leaves in full batches; an install does not, and nothing
// merges behind the deletion of anything but a session.
func TestApplyQueueMergesANarrowBehindSessionDeletions(t *testing.T) {
	q := newApplyQueue()
	q.pushNarrowing(live(1, []string{"a"}, nil))
	q.pushNarrowing(live(2, []string{"b"}, nil))
	q.push(live(3, nil, []string{"a"}))
	q.pushNarrowing(live(4, []string{"c"}, nil))
	q.push(live(5, nil, []string{"b"}))
	q.push(live(6, []string{"new"}, nil))
	q.pushNarrowing(live(7, []string{"d"}, nil))
	b := q.next()
	if ups, dels := ids(b); ups != "a b c " || dels != "a b " || b.GetGeneration().GetValue() != 5 {
		t.Fatalf("first batch %q %q gen %d", ups, dels, b.GetGeneration().GetValue())
	}
	b = q.next()
	if ups, dels := ids(b); ups != "new d " || dels != "" {
		t.Fatalf("second batch %q %q", ups, dels)
	}
	if len(q.narrowing) != 0 {
		t.Fatalf("%d narrowing marks left behind", len(q.narrowing))
	}

	q = newApplyQueue()
	circuit := &upv1.Apply{Generation: &upv1.Generation{Value: 1},
		Deletions: []*upv1.Deletion{{EntityType: "attachment_circuit", EntityId: "ac-1"}}}
	q.push(circuit)
	q.pushNarrowing(live(2, []string{"a"}, nil))
	if b := q.next(); len(b.GetUpserts()) != 0 || len(b.GetDeletions()) != 1 {
		t.Fatalf("a narrow merged behind a circuit's deletion: %v", b)
	}
	q.owe()
	if len(q.narrowing) != 0 {
		t.Fatal("a dropped queue kept its narrowing marks")
	}
}

// The server marks a placement that only narrows sessions the UP
// holds: a release storm placed session by session (a family
// released, then the session ended) leaves the queue as one batch,
// where an install after a deletion still starts the next. Placed on
// the shard, as the pipeline places a session (the circuit it names is
// what reaches a UP), and on the one UP.
func TestReleaseStormLeavesTheQueueInOneBatch(t *testing.T) {
	t.Run("shard", func(t *testing.T) { releaseStorm(t, "") })
	t.Run("one up", func(t *testing.T) { releaseStorm(t, "up-1") })
}

func releaseStorm(t *testing.T, up string) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	a := &association{q: newApplyQueue(), audits: make(chan struct{}, 1), capabilities: advertising()}
	s.mu.Lock()
	s.assoc["up-1"] = a
	s.mu.Unlock()
	dual := func(id, v4, v6 string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: "ac-1",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: v4, Ipv6Address: v6}}}}
	}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{circuitOn("ac-1", "access0")}, nil); err != nil {
		t.Fatal(err)
	}
	const n = 20
	for i := range n {
		id := fmt.Sprintf("s%d", i)
		if _, err := s.ApplyTo(up, []*upv1.Entity{dual(id, fmt.Sprintf("100.64.0.%d", i), fmt.Sprintf("2001:db8::%d", i))}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if b := a.q.next(); len(b.GetUpserts()) != n+1 {
		t.Fatalf("the installs left as %d upserts, want %d", len(b.GetUpserts()), n+1)
	}
	a.q.acked()
	for i := range n {
		id := fmt.Sprintf("s%d", i)
		if _, err := s.ApplyTo(up, []*upv1.Entity{dual(id, "", fmt.Sprintf("2001:db8::%d", i))}, nil); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if _, err := s.ApplyTo(up, nil, []*upv1.Deletion{{EntityType: "ipoe_session", EntityId: fmt.Sprintf("s%d", i-1)}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A session installed at an address a deletion freed stays behind it.
	if _, err := s.ApplyTo(up, []*upv1.Entity{dual("new", "100.64.0.0", "")}, nil); err != nil {
		t.Fatal(err)
	}
	b := a.q.next()
	if len(b.GetUpserts()) != n || len(b.GetDeletions()) != n-1 {
		t.Fatalf("the release left as %d upserts and %d deletions, want %d and %d in one batch", len(b.GetUpserts()), len(b.GetDeletions()), n, n-1)
	}
	if b = a.q.next(); len(b.GetUpserts()) != 1 || b.GetUpserts()[0].GetIpoeSession().GetId() != "new" {
		t.Fatalf("the install did not wait for the deletions' batch: %v", b)
	}
}
