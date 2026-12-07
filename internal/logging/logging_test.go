// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingWriter simulates a stalled sink (hung journald, full pipe).
type blockingWriter struct {
	release chan struct{}
	mu      sync.Mutex
	lines   int
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.release
	b.mu.Lock()
	b.lines++
	b.mu.Unlock()
	return len(p), nil
}

func TestStalledSinkNeverBlocksCaller(t *testing.T) {
	bw := &blockingWriter{release: make(chan struct{})}
	l := New(bw, slog.LevelInfo)

	start := time.Now()
	for i := 0; i < defaultQueueDepth+100; i++ {
		l.Info("event", "i", i)
	}
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("logging blocked for %v with stalled sink", elapsed)
	}
	if l.writer.drops.Load() == 0 {
		t.Fatal("expected drops with stalled sink and overfull queue")
	}
	close(bw.release)
	l.Close()
}

func TestLinesReachSink(t *testing.T) {
	var sb strings.Builder
	var mu sync.Mutex
	l := New(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return sb.Write(p)
	}), slog.LevelInfo)

	l.Info("hello", "k", "v")
	l.Close()

	mu.Lock()
	out := sb.String()
	mu.Unlock()
	if !strings.Contains(out, `"msg":"hello"`) || !strings.Contains(out, `"k":"v"`) {
		t.Fatalf("json line missing fields: %s", out)
	}
}

// A goroutine still logging while the binary's fatal path closes the
// logger must be dropped and counted, never panic the process on the
// closed queue; and the deferred Close after a fatal Close is a no-op.
func TestLogAfterCloseDropsInsteadOfPanicking(t *testing.T) {
	l := New(writerFunc(func(p []byte) (int, error) { return len(p), nil }), slog.LevelInfo)
	l.Close()
	l.Info("late line")
	if l.writer.drops.Load() != 1 {
		t.Fatalf("drops = %d, want the late line counted", l.writer.drops.Load())
	}
	l.Close()
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestDebugDisabledIsCheap(t *testing.T) {
	l := New(writerFunc(func(p []byte) (int, error) { return len(p), nil }), slog.LevelInfo)
	defer l.Close()
	if l.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("debug unexpectedly enabled")
	}
	if !l.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("info should be enabled")
	}
}
