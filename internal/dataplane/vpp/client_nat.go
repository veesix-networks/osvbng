// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// cgnat's binapi (ADR 0062; vpp/plugins/cgnat/cgnat.api 1.0): the pool
// and mapping upserts, their deletes and dumps, the per-mapping
// counters and the ports-exhausted events. Table ids, addresses and
// interface indices cross this file in the plugin's units and no
// further (rule 5).

func (c *govppClient) NatPoolUpsert(ctx context.Context, a natPoolArgs) error {
	req, err := natPoolUpsertAPI(a)
	if err != nil {
		return fmt.Errorf("cgnat_pool_upsert: %w", err)
	}
	if _, err := c.nat.CgnatPoolUpsert(ctx, req); err != nil {
		if errors.Is(err, api.TABLE_TOO_BIG) {
			// The plugin's refusal of a resize below what a worker holds
			// (ADR 0062 point 11; the worker and its counts are in VPP's
			// log): named here so the entity status the CP shows says
			// what was refused, not a table error.
			return fmt.Errorf("cgnat_pool_upsert: max_sessions %d is below the sessions a worker holds, the pool stands as it was", a.MaxSessions)
		}
		if errors.Is(err, api.INVALID_MEMORY_SIZE) {
			// The plugin takes a pool's memory whole when it is made
			// (ADR 0138); what it needs and what there is are in VPP's log.
			return fmt.Errorf("cgnat_pool_upsert: the machine has not the memory for %d sessions, about %d MB: lower max-sessions or give the user plane more memory",
				a.MaxSessions, natPoolMemoryMB(a.MaxSessions))
		}
		return fmt.Errorf("cgnat_pool_upsert: %w", err)
	}
	return nil
}

// natPoolMemoryMB is about what the sessions of a pool take, 440 bytes
// each as measured, and up to 510 where a table's size is rounded up.
func natPoolMemoryMB(sessions uint32) uint64 { return uint64(sessions) * 440 >> 20 }

// natPoolUpsertAPI is the wire form of a pool: the fixed arrays with
// their counts in use.
func natPoolUpsertAPI(a natPoolArgs) (*cgnat.CgnatPoolUpsert, error) {
	req := &cgnat.CgnatPoolUpsert{
		PoolID: a.PoolID, Filtering: cgnat.CgnatFiltering(a.Filtering), OutsideVrfID: a.OutsideTable,
		NInsideVrfs: uint8(len(a.InsideTables)), InsideVrfIds: a.InsideTables,
		NOutsidePrefixes: uint8(len(a.OutsidePrefixes)),
		PortRangeStart:   a.PortRangeStart, PortRangeEnd: a.PortRangeEnd, BlockSize: a.BlockSize,
		MaxBlocksPerSubscriber: a.MaxBlocksPerSubscriber, MaxSessionsPerSubscriber: a.MaxSessionsPerSubscriber,
		SessionRateLimit: a.SessionRateLimit, MaxSessions: a.MaxSessions, PortReuseTimeout: a.PortReuseTimeout,
		UDPTimeout: a.UDPTimeout, TCPEstablishedTimeout: a.TCPEstablishedTimeout,
		TCPTransitoryTimeout: a.TCPTransitoryTimeout, ICMPTimeout: a.ICMPTimeout, PortKey: a.PortKey,
	}
	// Both arrays are 16 wide in the message (u32[16], prefix[16]).
	if n := len(req.OutsidePrefixes); len(a.InsideTables) > n || len(a.OutsidePrefixes) > n {
		return nil, fmt.Errorf("pool %d: more tables or prefixes than the message holds (%d)", a.PoolID, n)
	}
	for i, p := range a.OutsidePrefixes {
		pfx, err := ip_types.ParsePrefix(p)
		if err != nil {
			return nil, fmt.Errorf("outside prefix %q: %w", p, err)
		}
		req.OutsidePrefixes[i] = pfx
	}
	return req, nil
}

