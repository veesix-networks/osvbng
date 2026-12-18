// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lcp"
)

// lcpPair is one linux-cp pair as the plugin holds it: the VPP
// interface, its tap's VPP index and the tap's kernel name.
type lcpPair struct {
	phy, host uint32
	name      string
}

// LcpPairAdd mirrors an interface into the kernel as a TAP named name
// in linux-cp's default namespace (the startup conf's `default netns`;
// lcp.rst: a TAP for a multipoint interface). The pair outlives no VPP:
// a new dataplane life recreates it (ADR 0038 point 10).
func (c *govppClient) LcpPairAdd(ctx context.Context, swIfIndex uint32, name string) error {
	if _, err := c.lcp.LcpItfPairAddDelV3(ctx, &lcp.LcpItfPairAddDelV3{
		IsAdd: true, SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		HostIfName: name, HostIfType: lcp.LCP_API_ITF_HOST_TAP,
	}); err != nil {
		return fmt.Errorf("lcp_itf_pair_add_del_v3: %w", err)
	}
	return nil
}

func (c *govppClient) LcpPairDel(ctx context.Context, swIfIndex uint32) error {
	if _, err := c.lcp.LcpItfPairAddDelV3(ctx, &lcp.LcpItfPairAddDelV3{
		IsAdd: false, SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	}); err != nil {
		return fmt.Errorf("lcp_itf_pair_add_del_v3: %w", err)
	}
	return nil
}

// LcpPairDump lists every pair, for adoption: an agent restart claims
// the taps it made instead of recreating them. It uses the v1 get:
// VPP 26.06's lcp_itf_pair_get_v2 answers a dump of all pairs with
// the v1 reply message (lcp_api.c, the sw_if_index ~0 branch), which a
// v2 client refuses (found by tests/03 on the first deploy).
func (c *govppClient) LcpPairDump(ctx context.Context) ([]lcpPair, error) {
	var out []lcpPair
	cursor := uint32(0)
	for {
		stream, err := c.lcp.LcpItfPairGet(ctx, &lcp.LcpItfPairGet{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("lcp_itf_pair_get: %w", err)
		}
		for {
			d, reply, err := stream.Recv()
			if err == io.EOF {
				return out, nil
			}
			// A long dump is paged (REPLY_AND_DETAILS_MACRO_END): the
			// reply's EAGAIN says the cursor is where to go on from.
			if reply != nil && errors.Is(err, api.EAGAIN) {
				cursor = reply.Cursor
				break
			}
			if err != nil {
				return nil, fmt.Errorf("lcp_itf_pair_get: %w", err)
			}
			out = append(out, lcpPair{phy: uint32(d.PhySwIfIndex), host: uint32(d.HostSwIfIndex),
				name: strings.TrimRight(d.HostIfName, "\x00")})
		}
	}
}

// LcpKernelResync has linux-cp's netlink listener read the kernel
// again (osvbng-vpp patch 0011): a dump of its links, addresses,
// neighbours and routes, the synchronization it runs by itself after
// a socket error. VPP answers at once and reads afterwards. A VPP
// with no listener loaded mirrors nothing, which is no error here.
func (c *govppClient) LcpKernelResync(ctx context.Context) error {
	if _, err := c.lcp.LcpKernelResync(ctx, &lcp.LcpKernelResync{}); err != nil && !errors.Is(err, api.FEATURE_DISABLED) {
		return fmt.Errorf("lcp_kernel_resync: %w", err)
	}
	return nil
}
