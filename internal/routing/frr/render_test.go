// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// -update rewrites the golden files from the renderer; the diff is then
// reviewed line by line against FRR's own running-config shapes.
var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("%s differs from the render (go test -run %s -update to rewrite, then review):\n%s", path, t.Name(), got)
	}
}

func ent(k any) *upv1.Entity {
	switch x := k.(type) {
	case *upv1.RoutingInstance:
		return &upv1.Entity{Kind: &upv1.Entity_RoutingInstance{RoutingInstance: x}}
	case *upv1.BgpPeerGroup:
		return &upv1.Entity{Kind: &upv1.Entity_BgpPeerGroup{BgpPeerGroup: x}}
	case *upv1.BgpNeighbor:
		return &upv1.Entity{Kind: &upv1.Entity_BgpNeighbor{BgpNeighbor: x}}
	case *upv1.PrefixSet:
		return &upv1.Entity{Kind: &upv1.Entity_PrefixSet{PrefixSet: x}}
	case *upv1.CommunitySet:
		return &upv1.Entity{Kind: &upv1.Entity_CommunitySet{CommunitySet: x}}
	case *upv1.AsPathSet:
		return &upv1.Entity{Kind: &upv1.Entity_AsPathSet{AsPathSet: x}}
	case *upv1.RoutePolicy:
		return &upv1.Entity{Kind: &upv1.Entity_RoutePolicy{RoutePolicy: x}}
	case *upv1.StaticRoute:
		return &upv1.Entity{Kind: &upv1.Entity_StaticRoute{StaticRoute: x}}
	case *upv1.OspfInstance:
		return &upv1.Entity{Kind: &upv1.Entity_OspfInstance{OspfInstance: x}}
	case *upv1.Ospf6Instance:
		return &upv1.Entity{Kind: &upv1.Entity_Ospf6Instance{Ospf6Instance: x}}
	case *upv1.IsisInstance:
		return &upv1.Entity{Kind: &upv1.Entity_IsisInstance{IsisInstance: x}}
	case *upv1.LdpInstance:
		return &upv1.Entity{Kind: &upv1.Entity_LdpInstance{LdpInstance: x}}
	}
	panic("not an entity")
}

func mustApply(t *testing.T, s *state, typeName, id string, k any) {
	t.Helper()
	if _, err := s.apply(typeName, id, ent(k)); err != nil {
		t.Fatal(err)
	}
}

const v4 = upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST

