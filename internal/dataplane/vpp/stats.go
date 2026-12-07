// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Per-session counters for the agent's SessionStatsReport (TR-459
// 4.5.46; ADR 0033 point 6). A PPPoE session is counted by bng_pppoe
// (rx what it decapsulated from the subscriber, tx what it encapsulated
// toward it, ADR 0034) and an IPoE session by bng_ipoe (rx what passed
// its filter from the subscriber, tx what it encapsulated toward it,
// ADR 0036), IPv4 only as both plugins forward. One dump per plugin
// answers every session and is kept for statsCache, so a push interval
// over thousands of sessions costs one dump per second per plugin, not
// one per session. A session the driver does not hold, one its plugin
// does not list, or a dump that fails report nothing: the CP accounts
// from what it holds (never zeros standing in for a count). A session
// with a NAT mapping carries the mapping's counters too (nat.go
// natCounters, ADR 0062), absent for one without.

const statsCache = time.Second

type statsSnapshot struct {
	at       time.Time
	counters map[pppoeKey]pppoeCounters
}

type ipoeStatsSnapshot struct {
	at       time.Time
	counters map[ipoeKey]ipoeCounters
}

// SessionCounters is the agent's read of one session.
func (d *Driver) SessionCounters(typeName, id string) (*upv1.SessionCounters, bool) {
	switch typeName {
	case "pppoe_session":
		s, ok := d.circuits.pppoeByID(id)
		if !ok {
			return nil, false
		}
		snap, err := d.pppoeStats()
		if err != nil {
			d.log.Warn("pppoe counters unavailable", "err", err)
			return nil, false
		}
		c, ok := snap[pppoeKey{s.SessionID, strings.ToLower(s.ClientMAC)}]
		if !ok {
			return nil, false
		}
		return &upv1.SessionCounters{Ipv4RxPackets: c.RxPackets, Ipv4RxBytes: c.RxBytes, Ipv4TxPackets: c.TxPackets, Ipv4TxBytes: c.TxBytes,
			Ipv6RxPackets: c.Rx6Packets, Ipv6RxBytes: c.Rx6Bytes, Ipv6TxPackets: c.Tx6Packets, Ipv6TxBytes: c.Tx6Bytes,
			UpstreamPolicer: policerCountersProto(s.UpPolicer, c.Up), DownstreamPolicer: policerCountersProto(s.DownPolicer, c.Down),
			DownstreamScheduler: schedulerCountersProto(s.DownScheduler, c.Sched), Nat: d.natCounters(id)}, true
	case "ipoe_session":
		s, ok := d.circuits.sessionByID(id)
		if !ok {
			return nil, false
		}
		snap, err := d.ipoeStatsMap()
		if err != nil {
			d.log.Warn("ipoe counters unavailable", "err", err)
			return nil, false
		}
		c, ok := snap[s.key()]
		if !ok {
			return nil, false
		}
		return &upv1.SessionCounters{Ipv4RxPackets: c.RxPackets, Ipv4RxBytes: c.RxBytes, Ipv4TxPackets: c.TxPackets, Ipv4TxBytes: c.TxBytes,
			Ipv6RxPackets: c.Rx6Packets, Ipv6RxBytes: c.Rx6Bytes, Ipv6TxPackets: c.Tx6Packets, Ipv6TxBytes: c.Tx6Bytes,
			UpstreamPolicer: policerCountersProto(s.UpPolicer, c.Up), DownstreamPolicer: policerCountersProto(s.DownPolicer, c.Down),
			DownstreamScheduler: schedulerCountersProto(s.DownScheduler, c.Sched), Nat: d.natCounters(id)}, true
	case "l2tp_session":
		// An LNS session (ADR 0073 point 9); a LAC session is counted as
		// its PppoeSession, whose half carries the QoS and the counters.
		return d.l2tpSessionCounters(id)
	case "l2gw_circuit":
		// A line's frames of every ethertype (contract v0.18).
		return d.l2gwLineCounters(id)
	}
	return nil, false
}

// pppoeStats is bng_pppoe's counters for every session, dumped at most
// once per statsCache.
func (d *Driver) pppoeStats() (map[pppoeKey]pppoeCounters, error) {
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	if d.stats != nil && time.Since(d.stats.at) < statsCache {
		return d.stats.counters, nil
	}
	api, err := d.api()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	all, err := api.PppoeSessionCounters(ctx)
	if err != nil {
		return nil, err
	}
	snap := &statsSnapshot{at: time.Now(), counters: make(map[pppoeKey]pppoeCounters, len(all))}
	for _, c := range all {
		snap.counters[pppoeKey{c.SessionID, strings.ToLower(c.ClientMAC)}] = c
	}
	d.stats = snap
	return snap.counters, nil
}

// ipoeStatsMap is bng_ipoe's counters for every session, dumped at
// most once per statsCache.
func (d *Driver) ipoeStatsMap() (map[ipoeKey]ipoeCounters, error) {
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	if d.ipoeStats != nil && time.Since(d.ipoeStats.at) < statsCache {
		return d.ipoeStats.counters, nil
	}
	api, err := d.api()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	all, err := api.IpoeSessionCounters(ctx)
	if err != nil {
		return nil, err
	}
	snap := &ipoeStatsSnapshot{at: time.Now(), counters: make(map[ipoeKey]ipoeCounters, len(all))}
	for _, c := range all {
		snap.counters[c.ipoeKey] = c
	}
	d.ipoeStats = snap
	return snap.counters, nil
}

// rekeyIpoeStats moves a session's entry in the cached dump to the key
// its change gave it (applyIpoeSession): the plugin changed the
// session in place, so the counters continue, at most statsCache old
// as any lookup inside the window.
func (d *Driver) rekeyIpoeStats(old, now ipoeKey) {
	if old == now {
		return
	}
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	if d.ipoeStats == nil {
		return
	}
	if c, ok := d.ipoeStats.counters[old]; ok {
		c.ipoeKey = now
		d.ipoeStats.counters[now] = c
		delete(d.ipoeStats.counters, old)
	}
}
