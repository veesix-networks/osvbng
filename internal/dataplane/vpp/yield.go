// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// The agent runs on the core of VPP's main thread (ADR 0050 point 8),
// and with workers that thread is what closes the barrier the workers
// wait at: every API call that changes a session closes it for the
// length of the handler. While the agent kept one call in flight the
// two took turns on the core. With a batch's sessions in flight
// together (ADR 0101) both have work at once, the kernel shares the
// core between them, and a main thread descheduled inside a handler
// leaves the barrier closed for a scheduler slice: 57 to 89 ms in a
// stop of 100,000 subscribers, where the access port's receive ring
// holds about 20 ms of it. The frames lost were DHCPRELEASEs, which are
// sent once, and their sessions stayed (research/up-apply-rate.md, M10).
//
// So the agent runs at the lowest priority while its dataplane has
// workers: the main thread takes the core whenever it has work and the
// agent has what is left, which is most of it, since that thread sleeps
// when it has nothing to do. Without workers there is no barrier and
// the main thread forwards without ever sleeping, so the agent keeps
// its share there.
const yieldNice = 19

// The calls, for a test to stand in for.
var (
	setPriority = func(tid, nice int) error { return unix.Setpriority(unix.PRIO_PROCESS, tid, nice) }
	ownThreads  = func() []int {
		var tids []int
		entries, _ := os.ReadDir("/proc/self/task")
		for _, e := range entries {
			if tid, err := strconv.Atoi(e.Name()); err == nil {
				tids = append(tids, tid)
			}
		}
		return tids
	}
)

// yield sets the agent's priority for a dataplane with this many
// workers. A thread the runtime starts later inherits the priority of
// the thread that starts it, so the threads there are now are enough.
// An agent that may not raise its priority again does not lower it: a
// VPP it launched later would start at the lowered priority
// (startOver), which is the opposite of the point.
func (d *Driver) yield(workers uint32) {
	nice := 0
	if workers > 0 {
		nice = yieldNice
	}
	d.launchMu.Lock()
	was := d.niced
	d.launchMu.Unlock()
	if nice == was {
		return
	}
	if nice > 0 && !canRaisePriority() {
		d.log.Info("the agent keeps its scheduling priority: it may not raise it again (no CAP_SYS_NICE)")
		return
	}
	for _, tid := range ownThreads() {
		if err := setPriority(tid, nice); err != nil {
			d.log.Debug("agent thread priority", "tid", tid, "nice", nice, "err", err)
		}
	}
	d.launchMu.Lock()
	d.niced = nice
	d.launchMu.Unlock()
	d.log.Info("agent scheduling priority", "nice", nice, "dataplane_workers", workers)
}

// canRaisePriority lowers one thread's priority by a step and raises
// it back. A thread that could not be raised is left locked to its
// goroutine, which ends it.
func canRaisePriority() bool {
	ok := make(chan bool)
	go func() {
		runtime.LockOSThread()
		if setPriority(0, 1) != nil {
			runtime.UnlockOSThread()
			ok <- false
			return
		}
		if setPriority(0, 0) != nil {
			ok <- false
			return
		}
		runtime.UnlockOSThread()
		ok <- true
	}()
	return <-ok
}
