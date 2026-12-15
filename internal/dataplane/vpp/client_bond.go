// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bond"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lacp"
)

// VPP's bonding and lacp plugin as the driver calls them (ADR 0111;
// research/port-aggregation.md "What VPP does, as read"). A bond's mode
// and hash are fixed by bond_create2 and a member's LACP flags by
// bond_add_member: neither has a set message, which is why the
// aggregation is a launch setting (aggregate.go).

// lacpMember is one member's LACP state as sw_interface_lacp_dump gives
// it: the actor's state bits and the partner it last heard.
type lacpMember struct {
	SwIfIndex     uint32
	ActorState    uint8
	PartnerSystem net.HardwareAddr
	PartnerKey    uint16
}

// The actor state bits the driver reads (lacp protocol.h
// foreach_lacp_state_flag): a member carries traffic once it both
// collects and distributes.
const (
	lacpCollecting   = 1 << 4
	lacpDistributing = 1 << 5
)

// CreateBond makes a bond with the mode, the hash and the MAC it keeps
// for its life, and returns its interface index.
func (c *govppClient) CreateBond(ctx context.Context, s aggSettings, mac net.HardwareAddr) (uint32, error) {
	req := &bond.BondCreate2{Mode: bond.BOND_API_MODE_LACP, Lb: bond.BOND_API_LB_ALGO_L34, UseCustomMac: true, ID: ^uint32(0)}
	if s.LagType == lagStatic {
		// STATIC is VPP's XOR: the hash over the members whose link
		// is up, no negotiation (ADR 0111 point 3).
		req.Mode = bond.BOND_API_MODE_XOR
	}
	switch s.Hash {
	case hashL2:
		req.Lb = bond.BOND_API_LB_ALGO_L2
	case hashL23:
		req.Lb = bond.BOND_API_LB_ALGO_L23
	}
	copy(req.MacAddress[:], mac)
	reply, err := c.bond.BondCreate2(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("bond_create2: %w", err)
	}
	return uint32(reply.SwIfIndex), nil
}

// AddBondMember adds an interface to a bond with its LACP flags.
func (c *govppClient) AddBondMember(ctx context.Context, bondIdx, member uint32, passive, longTimeout bool) error {
	if _, err := c.bond.BondAddMember(ctx, &bond.BondAddMember{
		SwIfIndex:     interface_types.InterfaceIndex(member),
		BondSwIfIndex: interface_types.InterfaceIndex(bondIdx),
		IsPassive:     passive,
		IsLongTimeout: longTimeout,
	}); err != nil {
		return fmt.Errorf("bond_add_member: %w", err)
	}
	return nil
}

// DumpBondMembers lists a bond's members by interface name.
func (c *govppClient) DumpBondMembers(ctx context.Context, bondIdx uint32) (map[string]uint32, error) {
	stream, err := c.bond.SwMemberInterfaceDump(ctx, &bond.SwMemberInterfaceDump{
		SwIfIndex: interface_types.InterfaceIndex(bondIdx),
	})
	if err != nil {
		return nil, fmt.Errorf("sw_member_interface_dump: %w", err)
	}
	out := map[string]uint32{}
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("sw_member_interface_dump: %w", err)
		}
		out[strings.TrimRight(d.InterfaceName, "\x00")] = uint32(d.SwIfIndex)
	}
}

// DumpLACP reads every LACP member's state. It fails on a dataplane
// without the lacp plugin, which is how the capability is answered.
func (c *govppClient) DumpLACP(ctx context.Context) ([]lacpMember, error) {
	stream, err := c.lacp.SwInterfaceLacpDump(ctx, &lacp.SwInterfaceLacpDump{})
	if err != nil {
		return nil, fmt.Errorf("sw_interface_lacp_dump: %w", err)
	}
	var out []lacpMember
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("sw_interface_lacp_dump: %w", err)
		}
		partner := make(net.HardwareAddr, 6)
		copy(partner, d.PartnerSystem[:])
		out = append(out, lacpMember{SwIfIndex: uint32(d.SwIfIndex), ActorState: d.ActorState,
			PartnerSystem: partner, PartnerKey: d.PartnerKey})
	}
}