func (c *govppClient) NatPoolDel(ctx context.Context, poolID uint32) error {
	if _, err := c.nat.CgnatPoolDel(ctx, &cgnat.CgnatPoolDel{PoolID: poolID}); err != nil {
		return fmt.Errorf("cgnat_pool_del: %w", err)
	}
	return nil
}

func (c *govppClient) NatPoolDump(ctx context.Context) ([]natPoolDetail, error) {
	stream, err := c.nat.CgnatPoolDump(ctx, &cgnat.CgnatPoolDump{})
	if err != nil {
		return nil, fmt.Errorf("cgnat_pool_dump: %w", err)
	}
	var out []natPoolDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("cgnat_pool_dump: %w", err)
		}
		detail := natPoolDetail{
			natPoolArgs: natPoolArgsOf(d),
			Sessions:    d.Sessions, Mappings: d.Mappings, Bypassed: d.Bypassed,
			In2outPackets: d.In2outPackets, Out2inPackets: d.Out2inPackets,
			SessionsCreated: d.SessionsCreated, SessionsExpired: d.SessionsExpired,
			PortExhaustionDrops: d.PortExhaustionDrops, SessionLimitDrops: d.SessionLimitDrops,
			RateLimitDrops: d.RateLimitDrops, Handoffs: d.Handoffs,
			HandoffCongestionDrops: d.HandoffCongestionDrops, NoMappingDrops: d.NoMappingDrops,
			IcmpUnsupportedDrops: d.ICMPUnsupportedDrops, IcmpErrorNoMappingDrops: d.ICMPErrorNoMappingDrops,
			IcmpErrorsTranslated: d.ICMPErrorsTranslated, Hairpinned: d.Hairpinned, Fragments: d.Fragments,
		}
		n := min(int(d.NDestinations), len(d.Destinations))
		for _, x := range d.Destinations[:n] {
			detail.Destinations = append(detail.Destinations, natDestination{Prefix: x.Prefix.String(), PortStart: x.PortStart, PortEnd: x.PortEnd})
		}
		out = append(out, detail)
	}
}

// NatDestinationsSet replaces a pool's no-translate destination set
// (cgnat.api 1.2, rfc6888 REQ-6); an empty set clears it, an identical
// set changes nothing in the plugin.
func (c *govppClient) NatDestinationsSet(ctx context.Context, poolID uint32, dests []natDestination) error {
	req := &cgnat.CgnatDestinationsSet{PoolID: poolID, NDestinations: uint8(len(dests))}
	if len(dests) > len(req.Destinations) {
		return fmt.Errorf("cgnat_destinations_set: %d destinations, the message holds %d", len(dests), len(req.Destinations))
	}
	for i, d := range dests {
		pfx, err := ip_types.ParsePrefix(d.Prefix)
		if err != nil {
			return fmt.Errorf("cgnat_destinations_set: destination %q: %w", d.Prefix, err)
		}
		req.Destinations[i] = cgnat.CgnatDestination{Prefix: pfx, PortStart: d.PortStart, PortEnd: d.PortEnd}
	}
	if _, err := c.nat.CgnatDestinationsSet(ctx, req); err != nil {
		return fmt.Errorf("cgnat_destinations_set: %w", err)
	}
	return nil
}

