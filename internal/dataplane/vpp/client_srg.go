// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// srgAnnounceEntry is one announcement (ADR 0037): a gateway address
// of the group on a circuit with the exact tags to send it on. Never
// a subscriber's address: that frame is an address conflict for the
// subscriber (rfc5227 2.4).
type srgAnnounceEntry struct {
	swIfIndex    uint32
	outer, inner uint16
	outerTPID    uint16
	address      string
}

func (c *govppClient) SrgAddDel(ctx context.Context, name string, virtualMAC net.HardwareAddr,
	swIfIndices []uint32, isAdd bool) error {
	mac, err := ethernet_types.ParseMacAddress(virtualMAC.String())
	if err != nil {
		return fmt.Errorf("srg %s: virtual mac %q: %w", name, virtualMAC, err)
	}
	idx := make([]interface_types.InterfaceIndex, len(swIfIndices))
	for i, s := range swIfIndices {
		idx[i] = interface_types.InterfaceIndex(s)
	}
	if _, err := c.srg.BngSrgAddDel(ctx, &bng_srg.BngSrgAddDel{
		IsAdd: isAdd, Name: name, VirtualMac: mac,
		SwIfCount: uint32(len(idx)), SwIfIndices: idx,
	}); err != nil {
		return fmt.Errorf("bng_srg_add_del: %w", vmacRefused(err))
	}
	return nil
}

// errVmacRefused is bng_srg 1.4's UNSUPPORTED from an activation or
// an active group's change: a port of the group refused the virtual
// MAC as a hardware filter entry, and the group was left as it was
// (DPP-20, ADR 0052 point 10). The plugin's log names the device's
// error; the caller names the ports.
var errVmacRefused = errors.New("a port refuses the group's virtual mac (its hardware mac filter is full or it has none)")

func vmacRefused(err error) error {
	if errors.Is(err, api.UNSUPPORTED) {
		return fmt.Errorf("%w: %w", errVmacRefused, err)
	}
	return err
}

func (c *govppClient) SrgSetState(ctx context.Context, name string, active bool) error {
	if _, err := c.srg.BngSrgSetState(ctx, &bng_srg.BngSrgSetState{Name: name, IsActive: active}); err != nil {
		return fmt.Errorf("bng_srg_set_state: %w", vmacRefused(err))
	}
	return nil
}

func (c *govppClient) SrgGatewayAddDel(ctx context.Context, name, address string, isAdd bool) error {
	addr, err := ip_types.ParseAddress(address)
	if err != nil {
		return fmt.Errorf("srg %s: gateway %q: %w", name, address, err)
	}
	if _, err := c.srg.BngSrgGatewayAddDel(ctx, &bng_srg.BngSrgGatewayAddDel{
		Name: name, IsAdd: isAdd, Address: addr,
	}); err != nil {
		return fmt.Errorf("bng_srg_gateway_add_del: %w", err)
	}
	return nil
}

// srgLocal is one address a group owns on this member (contract v0.15,
// ADR 0069 point 2) as bng_srg holds it: the address in canonical
// form and this node's table for its network instance. The table
// number never leaves the driver (rule 5).
type srgLocal struct {
	table   uint32
	address string
}

func (c *govppClient) SrgLocalAddressAddDel(ctx context.Context, name string, local srgLocal, isAdd bool) error {
	addr, err := ip_types.ParseAddress(local.address)
	if err != nil {
		return fmt.Errorf("srg %s: local address %q: %w", name, local.address, err)
	}
	if _, err := c.srg.BngSrgLocalAddressAddDel(ctx, &bng_srg.BngSrgLocalAddressAddDel{
		Name: name, IsAdd: isAdd, TableID: local.table, Address: addr,
	}); err != nil {
		return fmt.Errorf("bng_srg_local_address_add_del: %w", err)
	}
	return nil
}

func (c *govppClient) SrgLocalAddresses(ctx context.Context, name string) ([]srgLocal, error) {
	stream, err := c.srg.BngSrgLocalAddressDump(ctx, &bng_srg.BngSrgLocalAddressDump{Name: name})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_local_address_dump: %w", err)
	}
	var out []srgLocal
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_srg_local_address_dump: %w", err)
		}
		out = append(out, srgLocal{table: d.TableID, address: d.Address.String()})
	}
}

// srgDetail is one group as VPP holds it: what adoption compares, and
// the sizes and counters the srg show passes through.
type srgDetail struct {
	name                 string
	vmac                 net.HardwareAddr
	active               bool
	interfaces, gateways uint32
	counters             srgCounters
}

