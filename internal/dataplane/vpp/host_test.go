// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// The polling CPUs are the workers', where `cpu { relative }` puts
// them: the first of the set that are neither the main thread's nor
// CPU 0. With no worker the main thread forwards.
func TestPollingCPUsAreTheWorkers(t *testing.T) {
	for _, c := range []struct {
		cpus     []int
		mainCore int
		workers  uint32
		want     []int
	}{
		{[]int{1, 2, 3, 4, 5}, 0, 2, []int{2, 3}},
		{[]int{0, 1, 2, 3}, 1, 2, []int{2, 3}},
		{[]int{2, 12, 14}, 0, 2, []int{12, 14}},
		{[]int{2, 12, 14}, 0, 0, []int{2}},
		{[]int{0, 1}, 0, 1, []int{1}},
		{nil, 0, 0, nil},
	} {
		if got := pollingCPUs(c.cpus, c.mainCore, firstWorkers(c.cpus, c.mainCore, int(c.workers))); !reflect.DeepEqual(got, c.want) {
			t.Errorf("pollingCPUs(%v, %d, %d) = %v, want %v", c.cpus, c.mainCore, c.workers, got, c.want)
		}
	}
}

// HOST-13: at a dataplane's start the driver reads the kernel for the
// workers' CPUs, warns once a finding and keeps the codes for the
// status; on a kernel booted for those CPUs it finds nothing.
func TestTheDriverReportsAnUnpreparedHost(t *testing.T) {
	saved := hostKernel
	t.Cleanup(func() { hostKernel = saved })
	root := t.TempDir()
	write := func(path, content string) {
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hostKernel = hostprep.Host{Root: root}

	var logged bytes.Buffer
	lc := defaultLaunchConfig()
	lc.CPUs = []int{1, 2, 3, 4}
	d := New(slog.New(slog.NewJSONHandler(&logged, nil)), Config{LaunchVPP: true, Launch: lc}, nil)
	if got := d.HostFindings(); len(got) != 0 {
		t.Fatalf("findings before any dataplane life: %v", got)
	}

	// Isolated and no more, what a host installed before osvbng #694
	// booted with: the main thread on 1, two workers on 2 and 3.
	write("/sys/devices/system/cpu/isolated", "1-4")
	write("/proc/cmdline", "ro isolcpus=1-4")
	d.checkHost(2)
	if got := d.HostFindings(); !reflect.DeepEqual(got, []string{hostprep.Ticking, hostprep.RCUOnCPU}) {
		t.Fatalf("findings %v", got)
	}
	if n := strings.Count(logged.String(), `"msg":"host not prepared"`); n != 2 {
		t.Fatalf("%d warnings: %s", n, logged.String())
	}
	if !strings.Contains(logged.String(), `"finding":"cpus-not-adaptive-tick"`) || !strings.Contains(logged.String(), "CPUs 2-3 ") {
		t.Fatalf("the warning names neither the finding nor the workers' CPUs: %s", logged.String())
	}

	// The same host after `osvbng host prepare` and a reboot.
	write("/sys/devices/system/cpu/nohz_full", "1-4")
	logged.Reset()
	d.checkHost(2)
	if got := d.HostFindings(); len(got) != 0 || logged.Len() != 0 {
		t.Fatalf("a prepared host: findings %v, log %s", got, logged.String())
	}

	// osvbng #933: the card is in the other socket than the workers, which
	// is one code however many things are said of it.
	write("/sys/devices/system/node/online", "0-1")
	write("/sys/devices/system/node/node0/cpulist", "0-3")
	write("/sys/devices/system/node/node1/cpulist", "4-7")
	write("/sys/bus/pci/devices/0000:12:00.0/numa_node", "1")
	d.cfg.Launch.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:12:00.0"}, {Role: "core0", Iface: "eth1"}}
	d.checkHost(2)
	if got := d.HostFindings(); !reflect.DeepEqual(got, []string{hostprep.SocketsApart}) {
		t.Fatalf("workers and card on two sockets: %v", got)
	}
	if n := strings.Count(logged.String(), "workers and ports are on different sockets"); n != 2 {
		t.Fatalf("%d warnings: %s", n, logged.String())
	}
}
