// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import upv1 "github.com/veesix-networks/osvbng/gen/up/v1"

const portType = "dataplane_port"

// aggregationConfig is a port's aggregation/config as the operator set
// it (ADR 0111 point 2): a leaf left unset is empty or nil here, since
// the tree is decoded without its defaults.
type aggregationConfig struct {
	LagType      string  `json:"lag-type"`
	Hash         string  `json:"hash"`
	LacpInterval string  `json:"lacp-interval"`
	LacpMode     string  `json:"lacp-mode"`
	MinLinks     *uint32 `json:"min-links"`
}

// set reports whether the operator set any leaf. A port with none is
// rendered with no aggregation: a UP whose node binds one device to
// the role takes it as the port it always was, and one whose node
// binds several aggregates them with the defaults (point 4).
func (a *aggregationConfig) set() bool {
	return a != nil && (a.LagType != "" || a.Hash != "" || a.LacpInterval != "" || a.LacpMode != "" || a.MinLinks != nil)
}

// portEntity renders one logical port as the DataplanePort placed on
// its UP (ADR 0052 point 4, DPP-1, DPP-3): the role name, as id and
// name, and the MTU, an unset leaf rendered as DefaultMTU so the UP
// never guesses. The devices the operator named for the role on this
// UP go to this UP alone (ADR 0127 points 1 and 2); none named leaves
// the role to the node's binding (ADR 0052 point 1). An aggregation
// the operator set is rendered with every leaf's default filled in,
// for the same reason the MTU is (AGG-5).
func portEntity(name string, mtu *uint32, flowControl bool, agg *aggregationConfig, devices []string) *upv1.Entity {
	e := &upv1.DataplanePort{Id: name, Name: name, Mtu: DefaultMTU, FlowControl: flowControl, Devices: devices}
	if mtu != nil {
		e.Mtu = *mtu
	}
	if agg.set() {
		a := &upv1.PortAggregation{
			LagType:      upv1.PortAggregation_LAG_TYPE_LACP,
			Hash:         upv1.PortAggregation_HASH_L34,
			LacpInterval: upv1.PortAggregation_LACP_INTERVAL_FAST,
			LacpMode:     upv1.PortAggregation_LACP_MODE_ACTIVE,
			MinLinks:     1,
		}
		if v, ok := upv1.PortAggregation_LagType_value["LAG_TYPE_"+agg.LagType]; ok {
			a.LagType = upv1.PortAggregation_LagType(v)
		}
		if v, ok := upv1.PortAggregation_Hash_value["HASH_"+agg.Hash]; ok {
			a.Hash = upv1.PortAggregation_Hash(v)
		}
		if v, ok := upv1.PortAggregation_LacpInterval_value["LACP_INTERVAL_"+agg.LacpInterval]; ok {
			a.LacpInterval = upv1.PortAggregation_LacpInterval(v)
		}
		if v, ok := upv1.PortAggregation_LacpMode_value["LACP_MODE_"+agg.LacpMode]; ok {
			a.LacpMode = upv1.PortAggregation_LacpMode(v)
		}
		if agg.MinLinks != nil {
			a.MinLinks = *agg.MinLinks
		}
		e.Aggregation = a
	}
	return &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: e}}
}

// aggregationRestarts reports whether a changed leaf of a port's
// aggregation is one the dataplane fixes when it makes the aggregate
// (ADR 0111 point 4, AGG-6): everything but min-links, which the UP
// keeps itself and applies live.
func aggregationRestarts(leaf string) bool {
	return leaf != "min-links"
}