// labState is the step 8 lab's shape (design/routing.md, tests/03 at
// #175): iBGP from the loopback to the core with a peer group,
// OSPF on the core link with MD5 and a passive loopback, the routing
// policy objects the active and backup tags name, a VRF instance with
// its own BGP process, and static routes in both.
func labState(t *testing.T) *state {
	s := newState()
	s.hostname = "up1"
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
		Bgp: &upv1.Bgp{Asn: 65000, AddressFamilies: []*upv1.BgpAddressFamily{{Family: v4,
			Redistribute: []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_CONNECTED, Policy: "loopbacks"}}},
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN}, {Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_VPN}}}})
	mustApply(t, s, "bgp_peer_group", "default/core", &upv1.BgpPeerGroup{Id: "default/core", InstanceId: "default", Name: "core",
		RemoteAsn: 65000, Password: "s3cret", Bfd: true, Description: "core routers",
		AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4, NextHopSelf: true, ExportPolicy: "to-core"},
			// The VPN families on the default instance's peers (ADR 0057
			// point 1, rfc4760 8; rfc4659 3.4), printed by bgpd in its
			// order: ipv4 vpn between the unicast families, ipv6 vpn last.
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN}, {Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_VPN}}})
	// The member's own family block rides the group's activation
	// (FRR prints no second activate), so only its export policy is
	// rendered.
	mustApply(t, s, "bgp_neighbor", "default/10.254.0.100", &upv1.BgpNeighbor{Id: "default/10.254.0.100", InstanceId: "default",
		Address: "10.254.0.100", PeerGroup: "core", UpdateSourceInterfaceId: "lo0",
		AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4, ExportPolicy: "loopbacks"}}})
	mustApply(t, s, "bgp_neighbor", "default/10.100.1.2", &upv1.BgpNeighbor{Id: "default/10.100.1.2", InstanceId: "default",
		Address: "10.100.1.2", RemoteAsn: 65001,
		AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4, SendCommunity: upv1.BgpNeighborFamily_SEND_COMMUNITY_STANDARD,
			ImportPolicy: "from-transit", ExportPolicy: "to-core"}}})
	mustApply(t, s, "prefix_set", "pools", &upv1.PrefixSet{Id: "pools", Name: "pools", Entries: []*upv1.PrefixSetEntry{
		{Sequence: 20, Prefix: "100.64.0.0/10", Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, Ge: 16, Le: 24},
		{Sequence: 10, Prefix: "10.1.1.0/24", Action: upv1.PolicyAction_POLICY_ACTION_PERMIT}}})
	mustApply(t, s, "prefix_set", "v6", &upv1.PrefixSet{Id: "v6", Name: "v6", Entries: []*upv1.PrefixSetEntry{
		{Prefix: "2001:db8::/32", Action: upv1.PolicyAction_POLICY_ACTION_DENY}}})
	mustApply(t, s, "community_set", "blackhole", &upv1.CommunitySet{Id: "blackhole", Name: "blackhole",
		Kind: upv1.CommunitySet_KIND_STANDARD, Members: []string{"65535:666", "65000:666"}})
	mustApply(t, s, "community_set", "lc", &upv1.CommunitySet{Id: "lc", Name: "lc",
		Kind: upv1.CommunitySet_KIND_LARGE, Members: []string{"65000:1:1"}})
	mustApply(t, s, "community_set", "ext", &upv1.CommunitySet{Id: "ext", Name: "ext",
		Kind: upv1.CommunitySet_KIND_EXTENDED, Members: []string{"rt 65000:1"}})
	mustApply(t, s, "as_path_set", "transit", &upv1.AsPathSet{Id: "transit", Name: "transit", Entries: []*upv1.AsPathSetEntry{
		{Regex: "^65001_", Action: upv1.PolicyAction_POLICY_ACTION_PERMIT}}})
	mustApply(t, s, "route_policy", "pref-high", &upv1.RoutePolicy{Id: "pref-high", Name: "pref-high", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, SetLocalPreference: 200, SetCommunity: "65000:100", SetCommunityAdditive: true}}})
	mustApply(t, s, "route_policy", "pref-low", &upv1.RoutePolicy{Id: "pref-low", Name: "pref-low", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, SetLocalPreference: 50, SetAsPathPrepend: "65000 65000"}}})
	mustApply(t, s, "route_policy", "to-core", &upv1.RoutePolicy{Id: "to-core", Name: "to-core", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_DENY, MatchCommunitySet: "blackhole"},
		// The routes imported from the VPN peers, never re-advertised
		// in unicast (ADR 0058 amendment of 2026-11-16).
		{Sequence: 15, Action: upv1.PolicyAction_POLICY_ACTION_DENY, MatchSourceNetworkInstance: "default"},
		{Sequence: 20, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, MatchPrefixSet: "pools", SetCommunityDelete: "lc",
			SetOrigin: upv1.RoutePolicyStatement_ORIGIN_IGP, SetNextHop: "10.254.0.1"}}})
	mustApply(t, s, "route_policy", "from-transit", &upv1.RoutePolicy{Id: "from-transit", Name: "from-transit", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, MatchAsPathSet: "transit", MatchMetric: 10, MatchTag: 7,
			SetMetric: 20, SetWeight: 100, SetTag: 9, SetLargeCommunity: "65000:2:2", SetLargeCommunityAdditive: true,
			SetOrigin: upv1.RoutePolicyStatement_ORIGIN_INCOMPLETE},
		{Sequence: 20, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, MatchPrefixSet: "v6", MatchCommunitySet: "ext",
			SetNextHop: "2001:db8::1", SetOrigin: upv1.RoutePolicyStatement_ORIGIN_EGP}}})
	mustApply(t, s, "route_policy", "loopbacks", &upv1.RoutePolicy{Id: "loopbacks", Name: "loopbacks", Statements: []*upv1.RoutePolicyStatement{
		{Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, MatchCommunitySet: "lc"}}})
	mustApply(t, s, "ospf_instance", "default", &upv1.OspfInstance{Id: "default", RouterId: "10.254.0.1", LogAdjacencyChanges: true,
		ReferenceBandwidthMbps: 100000, MaximumPaths: 4, DefaultMetric: 10, Distance: 110,
		Redistribute:       []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_CONNECTED}},
		DefaultInformation: &upv1.OspfDefaultInformation{Originate: true, Always: true, Metric: 10, MetricType: 1},
		Areas: []*upv1.OspfArea{{Id: "0.0.0.0", Authentication: upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST,
			Interfaces: []*upv1.OspfInterface{
				{InterfaceId: "core0", Cost: 10, NetworkType: upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_POINT, Bfd: true,
					HelloIntervalSeconds: 1, DeadIntervalSeconds: 4, MtuIgnore: true, Priority: 5,
					AuthenticationKey: "md5key", AuthenticationKeyId: 1},
				{InterfaceId: "lo0", Passive: true},
			}},
			{Id: "0.0.0.1", Authentication: upv1.OspfAuthentication_OSPF_AUTHENTICATION_SIMPLE, Interfaces: []*upv1.OspfInterface{
				{InterfaceId: "core1", AuthenticationKey: "plain"},
				{InterfaceId: "core2", Authentication: upv1.OspfAuthentication_OSPF_AUTHENTICATION_NONE},
				{InterfaceId: "core3", Authentication: upv1.OspfAuthentication_OSPF_AUTHENTICATION_SIMPLE, AuthenticationKey: "k3"},
				{InterfaceId: "core4", Authentication: upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST,
					AuthenticationKey: "k4", AuthenticationKeyId: 4},
			}}}})
	// The VRF exports both families to VPN (ADR 0057 point 1 and its
	// amendment for vbng #403; rfc4659 2 allows the IPv6 family its own
	// RD): the same list both ways is bgpd's `rt vpn both`.
	mustApply(t, s, "routing_instance", "internet", &upv1.RoutingInstance{Id: "internet", VrfId: "internet", RouterId: "10.254.1.1",
		Bgp: &upv1.Bgp{Asn: 65000, GracefulRestart: true, AddressFamilies: []*upv1.BgpAddressFamily{
			{Family: v4, RouteDistinguisher: "65000:100", ImportRouteTargets: []string{"65000:100"}, ExportRouteTargets: []string{"65000:100"}},
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST, RouteDistinguisher: "65000:106", ImportRouteTargets: []string{"65000:100"}, ExportRouteTargets: []string{"65000:100"}}}}})
	mustApply(t, s, "bgp_neighbor", "internet/10.200.0.2", &upv1.BgpNeighbor{Id: "internet/10.200.0.2", InstanceId: "internet",
		Address: "10.200.0.2", RemoteAsn: 65002,
		AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4, SendCommunity: upv1.BgpNeighborFamily_SEND_COMMUNITY_LARGE}}})
	mustApply(t, s, "static_route", "default/0.0.0.0/0", &upv1.StaticRoute{Id: "default/0.0.0.0/0", Prefix: "0.0.0.0/0", NextHop: "10.100.1.2", Distance: 250, Tag: 5})
	mustApply(t, s, "static_route", "default/192.0.2.0/24", &upv1.StaticRoute{Id: "default/192.0.2.0/24", Prefix: "192.0.2.1/24", Blackhole: true})
	mustApply(t, s, "static_route", "internet/198.51.100.0/24", &upv1.StaticRoute{Id: "internet/198.51.100.0/24", VrfId: "internet",
		Prefix: "198.51.100.0/24", InterfaceId: "core9", Distance: 1})
	mustApply(t, s, "static_route", "internet/2001:db8:1::/48", &upv1.StaticRoute{Id: "internet/2001:db8:1::/48", VrfId: "internet",
		Prefix: "2001:db8:1::/48", NextHop: "2001:db8::2"})

	s.setGroupPrefixes("srg-1", []*upv1.SrgPrefix{
		{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high", BackupPolicy: "pref-low", AdvertiseWhenBackup: true},
		{Prefix: "10.1.2.0/24"},
	})
	s.setGroupPrefixes("srg-2", []*upv1.SrgPrefix{
		{Prefix: "100.64.0.0/16", VrfId: "internet", ActivePolicy: "pref-high"},
		{Prefix: "2001:db8:100::/48", VrfId: "internet"},
	})
	s.setGroupState("srg-1", true)
	s.setGroupState("srg-2", true)
	return s
}

