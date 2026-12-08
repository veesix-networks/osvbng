// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"net"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2gw"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// L2gwCapabilities is bng_l2gw's own answer (bng_l2gw.api 1.0).
type L2gwCapabilities struct {
	APIVersion uint32
	// Punt: the trigger reaches bng_punt; false, an armed tuple's frames
	// drop, so a dhcp or packet circuit cannot make lines.
	Punt bool
}

// queryL2gwCapabilities asks bng_l2gw what it implements: an error or
// an answer without a version is the plugin's absence.
func queryL2gwCapabilities(ctx context.Context, conn api.Connection) (*L2gwCapabilities, error) {
	reply, err := bng_l2gw.NewServiceClient(conn).BngL2gwCapabilitiesGet(ctx, &bng_l2gw.BngL2gwCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2gw_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_l2gw_capabilities_get: answered no api version")
	}
	return &L2gwCapabilities{APIVersion: reply.APIVersion, Punt: reply.Punt}, nil
}

// l2gwArmArgs is one arming as bng_l2gw takes it: an interface's
// S-VLANs on which a tuple's first frame is punted (design/l2gw.md).
type l2gwArmArgs struct {
	SwIfIndex             uint32
	OuterFirst, OuterLast uint16
	TwoTags               bool
	Mode                  uint8
}

// The plugin's arming modes (bng_l2gw.h).
const (
	l2gwModeDHCP   = 1
	l2gwModePacket = 2
)

// l2gwLineArgs is one line as bng_l2gw takes it. The access tuple is
// its key in the plugin: an add naming one that exists is its new shape
// (rule 12).
type l2gwLineArgs struct {
	SwIfIndex             uint32
	OuterFirst, OuterLast uint16
	Inner                 uint16
	OuterTpid             uint16
	Transparent           bool
	HandoffSwIfIndex      uint32
	HandoffNTags          uint8
	HandoffOuter          uint16
	HandoffInner          uint16
	HandoffOuterTpid      uint16
	Group                 string
	ClientMAC             net.HardwareAddr
}

// l2gwCounters is one line's counters as the dump keys them.
type l2gwCounters struct {
	SwIfIndex              uint32
	Outer, Inner           uint16
	Transparent            bool
	UpPackets, UpBytes     uint64
	DownPackets, DownBytes uint64
}

func (c *govppClient) L2gwArm(ctx context.Context, a l2gwArmArgs, isAdd bool) error {
	if _, err := c.l2gw.BngL2gwArmAddDel(ctx, &bng_l2gw.BngL2gwArmAddDel{
		IsAdd: isAdd, SwIfIndex: interface_types.InterfaceIndex(a.SwIfIndex),
		OuterFirst: a.OuterFirst, OuterLast: a.OuterLast, TwoTags: a.TwoTags, Mode: a.Mode,
	}); err != nil {
		return fmt.Errorf("bng_l2gw_arm_add_del: %w", err)
	}
	return nil
}

func (c *govppClient) L2gwLineAdd(ctx context.Context, a l2gwLineArgs) error {
	m := &bng_l2gw.BngL2gwLineAdd{
		SwIfIndex: interface_types.InterfaceIndex(a.SwIfIndex), OuterFirst: a.OuterFirst, OuterLast: a.OuterLast,
		Inner: a.Inner, OuterTpid: a.OuterTpid, Transparent: a.Transparent,
		HandoffSwIfIndex: interface_types.InterfaceIndex(a.HandoffSwIfIndex), HandoffNTags: a.HandoffNTags,
		HandoffOuter: a.HandoffOuter, HandoffInner: a.HandoffInner, HandoffOuterTpid: a.HandoffOuterTpid,
		Group: a.Group,
	}
	if len(a.ClientMAC) == 6 {
		m.HasClientMac = true
		m.ClientMac = ethernet_types.MacAddress(a.ClientMAC)
	}
	if _, err := c.l2gw.BngL2gwLineAdd(ctx, m); err != nil {
		return fmt.Errorf("bng_l2gw_line_add: %w", err)
	}
	return nil
}

func (c *govppClient) L2gwLineDel(ctx context.Context, swIfIndex uint32, outer, inner uint16, transparent bool) error {
	if _, err := c.l2gw.BngL2gwLineDel(ctx, &bng_l2gw.BngL2gwLineDel{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Outer: outer, Inner: inner, Transparent: transparent,
	}); err != nil {
		return fmt.Errorf("bng_l2gw_line_del: %w", err)
	}
	return nil
}

func (c *govppClient) L2gwGroupSet(ctx context.Context, name string, active bool) error {
	if _, err := c.l2gw.BngL2gwGroupSet(ctx, &bng_l2gw.BngL2gwGroupSet{Name: name, IsActive: active}); err != nil {
		return fmt.Errorf("bng_l2gw_group_set: %w", err)
	}
	return nil
}

// L2gwLineCounters reads one line's counters with the dump that names
// its access tuple (bng_l2gw 1.1, ADR 0097), read to the stream's end
// as IpoeSessionCounters does.
func (c *govppClient) L2gwLineCounters(ctx context.Context, k l2gwKey) (l2gwCounters, bool, error) {
	stream, err := c.l2gw.BngL2gwLineCountersDump(ctx, &bng_l2gw.BngL2gwLineCountersDump{
		ByLine: true, SwIfIndex: interface_types.InterfaceIndex(k.SwIfIndex),
		Outer: k.Outer, Inner: k.Inner, Transparent: k.Transparent,
	})
	if err != nil {
		return l2gwCounters{}, false, fmt.Errorf("bng_l2gw_line_counters_dump: %w", err)
	}
	var out l2gwCounters
	found := false
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, found, nil
		}
		if err != nil {
			return l2gwCounters{}, false, fmt.Errorf("bng_l2gw_line_counters_dump: %w", err)
		}
		out, found = l2gwCounters{SwIfIndex: uint32(d.SwIfIndex), Outer: d.Outer, Inner: d.Inner,
			Transparent: d.Transparent, UpPackets: d.UpPackets, UpBytes: d.UpBytes,
			DownPackets: d.DownPackets, DownBytes: d.DownBytes}, true
	}
}
