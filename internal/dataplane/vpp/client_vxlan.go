// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vxlan"
)

// messageTable is the part of a govpp connection that says whether the
// attached VPP knows a message, from the table its socket handshake
// read, with no round trip.
type messageTable interface {
	GetMessageID(msg api.Message) (uint16, error)
}

// queryVxlan reports whether this VPP terminates VXLAN as the driver
// programs it (ADR 0091 point 1): the vxlan plugin is loaded with
// osvbng-vpp's patch, whose decap into ethernet-input a stock plugin
// refuses. The plugin has no capability message, so the patch's own
// message in VPP's table is the answer: a stock VPP has the plugin's
// other messages and never advertises the transport. The same patch
// holds a tunnel with no remote (vxlan.api 2.3.0, vbng #633), what a
// terminator learned by EVPN needs, and no message tells the two
// apart: VPP 26.06 registers no module version (vl_msg_api_add_version
// has no caller, so api_versions answers an empty list), and the UP
// image carries the osvbng-vpp build it is pinned to.
func queryVxlan(conn api.Connection) error {
	t, ok := conn.(messageTable)
	if !ok {
		return errors.New("vxlan: the api connection cannot say which messages vpp knows")
	}
	if _, err := t.GetMessageID(&vxlan.VxlanTunnelUpdate{}); err != nil {
		return fmt.Errorf("vxlan_tunnel_update: %w", err)
	}
	return nil
}

// message is the add or the delete of the tunnel: VPP finds a tunnel to
// delete by the same decap key it was added with (vxlan.c
// vnet_vxlan_add_del_tunnel).
func (a vxlanArgs) message(isAdd bool) (*vxlan.VxlanAddDelTunnelV3, error) {
	src, dst, err := a.addresses()
	if err != nil {
		return nil, err
	}
	return &vxlan.VxlanAddDelTunnelV3{
		IsAdd: isAdd,
		// VPP numbers the tunnel (~0) and the number names nothing
		// outside this driver (rule 5): the terminator is found again by
		// the tag carrying its id.
		Instance:   ^uint32(0),
		SrcAddress: src,
		DstAddress: dst,
		SrcPort:    a.SrcPort,
		DstPort:    a.DstPort,
		// A unicast remote names no multicast interface.
		McastSwIfIndex: ^interface_types.InterfaceIndex(0),
		EncapVrfID:     a.Table,
		DecapNextIndex: a.DecapNext,
		Vni:            a.VNI,
		// An Ethernet interface (is_l3 false): the circuits inside are
		// its sub-interfaces by their tags, as on a port.
		IsL3: false,
	}, nil
}

// addresses is the tunnel's two ends as the messages carry them. No
// remote (Dst empty) is the zero address of the local's family, which
// the patch holds as a tunnel that decapsulates nothing and sends
// nothing (vxlan.c VXLAN_KEY_NO_REMOTE); the add, the delete and the
// update name it so.
func (a vxlanArgs) addresses() (src, dst ip_types.Address, err error) {
	if src, err = ip_types.ParseAddress(a.Src); err != nil {
		return src, dst, fmt.Errorf("local address %q: %w", a.Src, err)
	}
	if a.Dst == "" {
		return src, ip_types.Address{Af: src.Af}, nil
	}
	if dst, err = ip_types.ParseAddress(a.Dst); err != nil {
		return src, dst, fmt.Errorf("remote address %q: %w", a.Dst, err)
	}
	return src, dst, nil
}

// errTunnelExists is the add's TUNNEL_EXIST: a tunnel VPP holds has the
// key already (vnet_vxlan_add_del_tunnel), which the entity layer
// claims rather than fails on (createTerminator).
var errTunnelExists = errors.New("a tunnel holds the key already")

