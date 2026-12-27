// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// ADR 0102: an agent whose priority the kernel will not lower at all
// is left as it is, and a thread that ended between the listing and
// the call, or that refuses, does not stop the others from being set.
func TestAnAgentTheKernelRefusesKeepsItsPriority(t *testing.T) {
	realSet, realThreads := setPriority, ownThreads
	defer func() { setPriority, ownThreads = realSet, realThreads }()
	var mu sync.Mutex
	var set []int
	refuse := 1
	setPriority = func(tid, nice int) error {
		mu.Lock()
		defer mu.Unlock()
		if tid == 0 && nice == refuse || tid == 12 {
			return errors.New("permission denied")
		}
		if tid != 0 {
			set = append(set, tid)
		}
		return nil
	}
	ownThreads = func() []int { return []int{11, 12, 13} }

	d := &Driver{log: slog.Default()}
	d.yield(2)
	if len(set) != 0 || d.niced != 0 {
		t.Fatalf("a thread that cannot be lowered: set %v, niced %d", set, d.niced)
	}
	refuse = -1
	d.yield(2)
	if !slices.Equal(set, []int{11, 13}) || d.niced != yieldNice {
		t.Fatalf("one thread refused: set %v, niced %d", set, d.niced)
	}
}

// The calls themselves, on the test's own threads: every thread of the
// process is listed, and one is given the affinity and the priority it
// has, which the kernel takes from anyone.
func TestTheAgentsOwnThreadsAreListedAndSet(t *testing.T) {
	tids := ownThreads()
	// The first thread of a process has the process's id.
	if !slices.Contains(tids, os.Getpid()) {
		t.Fatalf("the threads listed: %v", tids)
	}
	var have unix.CPUSet
	if err := unix.SchedGetaffinity(0, &have); err != nil {
		t.Fatal(err)
	}
	var cpus []int
	for c := 0; c < 1024; c++ {
		if have.IsSet(c) {
			cpus = append(cpus, c)
		}
	}
	if err := setAffinity(0, cpus); err != nil {
		t.Fatalf("a thread's own affinity: %v", err)
	}
	nice, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The call answers 20 less the nice value (getpriority(2), "C
	// library/kernel differences").
	if err := setPriority(0, 20-nice); err != nil {
		t.Fatalf("a thread's own priority: %v", err)
	}
}
