// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// pppoeEcho is the offload as programmed (ADR 0032 points 6 and 7).
type pppoeEcho struct {
	Enabled             bool
	Interval, MaxMissed uint32
	TxMagic, RxMagic    uint32
}

// pppoeDetail is one session as bng_pppoe holds it, the dump's shape
// and the adoption's input. Interface indices stay inside the driver.
type pppoeDetail struct {
	SessionID           uint16
	ClientMAC, LocalMAC string
	EncapSwIfIndex      uint32
	Outer, Inner, TPID  uint16
	IPv4                string
	// The IPv6 members (ADR 0042 amendment point 1): the SLAAC /64,
	// the delegated prefix, the IA_NA address and the peer's
	// link-local; each "" for none. A session holds IPv4, IPv6 or
	// both.
	SLAAC, DelegatedPrefix string
	IPv6, LinkLocal        string
	TableID                uint32
	MTU                    uint16
	// The TCP MSS clamp per family as programmed (ADR 0043), 0 for none.
	MSS4, MSS6 uint16
	Echo       pppoeEcho
	// The framed routes as framedRoutesText renders them (ADR 0038
	// point 4), "" for none.
	FramedRoutes string
	// The policer per direction as programmed (ADR 0060), the zero
	// value for none.
	UpPolicer, DownPolicer policerArgs
	// The downstream scheduler as programmed (ADR 0060 point 4), the
	// zero value for none.
	DownScheduler schedulerArgs
	// The session's group as the plugin keys its gate (api 2.0): the
	// Srg entity id, "" for a session in none.
	Group string
	// A LAC session's bridge member (api 2.2; ADR 0079 point 5): every
	// PPP frame goes to bng_l2tp's session L2tpIndex instead of
	// terminating here. A bridged session carries no address, clamp or
	// echo.
	L2tpBridged bool
	L2tpIndex   uint32
}

// pppoeHeld is one session as the dump shows it, with the plugin's
// index of it, which a bridge names and a comparison never reads.
type pppoeHeld struct {
	pppoeDetail
	Index uint32
}

// pppoeGroup is one group bng_pppoe has been told of, with its gate
// and session count (bng_pppoe_group_dump).
type pppoeGroup struct {
	Name     string
	Backup   bool
	Sessions uint32
}

// pppoeEchoState is the echo offload's running state per session, what
// the show passes through beside the parameters.
type pppoeEchoState struct {
	Missed                 uint32
	TimedOut               bool
	Sent, TimeoutsReported uint64
}

// pppoeShown is one session with everything the dump carries: the
// programmed detail, the echo state and the counters (the show's row).
type pppoeShown struct {
	pppoeDetail
	EchoState pppoeEchoState
	Counters  pppoeCounters
}

// pppoeCounters is one session's cumulative counters as the plugin
// holds them (rx is what it decapsulated from the subscriber, tx what
// it encapsulated toward it, per family), by the session's wire
// identity.
type pppoeCounters struct {
	SessionID                                  uint16
	ClientMAC                                  string
	RxPackets, RxBytes, TxPackets, TxBytes     uint64
	Rx6Packets, Rx6Bytes, Tx6Packets, Tx6Bytes uint64
	// The policers' per-color counters (ADR 0060; QOS-43), zero for
	// an unpoliced direction, and the scheduler's per class, zero for
	// an unshaped session.
	Up, Down policerCounters
	Sched    schedulerCounters
}

// pppoeIP6Fields turns the detail's IPv6 members into the plugin's
// fields; an empty member is the plugin's "none" (:: and length 0).
func pppoeIP6Fields(s *pppoeDetail) (slaac, pd ip_types.IP6Prefix, addr, ll ip_types.IP6Address, err error) {
	if s.SLAAC != "" {
		if slaac, err = ip_types.ParseIP6Prefix(s.SLAAC); err != nil {
			return slaac, pd, addr, ll, fmt.Errorf("pppoe session: slaac prefix %q: %w", s.SLAAC, err)
		}
	}
	if s.DelegatedPrefix != "" {
		if pd, err = ip_types.ParseIP6Prefix(s.DelegatedPrefix); err != nil {
			return slaac, pd, addr, ll, fmt.Errorf("pppoe session: delegated prefix %q: %w", s.DelegatedPrefix, err)
		}
	}
	if s.IPv6 != "" {
		if addr, err = ip_types.ParseIP6Address(s.IPv6); err != nil {
			return slaac, pd, addr, ll, fmt.Errorf("pppoe session: ipv6 address %q: %w", s.IPv6, err)
		}
	}
	if s.LinkLocal != "" {
		if ll, err = ip_types.ParseIP6Address(s.LinkLocal); err != nil {
			return slaac, pd, addr, ll, fmt.Errorf("pppoe session: link-local %q: %w", s.LinkLocal, err)
		}
	}
	return slaac, pd, addr, ll, nil
}

