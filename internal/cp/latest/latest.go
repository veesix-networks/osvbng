// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package latest is the queue for messages that say what is, not what
// happened: a newer one about the same subject makes the one still
// waiting worthless. It holds at most one message a subject, so a
// producer never waits, nothing is ever dropped, and its size is
// bounded by the subjects there are, however far behind the reader is.
//
// A bounded FIFO is wrong for such messages at any depth. Too shallow,
// it drops the last word on a subject and the reader keeps a stale one;
// deep enough not to, it has the reader work through every superseded
// message before it reaches the one that counts (#866: 256 user plane
// reports of 47 ms each stood between a port going down and the
// promotion it called for).
//
// Resilience contract (rule 10): a queue is the memory of the process
// that holds it and projects nothing.
package latest

import "sync"

// Queue holds the newest message of each subject, in the order the
// subjects started to wait. The zero value is not usable; New makes one.
type Queue[T any] struct {
	mu    sync.Mutex
	order []string
	by    map[string]T
	ready chan struct{}
}

func New[T any]() *Queue[T] {
	return &Queue[T]{by: map[string]T{}, ready: make(chan struct{}, 1)}
}

// Put makes v the message waiting for the subject. A subject already
// waiting keeps its place, so one that changes all the time is not
// pushed back for ever.
func (q *Queue[T]) Put(subject string, v T) {
	q.mu.Lock()
	if _, waiting := q.by[subject]; !waiting {
		q.order = append(q.order, subject)
	}
	q.by[subject] = v
	q.mu.Unlock()
	q.signal()
}

// Ready yields when a message may be waiting; the reader answers each
// with one Take. It is a channel so a reader can wait on it beside its
// timers and its context.
func (q *Queue[T]) Ready() <-chan struct{} { return q.ready }

// Take removes the message that has waited longest, false when there is
// none, and signals Ready again when more are waiting.
func (q *Queue[T]) Take() (v T, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return v, false
	}
	subject := q.order[0]
	q.order = q.order[1:]
	v = q.by[subject]
	delete(q.by, subject)
	if len(q.order) > 0 {
		q.signal()
	} else {
		// The slice's array is let go with the wave that grew it.
		q.order = nil
	}
	return v, true
}

// Clear discards what is waiting, for a reader about to read
// everything afresh.
func (q *Queue[T]) Clear() {
	q.mu.Lock()
	q.order, q.by = nil, map[string]T{}
	q.mu.Unlock()
}

func (q *Queue[T]) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}
