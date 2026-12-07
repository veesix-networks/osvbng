// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package lock

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func server(t *testing.T) (*miniredis.Miniredis, *Redis) {
	t.Helper()
	s := miniredis.RunT(t)
	r := New(s.Addr(), "shard-test")
	t.Cleanup(func() { r.Close() })
	r.Acquire = 200 * time.Millisecond
	return s, r
}

// RS-5: one writer per key at a time: a second taker waits for the
// release, and a key held elsewhere past the acquire bound is refused
// with the reason; other keys are not affected.
func TestOneWriterPerKey(t *testing.T) {
	_, r := server(t)
	ctx := context.Background()
	release, err := r.Lock(ctx, "ac-1/aa")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Lock(ctx, "ac-1/bb"); err != nil {
		t.Fatalf("another key blocked: %v", err)
	}
	if _, err := r.Lock(ctx, "ac-1/aa"); err == nil || !strings.Contains(err.Error(), "held elsewhere") {
		t.Fatalf("held key taken twice: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		rel, err := r.Lock(ctx, "ac-1/aa")
		if err == nil {
			rel()
		}
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	release()
	if err := <-done; err != nil {
		t.Fatalf("waiter did not get the key after the release: %v", err)
	}
}

// A holder that died takes its lock with it at the TTL, and a release
// after the TTL never deletes the next holder's lock.
func TestACrashedHolderExpiresAndCannotReleaseTheNext(t *testing.T) {
	s, r := server(t)
	r.TTL = 50 * time.Millisecond
	ctx := context.Background()
	stale, err := r.Lock(ctx, "ac-1/aa")
	if err != nil {
		t.Fatal(err)
	}
	s.FastForward(r.TTL)
	next, err := r.Lock(ctx, "ac-1/aa")
	if err != nil {
		t.Fatalf("expired lock not taken over: %v", err)
	}
	stale()
	if _, err := r.Lock(ctx, "ac-1/aa"); err == nil {
		t.Fatal("the stale release deleted the next holder's lock")
	}
	next()
	if _, err := r.Lock(ctx, "ac-1/aa"); err != nil {
		t.Fatalf("released key not free: %v", err)
	}
}

// Redis away is a refusal with the reason, never a lock taken on
// trust; a cancelled context stops the wait.
func TestRedisAwayRefuses(t *testing.T) {
	s, r := server(t)
	ctx := context.Background()
	release, _ := r.Lock(ctx, "ac-1/aa")
	// The retry is longer than the cancel so the waiter is parked in
	// its wait when the context ends, not inside the Redis call: both
	// paths refuse, but only the wait's is this test's branch, and
	// under the whole-tree coverage run a 10 ms retry lost that race
	// often enough to fail the ratchet.
	r.Retry = time.Second
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := r.Lock(cctx, "ac-1/aa"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
	release()
	// Every command fails while the server keeps its port: a closed
	// server's port can be taken by another test binary's listener on
	// a busy runner, and then the lock succeeds (hosted CI of osvbng
	// #325).
	s.SetError("redis away")
	if _, err := r.Lock(ctx, "ac-1/aa"); err == nil || !strings.HasPrefix(err.Error(), "lock ac-1/aa: ") {
		t.Fatalf("redis away: %v", err)
	}
}
