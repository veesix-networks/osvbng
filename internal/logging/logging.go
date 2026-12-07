// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package logging is the one logging construction path for osvbng
// binaries (design/cp-performance-and-logging.md). Guarantees: JSON to
// a bounded async ring, a stalled sink never blocks a caller, overflow
// drops whole lines and counts them.
package logging

import (
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

const defaultQueueDepth = 4096

// asyncWriter decouples log production from the sink. Write copies the
// line into a bounded queue and never blocks; a single goroutine
// drains to the underlying writer.
type asyncWriter struct {
	ch    chan []byte
	drops atomic.Uint64
	done  chan struct{}

	// A line logged after close is dropped, not sent on the closed
	// queue: a binary's fatal path closes the logger while listener
	// and watcher goroutines are still running, and a send from one of
	// them would turn an orderly exit into a panic (seen as refusal
	// runs losing their coverage counters in hosted CI, ADR 0027).
	// Readers share the lock so the hot path never contends with
	// anything but the one close.
	mu     sync.RWMutex
	closed bool
}

func newAsyncWriter(w io.Writer, depth int) *asyncWriter {
	a := &asyncWriter{ch: make(chan []byte, depth), done: make(chan struct{})}
	go func() {
		defer close(a.done)
		for line := range a.ch {
			w.Write(line)
		}
	}()
	return a
}

func (a *asyncWriter) Write(p []byte) (int, error) {
	line := make([]byte, len(p))
	copy(line, p)
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		a.drops.Add(1)
		return len(p), nil
	}
	select {
	case a.ch <- line:
	default:
		a.drops.Add(1)
	}
	return len(p), nil
}

// close is idempotent: a fatal path closes before os.Exit and the
// deferred Close of a normal life must stay safe to run twice.
func (a *asyncWriter) close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	close(a.ch)
	a.mu.Unlock()
	<-a.done
}

// Logger owns the async machinery behind a *slog.Logger.
type Logger struct {
	*slog.Logger

	writer *asyncWriter
}

// New builds the standard logger: JSON, level-controlled, non-blocking.
// Close flushes on shutdown. Dropped lines are counted in the writer;
// the metrics work that surfaces the count adds the accessor (ADR
// 0027 removed the unread one).
func New(w io.Writer, level slog.Level) *Logger {
	writer := newAsyncWriter(w, defaultQueueDepth)
	h := slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: level})
	return &Logger{Logger: slog.New(h), writer: writer}
}

func (l *Logger) Close() { l.writer.close() }
