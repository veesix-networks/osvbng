// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"os"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// ipoeDetail is one session as bng_ipoe holds it (ADR 0036), the add's
// input and the dump's shape. Interface indices stay inside the driver.
type ipoeDetail struct {
	ClientMAC, LocalMAC string
	EncapSwIfIndex      uint32
	Outer, Inner, TPID  uint16
	IPv4                string
	// The IPv6 members (ADR 0042 point 1), "" for none: the IA_NA
	// address, the delegated prefix with its length, the client's
	// link-local (carried for the dump, never a lookup key).
	IPv6            string
	DelegatedPrefix string
	LinkLocal       string
	TableID         uint32
	// The TCP MSS clamp per family as programmed (ADR 0043), 0 for none.
	MSS4, MSS6 uint16
	// The framed routes as framedRoutesText renders them (ADR 0038
	// point 4), "" for none.
	FramedRoutes string
	// The policer per direction as programmed (ADR 0060), the zero
	// value for none.
	UpPolicer, DownPolicer policerArgs
	// The downstream scheduler as programmed (ADR 0060 point 4), the
	// zero value for none.
	DownScheduler schedulerArgs
	// The session's group as the plugin's gate names it (bng_ipoe 1.10),
	// the Srg entity id, "" for a session of no group; and its BFD
	// session (ADR 0109), the zero value for none.
	Group string
	Bfd   bfdArgs
	// The add puts the session back after the dataplane lost its
	// forwarding state (rfc5880 6.8.15; bng_ipoe 1.11): its BFD session
	// starts with Diag 4. An instruction of the one add that makes the
	// BFD session, never state: the dump does not carry it and no
	// comparison reads it.
	BfdForwardingReset bool
}

// bfdArgs is a session's BFD session as the add programs it (contract
// v0.23 SubscriberBfd; ADR 0109): comparable, so an unchanged re-assert
// is no call (rule 12).
type bfdArgs struct {
	Enabled         bool
	Discriminator   uint32
	LocalAddress    string
	DesiredMinTxMs  uint32
	RequiredMinRxMs uint32
	DetectMult      uint8
}

// bfdArgsOf is the entity's BFD member as the plugin takes it; the
// zero value for a session without one.
func bfdArgsOf(b *upv1.SubscriberBfd) bfdArgs {
	if b == nil {
		return bfdArgs{}
	}
	return bfdArgs{Enabled: true, Discriminator: b.GetLocalDiscriminator(), LocalAddress: b.GetLocalAddress(),
		DesiredMinTxMs: b.GetDesiredMinTxMs(), RequiredMinRxMs: b.GetRequiredMinRxMs(), DetectMult: uint8(b.GetDetectMultiplier())}
}

// bfdHeld is a session's BFD session as the plugin holds it, read with
// the counters. States and diagnostics are rfc5880 4.1's numbers.
type bfdHeld struct {
	Enabled                         bool
	State, RemoteState              uint8
	LocalDiag, RemoteDiag           uint8
	LocalDiscr, RemoteDiscr         uint32
	TxIntervalUs, DetectionTimeUs   uint32
	DetectMult, RemoteDetectMult    uint8
	LastChangeSecondsAgo            uint32
	RxPackets, TxPackets, RxDropped uint64
	DownCount                       uint32
}

// ipoeBfdEvent is the plugin's report of a session's BFD state change,
// by the plugin's own name for the session.
type ipoeBfdEvent struct {
	ipoeKey
	State, PreviousState, RemoteState uint8
	LocalDiag, RemoteDiag             uint8
}

// ipoeKey is how the plugin names a session: the circuit it was learnt
// on and the client's addresses, IPv4 and IPv6 ("" when absent; a
// PD-only session is named by its prefix).
type ipoeKey struct {
	SwIfIndex       uint32
	IPv4            string
	IPv6            string
	DelegatedPrefix string
}

// ipoeHeld is a session as the plugin holds it, with the index that
// names it there: this VPP's own, never leaving the driver (rule 5).
type ipoeHeld struct {
	ipoeDetail
	Index uint32
}

// ipoeCounters is one session's cumulative counters as the plugin
// holds them (rx what the subscriber sent through the filter, tx what
// was encapsulated toward it, IP bytes both ways), by its key.
type ipoeCounters struct {
	ipoeKey
	RxPackets, RxBytes, TxPackets, TxBytes     uint64
	Rx6Packets, Rx6Bytes, Tx6Packets, Tx6Bytes uint64
	// The policers' per-color counters (ADR 0060; QOS-43), zero for
	// an unpoliced direction, and the scheduler's per class, zero for
	// an unshaped session.
	Up, Down policerCounters
	Sched    schedulerCounters
	// The session's BFD session as held (ADR 0109), and the packets it
	// sent to its own address on UDP 3785 that were forwarded back.
	Bfd            bfdHeld
	ProbeReflected uint64
}

