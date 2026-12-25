// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"slices"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// Where a dataplane's workers go (ADR 0136). Read from the machine at each
// launch and kept nowhere but in that life's record: CPUs, sockets and
// cards given or taken are followed by the next start, with no setting to
// change. A worker on a socket none of the cards is in makes the box slower
// and not faster, whatever it is given to do (osvbng #933: six workers
// beside the card carried more than those and six on the other socket), so
// none is put there while a card's own socket has a CPU to give.

// placeWorkers is the CPUs of the set the workers run on, ascending: want
// of them, or with auto as many as the machine has a use for, and fewer
// where there are not as many. main is the main thread's place in the set.
//
// CPU 0 is never one (workerCPUs). The sockets with cards give theirs in
// turn, so that each card has its share. With auto a core gives one of its
// hyperthreads, and one CPU is left for the agent when nothing else is
// (ADR 0102); a number the operator wrote is the operator's.
func placeWorkers(h hostprep.Host, cpus []int, main, want int, auto bool, pci []string) []int {
	var free []int
	for i, c := range cpus {
		if i != main && c != 0 {
			free = append(free, c)
		}
	}
	node := h.CPUNodes()
	var sockets []int
	for _, addr := range pci {
		if n, ok := h.DeviceNode(addr); ok && !slices.Contains(sockets, n) &&
			slices.ContainsFunc(free, func(c int) bool { on, known := node[c]; return known && on == n }) {
			sockets = append(sockets, n)
		}
	}
	slices.Sort(sockets)
	near := [][]int{free}
	if len(sockets) > 0 {
		near = make([][]int, len(sockets))
		for _, c := range free {
			if n, known := node[c]; known && slices.Contains(sockets, n) {
				at := slices.Index(sockets, n)
				near[at] = append(near[at], c)
			}
		}
	}
	total := 0
	for i := range near {
		if auto {
			// CPU 0's core is the host's whoever has its other thread
			taken := h.WithSiblings([]int{0})
			if main < len(cpus) {
				taken = append(taken, h.WithSiblings(cpus[main:main+1])...)
			}
			near[i] = slices.DeleteFunc(near[i], func(c int) bool {
				if slices.Contains(taken, c) {
					return true
				}
				taken = append(taken, h.WithSiblings([]int{c})...)
				return false
			})
		}
		total += len(near[i])
	}
	if auto {
		want = total
		if total == len(free) && total > 1 {
			want--
		}
	}
	var on []int
	for i := 0; len(on) < min(want, total); i++ {
		for _, cpus := range near {
			if i < len(cpus) && len(on) < want {
				on = append(on, cpus[i])
			}
		}
	}
	slices.Sort(on)
	return on
}

// firstWorkers is where `cpu { relative main-core N workers W }` puts them:
// the first of the set that are neither the main thread's nor CPU 0. A
// launch that asks for these is rendered that way.
func firstWorkers(cpus []int, main, workers int) []int {
	var on []int
	for i, c := range cpus {
		if i != main && c != 0 && len(on) < workers {
			on = append(on, c)
		}
	}
	return on
}

// workersOn is the CPUs a life's workers run on.
func (ls launchSettings) workersOn(cpus []int, main int) []int {
	if on, err := hostprep.ParseCPUs(ls.WorkerCPUs); err == nil && len(on) > 0 {
		return on
	}
	return firstWorkers(cpus, main, int(ls.Workers))
}

// portWorkers is which of the workers, by their place among them, are to
// read a port: those of its device's socket, where other workers are on
// another. nil is all of them: one socket, a device that names none, or
// one whose socket has no worker.
func portWorkers(h hostprep.Host, on []int, pci string) []int {
	socket, ok := h.DeviceNode(pci)
	if !ok {
		return nil
	}
	node := h.CPUNodes()
	var mine []int
	for i, c := range on {
		if n, known := node[c]; known && n == socket {
			mine = append(mine, i)
		}
	}
	if len(mine) == len(on) {
		return nil
	}
	return mine
}