// natPoolArgsOf is the dump's side of natPoolUpsertAPI, so an adopted
// pool compares equal to the entity that names it: the counts clamp the
// fixed arrays, the tables sorted as the driver sends them.
func natPoolArgsOf(d *cgnat.CgnatPoolDetails) natPoolArgs {
	a := natPoolArgs{
		PoolID: d.PoolID, Filtering: uint8(d.Filtering), OutsideTable: d.OutsideVrfID,
		PortRangeStart: d.PortRangeStart, PortRangeEnd: d.PortRangeEnd, BlockSize: d.BlockSize,
		MaxBlocksPerSubscriber: d.MaxBlocksPerSubscriber, MaxSessionsPerSubscriber: d.MaxSessionsPerSubscriber,
		SessionRateLimit: d.SessionRateLimit, MaxSessions: d.MaxSessions, PortReuseTimeout: d.PortReuseTimeout,
		UDPTimeout: d.UDPTimeout, TCPEstablishedTimeout: d.TCPEstablishedTimeout,
		TCPTransitoryTimeout: d.TCPTransitoryTimeout, ICMPTimeout: d.ICMPTimeout, PortKey: d.PortKey,
	}
	n := min(int(d.NInsideVrfs), len(d.InsideVrfIds))
	a.InsideTables = append([]uint32(nil), d.InsideVrfIds[:n]...)
	n = min(int(d.NOutsidePrefixes), len(d.OutsidePrefixes))
	for _, p := range d.OutsidePrefixes[:n] {
		a.OutsidePrefixes = append(a.OutsidePrefixes, p.String())
	}
	return a
}

func (c *govppClient) NatMappingUpsert(ctx context.Context, a natMappingArgs) error {
	req, err := natMappingUpsertAPI(a)
	if err != nil {
		return fmt.Errorf("cgnat_mapping_upsert: %w", err)
	}
	if _, err := c.nat.CgnatMappingUpsert(ctx, req); err != nil {
		return fmt.Errorf("cgnat_mapping_upsert: %w", err)
	}
	return nil
}

func natMappingUpsertAPI(a natMappingArgs) (*cgnat.CgnatMappingUpsert, error) {
	inside, err := ip_types.ParseIP4Address(a.InsideIP)
	if err != nil {
		return nil, err
	}
	req := &cgnat.CgnatMappingUpsert{
		PoolID: a.PoolID, VrfID: a.Table, InsideAddress: inside,
		SwIfIndex: interface_types.InterfaceIndex(a.SwIfIndex),
		NBlocks:   uint8(len(a.Blocks)), RestPorts: a.RestPorts,
	}
	if len(a.Blocks) > len(req.Blocks) {
		return nil, fmt.Errorf("%d blocks, the message holds %d", len(a.Blocks), len(req.Blocks))
	}
	for i, b := range a.Blocks {
		out, err := ip_types.ParseIP4Address(b.OutsideIP)
		if err != nil {
			return nil, err
		}
		req.Blocks[i] = cgnat.CgnatBlock{OutsideAddress: out, PortStart: b.PortStart, PortEnd: b.PortEnd}
	}
	return req, nil
}

func (c *govppClient) NatMappingDel(ctx context.Context, k natKey) error {
	inside, err := ip_types.ParseIP4Address(k.InsideIP)
	if err != nil {
		return fmt.Errorf("cgnat_mapping_del: %w", err)
	}
	if _, err := c.nat.CgnatMappingDel(ctx, &cgnat.CgnatMappingDel{VrfID: k.Table, InsideAddress: inside}); err != nil {
		return fmt.Errorf("cgnat_mapping_del: %w", err)
	}
	return nil
}

func (c *govppClient) NatMappingDump(ctx context.Context) ([]natMappingArgs, error) {
	stream, err := c.nat.CgnatMappingDump(ctx, &cgnat.CgnatMappingDump{All: true})
	if err != nil {
		return nil, fmt.Errorf("cgnat_mapping_dump: %w", err)
	}
	var out []natMappingArgs
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("cgnat_mapping_dump: %w", err)
		}
		a := natMappingArgs{PoolID: d.PoolID, Table: d.VrfID, InsideIP: d.InsideAddress.String()}
		n := min(int(d.NBlocks), len(d.Blocks))
		for _, b := range d.Blocks[:n] {
			a.Blocks = append(a.Blocks, natBlock{OutsideIP: b.OutsideAddress.String(), PortStart: b.PortStart, PortEnd: b.PortEnd})
		}
		out = append(out, a)
	}
}

