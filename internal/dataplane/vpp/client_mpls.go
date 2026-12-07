// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/mpls"
)

// mplsTableName is the tag VPP shows for the default MPLS table, which
// is the one table the label routes of the kernel's one MPLS table map
// to (lcp_router_table_k2f); a VRF has no MPLS table of its own.
const mplsTableName = "osvbng:mpls"

// MplsTableAdd creates the default MPLS table (ADR 0057 point 5). VPP
// does not create it on demand: "The MPLS default table must also be
// explicitly created via the API" (mpls_api.c mpls_table_create), and
// an enable on an interface before it exists is refused with "No such
// FIB" (mpls/interface.c mpls_sw_interface_enable_disable). The API
// holds one lock however many times the table is added, so a repeat
// changes nothing; the driver still issues the call once per dataplane
// life (rule 12) and reads the table at adoption.
func (c *govppClient) MplsTableAdd(ctx context.Context) error {
	if _, err := c.mpls.MplsTableAddDel(ctx, &mpls.MplsTableAddDel{
		MtIsAdd: true, MtTable: mpls.MplsTable{MtTableID: 0, MtName: mplsTableName},
	}); err != nil {
		return fmt.Errorf("mpls_table_add_del: %w", err)
	}
	return nil
}

// MplsTableDump lists the MPLS tables VPP holds, for adoption.
func (c *govppClient) MplsTableDump(ctx context.Context) ([]uint32, error) {
	stream, err := c.mpls.MplsTableDump(ctx, &mpls.MplsTableDump{})
	if err != nil {
		return nil, fmt.Errorf("mpls_table_dump: %w", err)
	}
	var out []uint32
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("mpls_table_dump: %w", err)
		}
		out = append(out, d.MtTable.MtTableID)
	}
}

// SetMplsEnable turns MPLS on or off on an interface (ADR 0057 point
// 5). It is the one call a CoreInterface.mpls_enabled change makes once
// the table exists: linux-cp's MPLS sync copies the state to the
// interface's tap and writes the tap's input sysctl under lcp-sync
// (lcp_mpls_sync.c), so no kernel write per interface precedes it. The
// enable count is per interface, so a repeat changes nothing in VPP;
// the driver still issues the call only on a change (rule 12).
func (c *govppClient) SetMplsEnable(ctx context.Context, swIfIndex uint32, enable bool) error {
	if _, err := c.mpls.SwInterfaceSetMplsEnable(ctx, &mpls.SwInterfaceSetMplsEnable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex), Enable: enable,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_mpls_enable: %w", err)
	}
	return nil
}

// MplsInterfaceDump lists the interfaces with MPLS enabled, for
// adoption: a restarted agent reads the flag it set in an earlier life
// instead of re-asserting it.
func (c *govppClient) MplsInterfaceDump(ctx context.Context) ([]uint32, error) {
	stream, err := c.mpls.MplsInterfaceDump(ctx, &mpls.MplsInterfaceDump{
		SwIfIndex: interface_types.InterfaceIndex(^uint32(0)),
	})
	if err != nil {
		return nil, fmt.Errorf("mpls_interface_dump: %w", err)
	}
	var out []uint32
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("mpls_interface_dump: %w", err)
		}
		out = append(out, uint32(d.SwIfIndex))
	}
}
