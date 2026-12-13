// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"maps"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Per-session counters for the agent's SessionStatsReport (TR-459
// 4.5.46; ADR 0033 point 6). A PPPoE session is counted by bng_pppoe
// (rx what it decapsulated from the subscriber, tx what it encapsulated
// toward it, ADR 0034) and an IPoE session by bng_ipoe (rx what passed
// its filter from the subscriber, tx what it encapsulated toward it,
// ADR 0036), per family as both plugins forward.
//
// A read names its sessions (ADR 0097): each plugin is asked once for
// the sessions of this read, by the indexes it gave them at their
// adds. Two costs shaped that. The dump of every session it replaced
// cost 100,000 detail messages for one session's final report, on the
// core the agent shares with VPP's main thread. And a call per session
// costs a round trip each: a VPP whose main thread forwards polls its
// API socket once in 1,024 busy loops, so under traffic one round trip
// was measured at 1.9 s (tests/32-ipoe-qos on the mlx5 host), and
// sixteen due reports read one by one held every apply behind them for
// half a minute. So the agent hands over all the sessions of a push
// or of an apply batch, and the cost is the sessions read and one call
// per plugin per countersChunk.
//
// A session the driver does not hold, one its plugin does not hold at
// that index, or a read that fails is absent from the answer: the CP
// accounts from what it holds (never zeros standing in for a count). A
// session with a NAT mapping carries the mapping's counters too
// (nat.go natCounters, ADR 0062), absent for one without.

// countersChunk is the sessions one call names: it bounds the burst of
// details VPP's main thread builds in one handler and what one bound
// (applyTimeout) has to cover.
const countersChunk = 256

