// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// closedWithin fails the test unless the channel closes inside the
// bound, and says how long it took.
func closedWithin(t *testing.T, what string, ch <-chan struct{}, bound time.Duration) time.Duration {
	t.Helper()
	started := time.Now()
	select {
	case <-ch:
		return time.Since(started)
	case <-time.After(bound):
		t.Fatalf("%s: nothing within %s", what, bound)
		return 0
	}
}

func stillOpen(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s: closed", what)
	case <-time.After(50 * time.Millisecond):
	}
}

// The end of a process is told by the kernel when it happens: a killed
// stand-in closes the channel well inside the 3 s the liveness probe
// took, a live one leaves it open, and a pid nobody has closes it at
// once.
func TestProcessGoneClosesWhenTheProcessEnds(t *testing.T) {
	pid := standIn(t, `while :; do sleep 1; done`)
	stop := make(chan struct{})
	defer close(stop)
	gone, err := processGone(pid, stop)
	if err != nil {
		t.Fatal(err)
	}
	stillOpen(t, "a running process", gone)
	if err := unix.Kill(pid, unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if took := closedWithin(t, "a killed process", gone, time.Second); took > 100*time.Millisecond {
		t.Fatalf("the kill was seen after %s", took)
	}

	// The stand-in was reaped by its waiter, so its pid names nobody.
	waitFor(t, "the stand-in to be reaped", func() bool { return unix.Kill(pid, 0) == unix.ESRCH })
	absent, err := processGone(pid, stop)
	if err != nil {
		t.Fatal(err)
	}
	closedWithin(t, "a pid nobody has", absent, time.Second)
}

// Stopping the watch ends it without saying the process is gone.
func TestProcessGoneStopsWithoutReportingAnExit(t *testing.T) {
	pid := standIn(t, `while :; do sleep 1; done`)
	stop := make(chan struct{})
	gone, err := processGone(pid, stop)
	if err != nil {
		t.Fatal(err)
	}
	close(stop)
	stillOpen(t, "a stopped watch", gone)
}

// A file made in the directory closes the channel when it is made, one
// already there closes it at once, another name does not, and a
// directory that is absent is an error.
func TestFileAppearsClosesWhenTheFileIsMade(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.sock")
	stop := make(chan struct{})
	defer close(stop)
	appeared, err := fileAppears(path, stop)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cli.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stillOpen(t, "another name", appeared)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if took := closedWithin(t, "the file", appeared, time.Second); took > 100*time.Millisecond {
		t.Fatalf("the file was seen after %s", took)
	}

	there, err := fileAppears(path, stop)
	if err != nil {
		t.Fatal(err)
	}
	closedWithin(t, "a file already there", there, time.Second)

	if _, err := fileAppears(filepath.Join(dir, "absent", "api.sock"), stop); err == nil {
		t.Fatal("a watch on an absent directory succeeded")
	}
}

// A file renamed into place counts, and a stopped watch says nothing.
func TestFileAppearsSeesARenameAndStops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.sock")
	stop := make(chan struct{})
	appeared, err := fileAppears(path, stop)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "api.sock.tmp")
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	closedWithin(t, "a renamed file", appeared, time.Second)
	close(stop)

	stopped := make(chan struct{})
	quiet, err := fileAppears(filepath.Join(dir, "never.sock"), stopped)
	if err != nil {
		t.Fatal(err)
	}
	close(stopped)
	stillOpen(t, "a stopped watch", quiet)
}

// A signal the agent takes while it watches (the runtime's own, an
// operator's) interrupts the wait and does not end the watch: the
// process's exit is still seen. A pid that can name no process is an
// error, not a process that has gone.
func TestProcessGoneWaitsThroughASignal(t *testing.T) {
	took := make(chan os.Signal, 64)
	signal.Notify(took, unix.SIGUSR1)
	defer signal.Stop(took)
	pid := standIn(t, `while :; do sleep 1; done`)
	stop := make(chan struct{})
	defer close(stop)
	gone, err := processGone(pid, stop)
	if err != nil {
		t.Fatal(err)
	}
	// Every thread of the test takes the signal, the one in the wait
	// among them.
	for range 3 {
		for _, tid := range ownThreads() {
			_ = unix.Tgkill(os.Getpid(), tid, unix.SIGUSR1)
		}
		<-took
	}
	stillOpen(t, "a watch a signal interrupted", gone)
	if err := unix.Kill(pid, unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	closedWithin(t, "a killed process after the signals", gone, time.Second)

	if _, err := processGone(-1, stop); err == nil || !strings.Contains(err.Error(), "pidfd_open -1") {
		t.Fatalf("a pid that names no process: %v", err)
	}
}
