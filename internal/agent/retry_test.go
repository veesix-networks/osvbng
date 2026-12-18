// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestRetryBacksOffDoublesAndResetsAfterAHealthyRun(t *testing.T) {
	const base = time.Millisecond
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	Retry(ctx, log, "sci", base, func(context.Context) error {
		runs++
		switch runs {
		case 1, 2, 3:
			// The first is tried again at once; the loop that
			// follows waits 1ms, then 2ms.
			return errors.New("refused")
		case 4:
			time.Sleep(12 * base) // a healthy run: nothing is owed after it
			return errors.New("dropped")
		default:
			cancel() // ending ctx inside a run returns without a wait
			return nil
		}
	})
	if runs != 5 {
		t.Fatalf("runs %d, want 5", runs)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want four retry lines, got\n%s", buf.String())
	}
	for i, want := range []string{"backoff=0s", "backoff=1ms", "backoff=2ms", "backoff=0s"} {
		if !strings.Contains(lines[i], want) || !strings.Contains(lines[i], "stream=sci") {
			t.Fatalf("line %d: %s, want %s", i, lines[i], want)
		}
	}
}

// A re-association the UP asks for (Resyncable) restarts at once at
// base, whatever backoff an earlier outage left: tests/12 saw an 8 s
// backoff hold a UP away past the CP's declaration time and its group
// promoted away. The parent context ending is not a resync.
func TestResyncRestartsAtOnce(t *testing.T) {
	const base = time.Hour // any wait would hang the test
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	var resync func()
	var run func(context.Context) error
	run, resync = Resyncable(func(inner context.Context) error {
		runs++
		if runs < 3 {
			resync()
			<-inner.Done()
			return inner.Err()
		}
		cancel()
		<-inner.Done()
		return inner.Err()
	})
	Retry(ctx, log, "sci", base, run)
	if runs != 3 || strings.Count(buf.String(), "re-associating") != 2 || strings.Contains(buf.String(), "retrying") {
		t.Fatalf("runs %d, log\n%s", runs, buf.String())
	}
	resync() // after the last run: a cancel already spent is harmless
	// A run's own error, with no resync asked, passes through.
	plain, _ := Resyncable(func(context.Context) error { return errors.New("refused") })
	if err := plain(context.Background()); err == nil || errors.Is(err, ErrResync) {
		t.Fatalf("plain run: %v", err)
	}
}

func TestRetryStopsDuringTheWaitAndNeverStartsOnADeadContext(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	Retry(ctx, log, "cpri", time.Hour, func(context.Context) error {
		runs++
		if runs == 2 {
			go cancel() // arrives while the loop waits out the backoff
		}
		return errors.New("refused")
	})
	// The first end is tried again with no wait (an hour's would hang
	// the test); the second in a row owes the backoff.
	if runs != 2 {
		t.Fatalf("runs %d, want 2", runs)
	}
	Retry(ctx, log, "cpri", time.Hour, func(context.Context) error {
		t.Fatal("ran on a cancelled context")
		return nil
	})
}

func TestRetryCapsTheBackoff(t *testing.T) {
	const base = time.Millisecond
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	Retry(ctx, log, "dataplane", base, func(context.Context) error {
		runs++
		if runs == 9 {
			cancel()
		}
		return errors.New("refused")
	})
	// None, then 1, 2, 4, 8, 16, 32 and capped: a sixth doubling would
	// pass 30ms.
	if n := strings.Count(buf.String(), "backoff=32ms"); n != 2 {
		t.Fatalf("want the cap held for two waits, got\n%s", buf.String())
	}
}
