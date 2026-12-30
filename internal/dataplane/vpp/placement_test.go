// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// machine is a kernel's word on a machine: its sockets' CPUs, its cards'
// sockets, and which CPUs are one core.
func machine(t *testing.T, sockets []string, cards map[string]int, cores [][2]int) hostprep.Host {
	t.Helper()
	root := t.TempDir()
	write := func(path, content string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if len(sockets) > 0 {
		write("/sys/devices/system/node/online", fmt.Sprintf("0-%d", len(sockets)-1))
	}
	for n, cpus := range sockets {
		write(fmt.Sprintf("/sys/devices/system/node/node%d/cpulist", n), cpus)
	}
	for card, n := range cards {
		write("/sys/bus/pci/devices/"+card+"/numa_node", fmt.Sprint(n))
	}
	for _, c := range cores {
		for _, cpu := range c {
			write(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpu), fmt.Sprintf("%d,%d", c[0], c[1]))
		}
	}
	return hostprep.Host{Root: root}
}

func span(from, to int) (out []int) {
	for c := from; c <= to; c++ {
		out = append(out, c)
	}
	return out
}

// PLACE-1 to PLACE-5 (ADR 0136): the workers are on the sockets the cards
// are in, each in its turn, and never more than there are CPUs for.
func TestWorkersArePlacedBesideTheCards(t *testing.T) {
	two := []string{"0-13", "14-27"}
	threads := [][2]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}}
	for _, c := range []struct {
		name    string
		sockets []string
		cards   map[string]int
		cores   [][2]int
		cpus    []int
		want    int
		auto    bool
		on      []int
	}{
		{"one socket", two[:1], map[string]int{"a": 0}, nil, span(1, 13), 8, false, span(2, 9)},
		{"both sockets' CPUs, the card in the first", two, map[string]int{"a": 0}, nil, span(1, 27), 20, false, span(2, 13)},
		{"the main thread in the first socket, the card in the second", two, map[string]int{"a": 1}, nil, span(1, 27), 4, false, span(14, 17)},
		{"a card in each", two, map[string]int{"a": 0, "b": 1}, nil, span(1, 27), 6, false, []int{2, 3, 4, 14, 15, 16}},
		{"a card in each and one socket short", two, map[string]int{"a": 0, "b": 1}, nil, append([]int{1, 2}, span(14, 19)...), 6, false, append([]int{2}, span(14, 18)...)},
		{"no CPU beside the card", two, map[string]int{"a": 1}, nil, span(1, 6), 4, false, span(2, 5)},
		{"a guest that is not told", two[:1], map[string]int{"a": -1}, nil, span(0, 3), 2, false, []int{1, 2}},
		{"no card of its own", two, nil, nil, span(1, 27), 14, false, span(2, 15)},
		{"a kernel that says nothing", nil, map[string]int{"a": 0}, nil, span(1, 4), 2, false, []int{2, 3}},
		{"fewer CPUs than asked", two[:1], map[string]int{"a": 0}, nil, span(1, 3), 8, false, []int{2, 3}},
		{"one CPU", two[:1], map[string]int{"a": 0}, nil, []int{1}, 8, false, nil},
		{"auto, one left for the agent", two[:1], map[string]int{"a": 0}, nil, span(1, 13), 0, true, span(2, 12)},
		{"auto, the agent on the other socket", two, map[string]int{"a": 0}, nil, span(1, 27), 0, true, span(2, 13)},
		{"auto, more CPUs given", two[:1], map[string]int{"a": 0}, nil, span(1, 7), 0, true, span(2, 6)},
		{"auto, a core gives one", []string{"0-7"}, map[string]int{"a": 0}, threads, span(1, 7), 0, true, []int{2, 3}},
		{"auto, two CPUs", two[:1], map[string]int{"a": 0}, nil, []int{1, 2}, 0, true, []int{2}},
		{"auto, one CPU", two[:1], map[string]int{"a": 0}, nil, []int{1}, 0, true, nil},
	} {
		var pci []string
		for card := range c.cards {
			pci = append(pci, card)
		}
		h := machine(t, c.sockets, c.cards, c.cores)
		if got := placeWorkers(h, c.cpus, 0, c.want, c.auto, pci); !slices.Equal(got, c.on) {
			t.Errorf("%s: %v, want %v", c.name, got, c.on)
		}
	}
}

