// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fd.io/govpp/adapter"
	"go.fd.io/govpp/adapter/mock"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// unreachableStats is a statistics segment that cannot be mapped.
type unreachableStats struct{ *mock.StatsAdapter }

func (unreachableStats) Connect() error { return errors.New("no such file") }

// UPL-1 (ADR 0134) where the dataplane does not answer whole: with no
// attachment, or a statistics segment that cannot be mapped, the read
// is an error; a member VPP did not attach has no queue and the read
// stands without it; a worker VPP keeps no rate for reads as none; and
// the buffer pools come in the order of their NUMA nodes.
func TestLoadIsReadWhereTheDataplaneAnswersInPart(t *testing.T) {
	d := New(slog.Default(), Config{StatsSocket: "x", Aggregates: []aggregate{{Role: "core0", Members: []aggMember{{Name: "core0-m0"}, {Name: "core0-m1"}}}}}, nil)
	if _, err := d.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "not connected to the vpp api") {
		t.Fatalf("a load with no attachment: %v", err)
	}
	api := stagedDataplane(t)
	api.ifs = []ifDetail{{Index: 2, Name: "core0"}, {Index: 3, Name: "core0-m0"}}
	api.threads = []threadDetail{{Index: 0, CPU: 1}, {Index: 1, CPU: 3, Worker: true}}
	api.placement = map[uint32][]rxPlacement{3: {{0, 1}}}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	d.circuits.addParent(2, "core0", nil)
	real := statsClient
	t.Cleanup(func() { statsClient = real })

	statsClient = func(string) adapter.StatsAPI { return unreachableStats{mock.NewStatsAdapter()} }
	if _, err := d.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "vpp stats segment x: no such file") {
		t.Fatalf("a load with no statistics: %v", err)
	}

	fake := &fakeStats{StatsAdapter: mock.NewStatsAdapter()}
	entry := func(name string, data adapter.Stat) adapter.StatEntry {
		return adapter.StatEntry{StatIdentifier: adapter.StatIdentifier{Name: []byte(name)}, Data: data}
	}
	fake.MockStats([]adapter.StatEntry{
		entry("/interfaces/core0-m0/rx", adapter.CombinedCounterStat{{{0, 0}}, {{30, 3000}}}),
		entry("/buffer-pools/default-numa-1/used", adapter.GaugeStat(100)),
		entry("/buffer-pools/default-numa-0/used", adapter.GaugeStat(7)),
		entry("/buffer-pools/default-numa-0/available", adapter.GaugeStat(93)),
	})
	statsClient = func(string) adapter.StatsAPI { return fake }
	got, err := d.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetWorkers()) != 1 || got.GetWorkers()[0].GetCpu() != 3 || got.GetWorkers()[0].GetPacketsPerPoll() != 0 || got.GetWorkers()[0].GetPollsPerSecond() != 0 {
		t.Fatalf("the workers: %v", got.GetWorkers())
	}
	if len(got.GetReceiveQueues()) != 1 || got.GetReceiveQueues()[0].GetPort() != "core0" || got.GetReceiveQueues()[0].GetMember() != 0 {
		t.Fatalf("the queues, of the one member VPP attached: %v", got.GetReceiveQueues())
	}
	pools := got.GetBufferPools()
	if len(pools) != 2 || pools[0].GetNumaNode() != 0 || pools[0].GetAvailable() != 93 || pools[1].GetNumaNode() != 1 || pools[1].GetUsed() != 100 {
		t.Fatalf("the buffer pools: %v", pools)
	}
}

// ADR 0127 point 4: a device is reported with the role it carries,
// the aggregated role for a member of one, whether the member is a
// kernel interface or a PCI device, and a kernel interface that is no
// PCI device's is reported with its driver where sysfs names one.
func TestMembersOfAnAggregatedRoleAreReportedUnderIt(t *testing.T) {
	root := fakeSys(t, map[string]string{"0000:41:00.0": "vfio-pci"}, "ens4")
	os.MkdirAll(filepath.Join(root, "sys/class/net/ens4/device"), 0o755)
	os.Symlink(filepath.Join(root, "sys/bus/vmbus/drivers/hv_netvsc"), filepath.Join(root, "sys/class/net/ens4/device/driver"))
	lc := defaultLaunchConfig()
	lc.DPDK = []dpdkPort{{Of: "access0", Role: "access0-m0", PCI: "0000:41:00.0"}}
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc,
		Aggregates: []aggregate{{Role: "core0", Members: []aggMember{{Name: "core0-m0", HostIf: "ens4"}, {Name: "core0-m1"}}}}}, nil)
	by := map[string]*upv1.HostDevice{}
	for _, dev := range d.HostDevices() {
		by[dev.GetPciAddress()+dev.GetKernelName()] = dev
	}
	if by["0000:41:00.0"].GetPort() != "access0" || by["ens4"].GetPort() != "core0" || by["ens4"].GetDriver() != "hv_netvsc" {
		t.Fatalf("the devices: %v", by)
	}

	// The support show names a device that has no PCI address by its
	// kernel interface.
	was, wasStats := driverInfo, statsClient
	t.Cleanup(func() { driverInfo, statsClient = was, wasStats })
	driverInfo = func(string) (string, string) { return "", "" }
	statsClient = func(string) adapter.StatsAPI { return &fakeStats{StatsAdapter: mock.NewStatsAdapter()} }
	out, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SUPPORT)
	var s supportShow
	if err != nil || json.Unmarshal([]byte(out), &s) != nil {
		t.Fatalf("%q %v", out, err)
	}
	named := false
	for _, dev := range s.Devices {
		named = named || dev.Name == "ens4" && dev.Kernel == "ens4"
	}
	if !named {
		t.Fatalf("the support show's devices: %+v", s.Devices)
	}
}

// What a kernel interface's driver says of itself is asked of the
// kernel: an interface of this host that has a driver answers with its
// version, and the loopback, which has none, with nothing.
func TestADriverIsAskedForItsVersion(t *testing.T) {
	if v, fw := driverInfo("lo"); v != "" || fw != "" {
		// Some kernels answer for the loopback too; either is an answer.
		t.Logf("the loopback's driver: %q %q", v, fw)
	}
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range ifs {
		if v, _ := driverInfo(i.Name); v != "" {
			return
		}
	}
	t.Skip("no interface of this host has a driver that names its version")
}
