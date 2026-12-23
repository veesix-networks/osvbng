// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostprep

import (
	"strings"
	"testing"
)

func TestTheReportSaysWhatAHostIsAndWhatToTurnOff(t *testing.T) {
	// A two socket Intel host as a distribution leaves it.
	h := tree(t, map[string]string{
		"/proc/cpuinfo":                                                               "processor\t: 0\nflags\t\t: fpu vme vmx sse\nbogus line\n",
		"/sys/kernel/iommu_groups/0/type":                                             "DMA",
		"/sys/devices/system/cpu/smt/active":                                          "1",
		"/sys/devices/system/node/node0/cpulist":                                      "0-13,28-41",
		"/sys/devices/system/node/node0/meminfo":                                      "Node 0 MemTotal:       98765432 kB\nNode 0 MemFree:        52428800 kB",
		"/sys/devices/system/node/node10/cpulist":                                     "14-27",
		"/sys/devices/system/node/node10/meminfo":                                     "Node 10 MemTotal: 1 kB",
		"/sys/devices/system/node/node2/cpulist":                                      "42-55",
		"/sys/devices/system/node/node2/meminfo":                                      "Node 2 MemFree: 2097152 kB",
		"/sys/kernel/mm/transparent_hugepage/enabled":                                 "always [madvise] never",
		"/sys/kernel/mm/ksm/run":                                                      "1",
		"/proc/sys/kernel/numa_balancing":                                             "1",
		"/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor":                       "performance",
		"/sys/devices/system/node/node2/hugepages/hugepages-1048576kB/free_hugepages": "16",
		"/sys/devices/system/node/node0/hugepages/hugepages-2048kB/free_hugepages":    "2048",
	})
	want := []string{
		"virtualisation: on (Intel VT-x)",
		"IOMMU: on",
		"hyperthreading: on: both threads of a core go to the dataplane together",
		"NUMA node 0: CPUs 0-13,28-41, 50 GB free, 0 free 1G hugepages, 2048 free 2M hugepages",
		"NUMA node 2: CPUs 42-55, 2 GB free, 16 free 1G hugepages, 0 free 2M hugepages",
		"NUMA node 10: CPUs 14-27, 0 GB free, 0 free 1G hugepages, 0 free 2M hugepages",
		"transparent hugepages: madvise: the kernel compacts memory under a dataplane; set never",
		"KSM: on: the kernel scans a guest's memory to merge it; turn it off",
		"NUMA balancing: on: the kernel moves a guest's memory between nodes; set kernel.numa_balancing=0",
		"CPU frequency governor: performance",
	}
	if got := h.Report(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// An AMD host with everything turned off or set, and one node.
	h = tree(t, map[string]string{
		"/proc/cpuinfo": "flags : fpu svm",
		"/sys/kernel/mm/transparent_hugepage/enabled": "always madvise [never]",
		"/sys/kernel/mm/ksm/run":                      "0",
		"/proc/sys/kernel/numa_balancing":             "0",
	})
	want = []string{
		"virtualisation: on (AMD-V)",
		"IOMMU: off: a device passed to a guest or bound to vfio-pci needs it (osvbng host prepare --iommu, and VT-d or AMD-Vi in the firmware)",
		"hyperthreading: off",
		"NUMA: one node",
		"transparent hugepages: never",
		"KSM: off",
		"NUMA balancing: off",
	}
	if got := h.Report(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A host that reads none of it says virtualisation is off.
	if got := tree(t, map[string]string{"/proc/cpuinfo": "processor : 0"}).Report(); got[0] != "virtualisation: off: enable VT-x or AMD-V in the firmware to run a guest" {
		t.Fatalf("got %q", got[0])
	}
}

func TestTheReportCommandAndTheHugepagesOfOneNode(t *testing.T) {
	h := tree(t, eightThreads(map[string]string{"/proc/cpuinfo": "flags : vmx"}))
	out, _, code, _ := host(t, h, "report")
	if code != 0 || !strings.HasPrefix(out, "virtualisation: on (Intel VT-x)\n") {
		t.Fatalf("report %d: %s", code, out)
	}
	node := 1
	got, err := h.Params(Plan{CPUs: "1", HugepageSize: "1G", Hugepages: 16, HugepageNode: &node})
	// A node's pages leave the host's default size alone.
	if err != nil || !strings.Contains(strings.Join(got, " "), " hugepagesz=1G hugepages=1:16") || strings.Contains(strings.Join(got, " "), "default_hugepagesz") {
		t.Fatalf("params %v err %v", got, err)
	}
	out, _, code, _ = host(t, h, "prepare", "--cpus", "1", "--hugepages", "16", "--hugepage-size", "1G", "--hugepage-node", "1", "--print")
	if code != 0 || !strings.Contains(out, "hugepages=1:16") {
		t.Fatalf("prepare --hugepage-node %d: %s", code, out)
	}
	if _, _, code, _ = host(t, h, "prepare", "--cpus", "1", "--hugepage-node", "one"); code != 2 {
		t.Fatalf("a node that is not a number: exit %d", code)
	}
}
