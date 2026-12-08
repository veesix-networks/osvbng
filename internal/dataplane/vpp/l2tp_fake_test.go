// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"slices"
)

// pppoeIndex is bng_pppoe's index of a session: one per identity,
// kept across re-adds as the plugin keeps it, starting at 500.
func (f *fakeAPI) pppoeIndex(k pppoeKey) uint32 {
	if f.pppoeIdx == nil {
		f.pppoeIdx = map[pppoeKey]uint32{}
	}
	if idx, ok := f.pppoeIdx[k]; ok {
		return idx
	}
	idx := uint32(500 + len(f.pppoeIdx))
	f.pppoeIdx[k] = idx
	return idx
}

// l2tpIndex is bng_l2tp's index of an object by its identity, kept
// across re-adds, so a test can tell an in-place change from a new
// object. Tunnels count from 10, sessions from 20, circuits from 30.
func (f *fakeAPI) l2tpIndex(kind string, base uint32, key any) uint32 {
	if f.l2tpIdx == nil {
		f.l2tpIdx = map[string]uint32{}
	}
	k := fmt.Sprintf("%s %v", kind, key)
	if idx, ok := f.l2tpIdx[k]; ok {
		return idx
	}
	n := uint32(0)
	for name := range f.l2tpIdx {
		if len(name) > len(kind) && name[:len(kind)] == kind {
			n++
		}
	}
	idx := base + n
	f.l2tpIdx[k] = idx
	return idx
}

func (f *fakeAPI) L2tpTunnelAdd(_ context.Context, a *l2tpTunnelArgs) (uint32, error) {
	if err := f.record("l2tp tunnel add table=%d local=%s peer=%s id=%d peer-id=%d port=%d df=%v csum=%v dscp=%v/%d rate=%d/%d",
		a.Table, a.Local, a.Peer, a.LocalID, a.PeerID, a.PeerPort, a.DF, a.DataChecksum, a.HasDSCP, a.DSCP, a.Rate, a.Burst); err != nil {
		return 0, err
	}
	return f.l2tpIndex("tunnel", 10, a.key()), nil
}

func (f *fakeAPI) L2tpTunnelDel(_ context.Context, k l2tpTunnelKey) error {
	return f.record("l2tp tunnel del table=%d local=%s id=%d", k.Table, k.Local, k.LocalID)
}

func (f *fakeAPI) L2tpTunnelDump(context.Context) (map[uint32]l2tpTunnelArgs, error) {
	return f.l2tpTunnels, f.dump("l2tp_tunnels")
}

func (f *fakeAPI) L2tpSessionAdd(_ context.Context, a *l2tpSessionArgs) (uint32, error) {
	if err := f.record("l2tp session add tunnel=%d id=%d peer-id=%d ip=%s slaac=%s pd=%s ip6=%s table=%d mtu=%d%s seq=%v dscp=%v/%d echo=%+v%s%s%s%s",
		a.TunnelIndex, a.LocalID, a.PeerID, a.IPv4, a.SLAAC, a.Delegated, a.IPv6, a.Table, a.MTU, mssText(a.MSS4, a.MSS6),
		a.SendSequence, a.HasDSCP, a.DSCP, a.Echo, framedText(a.FramedRoutes),
		policerText(a.UpPolicer, a.DownPolicer), schedulerText(a.DownScheduler), srgText(a.Group)); err != nil {
		return 0, err
	}
	return f.l2tpIndex("session", 20, l2tpSessionKey{a.TunnelIndex, a.LocalID}), nil
}

func (f *fakeAPI) L2tpBridgeAdd(_ context.Context, a *l2tpBridgeArgs) (uint32, error) {
	if err := f.record("l2tp bridge add tunnel=%d id=%d peer-id=%d access=%d dscp=%v/%d",
		a.TunnelIndex, a.LocalID, a.PeerID, a.Access, a.HasDSCP, a.DSCP); err != nil {
		return 0, err
	}
	return f.l2tpIndex("session", 20, l2tpSessionKey{a.TunnelIndex, a.LocalID}), nil
}

func (f *fakeAPI) L2tpSessionDel(_ context.Context, k l2tpSessionKey) error {
	return f.record("l2tp session del tunnel=%d id=%d", k.TunnelIndex, k.LocalID)
}

func (f *fakeAPI) L2tpSessionDump(context.Context) ([]l2tpHeldSession, error) {
	return f.l2tpSessions, f.dump("l2tp_sessions")
}

// L2tpSessionCounters answers for the terminated sessions a test
// staged at the indexes.
func (f *fakeAPI) L2tpSessionCounters(_ context.Context, indexes []uint32) (map[uint32]l2tpCounters, error) {
	f.counterReads++
	if err := f.dump("l2tp_counters"); err != nil {
		return nil, err
	}
	out := map[uint32]l2tpCounters{}
	for _, s := range f.l2tpSessions {
		if slices.Contains(indexes, s.Index) && !s.Bridged {
			out[s.Index] = s.Counters
		}
	}
	return out, nil
}

func (f *fakeAPI) L2tpCircuitAdd(_ context.Context, a *l2tpCircuitArgs) (uint32, error) {
	if err := f.record("l2tp circuit add table=%d local=%s peers=%s rate=%d/%d", a.Table, a.Local, a.Peers, a.Rate, a.Burst); err != nil {
		return 0, err
	}
	return f.l2tpIndex("circuit", 30, a.key()), nil
}

func (f *fakeAPI) L2tpCircuitDel(_ context.Context, k l2tpCircuitKey) error {
	return f.record("l2tp circuit del table=%d local=%s", k.Table, k.Local)
}

func (f *fakeAPI) L2tpCircuitDump(context.Context) (map[uint32]l2tpCircuitArgs, error) {
	return f.l2tpCircuits, f.dump("l2tp_circuits")
}

func (f *fakeAPI) L2tpSetGroupBackup(_ context.Context, group string, backup bool) error {
	return f.record("l2tp gate %s backup=%v", group, backup)
}

func (f *fakeAPI) L2tpGroupDump(context.Context) ([]string, error) {
	return f.l2tpBackup, f.dump("l2tp_groups")
}

func (f *fakeAPI) WatchL2tpKeepalives(context.Context) (<-chan l2tpKeepalive, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return f.l2tpKeepalives, nil
}
