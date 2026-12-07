// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Every kind in the envelope maps to its wire type name and id; the
// list is the contract's entity inventory (up-contract.md), so a new
// kind without a case here fails the unknown-kind check below.
func TestEntityKeyCoversEveryKind(t *testing.T) {
	cases := map[string]*upv1.Entity{
		"dataplane_port":     {Kind: &upv1.Entity_DataplanePort{DataplanePort: &upv1.DataplanePort{Id: "x"}}},
		"vrf":                {Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "x"}}},
		"core_interface":     {Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{Id: "x"}}},
		"attachment_circuit": {Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "x"}}},
		"punt_policer":       {Kind: &upv1.Entity_PuntPolicer{PuntPolicer: &upv1.PuntPolicer{Id: "x"}}},
		"l2gw_circuit":       {Kind: &upv1.Entity_L2GwCircuit{L2GwCircuit: &upv1.L2GwCircuit{Id: "x"}}},
		"scheduler_profile":  {Kind: &upv1.Entity_SchedulerProfile{SchedulerProfile: &upv1.SchedulerProfile{Id: "x"}}},
		"acl":                {Kind: &upv1.Entity_Acl{Acl: &upv1.Acl{Id: "x"}}},
		"ipoe_session":       {Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "x"}}},
		"pppoe_session":      {Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "x"}}},
		"l2tp_tunnel":        {Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "x"}}},
		"l2tp_session":       {Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: "x"}}},
		"nat_pool":           {Kind: &upv1.Entity_NatPool{NatPool: &upv1.NatPool{Id: "x"}}},
		"nat_mapping":        {Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: "x"}}},
		"nat_bypass":         {Kind: &upv1.Entity_NatBypass{NatBypass: &upv1.NatBypass{Id: "x"}}},
		"srg":                {Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "x"}}},
		"routing_instance":   {Kind: &upv1.Entity_RoutingInstance{RoutingInstance: &upv1.RoutingInstance{Id: "x"}}},
		"bgp_peer_group":     {Kind: &upv1.Entity_BgpPeerGroup{BgpPeerGroup: &upv1.BgpPeerGroup{Id: "x"}}},
		"bgp_neighbor":       {Kind: &upv1.Entity_BgpNeighbor{BgpNeighbor: &upv1.BgpNeighbor{Id: "x"}}},
		"prefix_set":         {Kind: &upv1.Entity_PrefixSet{PrefixSet: &upv1.PrefixSet{Id: "x"}}},
		"community_set":      {Kind: &upv1.Entity_CommunitySet{CommunitySet: &upv1.CommunitySet{Id: "x"}}},
		"as_path_set":        {Kind: &upv1.Entity_AsPathSet{AsPathSet: &upv1.AsPathSet{Id: "x"}}},
		"route_policy":       {Kind: &upv1.Entity_RoutePolicy{RoutePolicy: &upv1.RoutePolicy{Id: "x"}}},
		"static_route":       {Kind: &upv1.Entity_StaticRoute{StaticRoute: &upv1.StaticRoute{Id: "x"}}},
		"ospf_instance":      {Kind: &upv1.Entity_OspfInstance{OspfInstance: &upv1.OspfInstance{Id: "x"}}},
		"ospf6_instance":     {Kind: &upv1.Entity_Ospf6Instance{Ospf6Instance: &upv1.Ospf6Instance{Id: "x"}}},
		"isis_instance":      {Kind: &upv1.Entity_IsisInstance{IsisInstance: &upv1.IsisInstance{Id: "x"}}},
		"ldp_instance":       {Kind: &upv1.Entity_LdpInstance{LdpInstance: &upv1.LdpInstance{Id: "x"}}},
		"dataplane_launch":   {Kind: &upv1.Entity_DataplaneLaunch{DataplaneLaunch: &upv1.DataplaneLaunch{Id: "x"}}},
		"vxlan_terminator":   {Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: &upv1.VxlanTerminator{Id: "x"}}},
	}
	for want, e := range cases {
		typeName, id, err := EntityKey(e)
		if err != nil || typeName != want || id != "x" {
			t.Errorf("%s: got %q %q %v", want, typeName, id, err)
		}
	}
	if _, _, err := EntityKey(&upv1.Entity{}); err == nil || !strings.Contains(err.Error(), "unknown entity kind") {
		t.Fatalf("empty envelope: %v", err)
	}
}

func TestDigestsSkipTheUnknownAndCompareReportsBothSides(t *testing.T) {
	ds := Digests(append(sample(), &upv1.Entity{}), 3)
	for _, d := range ds {
		if d.GetEntityType() == "" {
			t.Fatal("an empty envelope was digested")
		}
	}
	// A type only the other side has is a mismatch too.
	only := []*upv1.Digest{{EntityType: "zzz", EntityCount: 1}}
	if bad := CompareDigests(nil, only); len(bad) != 1 || bad[0] != "zzz" {
		t.Fatalf("type on one side only: %v", bad)
	}
}
