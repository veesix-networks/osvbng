// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"

	interfaces "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vlib"
)

// ShowThreads is VPP's threads: the main one, the workers, and none of the
// type a plugin runs beside them.
func (c *govppClient) ShowThreads(ctx context.Context) ([]threadDetail, error) {
	reply, err := c.vlib.ShowThreads(ctx, &vlib.ShowThreads{})
	if err != nil {
		return nil, fmt.Errorf("show_threads: %w", err)
	}
	var out []threadDetail
	for _, t := range reply.ThreadData {
		if t.ID == 0 || t.Type == "workers" {
			out = append(out, threadDetail{Index: t.ID, CPU: t.CPUID, Worker: t.Type == "workers"})
		}
	}
	return out, nil
}

// RxPlacement is an interface's receive queues, each with the index of the
// thread that polls it.
func (c *govppClient) RxPlacement(ctx context.Context, swIfIndex uint32) ([]rxPlacement, error) {
	stream, err := c.ifc.SwInterfaceRxPlacementDump(ctx, &interfaces.SwInterfaceRxPlacementDump{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex)})
	if err != nil {
		return nil, fmt.Errorf("sw_interface_rx_placement_dump: %w", err)
	}
	var out []rxPlacement
	for {
		q, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("sw_interface_rx_placement_dump: %w", err)
		}
		out = append(out, rxPlacement{Queue: q.QueueID, Thread: q.WorkerID})
	}
}