// pppoeDetailOf is the dump's side of the add: the plugin's zero
// values read back as "" so an adopted session compares equal to the
// entity that names it.
func pppoeDetailOf(d *bng_pppoe.BngPppoeSessionDetails) pppoeDetail {
	det := pppoeDetail{
		SessionID: d.SessionID, ClientMAC: d.ClientMac.String(), LocalMAC: d.LocalMac.String(),
		Group:          trimAPIString(d.Group),
		EncapSwIfIndex: uint32(d.EncapSwIfIndex), Outer: d.OuterVlan, Inner: d.InnerVlan, TPID: d.OuterTpid,
		TableID: d.VrfID, MTU: d.PppMtu, MSS4: d.Mss4, MSS6: d.Mss6,
		Echo: pppoeEcho{Enabled: d.EchoEnabled, Interval: d.EchoInterval, MaxMissed: d.EchoMaxMissed,
			TxMagic: d.TxMagic, RxMagic: d.RxMagic},
		FramedRoutes: framedRoutesOf(d.FramedRoutes),
		UpPolicer:    policerOf(d.UpPolicer), DownPolicer: policerOf(d.DownPolicer),
		DownScheduler: schedulerOf(d.DownScheduler),
		L2tpBridged:   d.L2tpBridged, L2tpIndex: d.L2tpSessionIndex,
	}
	if d.ClientIP4 != (ip_types.IP4Address{}) {
		det.IPv4 = d.ClientIP4.String()
	}
	if d.SlaacPrefix.Len != 0 {
		det.SLAAC = d.SlaacPrefix.String()
	}
	det.IPv6, det.DelegatedPrefix = ip6Text(d.ClientIP6, d.DelegatedPrefix)
	if d.ClientLl != (ip_types.IP6Address{}) {
		det.LinkLocal = d.ClientLl.String()
	}
	return det
}

// pppoeKeepalive is the plugin's timeout report, by the session's wire
// identity; the driver maps it to the contract id.
type pppoeKeepalive struct {
	SessionID      uint16
	ClientMAC      string
	EncapSwIfIndex uint32
	Missed         uint32
}

func (c *govppClient) PppoeSessionAdd(ctx context.Context, s *pppoeDetail) (uint32, error) {
	client, err := ethernet_types.ParseMacAddress(s.ClientMAC)
	if err != nil {
		return 0, fmt.Errorf("pppoe session: client mac %q: %w", s.ClientMAC, err)
	}
	local, err := ethernet_types.ParseMacAddress(s.LocalMAC)
	if err != nil {
		return 0, fmt.Errorf("pppoe session: local mac %q: %w", s.LocalMAC, err)
	}
	var ip ip_types.IP4Address
	if s.IPv4 != "" {
		if ip, err = ip_types.ParseIP4Address(s.IPv4); err != nil {
			return 0, fmt.Errorf("pppoe session: address %q: %w", s.IPv4, err)
		}
	}
	slaac, pd, addr, ll, err := pppoeIP6Fields(s)
	if err != nil {
		return 0, err
	}
	framed, err := framedRoutesArg(s.FramedRoutes)
	if err != nil {
		return 0, fmt.Errorf("pppoe session: %w", err)
	}
	reply, err := c.pppoe.BngPppoeSessionAdd(ctx, &bng_pppoe.BngPppoeSessionAdd{
		SessionID: s.SessionID, ClientMac: client, LocalMac: local,
		EncapSwIfIndex: interface_types.InterfaceIndex(s.EncapSwIfIndex),
		OuterVlan:      s.Outer, InnerVlan: s.Inner, OuterTpid: s.TPID,
		ClientIP4: ip, SlaacPrefix: slaac, DelegatedPrefix: pd, ClientIP6: addr, ClientLl: ll,
		VrfID: s.TableID, PppMtu: s.MTU, Mss4: s.MSS4, Mss6: s.MSS6,
		EchoEnabled: s.Echo.Enabled, EchoInterval: s.Echo.Interval, EchoMaxMissed: s.Echo.MaxMissed,
		TxMagic: s.Echo.TxMagic, RxMagic: s.Echo.RxMagic, FramedRoutes: framed,
		UpPolicer: policerAPI(s.UpPolicer), DownPolicer: policerAPI(s.DownPolicer),
		DownScheduler: schedulerAPI(s.DownScheduler), Group: s.Group,
		L2tpBridged: s.L2tpBridged, L2tpSessionIndex: s.L2tpIndex,
	})
	if err != nil {
		return 0, fmt.Errorf("bng_pppoe_session_add: %w", err)
	}
	return reply.SessionIndex, nil
}

func (c *govppClient) PppoeSessionDel(ctx context.Context, sessionID uint16, clientMAC string) error {
	mac, err := ethernet_types.ParseMacAddress(clientMAC)
	if err != nil {
		return fmt.Errorf("pppoe session: client mac %q: %w", clientMAC, err)
	}
	if _, err := c.pppoe.BngPppoeSessionDel(ctx, &bng_pppoe.BngPppoeSessionDel{
		SessionID: sessionID, ClientMac: mac,
	}); err != nil {
		return fmt.Errorf("bng_pppoe_session_del: %w", err)
	}
	return nil
}