// The whole lab shape renders to the reviewed golden file (ADR 0038
// points 5 and 11, research/routing.md option 13): `no bgp default
// ipv4-unicast` with per-family activation, GR only on the instance
// that asked, BFD only on the peer group that asked, one network line
// per group prefix with the active tag, a blackhole static per prefix,
// interface-mode OSPF only, sequences and static order as FRR prints.
func TestRenderLabGolden(t *testing.T) {
	s := labState(t)
	placed, errs := s.placePrefixes()
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	r := render(s, placed)
	if len(r.skipped) != 0 {
		t.Fatal(r.skipped)
	}
	golden(t, "lab.conf", r.conf)
}

// RT-4, RT-5 and RT-6: the state the dataplane holds the group in picks
// the tag. Backup with the flag advertises with the backup tag; backup
// without it keeps only the blackhole; a group whose state is not known
// yet advertises nothing (6.7.7: under Not-ready the UP may choose not
// to advertise); a prefix with no tag is advertised plainly.
func TestRenderGroupStates(t *testing.T) {
	s := labState(t)
	s.setGroupState("srg-1", false)
	s.setGroupState("srg-2", false)
	placed, _ := s.placePrefixes()
	golden(t, "backup.conf", render(s, placed).conf)

	conf := render(s, placed).conf
	for _, want := range []string{"  network 10.1.1.0/24 route-map pref-low\n", " ip route 100.64.0.0/16 blackhole\n", "ip route 10.1.2.0/24 blackhole\n"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("backup render lacks %q", want)
		}
	}
	for _, absent := range []string{"network 10.1.2.0/24", "network 100.64.0.0/16"} {
		if strings.Contains(conf, absent) {
			t.Fatalf("backup without the flag advertises %q", absent)
		}
	}
	// The flip touches the network lines only: every neighbor stays
	// active in its family.
	if !strings.Contains(conf, "  neighbor 10.200.0.2 activate\n") {
		t.Fatal("a vrf neighbor was deactivated by the group going backup")
	}

	u := newState()
	mustApply(t, u, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", Bgp: &upv1.Bgp{Asn: 65000}})
	u.setGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24"}})
	placed, _ = u.placePrefixes()
	conf = render(u, placed).conf
	if strings.Contains(conf, "network ") || !strings.Contains(conf, "ip route 10.1.1.0/24 blackhole") {
		t.Fatalf("a group with no known state:\n%s", conf)
	}

	// ADR 0062 point 13, reading 2: an advertised-only prefix (a group's
	// operator prefix) is never a blackhole static, since the instance's
	// own route carries it. A default route is originated per neighbor
	// with the group's policy (default-originate), so the default the
	// instance learns stays installed; any other such prefix is a
	// network line with the import check off; the pool prefix beside
	// them keeps its blackhole.
	a := newState()
	mustApply(t, a, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", Bgp: &upv1.Bgp{Asn: 65000}})
	mustApply(t, a, "bgp_neighbor", "default/10.20.1.2", &upv1.BgpNeighbor{Id: "default/10.20.1.2", InstanceId: "default",
		Address: "10.20.1.2", RemoteAsn: 65000, AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4}}})
	// A neighbor in another family alone gets no default of this one.
	mustApply(t, a, "bgp_neighbor", "default/2001:db8::2", &upv1.BgpNeighbor{Id: "default/2001:db8::2", InstanceId: "default",
		Address: "2001:db8::2", RemoteAsn: 65000, AddressFamilies: []*upv1.BgpNeighborFamily{{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST}}})
	mustApply(t, a, "route_policy", "pref-high", &upv1.RoutePolicy{Id: "pref-high", Name: "pref-high", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, SetLocalPreference: 200}}})
	mustApply(t, a, "route_policy", "pref-low", &upv1.RoutePolicy{Id: "pref-low", Name: "pref-low", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_PERMIT, SetLocalPreference: 50}}})
	a.setGroupPrefixes("srg-nat", []*upv1.SrgPrefix{{Prefix: "0.0.0.0/0", AdvertiseOnly: true, ActivePolicy: "pref-high", BackupPolicy: "pref-low", AdvertiseWhenBackup: true},
		{Prefix: "198.51.100.0/24", AdvertiseOnly: true}, {Prefix: "100.64.0.0/29"}})
	a.setGroupState("srg-nat", true)
	placed, errs := a.placePrefixes()
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conf = render(a, placed).conf
	for _, want := range []string{"  neighbor 10.20.1.2 default-originate route-map pref-high\n", "  network 198.51.100.0/24\n", "  network 100.64.0.0/29\n", "ip route 100.64.0.0/29 blackhole\n", " no bgp network import-check\n"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("advertised-only render lacks %q:\n%s", want, conf)
		}
	}
	for _, bad := range []string{"network 0.0.0.0/0", "ip route 0.0.0.0/0 blackhole", "ip route 198.51.100.0/24 blackhole", "neighbor 2001:db8::2 default-originate"} {
		if strings.Contains(conf, bad) {
			t.Fatalf("advertised-only render has %q:\n%s", bad, conf)
		}
	}
	if lines := a.originateLines(placedPrefix{vrfID: "nowhere", asn: 65000}); lines != nil {
		t.Fatalf("a default in no instance originated %v", lines)
	}
	// Backup: the default originated with the backup policy when the
	// group advertises when backup; the other advertised-only prefix,
	// which does not, is gone from the backup member's block.
	a.setGroupState("srg-nat", false)
	placed, _ = a.placePrefixes()
	conf = render(a, placed).conf
	if !strings.Contains(conf, "  neighbor 10.20.1.2 default-originate route-map pref-low\n") || strings.Contains(conf, "network 198.51.100.0/24") {
		t.Fatalf("the backup member's render:\n%s", conf)
	}
}