// ip6Fields turns the detail's IPv6 members into the plugin's fields;
// an empty member is the plugin's "none" (:: and length 0).
func ip6Fields(s *ipoeDetail) (addr, ll ip_types.IP6Address, pd ip_types.IP6Prefix, err error) {
	if s.IPv6 != "" {
		if addr, err = ip_types.ParseIP6Address(s.IPv6); err != nil {
			return addr, ll, pd, fmt.Errorf("ipoe session: ipv6 address %q: %w", s.IPv6, err)
		}
	}
	if s.LinkLocal != "" {
		if ll, err = ip_types.ParseIP6Address(s.LinkLocal); err != nil {
			return addr, ll, pd, fmt.Errorf("ipoe session: link-local %q: %w", s.LinkLocal, err)
		}
	}
	if s.DelegatedPrefix != "" {
		if pd, err = ip_types.ParseIP6Prefix(s.DelegatedPrefix); err != nil {
			return addr, ll, pd, fmt.Errorf("ipoe session: delegated prefix %q: %w", s.DelegatedPrefix, err)
		}
	}
	return addr, ll, pd, nil
}

// ip6Text is the dump's side of ip6Fields.
func ip6Text(addr ip_types.IP6Address, pd ip_types.IP6Prefix) (string, string) {
	var ipv6, prefix string
	if addr != (ip_types.IP6Address{}) {
		ipv6 = addr.String()
	}
	if pd.Len != 0 {
		prefix = pd.String()
	}
	return ipv6, prefix
}

// IpoeSessionAdd programs a session, or gives the one its addresses
// name its new shape, and returns the plugin's index for it: the same
// index across a change in place, the name its counters are read by.
func (c *govppClient) IpoeSessionAdd(ctx context.Context, s *ipoeDetail) (uint32, error) {
	client, err := ethernet_types.ParseMacAddress(s.ClientMAC)
	if err != nil {
		return 0, fmt.Errorf("ipoe session: client mac %q: %w", s.ClientMAC, err)
	}
	local, err := ethernet_types.ParseMacAddress(s.LocalMAC)
	if err != nil {
		return 0, fmt.Errorf("ipoe session: local mac %q: %w", s.LocalMAC, err)
	}
	var ip ip_types.IP4Address
	if s.IPv4 != "" {
		if ip, err = ip_types.ParseIP4Address(s.IPv4); err != nil {
			return 0, fmt.Errorf("ipoe session: address %q: %w", s.IPv4, err)
		}
	}
	addr, ll, pd, err := ip6Fields(s)
	if err != nil {
		return 0, err
	}
	framed, err := framedRoutesArg(s.FramedRoutes)
	if err != nil {
		return 0, fmt.Errorf("ipoe session: %w", err)
	}
	var bfdLocal ip_types.IP4Address
	if s.Bfd.Enabled {
		if bfdLocal, err = ip_types.ParseIP4Address(s.Bfd.LocalAddress); err != nil {
			return 0, fmt.Errorf("ipoe session: bfd local address %q: %w", s.Bfd.LocalAddress, err)
		}
	}
	reply, err := c.ipoe.BngIpoeSessionAdd(ctx, &bng_ipoe.BngIpoeSessionAdd{
		Group:      s.Group,
		BfdEnabled: s.Bfd.Enabled, BfdLocalDiscriminator: s.Bfd.Discriminator, BfdLocalIP4: bfdLocal,
		BfdDesiredMinTxMs: s.Bfd.DesiredMinTxMs, BfdRequiredMinRxMs: s.Bfd.RequiredMinRxMs, BfdDetectMult: s.Bfd.DetectMult,
		BfdForwardingReset: s.Bfd.Enabled && s.BfdForwardingReset,
		ClientMac:          client, LocalMac: local,
		EncapSwIfIndex: interface_types.InterfaceIndex(s.EncapSwIfIndex),
		OuterVlan:      s.Outer, InnerVlan: s.Inner, OuterTpid: s.TPID,
		ClientIP4: ip, ClientIP6: addr, DelegatedPrefix: pd, ClientLl: ll,
		VrfID: s.TableID, Mss4: s.MSS4, Mss6: s.MSS6, FramedRoutes: framed,
		UpPolicer: policerAPI(s.UpPolicer), DownPolicer: policerAPI(s.DownPolicer),
		DownScheduler: schedulerAPI(s.DownScheduler),
	})
	if err != nil {
		return 0, fmt.Errorf("bng_ipoe_session_add: %w", err)
	}
	return reply.SessionIndex, nil
}

