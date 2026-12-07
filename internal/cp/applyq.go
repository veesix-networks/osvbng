// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"sync"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0010's Apply flow control: a batch carries at most applyBatchMax
// entities, at most applyWindow unacknowledged batches are in flight
// per association (the agent's SyncAck per live batch is the ack), and
// what waits behind the window is held here, bounded by
// applyQueueMax entities. The window is what paces the CP to the UP:
// before it existed the live batches went into a 64-deep channel that
// dropped when the agent fell behind, the audit found the holes and
// resynced, and a storm became a resync loop (vbng #279's storm, 2587
// of 4000 sessions in five minutes).
//
// The window is also what one agent flush can cover: the agent answers
// every live batch already waiting with one fsync (ADR 0010 point 8),
// so the window bounds entities per fsync. At 4 batches a release
// wave (a narrow then a deletion per session, never merged, see next)
// paid one 8 ms fsync per 4 sessions and drained at about 1000 a
// second, no faster than bngblaster released (vbng #304). At 32 a slow
// disk grows the group instead of the backlog.
const (
	applyBatchMax = 1000
	applyWindow   = 32
	// The bound is memory, not pacing: a UP this far behind is resynced
	// (the full sync is bounded by the shard's state), never fed an
	// ever longer queue.
	applyQueueMax = 64 * applyBatchMax
)

// applyQueue is one association's live batches waiting for the window.
// Its lock is its own: ApplyTo pushes under the server's applyMu, the
// stream loop takes, the receive loop acknowledges, and none of them
// does I/O under it.
type applyQueue struct {
	mu       sync.Mutex
	pending  []*upv1.Apply
	queued   int // entities in pending
	inflight int
	// kick wakes the stream loop when a batch may be sendable.
	kick chan struct{}
}

func newApplyQueue() *applyQueue { return &applyQueue{kick: make(chan struct{}, 1)} }

func size(a *upv1.Apply) int { return len(a.GetUpserts()) + len(a.GetDeletions()) }

// push queues one live Apply, split into batches of at most
// applyBatchMax entities (its upserts first, then its deletions, the
// order the agent applies one Apply in). False when the queue would
// pass its bound: the caller resyncs the UP instead.
func (q *applyQueue) push(a *upv1.Apply) bool {
	q.mu.Lock()
	if q.queued+size(a) > applyQueueMax {
		q.mu.Unlock()
		return false
	}
	q.queued += size(a)
	if size(a) <= applyBatchMax {
		q.pending = append(q.pending, a)
	} else {
		ups, dels := a.GetUpserts(), a.GetDeletions()
		for len(ups) > 0 {
			n := min(len(ups), applyBatchMax)
			q.pending = append(q.pending, &upv1.Apply{Generation: a.GetGeneration(), Upserts: ups[:n]})
			ups = ups[n:]
		}
		for len(dels) > 0 {
			n := min(len(dels), applyBatchMax)
			q.pending = append(q.pending, &upv1.Apply{Generation: a.GetGeneration(), Deletions: dels[:n]})
			dels = dels[n:]
		}
	}
	q.mu.Unlock()
	q.wake()
	return true
}

// next takes the next batch if the window has room: consecutive queued
// Applies merged up to applyBatchMax entities, as long as the merge is
// what applying them one by one would leave. The agent applies an
// Apply's upserts before its deletions, so an Apply with upserts is
// never merged behind a batch that already deletes (a circuit deleted,
// then a session on it upserted, must stay in that order). The batch
// carries the last merged Apply's generation.
func (q *applyQueue) next() *upv1.Apply {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inflight >= applyWindow || len(q.pending) == 0 {
		return nil
	}
	first := q.pending[0]
	batch := &upv1.Apply{Generation: first.GetGeneration(),
		Upserts:   append([]*upv1.Entity(nil), first.GetUpserts()...),
		Deletions: append([]*upv1.Deletion(nil), first.GetDeletions()...)}
	taken := 1
	for _, a := range q.pending[1:] {
		if size(batch)+size(a) > applyBatchMax || (len(batch.Deletions) > 0 && len(a.GetUpserts()) > 0) {
			break
		}
		batch.Upserts = append(batch.Upserts, a.GetUpserts()...)
		batch.Deletions = append(batch.Deletions, a.GetDeletions()...)
		batch.Generation = a.GetGeneration()
		taken++
	}
	q.pending = q.pending[taken:]
	q.queued -= size(batch)
	q.inflight++
	return batch
}

// idle reports nothing queued and nothing unacknowledged: the agent
// has applied every batch the server's state holds for it.
func (q *applyQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending) == 0 && q.inflight == 0
}

// acked releases one batch of the window.
func (q *applyQueue) acked() {
	q.mu.Lock()
	if q.inflight > 0 {
		q.inflight--
	}
	q.mu.Unlock()
	q.wake()
}

func (q *applyQueue) wake() {
	select {
	case q.kick <- struct{}{}:
	default:
	}
}
