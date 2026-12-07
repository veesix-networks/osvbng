// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// bng_qos's own binapi (ADR 0060 point 5): the port trees. The policers
// and the schedulers ride the session plugins' messages (client_ipoe.go,
// client_pppoe.go) through bng_qos_types.

func (c *govppClient) QosPortSet(ctx context.Context, swIfIndex uint32, t portTreeArgs) error {
	groups := make([]bng_qos_types.BngQosSvlanGroup, 0, len(t.Groups))
	for _, g := range t.Groups {
		groups = append(groups, svlanGroupAPI(g))
	}
	if _, err := c.qos.BngQosPortSet(ctx, &bng_qos.BngQosPortSet{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		RateKbps:  t.RateKbps, BurstBytes: t.BurstBytes, Groups: groups,
	}); err != nil {
		return fmt.Errorf("bng_qos_port_set: %w", err)
	}
	return nil
}

func (c *govppClient) QosPortDel(ctx context.Context, swIfIndex uint32) error {
	if _, err := c.qos.BngQosPortDel(ctx, &bng_qos.BngQosPortDel{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	}); err != nil {
		return fmt.Errorf("bng_qos_port_del: %w", err)
	}
	return nil
}

func (c *govppClient) QosPortDump(ctx context.Context) ([]portTreeDetail, error) {
	stream, err := c.qos.BngQosPortDump(ctx, &bng_qos.BngQosPortDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_qos_port_dump: %w", err)
	}
	var out []portTreeDetail
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_qos_port_dump: %w", err)
		}
		t := portTreeArgs{RateKbps: d.RateKbps, BurstBytes: d.BurstBytes}
		for _, g := range d.Groups {
			t.Groups = append(t.Groups, svlanGroupOf(g.Config))
		}
		out = append(out, portTreeDetail{SwIfIndex: uint32(d.SwIfIndex), Tree: t})
	}
}

// svlanGroupAPI is the wire form of one group: the fixed array of
// ranges with the count in use.
func svlanGroupAPI(g svlanGroupArgs) bng_qos_types.BngQosSvlanGroup {
	out := bng_qos_types.BngQosSvlanGroup{RateKbps: g.RateKbps, BurstBytes: g.BurstBytes, Weight: g.Weight,
		NRanges: uint8(len(g.Ranges))}
	for i, r := range g.Ranges {
		if i >= len(out.Ranges) {
			break
		}
		out.Ranges[i] = bng_qos_types.BngQosVlanRange{Low: r.Low, High: r.High}
	}
	return out
}

// svlanGroupOf is the dump's side of svlanGroupAPI, so an adopted tree
// compares equal to the entity that names it.
func svlanGroupOf(g bng_qos_types.BngQosSvlanGroup) svlanGroupArgs {
	out := svlanGroupArgs{RateKbps: g.RateKbps, BurstBytes: g.BurstBytes, Weight: g.Weight}
	n := int(g.NRanges)
	if n > len(g.Ranges) {
		n = len(g.Ranges)
	}
	for i := 0; i < n; i++ {
		out.Ranges = append(out.Ranges, vlanRange{Low: g.Ranges[i].Low, High: g.Ranges[i].High})
	}
	return out
}
