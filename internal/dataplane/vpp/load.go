// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.fd.io/govpp/adapter"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// How the dataplane's load is shared (ADR 0134, research/dataplane-load-
// and-support-capture.md). The counters are read from VPP's statistics
// memory, which takes no lock and no barrier. Two things are not there,
// each worker's CPU and the worker of each queue. They are fixed once a port
// is made, so they are asked for once in a dataplane life and again when an
// interface of ours has come or gone, by messages that hold no worker
// (CLAUDE.md rule 16).

// threadDetail is one VPP thread: its index, which the statistics' vectors
// and the queues' placement are by, and its CPU.
type threadDetail struct {
	Index, CPU uint32
	Worker     bool
}

// rxPlacement is one receive queue of an interface and the thread that
// polls it.
type rxPlacement struct {
	Queue, Thread uint32
}

// loadDevice is one device of a port: the port itself, or a member of an
// aggregated one.
type loadDevice struct {
	port   string
	member uint32
	name   string // VPP's
	index  uint32
	queues []rxPlacement
}

// loadLayout is what is fixed while the devices are these.
type loadLayout struct {
	api     apiClient // the connection it was asked on, one to a life
	key     string
	threads []threadDetail
	devices []loadDevice
}

// spreadNodes hand a packet to the worker it belongs to (osvbng-vpp's patch
// 0023 and the plugins' own); each counts what it gave and what it dropped.
var spreadNodes = []string{"dpdk-spread", "bng-l2tp-spread", "bng-pppoe-spread"}

var portBufferDrops = kernelnet.PortBufferDrops // a variable for the tests

// Load is the workers, the queues they read and what the ports lost.
func (d *Driver) Load(ctx context.Context) (*upv1.DataplaneLoad, error) {
	layout, answered, err := d.loadLayout(ctx)
	if err != nil {
		return nil, err
	}
	sc := statsClient(d.cfg.StatsSocket)
	if err := sc.Connect(); err != nil {
		return nil, fmt.Errorf("vpp stats segment %s: %w", d.cfg.StatsSocket, err)
	}
	defer sc.Disconnect()
	entries, err := sc.DumpStats(loadPatterns(layout)...)
	if err != nil {
		return nil, fmt.Errorf("vpp stats segment %s: %w", d.cfg.StatsSocket, err)
	}
	stats := make(map[string]adapter.Stat, len(entries))
	for _, e := range entries {
		stats[string(e.Name)] = e.Data
	}
	load := renderLoad(layout, stats)
	load.ControlAnswerUs = uint64(answered.Microseconds())
	for i, dev := range layout.devices {
		load.PortLosses[i].RxPortBuffer = d.cardDrops(dev)
	}
	return load, nil
}

// cardDrops is what a ConnectX port discarded before any queue had it,
// which its kernel interface counts and the dataplane does not see. nil
// for a device that has no such count.
func (d *Driver) cardDrops(dev loadDevice) *uint64 {
	for _, p := range d.cfg.Launch.DPDK {
		ifname := ""
		if (p.Role == dev.name || p.Role == dev.port) && p.mlx5() {
			ifname = pciNetdev(p.PCI)
		}
		if ifname == "" {
			continue
		}
		n, ok, err := portBufferDrops(ifname)
		if err != nil {
			d.log.Warn("a port's own discards were not read", "port", dev.port, "err", err)
		}
		if ok {
			return &n
		}
	}
	return nil
}

// loadPatterns are the statistics a layout's load is made of, anchored: the
// segment has thousands of entries.
func loadPatterns(l *loadLayout) []string {
	out := []string{"^/sys/vector_rate_per_worker$", "^/sys/loops_per_worker$", "^/buffer-pools/", "^/receive-spread/"}
	for _, n := range spreadNodes {
		out = append(out, "^/err/"+n+"/")
	}
	for _, dev := range l.devices {
		out = append(out, "^/interfaces/"+dev.name+"/(rx|rx-miss|rx-no-buf|rx-error|tx-error)$")
	}
	return out
}