// srgCounters is bng_srg's per-group counters as its dump names them
// (the columns of `show bng srg`).
type srgCounters struct {
	ArpReplied, ArpDroppedBackup, NaReplied, NaDroppedBackup uint64
	Announced, NaSent, AnnounceSkipped, MacAdds, MacRemoves  uint64
}

func (c *govppClient) SrgDump(ctx context.Context) ([]srgDetail, error) {
	stream, err := c.srg.BngSrgDump(ctx, &bng_srg.BngSrgDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_dump: %w", err)
	}
	var out []srgDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_srg_dump: %w", err)
		}
		mac, _ := net.ParseMAC(d.VirtualMac.String())
		out = append(out, srgDetail{name: strings.TrimRight(d.Name, "\x00"), vmac: mac, active: d.IsActive,
			interfaces: d.NInterfaces, gateways: d.NGateways,
			counters: srgCounters{ArpReplied: d.ArpReplied, ArpDroppedBackup: d.ArpDroppedBackup, NaReplied: d.NaReplied, NaDroppedBackup: d.NaDroppedBackup,
				Announced: d.GarpSent, NaSent: d.NaSent, AnnounceSkipped: d.AnnounceSkipped, MacAdds: d.MacAdds, MacRemoves: d.MacRemoves}})
	}
}

func (c *govppClient) SrgMembers(ctx context.Context, name string) ([]uint32, error) {
	stream, err := c.srg.BngSrgMemberDump(ctx, &bng_srg.BngSrgMemberDump{Name: name})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_member_dump: %w", err)
	}
	var out []uint32
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_srg_member_dump: %w", err)
		}
		out = append(out, uint32(d.SwIfIndex))
	}
}

func (c *govppClient) SrgGateways(ctx context.Context, name string) ([]string, error) {
	stream, err := c.srg.BngSrgGatewayDump(ctx, &bng_srg.BngSrgGatewayDump{Name: name})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_gateway_dump: %w", err)
	}
	var out []string
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_srg_gateway_dump: %w", err)
		}
		out = append(out, d.Address.String())
	}
}

func (c *govppClient) SrgAnnounce(ctx context.Context, name string, entries []srgAnnounceEntry) error {
	out := make([]bng_srg.BngSrgAnnounceEntry, 0, len(entries))
	for _, e := range entries {
		addr, err := ip_types.ParseAddress(e.address)
		if err != nil {
			return fmt.Errorf("srg %s: announce %q: %w", name, e.address, err)
		}
		out = append(out, bng_srg.BngSrgAnnounceEntry{
			SwIfIndex: interface_types.InterfaceIndex(e.swIfIndex),
			OuterVlan: e.outer, InnerVlan: e.inner, OuterTpid: e.outerTPID,
			IPAddress: addr,
		})
	}
	if _, err := c.srg.BngSrgAnnounce(ctx, &bng_srg.BngSrgAnnounce{
		Name: name, Count: uint32(len(out)), Entries: out,
	}); err != nil {
		return fmt.Errorf("bng_srg_announce: %w", err)
	}
	return nil
}

// raParams is a circuit's RA configuration as bng_srg takes it (ADR
// 0041 point 3): the entity's leaves, the DNS search list already
// encoded as rfc1035 labels (rfc8106 5.2), the MTU 0 for the UP's own.
type raParams struct {
	MaxInterval    uint16
	RouterLifetime uint16
	HopLimit       uint8
	MTU            uint32
	Managed, Other bool
	DNS            []string
	DNSSL          []byte
	// Prefixes: the Prefix Information options, a PPP link's SLAAC
	// /64 (ADR 0041 amendment point 1); an IPoE circuit has none.
	Prefixes []raPrefix
	// The neighbour probe of an Ethernet link (bng_srg 1.10; ADR 0105):
	// zero interval for none, else the subscriber's link-local as the
	// target and the misses at which the plugin reports it.
	ProbeInterval  uint16
	ProbeMaxMissed uint8
	ProbeTarget    string
}

// srgUnreachable is bng_srg's report of an Ethernet link whose
// subscriber missed its probes.
type srgUnreachable struct {
	SwIfIndex uint32
	ClientMAC string
	InnerVlan uint16
	Missed    uint32
}

