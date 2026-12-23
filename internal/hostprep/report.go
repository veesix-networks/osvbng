// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostprep

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Report is what a host is, a line a fact, for an operator to read
// before a user plane or a guest is put on it and for the host's setup
// script to print first (deploy/host, osvbng #890). It reads the kernel
// and changes nothing. A line that names something to do says so after
// a colon; the rest are for choosing by.
func (h Host) Report() []string {
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }

	flags := " " + strings.Join(strings.Fields(h.cpuFlags()), " ") + " "
	switch {
	case strings.Contains(flags, " vmx "):
		add("virtualisation: on (Intel VT-x)")
	case strings.Contains(flags, " svm "):
		add("virtualisation: on (AMD-V)")
	default:
		add("virtualisation: off: enable VT-x or AMD-V in the firmware to run a guest")
	}
	if groups, _ := os.ReadDir(filepath.Join(h.Root, "/sys/kernel/iommu_groups")); len(groups) > 0 {
		add("IOMMU: on")
	} else {
		add("IOMMU: off: a device passed to a guest or bound to vfio-pci needs it (osvbng host prepare --iommu, and VT-d or AMD-Vi in the firmware)")
	}
	// A core's second thread runs beside a polling worker and takes
	// from it, so prepare isolates the two together; on is not wrong.
	if h.read("/sys/devices/system/cpu/smt/active") == "1" {
		add("hyperthreading: on: both threads of a core go to the dataplane together")
	} else {
		add("hyperthreading: off")
	}

	nodes, _ := filepath.Glob(filepath.Join(h.Root, "/sys/devices/system/node/node[0-9]*"))
	sort.Slice(nodes, func(i, j int) bool { return nodeNumber(nodes[i]) < nodeNumber(nodes[j]) })
	for _, dir := range nodes {
		rel := strings.TrimPrefix(dir, h.Root)
		add("NUMA node %d: CPUs %s, %d GB free, %s free 1G hugepages, %s free 2M hugepages",
			nodeNumber(dir), h.read(rel+"/cpulist"), h.nodeFreeGB(rel),
			orZero(h.read(rel+"/hugepages/hugepages-1048576kB/free_hugepages")),
			orZero(h.read(rel+"/hugepages/hugepages-2048kB/free_hugepages")))
	}
	if len(nodes) == 0 {
		add("NUMA: one node")
	}

	// What stalls a polling worker or a guest from inside the kernel's
	// memory management: each is the host's to turn off.
	if thp := bracketed.FindStringSubmatch(h.read("/sys/kernel/mm/transparent_hugepage/enabled")); thp != nil && thp[1] != "never" {
		add("transparent hugepages: %s: the kernel compacts memory under a dataplane; set never", thp[1])
	} else {
		add("transparent hugepages: never")
	}
	if h.read("/sys/kernel/mm/ksm/run") == "1" {
		add("KSM: on: the kernel scans a guest's memory to merge it; turn it off")
	} else {
		add("KSM: off")
	}
	if b := h.read("/proc/sys/kernel/numa_balancing"); b != "" && b != "0" {
		add("NUMA balancing: on: the kernel moves a guest's memory between nodes; set kernel.numa_balancing=0")
	} else {
		add("NUMA balancing: off")
	}
	if governor := h.read("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"); governor != "" {
		add("CPU frequency governor: %s", governor)
	}
	return out
}

var bracketed = regexp.MustCompile(`\[(\w+)\]`)

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func nodeNumber(dir string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(dir), "node"))
	return n
}

// cpuFlags is the first CPU's flags line of /proc/cpuinfo.
func (h Host) cpuFlags() string {
	for _, line := range strings.Split(h.read("/proc/cpuinfo"), "\n") {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "flags" {
			return value
		}
	}
	return ""
}

// nodeFreeGB is a node's free memory, from its meminfo's MemFree line
// ("Node 0 MemFree: 1234 kB").
func (h Host) nodeFreeGB(rel string) int {
	for _, line := range strings.Split(h.read(rel+"/meminfo"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[2] == "MemFree:" {
			kb, _ := strconv.Atoi(fields[3])
			return kb / 1048576
		}
	}
	return 0
}
