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

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	interfaces "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip"
)

// The read side of the API: what adoption dumps from a live VPP to
// rebuild the registry without reprogramming (ADR 0022, UPS-11). The
// shapes are the driver's own, not binapi's, so the fake in tests and
// the entity layer never see VPP message types.

type ifDetail struct {
	Index, Sup   uint32
	Name, Tag    string
	DevType      string // the device class, "dpdk" for a DPDK port
	AdminUp      bool
	LinkUp       bool // the hardware link, a DPDK port's link source
	MAC          net.HardwareAddr
	SubID        uint32
	NTags        uint8
	Outer, Inner uint16
	SubFlags     uint32
	MTU          uint32
}

type tableDetail struct {
	ID   uint32
	IP6  bool
	Name string
}

// Tags carry the contract id of the object that owns an interface, so
// an agent that restarts finds its circuits and core interfaces by
// identity instead of by a naming convention (v0 matched
// "parent.svlan" and paid for it; research/up-intended-state.md).
const tagPrefix = "osvbng:"

func tagFor(typeName, id string) (string, error) {
	tag := tagPrefix + typeName + ":" + id
	if len(tag) > 63 {
		return "", fmt.Errorf("%s %s: id too long to tag (%d bytes, 63 allowed)", typeName, id, len(tag))
	}
	return tag, nil
}

func parseTag(tag string) (typeName, id string, ok bool) {
	rest, found := strings.CutPrefix(tag, tagPrefix)
	if !found {
		return "", "", false
	}
	typeName, id, ok = strings.Cut(rest, ":")
	return typeName, id, ok && typeName != "" && id != ""
}

// VRF tables are named for their contract id for the same reason.
func vrfTableName(id string) string { return tagPrefix + "vrf:" + id }

func vrfIDFromTableName(name string) (string, bool) {
	typeName, id, ok := parseTag(name)
	if !ok || typeName != "vrf" {
		return "", false
	}
	return id, true
}

func (c *govppClient) SetInterfaceTag(ctx context.Context, swIfIndex uint32, tag string) error {
	if _, err := c.ifc.SwInterfaceTagAddDel(ctx, &interfaces.SwInterfaceTagAddDel{
		IsAdd: true, SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Tag: tag,
	}); err != nil {
		return fmt.Errorf("sw_interface_tag_add_del: %w", err)
	}
	return nil
}

func (c *govppClient) DumpInterfaces(ctx context.Context) ([]ifDetail, error) {
	stream, err := c.ifc.SwInterfaceDump(ctx, &interfaces.SwInterfaceDump{
		SwIfIndex: ^interface_types.InterfaceIndex(0),
	})
	if err != nil {
		return nil, fmt.Errorf("sw_interface_dump: %w", err)
	}
	var out []ifDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("sw_interface_dump: %w", err)
		}
		mac := make(net.HardwareAddr, 6)
		copy(mac, d.L2Address[:])
		det := ifDetail{
			Index: uint32(d.SwIfIndex), Sup: d.SupSwIfIndex,
			Name: strings.TrimRight(d.InterfaceName, "\x00"), Tag: strings.TrimRight(d.Tag, "\x00"),
			DevType:  strings.TrimRight(d.InterfaceDevType, "\x00"),
			AdminUp:  d.Flags&interface_types.IF_STATUS_API_FLAG_ADMIN_UP != 0,
			LinkUp:   d.Flags&interface_types.IF_STATUS_API_FLAG_LINK_UP != 0,
			MAC:      mac,
			SubID:    d.SubID,
			NTags:    d.SubNumberOfTags,
			Outer:    d.SubOuterVlanID,
			Inner:    d.SubInnerVlanID,
			SubFlags: uint32(d.SubIfFlags),
		}
		if len(d.Mtu) > 0 {
			det.MTU = d.Mtu[0]
		}
		out = append(out, det)
	}
}

func (c *govppClient) DumpTables(ctx context.Context) ([]tableDetail, error) {
	stream, err := c.ips.IPTableDump(ctx, &ip.IPTableDump{})
	if err != nil {
		return nil, fmt.Errorf("ip_table_dump: %w", err)
	}
	var out []tableDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("ip_table_dump: %w", err)
		}
		out = append(out, tableDetail{ID: d.Table.TableID, IP6: d.Table.IsIP6,
			Name: strings.TrimRight(d.Table.Name, "\x00")})
	}
}

func (c *govppClient) InterfaceTable(ctx context.Context, swIfIndex uint32) (uint32, error) {
	reply, err := c.ifc.SwInterfaceGetTable(ctx, &interfaces.SwInterfaceGetTable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	})
	if err != nil {
		return 0, fmt.Errorf("sw_interface_get_table: %w", err)
	}
	return reply.VrfID, nil
}

func (c *govppClient) DumpAddresses(ctx context.Context, swIfIndex uint32) ([]string, error) {
	var out []string
	for _, ip6 := range []bool{false, true} {
		stream, err := c.ips.IPAddressDump(ctx, &ip.IPAddressDump{
			SwIfIndex: interface_types.InterfaceIndex(swIfIndex), IsIPv6: ip6,
		})
		if err != nil {
			return nil, fmt.Errorf("ip_address_dump: %w", err)
		}
		for {
			d, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("ip_address_dump: %w", err)
			}
			out = append(out, d.Prefix.String())
		}
	}
	return out, nil
}

// DumpUnnumbered returns borrower to lender pairs.
func (c *govppClient) DumpUnnumbered(ctx context.Context) ([][2]uint32, error) {
	stream, err := c.ips.IPUnnumberedDump(ctx, &ip.IPUnnumberedDump{
		SwIfIndex: ^interface_types.InterfaceIndex(0),
	})
	if err != nil {
		return nil, fmt.Errorf("ip_unnumbered_dump: %w", err)
	}
	var out [][2]uint32
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("ip_unnumbered_dump: %w", err)
		}
		out = append(out, [2]uint32{uint32(d.SwIfIndex), uint32(d.IPSwIfIndex)})
	}
}

func (c *govppClient) DumpPuntRegistrations(ctx context.Context, swIfIndex uint32) ([]uint8, error) {
	stream, err := c.punt.BngPuntRegistrationDump(ctx, &bng_punt.BngPuntRegistrationDump{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	})
	if err != nil {
		return nil, fmt.Errorf("bng_punt_registration_dump: %w", err)
	}
	var out []uint8
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_punt_registration_dump: %w", err)
		}
		if uint32(d.SwIfIndex) == swIfIndex {
			out = append(out, d.Protocol)
		}
	}
}
