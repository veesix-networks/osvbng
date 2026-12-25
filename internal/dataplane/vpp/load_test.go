// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.fd.io/govpp/adapter"
	"go.fd.io/govpp/adapter/mock"
	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func (f *fakeAPI) ShowThreads(context.Context) ([]threadDetail, error) {
	return f.threads, f.dump("threads")
}

func (f *fakeAPI) RxPlacement(_ context.Context, swIfIndex uint32) ([]rxPlacement, error) {
	return f.placement[swIfIndex], f.dump("placement")
}

// UPL-1, UPL-2, UPL-4 (ADR 0134): each worker by its CPU, each queue by the
// port's role name and the worker that reads it, from the statistics; the
// calls that hold the workers are made once while the devices are the same.
func TestLoadIsReadFromTheStatisticsByRoleName(t *testing.T) {
	entry := func(name string, data adapter.Stat) adapter.StatEntry {
		return adapter.StatEntry{StatIdentifier: adapter.StatIdentifier{Name: []byte(name)}, Data: data}
	}
	rx := func(n uint64) []adapter.CombinedCounter { return []adapter.CombinedCounter{{n, n * 100}} }
	d := New(slog.Default(), Config{StatsSocket: "x", Aggregates: []aggregate{{Role: "core0", Members: []aggMember{{Name: "core0-m0"}, {Name: "core0-m1"}}}}}, nil)
	api := stagedDataplane(t)
	api.ifs = []ifDetail{{Index: 1, Name: "TenGig0"}, {Index: 2, Name: "core0"}, {Index: 3, Name: "core0-m0"}, {Index: 4, Name: "core0-m1"}}
	api.threads = []threadDetail{{Index: 0, CPU: 1}, {Index: 2, CPU: 5, Worker: true}, {Index: 1, CPU: 3, Worker: true}}
	api.placement = map[uint32][]rxPlacement{1: {{0, 1}, {1, 2}}, 3: {{0, 2}}, 4: {{0, 1}, {1, 1}}}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	d.circuits.addParent(1, "access0", nil)
	d.circuits.addParent(2, "core0", nil)
	fake := &fakeStats{StatsAdapter: mock.NewStatsAdapter()}
	fake.MockStats([]adapter.StatEntry{
		entry("/sys/vector_rate_per_worker", adapter.SimpleCounterStat{{0, 7, 256}}),
		entry("/sys/loops_per_worker", adapter.SimpleCounterStat{{9, 4000000, 90000}}),
		entry("/err/dpdk-spread/spread", adapter.SimpleCounterStat{{0}, {0}, {50}}),
		entry("/err/bng-l2tp-spread/spread", adapter.SimpleCounterStat{{0}, {0}, {5}}),
		entry("/err/dpdk-spread/congestion", adapter.SimpleCounterStat{{0}, {0}, {2}}),
		entry("/interfaces/TenGig0/rx", adapter.CombinedCounterStat{rx(0), rx(10), rx(20)}),
		entry("/interfaces/TenGig0/rx-miss", adapter.SimpleCounterStat{{3}, {0}, {1}}),
		entry("/interfaces/core0-m0/rx", adapter.CombinedCounterStat{rx(0), rx(0), rx(30)}),
		entry("/interfaces/core0-m1/rx", adapter.CombinedCounterStat{rx(0), rx(40)}),
		entry("/receive-spread/1/software-mpls", adapter.GaugeStat(1)),
		entry("/receive-spread/1/software-pppoe", adapter.GaugeStat(1)),
		entry("/receive-spread/1/software-l2tp", adapter.GaugeStat(0)),
		entry("/receive-spread/4/rules-refused", adapter.GaugeStat(2)),
		entry("/buffer-pools/default-numa-1/used", adapter.GaugeStat(100)),
		entry("/buffer-pools/default-numa-1/available", adapter.GaugeStat(900)),
	})
	real := statsClient
	statsClient = func(string) adapter.StatsAPI { return fake }
	t.Cleanup(func() { statsClient = real })
	n := func(v uint64) *uint64 { return &v }
	// access0 is a ConnectX, whose kernel interface counts what the card
	// itself had no room for, and one that cannot be read says nothing.
	wasDrops, wasDev := portBufferDrops, pciNetdev
	t.Cleanup(func() { portBufferDrops, pciNetdev = wasDrops, wasDev })
	var unread error
	portBufferDrops = func(ifname string) (uint64, bool, error) { return 77, ifname == "ens1f0np0" && unread == nil, unread }
	pciNetdev = func(string) string { return "ens1f0np0" }
	d.cfg.Launch.DPDK = []dpdkPort{{Role: "core0", PCI: "0000:37:00.0", Kernel: "vfio-pci"}, {Role: "access0", PCI: "0000:12:00.0", Kernel: mlx5KernelDriver}}
	want := &upv1.DataplaneLoad{
		Workers: []*upv1.WorkerLoad{
			{Index: 0, Cpu: 3, PacketsPerPoll: 7, PollsPerSecond: 4000000},
			{Index: 1, Cpu: 5, PacketsPerPoll: 256, PollsPerSecond: 90000, HandedOver: 55, HandOverDrops: 2}},
		ReceiveQueues: []*upv1.ReceiveQueue{
			{Port: "access0", Queue: 0, Worker: 0, RxPackets: n(10), RxOctets: n(1000)},
			{Port: "access0", Queue: 1, Worker: 1, RxPackets: n(20), RxOctets: n(2000)},
			{Port: "core0", Queue: 0, Worker: 1, RxPackets: n(30), RxOctets: n(3000)},
			// one worker on two queues: what each received is not known
			{Port: "core0", Member: 1, Queue: 0, Worker: 0},
			{Port: "core0", Member: 1, Queue: 1, Worker: 0}},
		PortLosses:  []*upv1.PortLoss{{Port: "access0", RxMissed: 4, RxPortBuffer: n(77)}, {Port: "core0"}, {Port: "core0", Member: 1}},
		BufferPools: []*upv1.BufferPool{{NumaNode: 1, Used: 100, Available: 900}},
		ReceiveSpreads: []*upv1.ReceiveSpread{
			{Port: "access0", Software: []upv1.ReceiveSpread_Kind{upv1.ReceiveSpread_KIND_PPPOE, upv1.ReceiveSpread_KIND_MPLS}},
			{Port: "core0"}, {Port: "core0", Member: 1, RulesRefused: 2}},
	}
	for range 2 {
		got, err := d.Load(context.Background())
		want.ControlAnswerUs = got.GetControlAnswerUs() // as long as it took
		if err != nil || !proto.Equal(got, want) {
			t.Fatalf("load %v\nwant %v (%v)", got, want, err)
		}
		api.threads, api.placement = nil, nil // asked again it would be empty
	}
	unread = errVPP
	if got, err := d.Load(context.Background()); err != nil || got.GetPortLosses()[0].RxPortBuffer != nil {
		t.Fatalf("a card that was not read said %v (%v)", got.GetPortLosses()[0], err)
	}
	// Another device under a role is another layout.
	api.ifs[0].Index = 9
	d.circuits.addParent(9, "access0", nil)
	api.threads = []threadDetail{{Index: 0, CPU: 1}}
	got, err := d.Load(context.Background())
	if err != nil || len(got.GetWorkers()) != 1 || got.GetWorkers()[0].GetCpu() != 1 {
		t.Fatalf("a dataplane with no workers forwards on its main thread: %v %v", got, err)
	}
	fake.dumpErr = errVPP
	if _, err := d.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "stats segment") {
		t.Fatalf("failed dump: %v", err)
	}
	for _, asked := range []string{"threads", "placement", "interfaces"} {
		api.failDump, d.loadHeld = asked, nil
		if _, err := d.Load(context.Background()); err == nil {
			t.Fatalf("no error when %s fails", asked)
		}
	}
}