// RT-14: a prefix the stack cannot place is reported per group with the
// TR-459 6.9.22 code, and the rest of the group is still placed.
func TestPrefixConditions(t *testing.T) {
	s := newState()
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", Bgp: &upv1.Bgp{Asn: 65000}})
	mustApply(t, s, "routing_instance", "ospf-only", &upv1.RoutingInstance{Id: "ospf-only", VrfId: "voice"})
	mustApply(t, s, "route_policy", "known", &upv1.RoutePolicy{Id: "known", Name: "known"})
	s.setGroupPrefixes("g", []*upv1.SrgPrefix{
		{Prefix: "10.1.1.0/24", ActivePolicy: "known"},
		{Prefix: "not-a-prefix"},
		{Prefix: "10.2.0.0/16", VrfId: "nowhere"},
		{Prefix: "10.3.0.0/16", VrfId: "voice"},
		{Prefix: "10.4.0.0/16", ActivePolicy: "missing"},
		{Prefix: "10.5.0.0/16", BackupPolicy: "missing"},
	})
	s.setGroupState("g", true)
	placed, errs := s.placePrefixes()
	if len(placed) != 1 || placed[0].prefix.String() != "10.1.1.0/24" {
		t.Fatalf("placed %+v", placed)
	}
	for _, code := range []string{"0x8", "0x9", "0xA", "0xB"} {
		if !strings.Contains(errs["g"], "6.9.22 "+code) {
			t.Fatalf("condition %s missing: %s", code, errs["g"])
		}
	}
	if strings.Count(errs["g"], "0x9") != 2 {
		t.Fatalf("both instance conditions: %s", errs["g"])
	}
}