// IpoeSessionDel deletes by the plugin's identity: the IPv4 address
// when the session has one, else the IPv6 address or the delegated
// prefix, as the add gave them.
func (c *govppClient) IpoeSessionDel(ctx context.Context, k ipoeKey) error {
	d := &ipoeDetail{EncapSwIfIndex: k.SwIfIndex, IPv4: k.IPv4, IPv6: k.IPv6, DelegatedPrefix: k.DelegatedPrefix}
	var ip ip_types.IP4Address
	var err error
	if k.IPv4 != "" {
		if ip, err = ip_types.ParseIP4Address(k.IPv4); err != nil {
			return fmt.Errorf("ipoe session: address %q: %w", k.IPv4, err)
		}
	}
	addr, _, pd, err := ip6Fields(d)
	if err != nil {
		return err
	}
	if _, err := c.ipoe.BngIpoeSessionDel(ctx, &bng_ipoe.BngIpoeSessionDel{
		EncapSwIfIndex: interface_types.InterfaceIndex(k.SwIfIndex), ClientIP4: ip,
		ClientIP6: addr, DelegatedPrefix: pd,
	}); err != nil {
		return fmt.Errorf("bng_ipoe_session_del: %w", err)
	}
	return nil
}

func (c *govppClient) IpoeInterfaceEnableDisable(ctx context.Context, swIfIndex uint32, enable bool) error {
	if _, err := c.ipoe.BngIpoeInterfaceEnableDisable(ctx, &bng_ipoe.BngIpoeInterfaceEnableDisable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Enable: enable,
	}); err != nil {
		return fmt.Errorf("bng_ipoe_interface_enable_disable: %w", err)
	}
	return nil
}

// IpoeInterfaceDump is every interface the anti-spoof node runs on.
func (c *govppClient) IpoeInterfaceDump(ctx context.Context) ([]uint32, error) {
	stream, err := c.ipoe.BngIpoeInterfaceDump(ctx, &bng_ipoe.BngIpoeInterfaceDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_interface_dump: %w", err)
	}
	var out []uint32
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_ipoe_interface_dump: %w", err)
		}
		out = append(out, uint32(d.SwIfIndex))
	}
}

func (c *govppClient) IpoeSessionDump(ctx context.Context) ([]ipoeHeld, error) {
	stream, err := c.ipoe.BngIpoeSessionDump(ctx, &bng_ipoe.BngIpoeSessionDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_session_dump: %w", err)
	}
	var out []ipoeHeld
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_ipoe_session_dump: %w", err)
		}
		ipv6, prefix := ip6Text(d.ClientIP6, d.DelegatedPrefix)
		det := ipoeDetail{
			ClientMAC: d.ClientMac.String(), LocalMAC: d.LocalMac.String(),
			EncapSwIfIndex: uint32(d.EncapSwIfIndex), Outer: d.OuterVlan, Inner: d.InnerVlan, TPID: d.OuterTpid,
			IPv6: ipv6, DelegatedPrefix: prefix, TableID: d.VrfID, MSS4: d.Mss4, MSS6: d.Mss6,
			FramedRoutes: framedRoutesOf(d.FramedRoutes),
			UpPolicer:    policerOf(d.UpPolicer), DownPolicer: policerOf(d.DownPolicer),
			DownScheduler: schedulerOf(d.DownScheduler),
			Group:         d.Group,
		}
		if d.BfdEnabled {
			det.Bfd = bfdArgs{Enabled: true, Discriminator: d.BfdLocalDiscriminator, LocalAddress: d.BfdLocalIP4.String(),
				DesiredMinTxMs: d.BfdDesiredMinTxMs, RequiredMinRxMs: d.BfdRequiredMinRxMs, DetectMult: d.BfdDetectMult}
		}
		if d.ClientIP4 != (ip_types.IP4Address{}) {
			det.IPv4 = d.ClientIP4.String()
		}
		if d.ClientLl != (ip_types.IP6Address{}) {
			det.LinkLocal = d.ClientLl.String()
		}
		out = append(out, ipoeHeld{ipoeDetail: det, Index: d.SessionIndex})
	}
}

