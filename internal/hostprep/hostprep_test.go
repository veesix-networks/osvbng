// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostprep

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// tree writes files under a temporary root and returns the Host that
// reads it.
func tree(t *testing.T, files map[string]string) Host {
	t.Helper()
	root := t.TempDir()
	for path, content := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Host{Root: root}
}

// eightThreads is four cores of two threads, numbered as Intel does:
// CPU n and CPU n+4 share a core.
func eightThreads(more map[string]string) map[string]string {
	files := map[string]string{"/sys/devices/system/cpu/present": "0-7"}
	for c := 0; c < 4; c++ {
		pair := string(rune('0'+c)) + "," + string(rune('0'+c+4))
		files["/sys/devices/system/cpu/cpu"+string(rune('0'+c))+"/topology/thread_siblings_list"] = pair
		files["/sys/devices/system/cpu/cpu"+string(rune('0'+c+4))+"/topology/thread_siblings_list"] = pair
	}
	for k, v := range more {
		files[k] = v
	}
	return files
}

func TestCPUListsParseAndPrint(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []int
		out  string
	}{
		{"2-5", []int{2, 3, 4, 5}, "2-5"},
		{"2,3,8-11", []int{2, 3, 8, 9, 10, 11}, "2-3,8-11"},
		{"7,1, 3", []int{1, 3, 7}, "1,3,7"},
		{"4,4,4-5", []int{4, 5}, "4-5"},
		{"", nil, ""},
	} {
		got, err := ParseCPUs(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseCPUs(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
		if out := FormatCPUs(got); out != c.out {
			t.Errorf("FormatCPUs(%v) = %q, want %q", got, out, c.out)
		}
	}
	for _, bad := range []string{"a", "1-", "5-2", "-3", "1,,2"} {
		if _, err := ParseCPUs(bad); err == nil {
			t.Errorf("ParseCPUs(%q) was accepted", bad)
		}
	}
}

// HOST-1 to HOST-3 and HOST-6: the three parameters name the plan's
// CPUs and the hyperthreads beside them, then the hugepages and, for a
// port on vfio-pci, the IOMMU.
func TestParamsIsolateThePlansCPUsWithTheirSiblings(t *testing.T) {
	h := tree(t, eightThreads(nil))
	got, err := h.Params(Plan{CPUs: "1-2", HugepageSize: "2M", Hugepages: 1024, IOMMU: true})
	if err != nil {
		t.Fatal(err)
	}
	want := "isolcpus=managed_irq,domain,1-2,5-6 nohz_full=1-2,5-6 rcu_nocbs=1-2,5-6 irqaffinity=0,3-4,7 default_hugepagesz=2M hugepagesz=2M hugepages=1024 intel_iommu=on iommu=pt"
	if strings.Join(got, " ") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(got, " "), want)
	}
	// No hugepages and no vfio port: the CPUs alone.
	got, _ = h.Params(Plan{CPUs: "3"})
	if strings.Join(got, " ") != "isolcpus=managed_irq,domain,3,7 nohz_full=3,7 rcu_nocbs=3,7 irqaffinity=0-2,4-6" {
		t.Fatalf("got %v", got)
	}
}

// HOST-2: the boot CPU is never isolated, named or as the sibling of
// a CPU named, and a plan of nothing else is refused.
func TestCPUZeroIsNeverIsolated(t *testing.T) {
	h := tree(t, eightThreads(nil))
	got, err := h.Params(Plan{CPUs: "0-1"})
	if err != nil || got[0] != "isolcpus=managed_irq,domain,1,4-5" || got[1] != "nohz_full=1,4-5" || got[3] != "irqaffinity=0,2-3,6-7" {
		t.Fatalf("got %v, %v", got, err)
	}
	got, err = h.Params(Plan{CPUs: "1-7"})
	if err != nil || got[0] != "isolcpus=managed_irq,domain,1-7" || got[3] != "irqaffinity=0" {
		t.Fatalf("got %v, %v", got, err)
	}
	// A host of one thread a core, as a small guest is.
	if _, err := (Host{Root: t.TempDir()}).Params(Plan{CPUs: "0"}); err == nil || !strings.Contains(err.Error(), "CPU 0") {
		t.Fatalf("CPU 0 alone was isolated: %v", err)
	}
	if _, err := h.Params(Plan{}); err == nil {
		t.Fatal("a plan with no CPU was accepted")
	}
	if _, err := h.Params(Plan{CPUs: "x"}); err == nil {
		t.Fatal("a list that is not one was accepted")
	}
}

// HOST-11: what is not on the booted command line is what a reboot is
// needed for.
func TestBootedNamesWhatTheRunningKernelLacks(t *testing.T) {
	h := tree(t, map[string]string{"/proc/cmdline": "ro quiet isolcpus=1-3 hugepages=1024"})
	missing := h.Booted([]string{"isolcpus=1-3", "nohz_full=1-3", "hugepages=1024"})
	if !reflect.DeepEqual(missing, []string{"nohz_full=1-3"}) {
		t.Fatalf("missing %v", missing)
	}
}

func codes(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Code)
	}
	return out
}