// The IGPs whose labs come later (OSPFv3 and IS-IS with the IPv6 and
// IS-IS labs, LDP with suite 25) render v0's shapes from the contract
// now, so the renderer is written once (design/routing.md).
func TestRenderIgpsGolden(t *testing.T) {
	s := newState()
	mustApply(t, s, "ospf6_instance", "default", &upv1.Ospf6Instance{Id: "default", RouterId: "10.254.0.1", LogAdjacencyChanges: true,
		ReferenceBandwidthMbps: 1000, MaximumPaths: 2, Distance: 110,
		Redistribute:       []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_STATIC}},
		DefaultInformation: &upv1.OspfDefaultInformation{Originate: true},
		Areas: []*upv1.Ospf6Area{{Id: "0.0.0.0", Interfaces: []*upv1.Ospf6Interface{
			{InterfaceId: "core0", Cost: 10, NetworkType: upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_POINT, Bfd: true,
				HelloIntervalSeconds: 1, DeadIntervalSeconds: 4, MtuIgnore: true, Priority: 1,
				AuthenticationKeyId: 1, AuthenticationHash: "hmac-sha-256", AuthenticationKey: "k"},
			{InterfaceId: "lo0", Passive: true},
		}}}})
	mustApply(t, s, "ospf6_instance", "internet", &upv1.Ospf6Instance{Id: "internet", VrfId: "internet"})
	mustApply(t, s, "isis_instance", "core", &upv1.IsisInstance{Id: "core", Net: "49.0001.0102.5400.0001.00",
		Level: upv1.IsisInstance_LEVEL_2, MetricStyle: upv1.IsisInstance_METRIC_STYLE_WIDE, LogAdjacencyChanges: true,
		SetOverloadBit: true, LspMtu: 1400, LspGenIntervalSeconds: 5, LspRefreshIntervalSeconds: 900,
		MaxLspLifetimeSeconds: 1200, SpfIntervalSeconds: 2, AreaPassword: "a", DomainPassword: "d",
		Redistribute:                []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_CONNECTED, Policy: "p"}},
		DefaultInformationOriginate: true,
		Interfaces: []*upv1.IsisInterface{{InterfaceId: "core0", Passive: true, Metric: 10, PointToPoint: true, Bfd: true,
			CircuitLevel: upv1.IsisInstance_LEVEL_1_2, HelloIntervalSeconds: 3, HelloMultiplier: 4, Priority: 64}}})
	mustApply(t, s, "isis_instance", "edge", &upv1.IsisInstance{Id: "edge", Net: "49.0002.0102.5400.0001.00", DynamicHostname: true,
		Level: upv1.IsisInstance_LEVEL_1, Interfaces: []*upv1.IsisInterface{{InterfaceId: "core1", CircuitLevel: upv1.IsisInstance_LEVEL_1}}})
	mustApply(t, s, "ldp_instance", "default", &upv1.LdpInstance{Id: "default", RouterId: "10.254.0.1",
		DiscoveryHelloHoldtimeSeconds: 15, DiscoveryHelloIntervalSeconds: 5, OrderedControl: true, DualStackPreferIpv4: true,
		AddressFamilies: []*upv1.LdpAddressFamily{
			{Family: v4, TransportAddress: "10.254.0.1", InterfaceIds: []string{"core0"}},
			{Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST, TransportAddress: "2001:db8:fe::1", InterfaceIds: []string{"core0"}}},
		Neighbors: []*upv1.LdpNeighbor{{Address: "10.254.0.100", Password: "p", SessionHoldtimeSeconds: 180}}})
	placed, _ := s.placePrefixes()
	golden(t, "igp.conf", render(s, placed).conf)
}

