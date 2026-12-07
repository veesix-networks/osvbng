// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package contract holds helpers shared by the CP and the UP agent for
// working with the SCi entity envelope. Entity identity on the wire is
// (type name, CP-allocated id) per the up-contract modeling rules; this
// is the one place that mapping is defined.
package contract

import (
	"fmt"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func EntityKey(e *upv1.Entity) (typeName, id string, err error) {
	switch k := e.GetKind().(type) {
	case *upv1.Entity_DataplanePort:
		return "dataplane_port", k.DataplanePort.GetId(), nil
	case *upv1.Entity_Vrf:
		return "vrf", k.Vrf.GetId(), nil
	case *upv1.Entity_CoreInterface:
		return "core_interface", k.CoreInterface.GetId(), nil
	case *upv1.Entity_AttachmentCircuit:
		return "attachment_circuit", k.AttachmentCircuit.GetId(), nil
	case *upv1.Entity_PuntPolicer:
		return "punt_policer", k.PuntPolicer.GetId(), nil
	case *upv1.Entity_L2GwCircuit:
		return "l2gw_circuit", k.L2GwCircuit.GetId(), nil
	case *upv1.Entity_SchedulerProfile:
		return "scheduler_profile", k.SchedulerProfile.GetId(), nil
	case *upv1.Entity_PortScheduler:
		return "port_scheduler", k.PortScheduler.GetId(), nil
	case *upv1.Entity_Acl:
		return "acl", k.Acl.GetId(), nil
	case *upv1.Entity_IpoeSession:
		return "ipoe_session", k.IpoeSession.GetId(), nil
	case *upv1.Entity_PppoeSession:
		return "pppoe_session", k.PppoeSession.GetId(), nil
	case *upv1.Entity_L2TpTunnel:
		return "l2tp_tunnel", k.L2TpTunnel.GetId(), nil
	case *upv1.Entity_L2TpSession:
		return "l2tp_session", k.L2TpSession.GetId(), nil
	case *upv1.Entity_NatPool:
		return "nat_pool", k.NatPool.GetId(), nil
	case *upv1.Entity_NatMapping:
		return "nat_mapping", k.NatMapping.GetId(), nil
	case *upv1.Entity_NatBypass:
		return "nat_bypass", k.NatBypass.GetId(), nil
	case *upv1.Entity_Srg:
		return "srg", k.Srg.GetId(), nil
	case *upv1.Entity_RoutingInstance:
		return "routing_instance", k.RoutingInstance.GetId(), nil
	case *upv1.Entity_BgpPeerGroup:
		return "bgp_peer_group", k.BgpPeerGroup.GetId(), nil
	case *upv1.Entity_BgpNeighbor:
		return "bgp_neighbor", k.BgpNeighbor.GetId(), nil
	case *upv1.Entity_PrefixSet:
		return "prefix_set", k.PrefixSet.GetId(), nil
	case *upv1.Entity_CommunitySet:
		return "community_set", k.CommunitySet.GetId(), nil
	case *upv1.Entity_AsPathSet:
		return "as_path_set", k.AsPathSet.GetId(), nil
	case *upv1.Entity_RoutePolicy:
		return "route_policy", k.RoutePolicy.GetId(), nil
	case *upv1.Entity_StaticRoute:
		return "static_route", k.StaticRoute.GetId(), nil
	case *upv1.Entity_OspfInstance:
		return "ospf_instance", k.OspfInstance.GetId(), nil
	case *upv1.Entity_Ospf6Instance:
		return "ospf6_instance", k.Ospf6Instance.GetId(), nil
	case *upv1.Entity_IsisInstance:
		return "isis_instance", k.IsisInstance.GetId(), nil
	case *upv1.Entity_LdpInstance:
		return "ldp_instance", k.LdpInstance.GetId(), nil
	case *upv1.Entity_DataplaneLaunch:
		return "dataplane_launch", k.DataplaneLaunch.GetId(), nil
	case *upv1.Entity_VxlanTerminator:
		return "vxlan_terminator", k.VxlanTerminator.GetId(), nil
	default:
		return "", "", fmt.Errorf("unknown entity kind %T", e.GetKind())
	}
}
