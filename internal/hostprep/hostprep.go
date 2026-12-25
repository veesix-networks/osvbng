// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hostprep is what a user plane needs of the kernel under it,
// as one list of conditions with two readers (ADR 0113,
// context/research/host-preparation.md, ledger HOST): Params is what a
// host is booted with to meet them, and Check is which of them the
// running kernel does not meet. `osvbng host prepare`, `osvbng
// install` and the user plane at its start all go through here, so
// what is written and what is looked for cannot drift (HOST-14).
//
// The conditions exist because a worker polls and never sleeps: held
// off its CPU for a few milliseconds it is away for longer than a
// receive queue lasts, and the NIC drops what arrives. A kernel that
// was only told to keep programs off those CPUs (isolcpus) still runs
// its own periodic work there; context/design/load.md has the
// measurements.
package hostprep

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ParseCPUs reads a kernel CPU list ("2-5", "2,3,8-11") into its CPUs
// in rising order, each once. The empty list is no CPU.
func ParseCPUs(list string) ([]int, error) {
	list = strings.TrimSpace(list)
	if list == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	for _, part := range strings.Split(list, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil, fmt.Errorf("%q is not a CPU list like 2-5 or 2,3,8-11", list)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				return nil, fmt.Errorf("%q is not a CPU list like 2-5 or 2,3,8-11", list)
			}
		}
		if b < a {
			return nil, fmt.Errorf("%q runs backwards", part)
		}
		for c := a; c <= b; c++ {
			seen[c] = true
		}
	}
	out := make([]int, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Ints(out)
	return out, nil
}