// An entity is checked at apply for what the renderer cannot express:
// the reason reaches the CP as the entity's error, never as a broken
// reload later.
func TestApplyRefusals(t *testing.T) {
	s := newState()
	refuse := func(typeName string, k any, want string) {
		t.Helper()
		if _, err := s.apply(typeName, "x", ent(k)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", typeName, err, want)
		}
	}
	refuse("routing_instance", &upv1.RoutingInstance{}, "empty entity")
	refuse("routing_instance", &upv1.RoutingInstance{Id: "a", RouterId: "2001:db8::1"}, "dotted quad")
	refuse("routing_instance", &upv1.RoutingInstance{Id: "a", VrfId: "a-very-long-vrf-name"}, "kernel device")
	refuse("routing_instance", &upv1.RoutingInstance{Id: "a", Bgp: &upv1.Bgp{Asn: 1, AddressFamilies: []*upv1.BgpAddressFamily{
		{Family: upv1.AddressFamily_ADDRESS_FAMILY_UNSPECIFIED}}}}, "is not supported on this UP")
	refuse("routing_instance", &upv1.RoutingInstance{Id: "a", Bgp: &upv1.Bgp{Asn: 1, AddressFamilies: []*upv1.BgpAddressFamily{
		{Family: v4, Redistribute: []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_BGP}}}}}}, "cannot redistribute")
	refuse("bgp_peer_group", &upv1.BgpPeerGroup{}, "empty entity")
	refuse("bgp_peer_group", &upv1.BgpPeerGroup{Name: "g", AddressFamilies: []*upv1.BgpNeighborFamily{
		{Family: upv1.AddressFamily_ADDRESS_FAMILY_UNSPECIFIED}}}, "is not supported on this UP")
	refuse("bgp_neighbor", &upv1.BgpNeighbor{Address: "x"}, "address")
	refuse("bgp_neighbor", &upv1.BgpNeighbor{Address: "10.0.0.1", AddressFamilies: []*upv1.BgpNeighborFamily{
		{Family: upv1.AddressFamily_ADDRESS_FAMILY_UNSPECIFIED}}}, "is not supported on this UP")
	refuse("bgp_neighbor", &upv1.BgpNeighbor{Address: "10.0.0.1", UpdateSourceInterfaceId: "a/b"}, "kernel device")
	refuse("prefix_set", &upv1.PrefixSet{}, "empty entity")
	refuse("prefix_set", &upv1.PrefixSet{Name: "p", Entries: []*upv1.PrefixSetEntry{{Prefix: "x"}}}, "entry")
	refuse("community_set", &upv1.CommunitySet{}, "empty entity")
	refuse("as_path_set", &upv1.AsPathSet{}, "empty entity")
	refuse("route_policy", &upv1.RoutePolicy{}, "empty entity")
	refuse("static_route", &upv1.StaticRoute{Prefix: "x"}, "prefix")
	refuse("static_route", &upv1.StaticRoute{Prefix: "10.0.0.0/8", NextHop: "x"}, "next hop")
	refuse("static_route", &upv1.StaticRoute{Prefix: "10.0.0.0/8"}, "exactly one")
	refuse("static_route", &upv1.StaticRoute{Prefix: "10.0.0.0/8", NextHop: "10.0.0.1", Blackhole: true}, "exactly one")
	refuse("static_route", &upv1.StaticRoute{Prefix: "10.0.0.0/8", InterfaceId: "a:b"}, "kernel device")
	refuse("ospf_instance", &upv1.OspfInstance{}, "empty entity")
	refuse("ospf_instance", &upv1.OspfInstance{Id: "a", Areas: []*upv1.OspfArea{{Interfaces: []*upv1.OspfInterface{{InterfaceId: "much-too-long-ifname"}}}}}, "kernel device")
	refuse("ospf_instance", &upv1.OspfInstance{Id: "a", Redistribute: []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPF}}}, "cannot redistribute")
	refuse("ospf6_instance", &upv1.Ospf6Instance{}, "empty entity")
	refuse("ospf6_instance", &upv1.Ospf6Instance{Id: "a", Areas: []*upv1.Ospf6Area{{Interfaces: []*upv1.Ospf6Interface{{InterfaceId: "much-too-long-ifname"}}}}}, "kernel device")
	refuse("ospf6_instance", &upv1.Ospf6Instance{Id: "a", Redistribute: []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPFV3}}}, "cannot redistribute")
	refuse("isis_instance", &upv1.IsisInstance{}, "no net")
	refuse("isis_instance", &upv1.IsisInstance{Net: "49.0001", Interfaces: []*upv1.IsisInterface{{InterfaceId: "much-too-long-ifname"}}}, "kernel device")
	refuse("isis_instance", &upv1.IsisInstance{Net: "49.0001", Redistribute: []*upv1.Redistribute{{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_ISIS}}}, "cannot redistribute")
	refuse("ldp_instance", &upv1.LdpInstance{AddressFamilies: []*upv1.LdpAddressFamily{{InterfaceIds: []string{"much-too-long-ifname"}}}}, "kernel device")
	refuse("ldp_instance", &upv1.LdpInstance{AddressFamilies: []*upv1.LdpAddressFamily{{Family: v4, TransportAddress: "2001:db8::1"}}}, "not an address of the family")
	refuse("ldp_instance", &upv1.LdpInstance{AddressFamilies: []*upv1.LdpAddressFamily{{Family: v4, TransportAddress: "lo0"}}}, "not an address of the family")
	if _, err := s.apply("srg", "x", &upv1.Entity{}); err == nil {
		t.Fatal("a non-routing entity was taken")
	}
	if _, err := s.remove("srg", "x"); err == nil {
		t.Fatal("a non-routing removal was taken")
	}
	if _, err := s.apply("ldp_instance", "x", &upv1.Entity{}); err == nil {
		t.Fatal("an empty ldp entity was taken")
	}
}