// HOST-13: a kernel booted with what Params wrote has no finding, and
// each condition it lacks is one finding that names the CPUs.
func TestCheckFindsEachConditionTheKernelDoesNotMeet(t *testing.T) {
	prepared := tree(t, eightThreads(map[string]string{
		"/sys/devices/system/cpu/isolated":  "1-2,5-6",
		"/sys/devices/system/cpu/nohz_full": "1-2,5-6",
		"/proc/cmdline":                     "ro isolcpus=1-2,5-6 nohz_full=1-2,5-6 rcu_nocbs=1-2,5-6",
		"/proc/irq/default_smp_affinity":    "99",
	}))
	if got := prepared.Check([]int{1, 2}); len(got) != 0 {
		t.Fatalf("a prepared host has findings: %v", got)
	}
	if got := prepared.Check(nil); got != nil {
		t.Fatalf("no CPU to check and findings: %v", got)
	}

	// Nothing set, as a lab node or a laptop boots.
	bare := tree(t, eightThreads(map[string]string{
		"/sys/devices/system/cpu/isolated":  "",
		"/sys/devices/system/cpu/nohz_full": "",
		"/proc/cmdline":                     "ro quiet",
		"/proc/irq/default_smp_affinity":    "ff",
	}))
	got := bare.Check([]int{1, 2})
	if !reflect.DeepEqual(codes(got), []string{NotIsolated, Ticking, RCUOnCPU, SiblingBusy, Interrupted}) {
		t.Fatalf("findings %v", codes(got))
	}
	if !strings.Contains(got[0].Detail, "CPUs 1-2 ") || !strings.Contains(got[3].Detail, "CPUs 5-6 ") {
		t.Fatalf("details %q, %q", got[0].Detail, got[3].Detail)
	}

	// What `osvbng install` wrote before osvbng #694: isolated and no
	// more, the host whose workers lost 4 ms every minute.
	onlyIsolated := tree(t, eightThreads(map[string]string{
		"/sys/devices/system/cpu/isolated":  "1-2",
		"/sys/devices/system/cpu/nohz_full": "",
		"/proc/cmdline":                     "ro isolcpus=1-2",
	}))
	if got := codes(onlyIsolated.Check([]int{1, 2})); !reflect.DeepEqual(got, []string{Ticking, RCUOnCPU, SiblingBusy}) {
		t.Fatalf("findings %v", got)
	}

	// A kernel without adaptive ticks that still offloads RCU: the
	// tick is the finding, the callbacks are not.
	offloaded := tree(t, eightThreads(map[string]string{
		"/sys/devices/system/cpu/isolated": "1-2,5-6",
		"/proc/cmdline":                    "ro isolcpus=1-2,5-6 rcu_nocbs=1-2,5-6",
	}))
	if got := codes(offloaded.Check([]int{1, 2})); !reflect.DeepEqual(got, []string{Ticking}) {
		t.Fatalf("findings %v", got)
	}
}

// HOST-4: the default interrupt affinity is a mask in 32 bit words,
// the highest first; a CPU past the first word is read from the word
// it is in, and a kernel that does not say is no finding.
func TestTheDefaultInterruptAffinityIsReadAcrossItsWords(t *testing.T) {
	// A host of 56 CPUs booted with irqaffinity=0,14-28,42-55.
	h := tree(t, map[string]string{"/proc/irq/default_smp_affinity": "fffc00,1fffc001"})
	if got := h.interruptible([]int{0, 2, 13, 14, 28, 29, 41, 42, 55, 200}); !reflect.DeepEqual(got, []int{0, 14, 28, 42, 55}) {
		t.Fatalf("interruptible %v", got)
	}
	if got := (Host{Root: t.TempDir()}).interruptible([]int{1, 2}); got != nil {
		t.Fatalf("a kernel that does not say: %v", got)
	}
	if got := tree(t, map[string]string{"/proc/irq/default_smp_affinity": "zz"}).interruptible([]int{1}); got != nil {
		t.Fatalf("a mask that is not one: %v", got)
	}
}

// osvbng #933: a worker on a socket with no card and a card on a socket with
// no worker are each said, and a device that names no node says nothing.
func TestSocketsApart(t *testing.T) {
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
	h := Host{Root: root}
	write("/sys/devices/system/node/online", "0-1")
	write("/sys/devices/system/node/node0/cpulist", "0-3,8-11")
	write("/sys/devices/system/node/node1/cpulist", "4-7,12-15")
	for addr, node := range map[string]string{"near": "0", "far": "1", "one-socket": "-1"} {
		write("/sys/bus/pci/devices/"+addr+"/numa_node", node)
	}
	for _, c := range []struct {
		name string
		cpus []int
		pci  []string
		want []string
	}{
		{"one socket", []int{2, 3}, []string{"near"}, nil},
		{"a card in each and workers on each", []int{2, 3, 4, 5}, []string{"near", "far"}, nil},
		{"workers on both, the card on one", []int{2, 3, 4, 5}, []string{"near"}, []string{"CPUs 4-5 are on NUMA node 1"}},
		{"a card in each, workers on one", []int{2, 3}, []string{"near", "far"}, []string{"no worker is on NUMA node 1, which far is on"}},
		{"apart", []int{2, 3}, []string{"far"}, []string{"CPUs 2-3 are on NUMA node 0", "no worker is on NUMA node 1"}},
		{"a machine of one socket", []int{2, 3}, []string{"one-socket"}, nil},
		{"no such device", []int{2, 3}, []string{"gone"}, nil},
		{"no worker", nil, []string{"near"}, nil},
	} {
		got := h.Sockets(c.cpus, c.pci)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v", c.name, got)
			continue
		}
		for i, f := range got {
			if f.Code != SocketsApart || !strings.Contains(f.Detail, c.want[i]) {
				t.Errorf("%s: %v, want %q", c.name, f, c.want[i])
			}
		}
	}
}