// FormatCPUs is the shortest kernel list of the CPUs given.
func FormatCPUs(cpus []int) string {
	cpus = append([]int(nil), cpus...)
	sort.Ints(cpus)
	var parts []string
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] <= cpus[j]+1 {
			j++
		}
		if cpus[j] == cpus[i] {
			parts = append(parts, strconv.Itoa(cpus[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", cpus[i], cpus[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

// Host is a kernel read through its /proc and /sys; Root is "" on the
// host itself and a tree of files in a test.
type Host struct {
	Root string
}

func (h Host) read(path string) string {
	b, _ := os.ReadFile(filepath.Join(h.Root, path))
	return strings.TrimSpace(string(b))
}

func (h Host) cpus(path string) []int {
	c, _ := ParseCPUs(h.read(path))
	return c
}

// WithSiblings is the CPUs given and the hyperthreads that share a
// core with one of them (HOST-6). A sibling left to the host runs the
// host's work on a worker's core; kept idle it costs nothing that
// could be measured.
func (h Host) WithSiblings(cpus []int) []int {
	seen := map[int]bool{}
	for _, c := range cpus {
		seen[c] = true
		for _, s := range h.cpus(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", c)) {
			seen[s] = true
		}
	}
	out := make([]int, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Ints(out)
	return out
}

// Plan is what the operator decided: the CPUs the user plane runs on
// (VPP's main thread, its workers, the agent) and the hugepages its
// buffers and DPDK take. IOMMU is set for a port on vfio-pci.
type Plan struct {
	CPUs         string
	HugepageSize string // "2M" or "1G"; empty with no hugepages
	Hugepages    int
	// HugepageNode, when set, is the NUMA node the hugepages are
	// reserved on: a guest's memory is taken from the node its NICs
	// are on, and pages the kernel shared out over every node leave
	// that one short (osvbng #890). Nil leaves the sharing to the
	// kernel.
	HugepageNode *int
	IOMMU        bool
}

// Isolated is the CPU list the plan keeps from the kernel: the plan's
// CPUs with their siblings, less the boot CPU (HOST-2), which keeps
// the time for the others, is never adaptive-tick and so leaves the
// host the one CPU it needs for itself.
func (h Host) Isolated(p Plan) ([]int, error) {
	cpus, err := ParseCPUs(p.CPUs)
	if err != nil {
		return nil, err
	}
	if len(cpus) == 0 {
		return nil, fmt.Errorf("no CPU was named for the user plane")
	}
	// CPU 0 is never in the list: the kernel keeps its own time there
	// and forces it out of nohz_full itself. A plan may still name it,
	// as a host of two CPUs must: it is then VPP's main thread's, the
	// first of the list, which forwards nothing. A worker that lands
	// there, or beside it on the same core, is what Check reports.
	iso := h.WithSiblings(cpus)
	if iso[0] == 0 {
		iso = iso[1:]
	}
	if len(iso) == 0 {
		return nil, fmt.Errorf("CPU 0 alone cannot be isolated: the kernel keeps its own time there; name the CPUs the workers poll on as well")
	}
	return iso, nil
}

// Params is the kernel command line the plan asks for, in the order
// it is written.
//
// isolcpus keeps the scheduler's tasks off the CPUs and not the
// kernel's own work: a polling worker never idles, so the timers of
// the idle CPUs expire on its CPU and their work runs there (4 ms at
// a time on Debian 13's 6.12, context/design/load.md). nohz_full
// stops the tick on a CPU with one task and takes that work with it;
// rcu_nocbs is implied by it and written for a kernel built without
// CONFIG_NO_HZ_FULL (HOST-1 to HOST-3).
func (h Host) Params(p Plan) ([]string, error) {
	iso, err := h.Isolated(p)
	if err != nil {
		return nil, err
	}
	list := FormatCPUs(iso)
	// managed_irq keeps the interrupts the kernel places itself (a
	// storage queue a CPU) off the CPUs where it can; domain is what
	// isolcpus means with no flag, named because a flag is given.
	out := []string{"isolcpus=managed_irq,domain," + list, "nohz_full=" + list, "rcu_nocbs=" + list}
	// HOST-4: every other device interrupt starts on the host's CPUs.
	// Measured on a prepared lab node at 30 Gb/s each way: 27,000
	// interrupts in 100 seconds on eight workers' CPUs and a longest
	// delay through the box of 4 ms; with them moved, 2,400 and 1 ms
	// (context research/host-preparation.md, "Measured").
	if house := h.housekeeping(iso); len(house) > 0 {
		out = append(out, "irqaffinity="+FormatCPUs(house))
	}
	if p.Hugepages > 0 {
		// The kernel takes a node's count as <node>:<count>
		// (Documentation/admin-guide/kernel-parameters.txt, hugepages=).
		//
		// A node's pages are a guest's, and libvirt names their size
		// to it, so the host's default size is left as it is: made
		// 1G, a vm.nr_hugepages the host already set for 2M pages
		// asks for that many gigabytes, and a lab node with 4096 of
		// them reserved 181 GB at its next boot (osvbng #890).
		if p.HugepageNode != nil {
			out = append(out, "hugepagesz="+p.HugepageSize, fmt.Sprintf("hugepages=%d:%d", *p.HugepageNode, p.Hugepages))
		} else {
			out = append(out, "default_hugepagesz="+p.HugepageSize, "hugepagesz="+p.HugepageSize, fmt.Sprintf("hugepages=%d", p.Hugepages))
		}
	}
	if p.IOMMU {
		// Passthrough, so the host's own drivers keep their speed;
		// intel_iommu is ignored where the IOMMU is AMD's, which is on
		// by default.
		out = append(out, "intel_iommu=on", "iommu=pt")
	}
	return out, nil
}

// Booted reports which of the parameters the running kernel was not
// started with: a host whose list is not empty needs a reboot.
func (h Host) Booted(params []string) (missing []string) {
	have := map[string]bool{}
	for _, f := range strings.Fields(h.read("/proc/cmdline")) {
		have[f] = true
	}
	for _, p := range params {
		if !have[p] {
			missing = append(missing, p)
		}
	}
	return missing
}

// Finding is one condition the running kernel does not meet for the
// CPUs asked about. Code is stable and is what a status carries;
// Detail is for a person.
type Finding struct {
	Code   string
	Detail string
}

// The findings' codes.
const (
	NotIsolated = "cpus-not-isolated"
	Ticking     = "cpus-not-adaptive-tick"
	RCUOnCPU    = "rcu-callbacks-on-cpus"
	SiblingBusy = "siblings-not-isolated"
	Interrupted = "interrupts-on-cpus"
	// RDMAKeepsPort is a ConnectX port whose card keeps UDP port 4791 (the
	// VPP driver's finding, osvbng #939).
	RDMAKeepsPort = "rdma-keeps-udp-4791"
	// FewerNATSessions is a CGNAT pool made for fewer sessions than its
	// max-sessions, for want of memory (the VPP driver's, ADR 0139).
	FewerNATSessions = "fewer-nat-sessions-than-configured"
	// SocketsApart is Sockets' and no part of a host's preparation: the
	// CPUs a user plane was given and the slots its cards are in.
	SocketsApart = "workers-and-ports-on-other-sockets"
	// FewerWorkers is said by the user plane that has them (ADR 0136).
	FewerWorkers = "fewer-workers-than-configured"
)

// CPUNodes is the NUMA node, the CPU socket on most machines, of each CPU.
// Empty where the kernel does not say.
func (h Host) CPUNodes() map[int]int {
	out := map[int]int{}
	for _, n := range h.cpus("/sys/devices/system/node/online") {
		for _, c := range h.cpus(fmt.Sprintf("/sys/devices/system/node/node%d/cpulist", n)) {
			out[c] = n
		}
	}
	return out
}

// DeviceNode is the NUMA node a PCI device is on, false where it names
// none: a machine with one, or a guest that is not told.
func (h Host) DeviceNode(pci string) (int, bool) {
	n, err := strconv.Atoi(h.read("/sys/bus/pci/devices/" + pci + "/numa_node"))
	return n, err == nil && n >= 0
}

// Sockets reports the workers whose NUMA node none of the ports' devices
// is on, and the devices whose node has no worker. A packet of either is
// read across the link between the sockets, and a subscriber's limit,
// shaper and CGNAT are always worked on their port's (osvbng #933). Nothing
// is said of a device that names no node, a kernel interface with none
// behind it among them, nor where no device names one.
func (h Host) Sockets(cpus []int, pci []string) []Finding {
	ports := map[int][]string{}
	for _, addr := range pci {
		if n, ok := h.DeviceNode(addr); ok {
			ports[n] = append(ports[n], addr)
		}
	}
	if len(cpus) == 0 || len(ports) == 0 {
		return nil
	}
	workers, node := map[int][]int{}, h.CPUNodes()
	for _, c := range cpus {
		if n, ok := node[c]; ok {
			workers[n] = append(workers[n], c)
		}
	}
	var out []Finding
	for _, n := range slices.Sorted(maps.Keys(workers)) {
		if ports[n] == nil {
			out = append(out, Finding{SocketsApart, fmt.Sprintf("the workers on CPUs %s are on NUMA node %d and no port is: every packet they take crosses between the sockets", FormatCPUs(workers[n]), n)})
		}
	}
	for _, n := range slices.Sorted(maps.Keys(ports)) {
		if workers[n] == nil {
			out = append(out, Finding{SocketsApart, fmt.Sprintf("no worker is on NUMA node %d, which %s is on: every packet of it crosses between the sockets", n, strings.Join(ports[n], ", "))})
		}
	}
	return out
}

// Check reads the running kernel for the CPUs a user plane polls on
// and returns what it does not meet (HOST-13), nothing on a prepared
// host. It changes nothing and never fails: a file it cannot read is
// a condition it cannot confirm, which is a finding.
func (h Host) Check(cpus []int) []Finding {
	if len(cpus) == 0 {
		return nil
	}
	var out []Finding
	lacks := func(set []int, of []int) []int {
		in := map[int]bool{}
		for _, c := range set {
			in[c] = true
		}
		var miss []int
		for _, c := range of {
			if !in[c] {
				miss = append(miss, c)
			}
		}
		return miss
	}
	isolated := h.cpus("/sys/devices/system/cpu/isolated")
	if miss := lacks(isolated, cpus); len(miss) > 0 {
		out = append(out, Finding{NotIsolated, fmt.Sprintf("CPUs %s are not isolated (isolcpus): the host's programs run beside the dataplane", FormatCPUs(miss))})
	}
	nohz := h.cpus("/sys/devices/system/cpu/nohz_full")
	if miss := lacks(nohz, cpus); len(miss) > 0 {
		out = append(out, Finding{Ticking, fmt.Sprintf("CPUs %s are not adaptive-tick (nohz_full): the kernel's periodic work runs on them and holds a worker off for milliseconds", FormatCPUs(miss))})
	}
	// A CPU in nohz_full has its callbacks offloaded whatever
	// rcu_nocbs says (kernel-parameters, nohz_full).
	offloaded := nohz
	for _, f := range strings.Fields(h.read("/proc/cmdline")) {
		if v, ok := strings.CutPrefix(f, "rcu_nocbs="); ok {
			c, _ := ParseCPUs(v)
			offloaded = append(append([]int(nil), offloaded...), c...)
		}
	}
	if miss := lacks(offloaded, cpus); len(miss) > 0 {
		out = append(out, Finding{RCUOnCPU, fmt.Sprintf("CPUs %s run their own RCU callbacks (rcu_nocbs)", FormatCPUs(miss))})
	}
	if miss := lacks(append(append([]int(nil), isolated...), cpus...), h.WithSiblings(cpus)); len(miss) > 0 {
		out = append(out, Finding{SiblingBusy, fmt.Sprintf("CPUs %s share a core with the dataplane's and are the host's to use: isolate them with it", FormatCPUs(miss))})
	}
	if on := h.interruptible(cpus); len(on) > 0 {
		out = append(out, Finding{Interrupted, fmt.Sprintf("device interrupts are placed on CPUs %s by default (irqaffinity): each one takes a worker from its queue", FormatCPUs(on))})
	}
	return out
}

// housekeeping is the CPUs left to the host: those present less the
// isolated. Empty where the kernel does not say what is present.
func (h Host) housekeeping(isolated []int) []int {
	iso := map[int]bool{}
	for _, c := range isolated {
		iso[c] = true
	}
	var out []int
	for _, c := range h.cpus("/sys/devices/system/cpu/present") {
		if !iso[c] {
			out = append(out, c)
		}
	}
	return out
}

// interruptible is which of the CPUs given a device interrupt is
// placed on by default: the kernel's default affinity
// (/proc/irq/default_smp_affinity, which irqaffinity= sets at boot),
// a hexadecimal mask in comma-separated words of 32 bits, the highest
// first. It is the default that is read and not each interrupt: some
// are bound to a CPU by what they are (an IOMMU's fault interrupt a
// unit) and never fire, and where the rest go changes as devices come
// and go. A kernel that does not say is not a finding.
func (h Host) interruptible(cpus []int) []int {
	words := strings.Split(h.read("/proc/irq/default_smp_affinity"), ",")
	if len(words) == 1 && words[0] == "" {
		return nil
	}
	var out []int
	for _, c := range cpus {
		i := len(words) - 1 - c/32
		if i < 0 {
			continue
		}
		w, err := strconv.ParseUint(words[i], 16, 32)
		if err == nil && w&(1<<(c%32)) != 0 {
			out = append(out, c)
		}
	}
	return out
}