// SessionCounters is the agent's read of the sessions named, by
// entity type and id.
func (d *Driver) SessionCounters(keys [][2]string) map[[2]string]*upv1.SessionCounters {
	out := make(map[[2]string]*upv1.SessionCounters, len(keys))
	var ipoe []*ipoeSess
	var pppoe []*pppoeSess
	var l2tp []l2tpSess
	var lines []l2gwLine
	for _, k := range keys {
		switch k[0] {
		case "pppoe_session":
			if s, ok := d.circuits.pppoeByID(k[1]); ok {
				pppoe = append(pppoe, s)
			}
		case "ipoe_session":
			if s, ok := d.circuits.sessionByID(k[1]); ok {
				ipoe = append(ipoe, s)
			}
		case "l2tp_session":
			// An LNS session (ADR 0073 point 9); a LAC session is
			// counted as its PppoeSession, whose half carries the QoS
			// and the counters.
			if s, ok := d.l2tpSessionHeld(k[1]); ok {
				l2tp = append(l2tp, s)
			}
		case "l2gw_circuit":
			// A line's frames of every ethertype (contract v0.18).
			if l, ok := d.l2gwLineHeld(k[1]); ok {
				lines = append(lines, l)
			}
		}
	}
	if len(ipoe)+len(pppoe)+len(l2tp)+len(lines) == 0 {
		return out
	}
	api, err := d.api()
	if err != nil {
		d.log.Warn("session counters unavailable", "err", err)
		return out
	}
	// The NAT counters of every session named, read once for all of
	// them (nat.go natCounters).
	ids := make([]string, 0, len(ipoe)+len(pppoe)+len(l2tp))
	for _, s := range ipoe {
		ids = append(ids, s.ID)
	}
	for _, s := range pppoe {
		ids = append(ids, s.ID)
	}
	for _, s := range l2tp {
		ids = append(ids, s.ID)
	}
	nat := d.natCounters(api, ids)

	if len(ipoe) > 0 {
		indexes := make([]uint32, len(ipoe))
		for i, s := range ipoe {
			indexes[i] = s.Index
		}
		got := readCounters(d, "ipoe", indexes, api.IpoeSessionCounters)
		// A session's BFD status is reported only where its group is
		// active (bfd.go bfdStatusProto): the gate as last programmed.
		read := time.Now()
		d.groupMu.Lock()
		backup := make(map[string]bool, len(d.ipoeGated))
		for g := range d.ipoeGated {
			backup[g] = true
		}
		d.groupMu.Unlock()
		for _, s := range ipoe {
			if c, ok := got[s.Index]; ok {
				out[[2]string{"ipoe_session", s.ID}] = &upv1.SessionCounters{
					Bfd:                   bfdStatusProto(c.Bfd, backup[s.Srg], read),
					ProbeReflectedPackets: c.ProbeReflected,
					Ipv4RxPackets:         c.RxPackets, Ipv4RxBytes: c.RxBytes, Ipv4TxPackets: c.TxPackets, Ipv4TxBytes: c.TxBytes,
					Ipv6RxPackets: c.Rx6Packets, Ipv6RxBytes: c.Rx6Bytes, Ipv6TxPackets: c.Tx6Packets, Ipv6TxBytes: c.Tx6Bytes,
					UpstreamPolicer: policerCountersProto(s.UpPolicer, c.Up), DownstreamPolicer: policerCountersProto(s.DownPolicer, c.Down),
					DownstreamScheduler: schedulerCountersProto(s.DownScheduler, c.Sched), Nat: nat[s.ID]}
			}
		}
	}
	if len(pppoe) > 0 {
		indexes := make([]uint32, len(pppoe))
		for i, s := range pppoe {
			indexes[i] = s.Index
		}
		got := readCounters(d, "pppoe", indexes, api.PppoeSessionCounters)
		for _, s := range pppoe {
			if c, ok := got[s.Index]; ok {
				out[[2]string{"pppoe_session", s.ID}] = &upv1.SessionCounters{
					Ipv4RxPackets: c.RxPackets, Ipv4RxBytes: c.RxBytes, Ipv4TxPackets: c.TxPackets, Ipv4TxBytes: c.TxBytes,
					Ipv6RxPackets: c.Rx6Packets, Ipv6RxBytes: c.Rx6Bytes, Ipv6TxPackets: c.Tx6Packets, Ipv6TxBytes: c.Tx6Bytes,
					UpstreamPolicer: policerCountersProto(s.UpPolicer, c.Up), DownstreamPolicer: policerCountersProto(s.DownPolicer, c.Down),
					DownstreamScheduler: schedulerCountersProto(s.DownScheduler, c.Sched), Nat: nat[s.ID]}
			}
		}
	}
	if len(l2tp) > 0 {
		indexes := make([]uint32, len(l2tp))
		for i, s := range l2tp {
			indexes[i] = s.Index
		}
		got := readCounters(d, "l2tp", indexes, api.L2tpSessionCounters)
		for _, s := range l2tp {
			if c, ok := got[s.Index]; ok {
				out[[2]string{"l2tp_session", s.ID}] = &upv1.SessionCounters{
					Ipv4RxPackets: c.RxPackets, Ipv4RxBytes: c.RxBytes, Ipv4TxPackets: c.TxPackets, Ipv4TxBytes: c.TxBytes,
					Ipv6RxPackets: c.Rx6Packets, Ipv6RxBytes: c.Rx6Bytes, Ipv6TxPackets: c.Tx6Packets, Ipv6TxBytes: c.Tx6Bytes,
					UpstreamPolicer: policerCountersProto(s.UpPolicer, c.Up), DownstreamPolicer: policerCountersProto(s.DownPolicer, c.Down),
					DownstreamScheduler: schedulerCountersProto(s.DownScheduler, c.Sched), Nat: nat[s.ID]}
			}
		}
	}
	// A line is named by its access tuple, one call each: lines are an
	// operator's wholesale circuits, tens on a box, not its subscribers.
	for _, l := range lines {
		ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
		c, ok, err := api.L2gwLineCounters(ctx, l2gwKey{l.SwIfIndex, l.Outer, l.Inner, l.Transparent})
		cancel()
		if err != nil {
			d.log.Warn("l2gw counters unavailable", "err", err)
			break
		}
		if ok {
			// Up is what crossed from the access side (rx from the
			// subscriber), down what crossed to it.
			out[[2]string{"l2gw_circuit", l.ID}] = &upv1.SessionCounters{L2RxPackets: c.UpPackets, L2RxBytes: c.UpBytes,
				L2TxPackets: c.DownPackets, L2TxBytes: c.DownBytes}
		}
	}
	return out
}

// readCounters asks one plugin for the counters at indexes,
// countersChunk to a call and each call under its own bound. A call
// that fails ends the read with what the calls before it answered:
// the sessions it did not reach report nothing this time.
func readCounters[C any](d *Driver, plugin string, indexes []uint32, read func(context.Context, []uint32) (map[uint32]C, error)) map[uint32]C {
	out := make(map[uint32]C, len(indexes))
	for start := 0; start < len(indexes); start += countersChunk {
		ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
		got, err := read(ctx, indexes[start:min(start+countersChunk, len(indexes))])
		cancel()
		if err != nil {
			d.log.Warn(plugin+" counters unavailable", "err", err)
			return out
		}
		maps.Copy(out, got)
	}
	return out
}

// l2tpSessionHeld is the terminated session an entity id programmed,
// copied out from under the L2TP lock.
func (d *Driver) l2tpSessionHeld(id string) (l2tpSess, bool) {
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	s, ok := d.l2tpLocked().sessions[id]
	if !ok {
		return l2tpSess{}, false
	}
	return *s, true
}

// l2gwLineHeld is the line an entity id programmed.
func (d *Driver) l2gwLineHeld(id string) (l2gwLine, bool) {
	d.circuits.mu.RLock()
	defer d.circuits.mu.RUnlock()
	l, ok := d.circuits.l2gwLines[id]
	if !ok {
		return l2gwLine{}, false
	}
	return *l, true
}