// Store and remove report change, so a re-assert costs no reload.
func TestStateReportsChange(t *testing.T) {
	s := labState(t)
	for _, typeName := range []string{"routing_instance", "bgp_peer_group", "bgp_neighbor", "prefix_set", "community_set",
		"as_path_set", "route_policy", "static_route", "ospf_instance", "ospf6_instance", "isis_instance", "ldp_instance"} {
		if ch, err := s.remove(typeName, "absent"); ch || err != nil {
			t.Fatalf("%s: removing an absent entity changed %v %v", typeName, ch, err)
		}
	}
	if ch, _ := s.apply("routing_instance", "default", ent(s.instances["default"])); ch {
		t.Fatal("a re-assert reported a change")
	}
	if ch, _ := s.remove("routing_instance", "default"); !ch {
		t.Fatal("a removal reported no change")
	}
	if s.setGroupPrefixes("srg-1", s.groups["srg-1"].prefixes) {
		t.Fatal("the same prefixes reported a change")
	}
	if !s.setGroupPrefixes("srg-1", nil) || !s.setGroupPrefixes("srg-3", []*upv1.SrgPrefix{{Prefix: "10.9.0.0/16"}}) {
		t.Fatal("new prefixes reported no change")
	}
	if s.setGroupState("srg-1", true) || !s.setGroupState("srg-9", false) {
		t.Fatal("group state change reporting")
	}
	if !s.deleteGroup("srg-9") || s.deleteGroup("srg-9") {
		t.Fatal("group delete reporting")
	}
	if s.empty() || !newState().empty() {
		t.Fatal("empty")
	}
}

// A neighbor whose peer group has not arrived is left out and named,
// never rendered into a configuration FRR would refuse.
func TestRenderSkipsAnUnresolvedPeerGroup(t *testing.T) {
	s := newState()
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", Bgp: &upv1.Bgp{Asn: 65000}})
	mustApply(t, s, "bgp_neighbor", "default/10.0.0.1", &upv1.BgpNeighbor{Id: "default/10.0.0.1", InstanceId: "default",
		Address: "10.0.0.1", PeerGroup: "later"})
	mustApply(t, s, "routing_instance", "nobgp", &upv1.RoutingInstance{Id: "nobgp", VrfId: "x"})
	r := render(s, nil)
	if len(r.skipped) != 1 || strings.Contains(r.conf, "10.0.0.1") || strings.Contains(r.conf, "vrf x") {
		t.Fatalf("skipped=%v\n%s", r.skipped, r.conf)
	}
}

// The VPN export lines in bgpd's spelling (ADR 0057 point 1): differing
// route target lists are two rt lines, an export-only VRF imports
// nothing, and no RD renders no export at all.
func TestRenderVpnExportLines(t *testing.T) {
	lines := func(f *upv1.BgpAddressFamily, isDefault bool) string {
		var b strings.Builder
		vpnExportLines(&b, f, isDefault)
		return b.String()
	}
	got := lines(&upv1.BgpAddressFamily{Family: v4, RouteDistinguisher: "65000:200",
		ImportRouteTargets: []string{"65000:201", "65000:202"}, ExportRouteTargets: []string{"65000:200"}}, false)
	want := "  label vpn export auto\n  rd vpn export 65000:200\n  rt vpn import 65000:201 65000:202\n  rt vpn export 65000:200\n  export vpn\n  import vpn\n"
	if got != want {
		t.Fatalf("differing lists:\n%s", got)
	}
	got = lines(&upv1.BgpAddressFamily{Family: v4, RouteDistinguisher: "65000:200", ExportRouteTargets: []string{"65000:200"}}, false)
	want = "  label vpn export auto\n  rd vpn export 65000:200\n  rt vpn export 65000:200\n  export vpn\n"
	if got != want {
		t.Fatalf("export only:\n%s", got)
	}
	if got := lines(&upv1.BgpAddressFamily{Family: v4, ExportRouteTargets: []string{"65000:200"}}, false); got != "" {
		t.Fatalf("no rd rendered %q", got)
	}
	// An import needs the target alone (ADR 0058 point 2, LEAK-6): a VRF
	// or the default instance that only receives another instance's
	// routes carries no RD.
	got = lines(&upv1.BgpAddressFamily{Family: v4, ImportRouteTargets: []string{"65000:100"}}, true)
	want = "  rt vpn import 65000:100\n  import vpn\n"
	if got != want {
		t.Fatalf("import only:\n%s", got)
	}
	// The default instance exports without the label line (ADR 0058
	// point 4, LEAK-10): implicit null, nothing for the mirror to pop.
	got = lines(&upv1.BgpAddressFamily{Family: v4, RouteDistinguisher: "65000:1",
		ImportRouteTargets: []string{"65000:100"}, ExportRouteTargets: []string{"65000:1"}}, true)
	want = "  rd vpn export 65000:1\n  rt vpn import 65000:100\n  rt vpn export 65000:1\n  export vpn\n  import vpn\n"
	if got != want {
		t.Fatalf("default instance:\n%s", got)
	}
}

