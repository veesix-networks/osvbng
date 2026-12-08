// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Per-session counters for the agent's SessionStatsReport (TR-459
// 4.5.46; ADR 0033 point 6). A PPPoE session is counted by bng_pppoe
// (rx what it decapsulated from the subscriber, tx what it encapsulated
// toward it, ADR 0034) and an IPoE session by bng_ipoe (rx what passed
// its filter from the subscriber, tx what it encapsulated toward it,
// ADR 0036), per family as both plugins forward. A read is one call
// that names the session by the index its plugin gave it at the add
// (ADR 0097): it costs that session, whatever the number on the box.
// The dump of every session it replaced cost 100,000 detail messages
// for one session's final report, on the core the agent shares with
// VPP's main thread. A session the driver does not hold, one its
// plugin does not hold at that index, or a read that fails report
// nothing: the CP accounts from what it holds (never zeros standing in
// for a count). A session with a NAT mapping carries the mapping's
// counters too (nat.go natCounters, ADR 0062), absent for one without.

// SessionCounters is the agent's read of one session.
func (d *Driver) SessionCounters(typeName, id string) (*upv1.SessionCounters, bool) {
	switch typeName {
	case "pppoe_session":
		s, ok := d.circuits.pppoeByID(id)
		if !ok {
			return nil, false
		}
		api, ctx, cancel, ok := d.statsAPI("pppoe")
		if !ok {
			return nil, false
		}
		defer cancel()
		c, ok, err := api.PppoeSessionCounters(ctx, s.Index)
		if err != nil {
			d.log.Warn("pppoe counters unavailable", "err", err)
			return nil, false
		}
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
		api, ctx, cancel, ok := d.statsAPI("ipoe")
		if !ok {
			return nil, false
		}
		defer cancel()
		c, ok, err := api.IpoeSessionCounters(ctx, s.Index)
		if err != nil {
			d.log.Warn("ipoe counters unavailable", "err", err)
			return nil, false
		}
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

// statsAPI is the client and the bound of one counter read. Without a
// client it says so in the log and answers false: the report then
// carries nothing.
func (d *Driver) statsAPI(plugin string) (apiClient, context.Context, context.CancelFunc, bool) {
	api, err := d.api()
	if err != nil {
		d.log.Warn(plugin+" counters unavailable", "err", err)
		return nil, nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	return api, ctx, cancel, true
}
