// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// Each way out of waitExit, taken alone, so that none is reached only
// when two events happen to fall in one order (osvbng #1012): the
// process's own ending with an hour's bound, the bound with a process
// that runs on, the context with both still to come, and a pid that
// names no process any more.
func TestWaitExitTakesEachWayOutByItself(t *testing.T) {
	// It ends by itself: the ending is what returns, long before the
	// bound.
	ends := exec.Command("/bin/sh", "-c", "sleep 0.2")
	if err := ends.Start(); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if !waitExit(context.Background(), ends.Process.Pid, time.Hour) {
		t.Fatal("a process that ended was not seen to end")
	}
	if took := time.Since(began); took > 30*time.Second {
		t.Fatalf("the ending was seen after %v", took)
	}
	// Reaped, its pid names nothing: gone, asked of the kernel now
	// and through the wait alike.
	_ = ends.Wait()
	if !processEnded(ends.Process.Pid) {
		t.Fatal("a reaped pid was taken for a running process")
	}
	if !waitExit(context.Background(), ends.Process.Pid, time.Hour) {
		t.Fatal("a reaped pid was waited for")
	}

	runs := exec.Command("/bin/sh", "-c", "exec sleep 60")
	if err := runs.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runs.Process.Kill(); _ = runs.Wait() })
	if processEnded(runs.Process.Pid) {
		t.Fatal("a running process was taken for an ended one")
	}
	// The bound: it runs on.
	if waitExit(context.Background(), runs.Process.Pid, 20*time.Millisecond) {
		t.Fatal("a running process was seen to end at the bound")
	}
	// The context, with the bound an hour away.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	began = time.Now()
	if waitExit(ctx, runs.Process.Pid, time.Hour) {
		t.Fatal("a running process was seen to end at the context's end")
	}
	if took := time.Since(began); took > 30*time.Second {
		t.Fatalf("an ended context was waited past for %v", took)
	}
}