// An address family with nothing in it renders no block: FRR keeps no
// empty address-family in its running configuration, so the block
// would be a line to add on every frr-reload (the VPN family the leak
// configures on an instance whose peers do not activate it, tests/42).
func TestRenderOmitsAnEmptyFamily(t *testing.T) {
	s := newState()
	s.hostname = "up1"
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", RouterId: "10.254.0.1",
		Bgp: &upv1.Bgp{Asn: 65000, AddressFamilies: []*upv1.BgpAddressFamily{{Family: v4}, {Family: upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN}}}})
	mustApply(t, s, "bgp_neighbor", "default/10.254.0.100", &upv1.BgpNeighbor{Id: "default/10.254.0.100", InstanceId: "default",
		Address: "10.254.0.100", RemoteAsn: 65000, AddressFamilies: []*upv1.BgpNeighborFamily{{Family: v4}}})
	conf := render(s, nil).conf
	if !strings.Contains(conf, " address-family ipv4 unicast\n  neighbor 10.254.0.100 activate\n exit-address-family\n") {
		t.Fatalf("the unicast family with its activation is missing:\n%s", conf)
	}
	if strings.Contains(conf, "address-family ipv4 vpn") {
		t.Fatalf("an empty family block rendered:\n%s", conf)
	}
}

// ADR 0118 point 4: the SUBSCRIBER source is the kernel routes the agent
// writes, so it renders as FRR's kernel source with the operator's
// policy, in any protocol that redistributes.
func TestRenderSubscriberSourceIsKernel(t *testing.T) {
	r := &upv1.Redistribute{Source: upv1.RedistributeSource_REDISTRIBUTE_SOURCE_SUBSCRIBER, Policy: "SESSION-ROUTES"}
	if got := redistributeLine(r); got != "redistribute kernel route-map SESSION-ROUTES" {
		t.Fatalf("got %q", got)
	}
	if err := checkRedistribute("bgp", upv1.RedistributeSource_REDISTRIBUTE_SOURCE_BGP, []*upv1.Redistribute{r}); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// A dual-stack LDP has both families enabled before either holds an
// interface, so ldpd's first hello carries the Dual-Stack capability
// TLV (rfc7552 6.1.1): a family written whole after the other let the
// first hello out single-stack, and the neighbour reset the session 15
// s later (tests/69). One family is written as ldpd prints it.
func TestRenderLdpDualStackEnablesBothFamiliesBeforeAnInterface(t *testing.T) {
	v4, v6 := upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST, upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST
	both := newState()
	mustApply(t, both, "ldp_instance", "default", &upv1.LdpInstance{Id: "default", RouterId: "10.254.0.1",
		AddressFamilies: []*upv1.LdpAddressFamily{
			{Family: v4, TransportAddress: "10.254.0.1", InterfaceIds: []string{"core0"}},
			{Family: v6, TransportAddress: "2001:db8:fe::1", InterfaceIds: []string{"core0"}}}})
	placed, _ := both.placePrefixes()
	conf := render(both, placed).conf
	first := strings.Index(conf, "  interface ")
	for _, enabled := range []string{" address-family ipv4\n", " address-family ipv6\n"} {
		if i := strings.Index(conf, enabled); i < 0 || i > first {
			t.Fatalf("%q is not before the first interface:\n%s", strings.TrimSpace(enabled), conf)
		}
	}
	if n := strings.Count(conf, "  interface "); n != 2 {
		t.Fatalf("%d interface lines, want one a family:\n%s", n, conf)
	}

	one := newState()
	mustApply(t, one, "ldp_instance", "default", &upv1.LdpInstance{Id: "default", RouterId: "10.254.0.1",
		AddressFamilies: []*upv1.LdpAddressFamily{
			{Family: v4, TransportAddress: "10.254.0.1", InterfaceIds: []string{"core0"}}}})
	placed, _ = one.placePrefixes()
	conf = render(one, placed).conf
	if strings.Count(conf, " address-family ipv4\n") != 1 || strings.Contains(conf, "address-family ipv6") {
		t.Fatalf("a single family is not written once, alone:\n%s", conf)
	}
}