func (c *govppClient) VxlanTunnelAdd(ctx context.Context, a vxlanArgs) (uint32, error) {
	m, err := a.message(true)
	if err != nil {
		return 0, fmt.Errorf("vxlan_add_del_tunnel_v3: %w", err)
	}
	reply, err := c.vxlan.VxlanAddDelTunnelV3(ctx, m)
	if errors.Is(err, api.TUNNEL_EXIST) {
		return 0, fmt.Errorf("vxlan_add_del_tunnel_v3: %w", errTunnelExists)
	}
	if err != nil {
		return 0, fmt.Errorf("vxlan_add_del_tunnel_v3: %w", err)
	}
	return uint32(reply.SwIfIndex), nil
}

// VxlanTunnelDel deletes the tunnel under the key; VPP's NO_SUCH_ENTRY
// for a key it does not hold is the delete's success (rule 12: a delete
// of what is absent succeeds), so a delete whose reply was lost is not
// an error on its retry.
func (c *govppClient) VxlanTunnelDel(ctx context.Context, a vxlanArgs) error {
	m, err := a.message(false)
	if err != nil {
		return fmt.Errorf("vxlan_add_del_tunnel_v3 delete: %w", err)
	}
	if _, err := c.vxlan.VxlanAddDelTunnelV3(ctx, m); err != nil && !errors.Is(err, api.NO_SUCH_ENTRY) {
		return fmt.Errorf("vxlan_add_del_tunnel_v3 delete: %w", err)
	}
	return nil
}

// VxlanTunnelUpdate is the patch's in-place update of a tunnel's whole
// unicast key (patch 0009, VXL-11; vxlan.api 2.2.0): the decap entry is
// re-keyed and the encap rebuilt, the tunnel's interface, its
// sub-interfaces and everything on them kept, and the key it has
// already is success with nothing changed (rule 12). VPP resolves the
// encap table in the tunnel's own family and refuses a change of family
// (INVALID_ADDRESS_FAMILY), which the caller never sends (updatable).
func (c *govppClient) VxlanTunnelUpdate(ctx context.Context, swIfIndex uint32, a vxlanArgs) error {
	src, dst, err := a.addresses()
	if err != nil {
		return fmt.Errorf("vxlan_tunnel_update: %w", err)
	}
	if _, err := c.vxlan.VxlanTunnelUpdate(ctx, &vxlan.VxlanTunnelUpdate{
		SwIfIndex:  interface_types.InterfaceIndex(swIfIndex),
		SrcAddress: src, DstAddress: dst,
		SrcPort: a.SrcPort, DstPort: a.DstPort,
		EncapVrfID: a.Table, Vni: a.VNI,
	}); err != nil {
		return fmt.Errorf("vxlan_tunnel_update: %w", err)
	}
	return nil
}

// VxlanTunnelDump reads every tunnel VPP holds as the args that made
// it: the dump answers the encap table by its table id, the number the
// add took (vxlan_api.c send_vxlan_tunnel_v2_details).
func (c *govppClient) VxlanTunnelDump(ctx context.Context) (map[uint32]vxlanArgs, error) {
	stream, err := c.vxlan.VxlanTunnelV2Dump(ctx, &vxlan.VxlanTunnelV2Dump{SwIfIndex: ^interface_types.InterfaceIndex(0)})
	if err != nil {
		return nil, fmt.Errorf("vxlan_tunnel_v2_dump: %w", err)
	}
	out := map[uint32]vxlanArgs{}
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("vxlan_tunnel_v2_dump: %w", err)
		}
		a := vxlanArgs{Src: d.SrcAddress.String(), Dst: d.DstAddress.String(),
			SrcPort: d.SrcPort, DstPort: d.DstPort, Table: d.EncapVrfID, VNI: d.Vni, DecapNext: d.DecapNextIndex}
		// A tunnel with no remote dumps the zero address (2.3.0).
		if dst, err := netip.ParseAddr(a.Dst); err == nil && dst.IsUnspecified() {
			a.Dst = ""
		}
		out[uint32(d.SwIfIndex)] = a
	}
}
