// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// Where the agent runs follows the dataplane it drives (ADR 0102).
//
// The entrypoint starts it on the core of VPP's main thread (ADR 0050
// point 8), so it is never on a core a worker polls. Once the VPP of
// this life exists the driver knows which CPUs of the set that VPP
// takes, the main thread's and one a worker, and moves the agent to
// the ones left over. On a CPU of its own the dataplane held a wave of
// 50,000 subscribers within 2 s of the control plane's answer; on the
// main thread's core it was 8 to 22 s behind, the agent's appliers
// waiting for a core the main thread also wants
// (research/agent-core.md).
//
// A set with no CPU to spare leaves the agent on the main core, and
// there, with workers, the main thread is what closes the barrier the
// workers wait at: every API call that changes a session closes it for
// the length of the handler. With a batch's sessions in flight
// together (ADR 0101) both have work at once, the kernel shares the
// core between them, and a main thread descheduled inside a handler
// leaves the barrier closed for a scheduler slice: 57 to 89 ms in a
// stop of 100,000 subscribers, where the access port's receive ring
// holds about 20 ms of it. The frames lost were DHCPRELEASEs, which are
// sent once, and their sessions stayed (research/up-apply-rate.md, M10).
//
// So an agent that shares the main core runs at the lowest priority
// while its dataplane has workers: the main thread takes the core
// whenever it has work and the agent has what is left, which is most
// of it, since that thread sleeps when it has nothing to do. Without
// workers there is no barrier and the main thread forwards without
// ever sleeping, so the agent keeps its share there.
const yieldNice = 19

// The calls, for a test to stand in for.
var (
	setPriority = func(tid, nice int) error { return unix.Setpriority(unix.PRIO_PROCESS, tid, nice) }
	setAffinity = func(tid int, cpus []int) error {
		var set unix.CPUSet
		for _, c := range cpus {
			set.Set(c)
		}
		return unix.SchedSetaffinity(tid, &set)
	}
	ownThreads = func() []int {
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

// spareCPUs is the CPUs of the set that a VPP with this many workers
// leaves alone, ascending. VPP's `cpu { relative main-core N workers W
// }` puts the main thread on the set's Nth CPU and the workers on the
// first W of the others in ascending order, never on CPU 0
// (workerCPUs; src/vlib/threads.c vlib_thread_init, each worker on
// clib_bitmap_first_set of the available CPUs with CPU 0 held out), so
// what is spare is every CPU after those, and CPU 0 when it is in the
// set and not the main thread's.
func spareCPUs(cpus []int, mainCore int, workers uint32) []int {
	var spare []int
	left := int(workers)
	for i, c := range cpus {
		switch {
		case i == mainCore:
		case c != 0 && left > 0:
			left--
		default:
			spare = append(spare, c)
		}
	}
	return spare
}

// place moves every thread of the agent to the CPUs VPP leaves spare
// and reports whether the agent now has CPUs of its own. With none
// spare it goes back to the main core, where an earlier dataplane of
// this agent life with fewer workers may have let it leave. Only a
// configured set is acted on: without one VPP launched over the
// agent's own affinity and there is nothing to tell apart. A thread
// the runtime starts later inherits the affinity of the thread that
// starts it, and a launch forks from a thread widened to the whole set
// (startOver), whatever the agent's own.
func (d *Driver) place(workers uint32) bool {
	lc := d.cfg.Launch
	if len(lc.CPUs) == 0 || lc.MainCore < 0 || lc.MainCore >= len(lc.CPUs) {
		return false
	}
	spare := spareCPUs(lc.CPUs, lc.MainCore, workers)
	to := spare
	if len(to) == 0 {
		to = []int{lc.CPUs[lc.MainCore]}
	}
	list := formatCPUList(to)
	d.launchMu.Lock()
	was := d.placed
	d.launchMu.Unlock()
	if len(spare) == 0 && was == "" {
		// Never moved: it is where the entrypoint put it.
		return false
	}
	if list != was {
		for _, tid := range ownThreads() {
			err := setAffinity(tid, to)
			if errors.Is(err, unix.ESRCH) {
				continue // a thread that ended since it was listed
			}
			if err != nil {
				// A CPU outside the container's cpuset: the agent
				// stays where it is and yields as an agent on the main
				// core does.
				d.log.Warn("agent cpus not taken, the agent shares the main core", "cpus", list, "tid", tid, "err", err)
				return false
			}
		}
		d.launchMu.Lock()
		d.placed = list
		d.launchMu.Unlock()
		d.log.Info("agent cpus", "cpus", list, "own", len(spare) > 0, "dataplane_workers", workers)
	}
	return len(spare) > 0
}

// yield places the agent and sets its priority for a dataplane with
// this many workers: the lowest while it shares the main core with a
// main thread that has workers, the default otherwise. A thread the
// runtime starts later inherits the priority of the thread that starts
// it, so the threads there are now are enough. An agent that may not
// raise its priority again does not lower it: a VPP it launched later
// would start at the lowered priority (startOver), which is the
// opposite of the point.
func (d *Driver) yield(workers uint32) {
	own := d.place(workers)
	nice := 0
	if workers > 0 && !own {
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