// loadLayout is the workers and the queues' placement, asked of VPP when it
// is another life or the devices are not those of the last answer; and how
// long VPP's main thread took over the one thing each read asks it, the
// interfaces there are.
func (d *Driver) loadLayout(ctx context.Context) (*loadLayout, time.Duration, error) {
	api, err := d.api()
	if err != nil {
		return nil, 0, err
	}
	asked := time.Now()
	ifs, err := api.DumpInterfaces(ctx)
	if err != nil {
		return nil, 0, err
	}
	answered := time.Since(asked)
	next := &loadLayout{api: api}
	index := map[string]uint32{}
	for _, i := range ifs {
		index[i.Name] = i.Index
	}
	for _, role := range d.circuits.portNames() {
		if at := slices.IndexFunc(d.cfg.Aggregates, func(a aggregate) bool { return a.Role == role }); at >= 0 {
			for n, m := range d.cfg.Aggregates[at].Members {
				next.devices = append(next.devices, loadDevice{port: role, member: uint32(n), name: m.Name})
			}
			continue
		}
		sw, _ := d.circuits.PortIndex(role)
		for _, i := range ifs {
			if i.Index == sw {
				next.devices = append(next.devices, loadDevice{port: role, name: i.Name})
			}
		}
	}
	for i, dev := range next.devices {
		next.devices[i].index = index[dev.name]
		next.key += fmt.Sprintf("%s=%d ", dev.name, index[dev.name])
	}
	d.loadMu.Lock()
	defer d.loadMu.Unlock()
	if l := d.loadHeld; l != nil && l.api == api && l.key == next.key {
		return l, answered, nil
	}
	if next.threads, err = api.ShowThreads(ctx); err != nil {
		return nil, 0, err
	}
	for i := range next.devices {
		sw, ok := index[next.devices[i].name]
		if !ok {
			continue // a member VPP did not attach has no queue
		}
		if next.devices[i].queues, err = api.RxPlacement(ctx, sw); err != nil {
			return nil, 0, err
		}
	}
	d.loadHeld = next
	return next, answered, nil
}

// renderLoad reads the statistics by the layout. A dataplane that forwards
// on its main thread, the lab's of one CPU, has that thread as its worker 0.
func renderLoad(l *loadLayout, stats map[string]adapter.Stat) *upv1.DataplaneLoad {
	out := &upv1.DataplaneLoad{}
	workers := slices.DeleteFunc(slices.Clone(l.threads), func(t threadDetail) bool { return !t.Worker })
	if len(workers) == 0 {
		workers = l.threads
	}
	slices.SortFunc(workers, func(a, b threadDetail) int { return cmp.Compare(a.Index, b.Index) })
	number := map[uint32]uint32{}
	for i, t := range workers {
		number[t.Index] = uint32(i)
		w := &upv1.WorkerLoad{Index: uint32(i), Cpu: t.CPU,
			PacketsPerPoll: uint32(threadValue(stats["/sys/vector_rate_per_worker"], t.Index)),
			PollsPerSecond: threadValue(stats["/sys/loops_per_worker"], t.Index)}
		for _, n := range spreadNodes {
			w.HandedOver += threadCount(stats["/err/"+n+"/spread"], t.Index)
			w.HandOverDrops += threadCount(stats["/err/"+n+"/congestion"], t.Index)
		}
		out.Workers = append(out.Workers, w)
	}
	for _, dev := range l.devices {
		reads := map[uint32]int{}
		for _, q := range dev.queues {
			reads[q.Thread]++
		}
		of := func(counter string) adapter.Stat { return stats["/interfaces/"+dev.name+"/"+counter] }
		for _, q := range dev.queues {
			rq := &upv1.ReceiveQueue{Port: dev.port, Member: dev.member, Queue: q.Queue, Worker: number[q.Thread]}
			if rx, ok := of("rx").(adapter.CombinedCounterStat); ok && reads[q.Thread] == 1 {
				var packets, octets uint64
				if int(q.Thread) < len(rx) {
					for _, c := range rx[q.Thread] {
						packets, octets = packets+c.Packets(), octets+c.Bytes()
					}
				}
				rq.RxPackets, rq.RxOctets = &packets, &octets
			}
			out.ReceiveQueues = append(out.ReceiveQueues, rq)
		}
		out.PortLosses = append(out.PortLosses, &upv1.PortLoss{Port: dev.port, Member: dev.member,
			RxMissed: total(of("rx-miss")), RxNoBuffer: total(of("rx-no-buf")),
			RxErrors: total(of("rx-error")), TxErrors: total(of("tx-error"))})
		out.ReceiveSpreads = append(out.ReceiveSpreads, receiveSpread(dev, stats))
	}
	for name, s := range stats {
		pool, found := strings.CutPrefix(name, "/buffer-pools/default-numa-")
		node, what, _ := strings.Cut(pool, "/")
		numa, err := strconv.ParseUint(node, 10, 32)
		if !found || err != nil || what != "used" {
			continue
		}
		used, _ := s.(adapter.GaugeStat)
		free, _ := stats["/buffer-pools/default-numa-"+node+"/available"].(adapter.GaugeStat)
		out.BufferPools = append(out.BufferPools, &upv1.BufferPool{NumaNode: uint32(numa), Used: uint64(used), Available: uint64(free)})
	}
	slices.SortFunc(out.BufferPools, func(a, b *upv1.BufferPool) int { return cmp.Compare(a.NumaNode, b.NumaNode) })
	return out
}