// raTarget is the advertising interface an RA configuration is for
// (ADR 0041 amendment point 1): the circuit itself when sessionID is
// zero, else the PPP link framed in that session to clientMAC with the
// tags, which the plugin keys by (circuit, session id, MAC); or, with
// l2tp set, the PPP link of a session inside a tunnel.
type raTarget struct {
	swIfIndex    uint32
	sessionID    uint16
	clientMAC    string
	outer, inner uint16
	outerTPID    uint16
	// The link's group (bng_srg 1.5, ADR 0065 point 4), the identity
	// its RA is sourced from; "" on an ungrouped circuit.
	srg string
	// A session bng_l2tp terminates (bng_srg 1.7, ADR 0087 point 6),
	// named by bng_l2tp's index of it in this VPP life (rule 5: never
	// leaves the driver). Such a link has no circuit, MAC or tag: the
	// plugin reads none of the fields above but srg, which it requires.
	l2tp        bool
	l2tpSession uint32
	// One IPoE subscriber of the circuit with a prefix of its own
	// (bng_srg 1.9, ADR 0104; rfc8273): named by the circuit, clientMAC
	// and the tags with sessionID zero, its RA an Ethernet frame to
	// that MAC alone.
	ether bool
}

// raListener is one session the circuit's RA teaches (ADR 0041 point
// 2): the add sends the unicast RA to it at once, from the listener's
// group (bng_srg 1.5, ADR 0065 point 4).
type raListener struct {
	swIfIndex    uint32
	clientMAC    string
	linkLocal    string
	outer, inner uint16
	outerTPID    uint16
	srg          string
}

// ndDetail is one circuit the ND node runs on, with its RA parameters
// when it has them, as the dump reports for adoption.
type ndDetail struct {
	swIfIndex uint32
	ra        *raParams
	listeners uint32
}

func (c *govppClient) SrgNdEnableDisable(ctx context.Context, swIfIndex uint32, enable bool) error {
	if _, err := c.srg.BngSrgNdEnableDisable(ctx, &bng_srg.BngSrgNdEnableDisable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Enable: enable,
	}); err != nil {
		return fmt.Errorf("bng_srg_nd_enable_disable: %w", err)
	}
	return nil
}

func (c *govppClient) SrgRaConfig(ctx context.Context, t raTarget, ra *raParams, isAdd bool) error {
	msg := &bng_srg.BngSrgRaConfig{SwIfIndex: interface_types.InterfaceIndex(t.swIfIndex), IsAdd: isAdd,
		PppoeSessionID: t.sessionID, OuterVlan: t.outer, InnerVlan: t.inner, OuterTpid: t.outerTPID, SrgName: t.srg,
		L2tpLink: t.l2tp, L2tpSessionIndex: t.l2tpSession, EtherLink: t.ether}
	if t.sessionID != 0 || t.ether {
		mac, err := ethernet_types.ParseMacAddress(t.clientMAC)
		if err != nil {
			return fmt.Errorf("ra config: client mac %q: %w", t.clientMAC, err)
		}
		msg.ClientMac = mac
	}
	// The fixed-size arrays are slices in the binding, sized here.
	msg.Dnssl = make([]byte, raMaxDNSSL)
	msg.PrefixValid, msg.PrefixPreferred = make([]uint32, raMaxPrefixes), make([]uint32, raMaxPrefixes)
	msg.PrefixFlags = make([]byte, raMaxPrefixes)
	if isAdd {
		if len(ra.DNS) > len(msg.DNS) || len(ra.DNSSL) > raMaxDNSSL || len(ra.Prefixes) > raMaxPrefixes {
			return fmt.Errorf("ra config: %d dns servers, %d octets of search list and %d prefixes exceed the plugin's %d, %d and %d",
				len(ra.DNS), len(ra.DNSSL), len(ra.Prefixes), len(msg.DNS), raMaxDNSSL, raMaxPrefixes)
		}
		msg.MaxInterval, msg.RouterLifetime = ra.MaxInterval, ra.RouterLifetime
		msg.HopLimit, msg.Mtu, msg.Managed, msg.Other = ra.HopLimit, ra.MTU, ra.Managed, ra.Other
		for i, s := range ra.DNS {
			a, err := ip_types.ParseIP6Address(s)
			if err != nil {
				return fmt.Errorf("ra config: dns server %q: %w", s, err)
			}
			msg.DNS[i] = a
		}
		msg.NDNS = uint8(len(ra.DNS))
		copy(msg.Dnssl[:], ra.DNSSL)
		msg.DnsslLen = uint8(len(ra.DNSSL))
		// The flag byte is the option's own (rfc4861 4.6.2): L at 0x80,
		// A at 0x40, the rest reserved.
		for i, p := range ra.Prefixes {
			pfx, err := ip_types.ParseIP6Prefix(p.Prefix)
			if err != nil {
				return fmt.Errorf("ra config: prefix %q: %w", p.Prefix, err)
			}
			msg.Prefix[i] = pfx
			msg.PrefixValid[i], msg.PrefixPreferred[i] = p.Valid, p.Preferred
			if p.OnLink {
				msg.PrefixFlags[i] |= 0x80
			}
			if p.Autonomous {
				msg.PrefixFlags[i] |= 0x40
			}
		}
		msg.NPrefixes = uint8(len(ra.Prefixes))
		if ra.ProbeInterval != 0 {
			target, err := ip_types.ParseIP6Address(ra.ProbeTarget)
			if err != nil {
				return fmt.Errorf("ra config: probe target %q: %w", ra.ProbeTarget, err)
			}
			msg.ProbeInterval, msg.ProbeMaxMissed, msg.ProbeTarget = ra.ProbeInterval, ra.ProbeMaxMissed, target
		}
	}
	if _, err := c.srg.BngSrgRaConfig(ctx, msg); err != nil {
		return fmt.Errorf("bng_srg_ra_config: %w", err)
	}
	return nil
}

