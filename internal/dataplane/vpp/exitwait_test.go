// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// osvbng #1055: a process that has ended is gone whichever instant it
// is asked about, the instant of its reaping included. There the kernel
// answers pidfd_open with EINVAL, the task unhashed and the number not
// yet free, and that was taken for a running process: the 1.2.2 cycle
// met it as a dataplane "still running" straight after its restart had
// waited for it. Each child here is known to have exited (its pidfd is
// readable) before one goroutine reaps it while this one asks; of 300
// children some tens are met in the window, and without the fix the
// test fails at the first of them.
func TestAProcessBeingReapedIsGone(t *testing.T) {
	for i := 0; i < 300; i++ {
		child := exec.Command("/bin/true")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		pid := child.Process.Pid
		if !waitExit(context.Background(), pid, time.Minute) {
			t.Fatalf("child %d did not end", i)
		}
		reaped := make(chan struct{})
		go func() { _ = child.Wait(); close(reaped) }()
		for asking := true; asking; {
			select {
			case <-reaped:
				asking = false
			default:
			}
			if !processEnded(pid) {
				t.Fatalf("child %d, ended, was taken for a running process", i)
			}
			if !waitExit(context.Background(), pid, 0) {
				t.Fatalf("child %d, ended, was not waited out", i)
			}
			if unix.Kill(pid, 0) == unix.ESRCH {
				asking = false
			}
		}
		<-reaped
	}
}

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