func (c *govppClient) PppoeSetGroupBackup(ctx context.Context, group string, backup bool) error {
	if _, err := c.pppoe.BngPppoeGroupSetBackup(ctx, &bng_pppoe.BngPppoeGroupSetBackup{
		Group: group, Backup: backup,
	}); err != nil {
		return fmt.Errorf("bng_pppoe_group_set_backup: %w", err)
	}
	return nil
}

func (c *govppClient) PppoeGroupAnnounce(ctx context.Context, group string) error {
	if _, err := c.pppoe.BngPppoeGroupAnnounce(ctx, &bng_pppoe.BngPppoeGroupAnnounce{Group: group}); err != nil {
		return fmt.Errorf("bng_pppoe_group_announce: %w", err)
	}
	return nil
}

func (c *govppClient) PppoeGroupDump(ctx context.Context) ([]pppoeGroup, error) {
	stream, err := c.pppoe.BngPppoeGroupDump(ctx, &bng_pppoe.BngPppoeGroupDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_group_dump: %w", err)
	}
	var out []pppoeGroup
	for {
		det, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_pppoe_group_dump: %w", err)
		}
		out = append(out, pppoeGroup{Name: trimAPIString(det.Group), Backup: det.Backup, Sessions: det.Sessions})
	}
}

func (c *govppClient) PppoeSessionDump(ctx context.Context) ([]pppoeHeld, error) {
	stream, err := c.pppoe.BngPppoeSessionDump(ctx, &bng_pppoe.BngPppoeSessionDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
	}
	var out []pppoeHeld
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
		}
		out = append(out, pppoeHeld{pppoeDetail: pppoeDetailOf(d), Index: d.SessionIndex})
	}
}

// PppoeSessionCounters reads the counters of the sessions at the
// indexes given, in the one dump that names them (bng_pppoe 2.3, ADR
// 0097), by index; an index the plugin holds no session at is absent
// from the answer. The plugin's per-thread counters are summed by the
// plugin before they reach the API.
func (c *govppClient) PppoeSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]pppoeCounters, error) {
	stream, err := c.pppoe.BngPppoeSessionDump(ctx, &bng_pppoe.BngPppoeSessionDump{ByIndex: true, SessionIndexes: indexes})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
	}
	out := make(map[uint32]pppoeCounters, len(indexes))
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
		}
		out[d.SessionIndex] = pppoeCountersOf(d)
	}
}

func pppoeCountersOf(d *bng_pppoe.BngPppoeSessionDetails) pppoeCounters {
	return pppoeCounters{SessionID: d.SessionID, ClientMAC: d.ClientMac.String(),
		RxPackets: d.RxPackets, RxBytes: d.RxBytes, TxPackets: d.TxPackets, TxBytes: d.TxBytes,
		Rx6Packets: d.Rx6Packets, Rx6Bytes: d.Rx6Bytes, Tx6Packets: d.Tx6Packets, Tx6Bytes: d.Tx6Bytes,
		Up: policerCountersOf(d.UpCounters), Down: policerCountersOf(d.DownCounters),
		Sched: schedulerCountersOf(d.DownSchedCounters)}
}

// PppoeSessionsShow reads the whole dump for the pppoe-sessions show:
// the detail, the echo state and the counters of every session.
func (c *govppClient) PppoeSessionsShow(ctx context.Context) ([]pppoeShown, error) {
	stream, err := c.pppoe.BngPppoeSessionDump(ctx, &bng_pppoe.BngPppoeSessionDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
	}
	var out []pppoeShown
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_pppoe_session_dump: %w", err)
		}
		out = append(out, pppoeShown{pppoeDetail: pppoeDetailOf(d), Counters: pppoeCountersOf(d),
			EchoState: pppoeEchoState{Missed: d.EchoMissed, TimedOut: d.EchoTimedOut, Sent: d.EchoSent, TimeoutsReported: d.EchoTimeoutsReported}})
	}
}

// PppoeInterfaceDump is the backup gate as the plugin holds it: the
// interfaces marked backup (api 1.3).
// WatchPppoeKeepalives registers for bng_pppoe's keepalive events and
// hands them over as they arrive until ctx ends; the channel closes
// with the watch. Registration follows the watch so no event is lost
// between the two.
func (c *govppClient) WatchPppoeKeepalives(ctx context.Context) (<-chan pppoeKeepalive, error) {
	w, err := c.conn.WatchEvent(ctx, &bng_pppoe.BngPppoeKeepaliveEvent{})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_keepalive_event: %w", err)
	}
	if _, err := c.pppoe.WantBngPppoeKeepaliveEvents(ctx, &bng_pppoe.WantBngPppoeKeepaliveEvents{
		EnableDisable: true, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_bng_pppoe_keepalive_events: %w", err)
	}
	out := make(chan pppoeKeepalive, 64)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*bng_pppoe.BngPppoeKeepaliveEvent)
			if !ok {
				continue
			}
			out <- pppoeKeepalive{SessionID: e.SessionID, ClientMAC: e.ClientMac.String(),
				EncapSwIfIndex: uint32(e.EncapSwIfIndex), Missed: e.Missed}
		}
	}()
	return out, nil
}