// PLACE-6: what VPP is started with. The workers that are not the set's
// first are named, and with a card in each socket each card's queues are its
// own socket's workers'; anything else is rendered as it was.
func TestStartupConfKeepsAPortToItsSocket(t *testing.T) {
	saved := hostKernel
	t.Cleanup(func() { hostKernel = saved })
	render := func(cards map[string]int, e *upv1.DataplaneLaunch) (launchSettings, string) {
		hostKernel = machine(t, []string{"0-13", "14-27"}, cards, nil)
		lc := defaultLaunchConfig()
		lc.CPUs = span(1, 27)
		lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:12:00.0", Kernel: mlx5KernelDriver}, {Role: "core0", PCI: "0000:37:00.0"}}
		s := lc.settings(e)
		return s, renderStartupConf(lc, s, "/punt", "/events")
	}
	has := func(conf string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(conf, w) {
				t.Errorf("no %q in\n%s", w, conf)
			}
		}
	}
	near := map[string]int{"0000:12:00.0": 0, "0000:37:00.0": 0}
	s, conf := render(near, &upv1.DataplaneLaunch{Workers: 8})
	has(conf, "cpu { relative main-core 0 workers 8 }", "dev 0000:37:00.0 { name core0 num-rx-queues 8 }")
	if s.WorkerCPUs != "" || s.Asked != 0 {
		t.Errorf("a machine that needs no placement: %+v", s)
	}
	s, conf = render(near, &upv1.DataplaneLaunch{Workers: 20})
	has(conf, "cpu { relative main-core 0 workers 12 }", "num-rx-queues 12 num-rx-desc")
	if s.Workers != 12 || s.Asked != 20 {
		t.Errorf("twenty workers with twelve CPUs beside the cards: %+v", s)
	}
	s, conf = render(map[string]int{"0000:12:00.0": 0, "0000:37:00.0": 1}, &upv1.DataplaneLaunch{Workers: 6})
	has(conf, "cpu { main-core 1 corelist-workers 2-4,14-16 }",
		fmt.Sprintf("dev 0000:12:00.0 { name access0 num-rx-queues 3 num-rx-desc %d workers 0-2 }", mlx5RxDesc),
		"dev 0000:37:00.0 { name core0 num-rx-queues 3 workers 3-5 }")
	if s.WorkerCPUs != "2-4,14-16" {
		t.Errorf("workers on %q", s.WorkerCPUs)
	}
	s, _ = render(near, &upv1.DataplaneLaunch{WorkersAuto: true})
	if s.Workers != 12 || s.Asked != 0 {
		t.Errorf("auto: %+v", s)
	}
}

// ADR 0137: a node may say what an unset `workers` is there; what the
// operator gives is the operator's, zero included.
func TestANodeCountsTheWorkersNobodyGave(t *testing.T) {
	saved := hostKernel
	t.Cleanup(func() { hostKernel = saved })
	hostKernel = machine(t, []string{"0-13"}, map[string]int{"0000:12:00.0": 0}, nil)
	lc := defaultLaunchConfig()
	lc.CPUs = span(1, 13)
	for _, c := range []struct {
		node bool
		e    *upv1.DataplaneLaunch
		want uint32
	}{
		{false, nil, 0},
		{true, nil, 11},
		{true, &upv1.DataplaneLaunch{PacketBuffers: 65536}, 11},
		{true, &upv1.DataplaneLaunch{WorkersGiven: true}, 0},
		{true, &upv1.DataplaneLaunch{Workers: 4, WorkersGiven: true}, 4},
		{true, &upv1.DataplaneLaunch{Workers: 4}, 4},
		{false, &upv1.DataplaneLaunch{WorkersAuto: true, WorkersGiven: true}, 11},
	} {
		lc.AutoWorkers = c.node
		if s := lc.settings(c.e); s.Workers != c.want || s.Asked != 0 {
			t.Errorf("node %v, %v: %+v, want %d workers", c.node, c.e, s, c.want)
		}
	}
}

// PLACE-3, PLACE-4: more CPUs with no more hugepages is as many workers as
// have packet buffers, and is said; buffers the operator counted are not
// counted again.
func TestWorkersStopAtTheMemory(t *testing.T) {
	saved := hostKernel
	t.Cleanup(func() { hostKernel = saved })
	hostKernel = machine(t, []string{"0-13"}, map[string]int{"0000:12:00.0": 0}, nil)
	lc := defaultLaunchConfig()
	lc.CPUs = span(1, 13)
	lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:12:00.0", Kernel: mlx5KernelDriver}}
	lc.HugepageSize, lc.Hugepages = 2<<20, 256<<20
	s := lc.settings(&upv1.DataplaneLaunch{WorkersAuto: true})
	if s.Workers == 0 || s.Workers >= 11 || s.Asked != 11 || lc.checkLaunch(s) != nil {
		t.Fatalf("eleven CPUs and 256 MB: %+v (%v)", s, lc.checkLaunch(s))
	}
	more := s
	more.Workers++
	more.PacketBuffers += rxRingBuffers(lc.DPDK, launchSettings{Workers: 1}) + txDesc
	if lc.checkLaunch(more) == nil {
		t.Errorf("one more worker fits: %+v", more)
	}
	if n := lc.settings(&upv1.DataplaneLaunch{Workers: 20}); n.Workers != s.Workers || n.Asked != 20 {
		t.Errorf("twenty asked for: %+v", n)
	}
	if err := lc.checkLaunch(lc.settings(&upv1.DataplaneLaunch{Workers: 4, PacketBuffers: 1 << 20})); err == nil {
		t.Error("a million packet buffers in 256 MB were taken")
	}
	lc.Hugepages = 4 << 30
	if s := lc.settings(&upv1.DataplaneLaunch{WorkersAuto: true}); s.Workers != 11 || s.Asked != 0 {
		t.Errorf("with 4 GB: %+v", s)
	}
}
