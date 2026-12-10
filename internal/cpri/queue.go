// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cpri

import "sync/atomic"

// dropQueue is the ADR 0010 CPRi discipline in miniature: a bounded
// buffer that sheds the OLDEST frame under pressure and counts what it
// dropped. Old control frames are the safest to lose: every CPRi
// protocol retransmits, and a newer frame usually supersedes the
// stalled one anyway.
//
// The count is its owner's, not the queue's: a stream that ends takes
// its queue with it, and what it shed is still what the operator reads.
type dropQueue[T any] struct {
	ch    chan T
	drops *atomic.Uint64
}

func newDropQueue[T any](capacity int, drops *atomic.Uint64) *dropQueue[T] {
	return &dropQueue[T]{ch: make(chan T, capacity), drops: drops}
}

func (q *dropQueue[T]) push(v T) {
	for {
		select {
		case q.ch <- v:
			return
		default:
		}
		select {
		case <-q.ch:
			q.drops.Add(1)
		default: // covskip: only a consumer draining the queue between the two selects lands here, and the loop then just retries
		}
	}
}

func (q *dropQueue[T]) out() <-chan T { return q.ch }
