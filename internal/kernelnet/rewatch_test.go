// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"context"
	"testing"
	"time"
)

// setWatchRetry sets the pause for one test, before anything reads it.
func setWatchRetry(t *testing.T, pause time.Duration) {
	t.Helper()
	prev := WatchRetry
	WatchRetry = pause
	t.Cleanup(func() { WatchRetry = prev })
}

// watching runs rewatch until the test ends, and has ended before the
// pause is put back.
func watching(t *testing.T, once func(ctx context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		rewatch(ctx, func() bool { return once(ctx) })
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// Rule 15, osvbng #1012: a subscription the kernel dropped is taken
// again at once, with no pause of the product's own between the drop
// and the listing that makes up for what was lost. WatchRetry is an
// hour here, so a resubscribe that waited for it would not come.
func TestADroppedSubscriptionIsTakenAgainAtOnce(t *testing.T) {
	setWatchRetry(t, time.Hour)
	taken := make(chan struct{}, 4)
	times := 0
	watching(t, func(ctx context.Context) bool {
		times++
		taken <- struct{}{}
		if times == 3 {
			<-ctx.Done()
		}
		// Up, listed, and dropped.
		return true
	})
	for got := 0; got < 3; got++ {
		select {
		case <-taken:
		case <-time.After(5 * time.Second):
			t.Fatalf("the subscription was taken %d times, want 3: the drop waited", got)
		}
	}
}

// A subscription that could not be taken is a loop already failing,
// and that one waits WatchRetry before the next try.
func TestASubscriptionThatCouldNotBeTakenWaits(t *testing.T) {
	setWatchRetry(t, 50*time.Millisecond)
	tries := make(chan time.Time, 8)
	watching(t, func(context.Context) bool {
		select {
		case tries <- time.Now():
		default:
		}
		return false
	})
	first, second := <-tries, <-tries
	if gap := second.Sub(first); gap < 50*time.Millisecond {
		t.Fatalf("the second try came %v after the first, before the pause", gap)
	}
}

// The pause ends with the context.
func TestTheWaitForASubscriptionEndsWithTheContext(t *testing.T) {
	setWatchRetry(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	tried := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		rewatch(ctx, func() bool {
			tried <- struct{}{}
			return false
		})
		close(done)
	}()
	<-tried
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pause outlived the context")
	}
}