// softwareKinds are the kinds of traffic osvbng-vpp says a device leaves to
// software (its patch 0028, bng_l2tp and bng_pppoe), by the entry's name.
var softwareKinds = []struct {
	entry string
	kind  upv1.ReceiveSpread_Kind
}{
	{"software-two-tags", upv1.ReceiveSpread_KIND_TWO_TAGS},
	{"software-pppoe", upv1.ReceiveSpread_KIND_PPPOE},
	{"software-l2tp", upv1.ReceiveSpread_KIND_L2TP},
	{"software-mpls", upv1.ReceiveSpread_KIND_MPLS},
	{"software-lines", upv1.ReceiveSpread_KIND_L2_LINES},
}

func receiveSpread(dev loadDevice, stats map[string]adapter.Stat) *upv1.ReceiveSpread {
	value := func(entry string) uint64 {
		v, _ := stats[fmt.Sprintf("/receive-spread/%d/%s", dev.index, entry)].(adapter.GaugeStat)
		return uint64(v)
	}
	s := &upv1.ReceiveSpread{Port: dev.port, Member: dev.member, RulesRefused: value("rules-refused")}
	for _, k := range softwareKinds {
		if value(k.entry) > 0 {
			s.Software = append(s.Software, k.kind)
		}
	}
	return s
}

// threadValue is one thread's value of a statistic that has one row with a
// place for each thread, as VPP keeps its own two (vlib/stats/init.c): a
// counter is the other way round, a row for each thread.
func threadValue(s adapter.Stat, thread uint32) uint64 {
	c, ok := s.(adapter.SimpleCounterStat)
	if !ok || len(c) == 0 || int(thread) >= len(c[0]) {
		return 0
	}
	return uint64(c[0][thread])
}

// threadCount is one thread's part of a counter, 0 where it has none.
func threadCount(s adapter.Stat, thread uint32) uint64 {
	c, ok := s.(adapter.SimpleCounterStat)
	if !ok || int(thread) >= len(c) {
		return 0
	}
	var n uint64
	for _, v := range c[thread] {
		n += uint64(v)
	}
	return n
}

func total(s adapter.Stat) uint64 {
	var n uint64
	if c, ok := s.(adapter.SimpleCounterStat); ok {
		for t := range c {
			n += threadCount(s, uint32(t))
		}
	}
	return n
}