// WatchSrgUnreachable registers for bng_srg's unreachable events and
// hands them over as they arrive until ctx ends; the channel closes
// with the watch (WatchPppoeKeepalives' shape).
func (c *govppClient) WatchSrgUnreachable(ctx context.Context) (<-chan srgUnreachable, error) {
	w, err := c.conn.WatchEvent(ctx, &bng_srg.BngSrgUnreachableEvent{})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_unreachable_event: %w", err)
	}
	if _, err := c.srg.WantBngSrgUnreachableEvents(ctx, &bng_srg.WantBngSrgUnreachableEvents{
		EnableDisable: true, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_bng_srg_unreachable_events: %w", err)
	}
	out := make(chan srgUnreachable, 64)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*bng_srg.BngSrgUnreachableEvent)
			if !ok {
				continue
			}
			out <- srgUnreachable{SwIfIndex: uint32(e.SwIfIndex), ClientMAC: e.ClientMac.String(), InnerVlan: e.InnerVlan, Missed: e.Missed}
		}
	}()
	return out, nil
}

func (c *govppClient) SrgRaListenerAddDel(ctx context.Context, l raListener, isAdd bool) error {
	mac, err := ethernet_types.ParseMacAddress(l.clientMAC)
	if err != nil {
		return fmt.Errorf("ra listener: client mac %q: %w", l.clientMAC, err)
	}
	ll, err := ip_types.ParseIP6Address(l.linkLocal)
	if err != nil {
		return fmt.Errorf("ra listener: link-local %q: %w", l.linkLocal, err)
	}
	if _, err := c.srg.BngSrgRaListenerAddDel(ctx, &bng_srg.BngSrgRaListenerAddDel{
		SwIfIndex: interface_types.InterfaceIndex(l.swIfIndex), IsAdd: isAdd,
		ClientMac: mac, ClientLl: ll, OuterVlan: l.outer, InnerVlan: l.inner, OuterTpid: l.outerTPID, SrgName: l.srg,
	}); err != nil {
		return fmt.Errorf("bng_srg_ra_listener_add_del: %w", err)
	}
	return nil
}

func (c *govppClient) SrgNdDump(ctx context.Context) ([]ndDetail, error) {
	stream, err := c.srg.BngSrgNdDump(ctx, &bng_srg.BngSrgNdDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_nd_dump: %w", err)
	}
	var out []ndDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_srg_nd_dump: %w", err)
		}
		det := ndDetail{swIfIndex: uint32(d.SwIfIndex), listeners: d.Listeners}
		if d.RaConfigured {
			ra := &raParams{MaxInterval: d.MaxInterval, RouterLifetime: d.RouterLifetime,
				HopLimit: d.HopLimit, MTU: d.Mtu, Managed: d.Managed, Other: d.Other}
			for i := 0; i < int(d.NDNS) && i < len(d.DNS); i++ {
				ra.DNS = append(ra.DNS, d.DNS[i].String())
			}
			if n := int(d.DnsslLen); n > 0 && n <= len(d.Dnssl) {
				ra.DNSSL = append([]byte(nil), d.Dnssl[:n]...)
			}
			det.ra = ra
		}
		out = append(out, det)
	}
}