func (c *govppClient) NatMappingCounters(ctx context.Context, keys []natKey) (map[int]natMappingCounters, error) {
	req := &cgnat.CgnatMappingCountersDump{Mappings: make([]cgnat.CgnatMappingKey, len(keys))}
	for i, k := range keys {
		inside, err := ip_types.ParseIP4Address(k.InsideIP)
		if err != nil {
			return nil, fmt.Errorf("cgnat_mapping_counters_dump: %w", err)
		}
		req.Mappings[i] = cgnat.CgnatMappingKey{VrfID: k.Table, InsideAddress: inside}
	}
	stream, err := c.nat.CgnatMappingCountersDump(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("cgnat_mapping_counters_dump: %w", err)
	}
	out := make(map[int]natMappingCounters, len(keys))
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("cgnat_mapping_counters_dump: %w", err)
		}
		// The plugin answers by the key's position; one outside the
		// request is not ours to place.
		if int(d.Index) >= len(keys) {
			continue
		}
		out[int(d.Index)] = natMappingCounters{ActiveSessions: d.ActiveSessions, PortsInUse: d.PortsInUse,
			In2outPackets: d.In2outPackets, Out2inPackets: d.Out2inPackets,
			PortExhaustionDrops: d.PortExhaustionDrops, SessionLimitDrops: d.SessionLimitDrops,
			PortlessDrops: d.PortlessDrops}
	}
}

// IP4ShallowReassemblySet is ip_reassembly_set for the IPv4 shallow
// virtual reassembly (vnet/ip/reass/ip4_sv_reass.c): the per-worker
// reassembly count, the timeout, and VPP's defaults for the rest (the
// length bound, the expiry walk's interval).
func (c *govppClient) IP4ShallowReassemblySet(ctx context.Context, maxReassemblies, timeoutMs uint32) error {
	if _, err := c.ips.IPReassemblySet(ctx, &ip.IPReassemblySet{
		TimeoutMs: timeoutMs, MaxReassemblies: maxReassemblies, MaxReassemblyLength: 3,
		ExpireWalkIntervalMs: 10000, IsIP6: false, Type: ip.IP_REASS_TYPE_SHALLOW_VIRTUAL,
	}); err != nil {
		return fmt.Errorf("ip_reassembly_set: %w", err)
	}
	return nil
}

// NatInterfaceEnableDisable runs cgnat-in2out on a circuit's
// sub-interface, or stops it; idempotent in the plugin (an enable of an
// enabled interface changes nothing).
func (c *govppClient) NatInterfaceEnableDisable(ctx context.Context, swIfIndex uint32, enable, dropUnmapped bool) error {
	if _, err := c.nat.CgnatInterfaceEnableDisable(ctx, &cgnat.CgnatInterfaceEnableDisable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Enable: enable, DropUnmapped: dropUnmapped,
	}); err != nil {
		return fmt.Errorf("cgnat_interface_enable_disable: %w", err)
	}
	return nil
}

// WatchNatEvents registers for cgnat's ports-exhausted events and hands
// them over until ctx ends; the channel closes with the watch.
// Registration follows the watch so no event is lost between the two
// (WatchPppoeKeepalives' shape).
func (c *govppClient) WatchNatEvents(ctx context.Context) (<-chan natEvent, error) {
	w, err := c.conn.WatchEvent(ctx, &cgnat.CgnatPortsExhaustedEvent{})
	if err != nil {
		return nil, fmt.Errorf("cgnat_ports_exhausted_event: %w", err)
	}
	if _, err := c.nat.WantCgnatEvents(ctx, &cgnat.WantCgnatEvents{
		EnableDisable: true, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_cgnat_events: %w", err)
	}
	out := make(chan natEvent, 64)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*cgnat.CgnatPortsExhaustedEvent)
			if !ok {
				continue
			}
			out <- natEvent{PoolID: e.PoolID, Table: e.VrfID, InsideIP: e.InsideAddress.String(), Reason: uint8(e.Reason), Protocol: e.Protocol}
		}
	}()
	return out, nil
}