// IpoeSessionCounters reads the counters of the sessions at the
// indexes given, in the one dump that names them (bng_ipoe 1.9, ADR
// 0097), by index; an index the plugin holds no session at is absent
// from the answer. The plugin's per-thread counters are summed by the
// plugin before they reach the API.
func (c *govppClient) IpoeSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]ipoeCounters, error) {
	stream, err := c.ipoe.BngIpoeSessionDump(ctx, &bng_ipoe.BngIpoeSessionDump{ByIndex: true, SessionIndexes: indexes})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_session_dump: %w", err)
	}
	out := make(map[uint32]ipoeCounters, len(indexes))
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_ipoe_session_dump: %w", err)
		}
		ipv6, prefix := ip6Text(d.ClientIP6, d.DelegatedPrefix)
		k := ipoeKey{SwIfIndex: uint32(d.EncapSwIfIndex), IPv6: ipv6, DelegatedPrefix: prefix}
		if d.ClientIP4 != (ip_types.IP4Address{}) {
			k.IPv4 = d.ClientIP4.String()
		}
		out[d.SessionIndex] = ipoeCounters{ipoeKey: k,
			RxPackets: d.RxPackets, RxBytes: d.RxBytes, TxPackets: d.TxPackets, TxBytes: d.TxBytes,
			Rx6Packets: d.Rx6Packets, Rx6Bytes: d.Rx6Bytes, Tx6Packets: d.Tx6Packets, Tx6Bytes: d.Tx6Bytes,
			Up: policerCountersOf(d.UpCounters), Down: policerCountersOf(d.DownCounters),
			Sched: schedulerCountersOf(d.DownSchedCounters),
			Bfd: bfdHeld{Enabled: d.BfdEnabled, State: d.BfdState, RemoteState: d.BfdRemoteState,
				LocalDiag: d.BfdLocalDiag, RemoteDiag: d.BfdRemoteDiag,
				LocalDiscr: d.BfdLocalDiscriminator, RemoteDiscr: d.BfdRemoteDiscriminator,
				TxIntervalUs: d.BfdTxIntervalUs, DetectionTimeUs: d.BfdDetectionTimeUs,
				DetectMult: d.BfdDetectMult, RemoteDetectMult: d.BfdRemoteDetectMult,
				LastChangeSecondsAgo: d.BfdLastChangeSecondsAgo,
				RxPackets:            d.BfdRxPackets, TxPackets: d.BfdTxPackets, RxDropped: d.BfdRxDropped,
				DownCount: d.BfdDownCount},
			ProbeReflected: d.ProbeReflectedPackets}
	}
}

// IpoeSetGroupBackup marks a group backup or active in bng_ipoe (1.10):
// the gate of its sessions' BFD (ADR 0109 point 4).
func (c *govppClient) IpoeSetGroupBackup(ctx context.Context, group string, backup bool) error {
	if _, err := c.ipoe.BngIpoeGroupSetBackup(ctx, &bng_ipoe.BngIpoeGroupSetBackup{
		Group: group, Backup: backup,
	}); err != nil {
		return fmt.Errorf("bng_ipoe_group_set_backup: %w", err)
	}
	return nil
}

// IpoeGroupDump is the gate as the plugin holds it: the groups marked
// backup, for adoption.
func (c *govppClient) IpoeGroupDump(ctx context.Context) ([]string, error) {
	stream, err := c.ipoe.BngIpoeGroupDump(ctx, &bng_ipoe.BngIpoeGroupDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_group_dump: %w", err)
	}
	var backup []string
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return backup, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_ipoe_group_dump: %w", err)
		}
		if d.Backup {
			backup = append(backup, d.Group)
		}
	}
}

// WatchIpoeBfd registers for bng_ipoe's BFD state events and hands them
// over as they arrive until ctx ends (WatchPppoeKeepalives' shape:
// registration follows the watch so no event is lost between the two).
func (c *govppClient) WatchIpoeBfd(ctx context.Context) (<-chan ipoeBfdEvent, error) {
	w, err := c.conn.WatchEvent(ctx, &bng_ipoe.BngIpoeBfdEvent{})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_bfd_event: %w", err)
	}
	if _, err := c.ipoe.WantBngIpoeBfdEvents(ctx, &bng_ipoe.WantBngIpoeBfdEvents{
		EnableDisable: true, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_bng_ipoe_bfd_events: %w", err)
	}
	out := make(chan ipoeBfdEvent, 256)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*bng_ipoe.BngIpoeBfdEvent)
			if !ok {
				continue
			}
			out <- ipoeBfdEvent{ipoeKey: ipoeKey{SwIfIndex: uint32(e.EncapSwIfIndex), IPv4: e.ClientIP4.String()},
				State: e.State, PreviousState: e.PreviousState, RemoteState: e.RemoteState,
				LocalDiag: e.LocalDiag, RemoteDiag: e.RemoteDiag}
		}
	}()
	return out, nil
}
