// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fd.io/govpp/adapter"
	"go.fd.io/govpp/adapter/mock"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// SUP-1 (ADR 0134): the node's host, devices, settings, log and counters,
// from files and the statistics, and what there is when VPP is not running.
func TestSupportShowReadsTheNode(t *testing.T) {
	root, run := t.TempDir(), t.TempDir()
	was, wasInfo, wasStats := sysRoot, driverInfo, statsClient
	t.Cleanup(func() { sysRoot, driverInfo, statsClient = was, wasInfo, wasStats })
	if v, fw := driverInfo("no-such-if0"); v != "" || fw != "" {
		t.Fatalf("an interface that is not there: %q %q", v, fw)
	}
	sysRoot = root
	driverInfo = func(ifname string) (string, string) { return "6.12", "22.31 " + ifname }
	dev := "sys/bus/pci/devices/0000:12:00.0/"
	for name, body := range map[string]string{
		"proc/cpuinfo": "processor : 0\nmodel name\t: A CPU\n", "proc/meminfo": "MemTotal:   64 kB\n", "proc/cmdline": "isolcpus=1-3\n",
		"sys/devices/system/node/node0/cpulist":                                   "0-3\n",
		"sys/devices/system/node/node0/hugepages/hugepages-2048kB/nr_hugepages":   "8\n",
		"sys/devices/system/node/node0/hugepages/hugepages-2048kB/free_hugepages": "3\n",
		dev + "class": "0x020000\n", dev + "net/ens1/address": "02:00:00:00:00:01\n",
		dev + "current_link_speed": "8.0 GT/s PCIe\n", dev + "current_link_width": "16\n", dev + "max_link_speed": "16.0 GT/s PCIe\n", dev + "max_link_width": "16\n",
	} {
		at := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(run+"/startup.conf", []byte("cpu { main-core 1 }\n"), 0o644)
	os.WriteFile(run+"/vpp.log", []byte("the first line\n"+strings.Repeat("a line of it\n", supportLogTail/13+5)), 0o644)
	lc := defaultLaunchConfig()
	lc.RunDir = run
	d := New(slog.Default(), Config{StatsSocket: "x", LaunchVPP: true, Launch: lc}, nil)
	fake := &fakeStats{StatsAdapter: mock.NewStatsAdapter()}
	fake.MockStats([]adapter.StatEntry{
		{StatIdentifier: adapter.StatIdentifier{Name: []byte("/interfaces/access0/rx")}, Data: adapter.CombinedCounterStat{{{5, 500}}, {{6, 600}}}},
		{StatIdentifier: adapter.StatIdentifier{Name: []byte("/interfaces/access0/rx-miss")}, Data: adapter.SimpleCounterStat{{0}, {2}}},
		{StatIdentifier: adapter.StatIdentifier{Name: []byte("/interfaces/access0/punt")}, Data: adapter.SimpleCounterStat{{0}, {0}}},
		{StatIdentifier: adapter.StatIdentifier{Name: []byte("/sys/heartbeat")}, Data: adapter.ScalarStat(16)},
		{StatIdentifier: adapter.StatIdentifier{Name: []byte("/buffer-pools/default-numa-0/used")}, Data: adapter.GaugeStat(77)}})
	statsClient = func(string) adapter.StatsAPI { return fake }
	show := func() (s supportShow) {
		t.Helper()
		out, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SUPPORT)
		if err != nil || json.Unmarshal([]byte(out), &s) != nil {
			t.Fatalf("%q %v", out, err)
		}
		return s
	}
	s := show()
	if s.Host.CPU != "A CPU" || s.Host.Memory != "64 kB" || s.Host.CommandLine != "isolcpus=1-3" || s.Host.NUMA["node0"] != "0-3" ||
		s.Host.Hugepages["node0 2048kB"] != "3 free of 8" || !strings.Contains(s.Dataplane.Config, "main-core 1") {
		t.Errorf("host %+v dataplane config %q", s.Host, s.Dataplane.Config)
	}
	if len(s.Devices) != 1 || s.Devices[0].Firmware != "22.31 ens1" || s.Devices[0].Slot != "8.0 GT/s PCIe x16" || s.Devices[0].SlotMost != "16.0 GT/s PCIe x16" {
		t.Errorf("devices %+v", s.Devices)
	}
	if strings.Contains(s.Dataplane.Log, "first") || !strings.HasPrefix(s.Dataplane.Log, "a line of it\n") || len(s.Dataplane.Log) > supportLogTail {
		t.Errorf("the log's end from the start of a line: %.40q, %d octets", s.Dataplane.Log, len(s.Dataplane.Log))
	}
	if len(s.Counters) != 4 || s.Counters["/buffer-pools/default-numa-0/used"] != 77 || s.Counters["/interfaces/access0/rx"] != 11 || s.Counters["/interfaces/access0/rx-miss"] != 2 || s.Counters["/sys/heartbeat"] != 16 {
		t.Errorf("counters %v", s.Counters)
	}
	statsClient = wasStats
	os.Remove(run + "/vpp.log")
	if s := show(); s.Host.CPU != "A CPU" || s.Dataplane.Log != "" || len(s.Counters) != 0 {
		t.Errorf("with no dataplane running: %+v", s)
	}
}
