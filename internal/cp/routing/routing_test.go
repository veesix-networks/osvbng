// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package routing

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

type fakePlacer struct {
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
	caps   map[string]*upv1.Capabilities
}

func newFakePlacer() *fakePlacer {
	return &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{}}
}

func (f *fakePlacer) PlacedEntities(up string) []*upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range f.placed[up] {
		out = append(out, e)
	}
	return out
}

func (f *fakePlacer) PlacedUPs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for up := range f.placed {
		out = append(out, up)
	}
	return out
}

func (f *fakePlacer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.placed[up] == nil {
		f.placed[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		t, id, _ := contract.EntityKey(e)
		f.placed[up][t+"/"+id] = e
	}
	for _, d := range dels {
		delete(f.placed[up], d.GetEntityType()+"/"+d.GetEntityId())
	}
	return 1, nil
}

func (f *fakePlacer) Capabilities(up string) (*upv1.Capabilities, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.caps[up]
	return c, ok
}

func (f *fakePlacer) advertise(up string, protocols ...upv1.RoutingProtocol) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps[up] = &upv1.Capabilities{RoutingProtocols: protocols}
}

// advertiseMpls is a UP whose namespace holds the label table (ADR
// 0057 point 7) beside the protocols it runs.
func (f *fakePlacer) advertiseMpls(up string, protocols ...upv1.RoutingProtocol) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps[up] = &upv1.Capabilities{RoutingProtocols: protocols, Mpls: true}
}

func (f *fakePlacer) get(up, key string) *upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up][key]
}

func (f *fakePlacer) count(up string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.placed[up])
}

// start loads the modules the routing one imports; the network-
// instances reconciler gets a placer of its own so it converges.
func start(t *testing.T) (*config.Component, *fakePlacer) {
	t.Helper()
	p := newFakePlacer()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(newFakePlacer()), Registration(p))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp, p
}

func commit(t *testing.T, ds *config.Datastore, js string, ack ...config.Impact) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

const twoUPs = `"user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]}`

const policy = `"routing-policy": {
    "defined-sets": {
      "prefix-sets": {"prefix-set": [{"config": {"name": "own"}, "prefixes": {"prefix": [{"config": {"sequence": 10, "prefix": "10.1.0.0/16", "le": 24}}]}}]},
      "community-sets": {"community-set": [{"config": {"name": "internal", "member": ["65000:999"]}}]},
      "as-path-sets": {"as-path-set": [{"config": {"name": "private"}, "entries": {"entry": [{"config": {"sequence": 10, "regex": "_64512_"}}]}}]}},
    "policy-definitions": {"policy-definition": [
      {"config": {"name": "pref-high"}, "statements": {"statement": [{"config": {"sequence": 10, "match-prefix-set": "own", "set-local-preference": 200, "set-community-delete": "internal"}}]}},
      {"config": {"name": "pref-low"}, "statements": {"statement": [{"config": {"sequence": 10, "match-as-path-set": "private", "action": "DENY"}}, {"config": {"sequence": 20, "set-local-preference": 50, "set-as-path-prepend": "65000 65000", "set-origin": "IGP"}}]}}]}}`

// The default instance with a loopback on every UP and an uplink on
// up1 only, BGP on both UPs with one neighbor each, OSPF on both with
// the loopback passive and the uplink point to point, and a static
// route on every UP plus one on up2.
const instances = `"network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
    "interfaces": {"interface": [
      {"config": {"id": "lo0", "type": "LOOPBACK", "ipv4-address": ["10.254.0.1/32"]}},
      {"config": {"id": "core-up1", "type": "UPLINK", "user-plane": "up1", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}}]},
    "protocols": {"protocol": [
      {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {
        "global": {"config": {"as": 65000}},
        "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]},
        "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "redistribute": ["CONNECTED"], "redistribute-policy": "pref-high"}}]},
        "peer-groups": {"peer-group": [{"config": {"name": "core", "remote-as": 65000, "password": "s3cret", "bfd": true},
          "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "next-hop-self": true, "send-community": "ALL", "export-policy": "pref-high"}}]}}]},
        "neighbors": {"neighbor": [
          {"config": {"address": "10.100.1.2", "user-plane": "up1", "peer-group": "core", "update-source": "core-up1"}},
          {"config": {"address": "10.100.2.2", "user-plane": "up2", "remote-as": 65001, "description": "up2 core"},
           "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "import-policy": "pref-low"}}]}}]}}},
      {"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {
        "global": {"config": {"redistribute": ["BGP"], "default-information-originate": true, "default-information-metric": 10}},
        "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]},
        "areas": {"area": [{"config": {"id": "0.0.0.0", "authentication": "MESSAGE_DIGEST"}, "interfaces": {"interface": [
          {"config": {"id": "lo0", "passive": true, "authentication-mode": "NULL"}},
          {"config": {"id": "core-up1", "network-type": "POINT_TO_POINT", "authentication-mode": "MESSAGE_DIGEST", "authentication-key": "ospf-md5", "authentication-key-id": 1}}]}}]}}},
      {"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {
        "global": {"config": {"redistribute": ["STATIC"], "distance": 115, "default-information-originate": true, "default-information-metric": 20}},
        "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]},
        "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [
          {"config": {"id": "lo0", "passive": true}},
          {"config": {"id": "core-up1", "network-type": "POINT_TO_POINT", "hello-interval": 1, "dead-interval": 4, "authentication-key-id": 7, "authentication-key": "ospfv3-trailer"}}]}}]}}},
      {"config": {"identifier": "STATIC", "name": "static"}, "static-routes": {"static-route": [
        {"config": {"prefix": "0.0.0.0/0", "user-plane": "up1", "next-hop": "10.100.1.2"}},
        {"config": {"prefix": "0.0.0.0/0", "user-plane": "up2", "next-hop": "10.100.2.2"}},
        {"config": {"prefix": "192.0.2.0/24", "user-plane": "up2", "blackhole": true, "tag": 7}}]}}]}}]}`

func full() string { return `{` + twoUPs + `, ` + policy + `, ` + instances + `}` }

// The rendering per UP: an instance with its BGP process and this
// UP's neighbors, the OSPF process with the interfaces present here,
// the static routes, and the policies on both.
func TestRenderPlacesProtocolsPerUP(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), full()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool {
		return p.get("up1", "routing_instance/default") != nil && p.get("up2", "ospf_instance/default") != nil && p.get("up2", "route_policy/pref-low") != nil
	})
	ri := p.get("up2", "routing_instance/default").GetRoutingInstance()
	if ri.GetVrfId() != "" || ri.GetRouterId() != "10.254.0.2" || ri.GetBgp().GetAsn() != 65000 || ri.GetBgp().GetGracefulRestart() {
		t.Fatalf("instance %v", ri)
	}
	if af := ri.GetBgp().GetAddressFamilies(); len(af) != 1 || af[0].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST ||
		af[0].GetRedistribute()[0].GetSource() != upv1.RedistributeSource_REDISTRIBUTE_SOURCE_CONNECTED || af[0].GetRedistribute()[0].GetPolicy() != "pref-high" {
		t.Fatalf("families %v", af)
	}
	pg := p.get("up1", "bgp_peer_group/default/core").GetBgpPeerGroup()
	if pg.GetInstanceId() != "default" || pg.GetRemoteAsn() != 65000 || pg.GetPassword() != "s3cret" || !pg.GetBfd() ||
		pg.GetAddressFamilies()[0].GetSendCommunity() != upv1.BgpNeighborFamily_SEND_COMMUNITY_ALL || !pg.GetAddressFamilies()[0].GetNextHopSelf() {
		t.Fatalf("peer group %v", pg)
	}
	n1 := p.get("up1", "bgp_neighbor/default/10.100.1.2").GetBgpNeighbor()
	if n1.GetPeerGroup() != "core" || n1.GetUpdateSourceInterfaceId() != "core-up1" || p.get("up2", "bgp_neighbor/default/10.100.1.2") != nil {
		t.Fatalf("neighbor on up1 %v", n1)
	}
	n2 := p.get("up2", "bgp_neighbor/default/10.100.2.2").GetBgpNeighbor()
	if n2.GetRemoteAsn() != 65001 || n2.GetAddressFamilies()[0].GetImportPolicy() != "pref-low" || p.get("up1", "bgp_neighbor/default/10.100.2.2") != nil {
		t.Fatalf("neighbor on up2 %v", n2)
	}
	o1 := p.get("up1", "ospf_instance/default").GetOspfInstance()
	if len(o1.GetAreas()) != 1 || len(o1.GetAreas()[0].GetInterfaces()) != 2 || o1.GetAreas()[0].GetAuthentication() != upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST ||
		!o1.GetDefaultInformation().GetOriginate() || o1.GetDefaultInformation().GetMetric() != 10 || !o1.GetLogAdjacencyChanges() {
		t.Fatalf("ospf on up1 %v", o1)
	}
	// List entries come in key order: the uplink sorts before the loopback.
	up := o1.GetAreas()[0].GetInterfaces()[0]
	if up.GetInterfaceId() != "core-up1" || up.GetNetworkType() != upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_POINT || up.GetAuthenticationKey() != "ospf-md5" || up.GetAuthenticationKeyId() != 1 {
		t.Fatalf("uplink in area %v", up)
	}
	if lo := o1.GetAreas()[0].GetInterfaces()[1]; lo.GetInterfaceId() != "lo0" || !lo.GetPassive() || lo.GetAuthentication() != upv1.OspfAuthentication_OSPF_AUTHENTICATION_NONE {
		t.Fatalf("loopback in area %v", lo)
	}
	o2 := p.get("up2", "ospf_instance/default").GetOspfInstance()
	if len(o2.GetAreas()[0].GetInterfaces()) != 1 || !o2.GetAreas()[0].GetInterfaces()[0].GetPassive() || o2.GetRouterId() != "10.254.0.2" {
		t.Fatalf("ospf on up2 holds the uplink of up1: %v", o2)
	}
	// OSPFv3 is projected the same way (ADR 0059): the uplink's trailer
	// key with the default hash in the stack's spelling, the loopback
	// passive on both members, no authentication on the area.
	o6 := p.get("up1", "ospf6_instance/default").GetOspf6Instance()
	if o6.GetRouterId() != "10.254.0.1" || o6.GetDistance() != 115 || len(o6.GetRedistribute()) != 1 || o6.GetRedistribute()[0].GetSource() != upv1.RedistributeSource_REDISTRIBUTE_SOURCE_STATIC ||
		!o6.GetDefaultInformation().GetOriginate() || o6.GetDefaultInformation().GetMetric() != 20 ||
		len(o6.GetAreas()) != 1 || o6.GetAreas()[0].GetId() != "0.0.0.0" || len(o6.GetAreas()[0].GetInterfaces()) != 2 {
		t.Fatalf("ospfv3 on up1 %v", o6)
	}
	if up6 := o6.GetAreas()[0].GetInterfaces()[0]; up6.GetInterfaceId() != "core-up1" || up6.GetNetworkType() != upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_POINT ||
		up6.GetHelloIntervalSeconds() != 1 || up6.GetDeadIntervalSeconds() != 4 || up6.GetAuthenticationKeyId() != 7 || up6.GetAuthenticationHash() != "hmac-sha-256" || up6.GetAuthenticationKey() != "ospfv3-trailer" {
		t.Fatalf("ospfv3 uplink in area %v", up6)
	}
	if lo6 := o6.GetAreas()[0].GetInterfaces()[1]; lo6.GetInterfaceId() != "lo0" || !lo6.GetPassive() || lo6.GetAuthenticationKeyId() != 0 || lo6.GetAuthenticationHash() != "" {
		t.Fatalf("ospfv3 loopback in area %v", lo6)
	}
	if o62 := p.get("up2", "ospf6_instance/default").GetOspf6Instance(); len(o62.GetAreas()[0].GetInterfaces()) != 1 || o62.GetRouterId() != "10.254.0.2" {
		t.Fatalf("ospfv3 on up2 holds the uplink of up1: %v", o62)
	}
	if p.get("up1", "static_route/default/0.0.0.0/0") == nil || p.get("up2", "static_route/default/0.0.0.0/0") == nil || p.get("up1", "static_route/default/192.0.2.0/24") != nil {
		t.Fatal("static routes misplaced")
	}
	if bh := p.get("up2", "static_route/default/192.0.2.0/24").GetStaticRoute(); !bh.GetBlackhole() || bh.GetTag() != 7 || bh.GetVrfId() != "" {
		t.Fatalf("blackhole %v", bh)
	}
	ps := p.get("up1", "prefix_set/own").GetPrefixSet()
	if len(ps.GetEntries()) != 1 || ps.GetEntries()[0].GetLe() != 24 || ps.GetEntries()[0].GetAction() != upv1.PolicyAction_POLICY_ACTION_PERMIT {
		t.Fatalf("prefix set %v", ps)
	}
	if cs := p.get("up1", "community_set/internal").GetCommunitySet(); cs.GetKind() != upv1.CommunitySet_KIND_STANDARD || len(cs.GetMembers()) != 1 {
		t.Fatalf("community set %v", cs)
	}
	if as := p.get("up2", "as_path_set/private").GetAsPathSet(); len(as.GetEntries()) != 1 || as.GetEntries()[0].GetRegex() != "_64512_" {
		t.Fatalf("as-path set %v", as)
	}
	low := p.get("up2", "route_policy/pref-low").GetRoutePolicy()
	if len(low.GetStatements()) != 2 || low.GetStatements()[0].GetAction() != upv1.PolicyAction_POLICY_ACTION_DENY ||
		low.GetStatements()[1].GetSetLocalPreference() != 50 || low.GetStatements()[1].GetSetAsPathPrepend() != "65000 65000" ||
		low.GetStatements()[1].GetSetOrigin() != upv1.RoutePolicyStatement_ORIGIN_IGP {
		t.Fatalf("policy %v", low)
	}
	if high := p.get("up1", "route_policy/pref-high").GetRoutePolicy(); high.GetStatements()[0].GetSetCommunityDelete() != "internal" {
		t.Fatalf("policy %v", high)
	}
	waitFor(t, "converged", comp.Converged)

	// Removing the protocols unplaces everything routing from both UPs.
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/network-instances/network-instance[name=default]/protocols"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unplaced", func() bool { return p.count("up1") == 0 && p.count("up2") == 0 })
	waitFor(t, "converged after removal", comp.Converged)
}

// A VRF instance renders with its id on every entity, and a UP the
// configuration lists nowhere gets nothing.
func TestVrfInstanceCarriesItsId(t *testing.T) {
	comp, p := start(t)
	js := `{` + twoUPs + `, "network-instances": {"network-instance": [{"config": {"name": "blue", "type": "L3VRF"},
	  "protocols": {"protocol": [
	    {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000, "graceful-restart": true}},
	      "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}}},
	    {"config": {"identifier": "STATIC", "name": "static"}, "static-routes": {"static-route": [{"config": {"prefix": "10.9.0.0/16", "user-plane": "up2", "blackhole": true}}]}}]}}]}}`
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool {
		return p.get("up1", "routing_instance/blue") != nil && p.get("up2", "static_route/blue/10.9.0.0/16") != nil
	})
	ri := p.get("up1", "routing_instance/blue").GetRoutingInstance()
	if ri.GetVrfId() != "blue" || !ri.GetBgp().GetGracefulRestart() || p.get("up2", "routing_instance/blue") != nil {
		t.Fatalf("instance %v", ri)
	}
	if p.get("up2", "static_route/blue/10.9.0.0/16").GetStaticRoute().GetVrfId() != "blue" {
		t.Fatal("static route lost its vrf")
	}
	// Policies are placed only where a process runs.
	if err := commit(t, comp.Datastore(), `{`+policy+`}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "policies on up1", func() bool { return p.get("up1", "route_policy/pref-high") != nil })
	time.Sleep(20 * time.Millisecond)
	if p.get("up2", "route_policy/pref-high") != nil {
		t.Fatal("policy placed on a UP with no routing process")
	}
	// A UP removed from the configuration keeps nothing routing; its
	// static route goes with it (the list is keyed by UP, and a route
	// naming a UP the configuration lists nowhere is refused).
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		// Built as elements: the string parser splits on "/" before
		// it reads keys, and the prefix key carries one.
		route := config.Path{{Name: "network-instances"}, {Name: "network-instance", Keys: map[string]string{"name": "blue"}},
			{Name: "protocols"}, {Name: "protocol", Keys: map[string]string{"identifier": "STATIC", "name": "static"}},
			{Name: "static-routes"}, {Name: "static-route", Keys: map[string]string{"user-plane": "up2", "prefix": "10.9.0.0/16"}}}
		if err := tree.Delete(route); err != nil {
			return err
		}
		return tree.Delete(config.MustParsePath("/user-planes/user-plane[name=up2]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up2 unplaced", func() bool { return p.count("up2") == 0 })
}

// The capability gate: a UP that advertised no OSPF gets none of its
// routing placed and the component reports why; once it advertises
// everything, the placement follows.
func TestCapabilityGateRefusesAProtocolTheUPLacks(t *testing.T) {
	comp, p := start(t)
	p.advertise("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC)
	p.advertise("up2", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPFV3, upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC)
	if err := commit(t, comp.Datastore(), full()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up2 placed", func() bool { return p.get("up2", "ospf_instance/default") != nil })
	time.Sleep(50 * time.Millisecond)
	if p.count("up1") != 0 {
		t.Fatal("routing placed on a UP that does not advertise OSPF")
	}
	if comp.Converged() {
		t.Fatal("converged with a refused placement")
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: p}
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "up1 does not advertise OSPF") {
		t.Fatalf("gate error: %v", err)
	}
	// A UP that advertises OSPF but not OSPFv3 is refused by that name
	// (ADR 0059 point 4), and once it advertises everything it is placed
	// on the next run (the component's resync, or the next commit).
	p.advertise("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF, upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC)
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "up1 does not advertise OSPFV3") {
		t.Fatalf("gate error without ospfv3: %v", err)
	}
	p.advertise("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPFV3, upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC)
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n == 0 || p.get("up1", "ospf_instance/default") == nil || p.get("up1", "ospf6_instance/default") == nil {
		t.Fatalf("after advertising: applied %d, err %v", n, err)
	}
	// A UP that has not associated is placed; its apply result decides.
	// Its static route is its own entry: the list is keyed by UP and
	// prefix, so a route meant for every member is written per member.
	if err := commit(t, comp.Datastore(), `{"user-planes": {"user-plane": [{"config": {"name": "up3"}, "ports": {"port": [{"config": {"name": "core0"}}]}}]},
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "protocols": {"protocol": [{"config": {"identifier": "STATIC", "name": "static"},
	    "static-routes": {"static-route": [{"config": {"prefix": "0.0.0.0/0", "user-plane": "up3", "next-hop": "10.100.3.2"}}]}}]}}]}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up3 placed unknown", func() bool { return p.get("up3", "static_route/default/0.0.0.0/0") != nil })
	waitFor(t, "converged", comp.Converged)
}

// The MPLS core (ADR 0057): the default instance with a loopback and an
// mpls-enabled uplink per UP, BGP on both with the core peer group
// activating IPV4_VPN, LDP on both with each UP's loopback as its
// transport interface (up1 dual-stack), and a VRF whose BGP family
// exports to VPN with its RD and route targets.
const mplsInstances = `"network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
       {"config": {"id": "lo-up1", "type": "LOOPBACK", "user-plane": "up1", "ipv4-address": ["10.254.0.1/32"], "ipv6-address": ["2001:db8::1/128"]}},
       {"config": {"id": "lo-up2", "type": "LOOPBACK", "user-plane": "up2", "ipv4-address": ["10.254.0.2/32"]}},
       {"config": {"id": "core-up1", "type": "UPLINK", "user-plane": "up1", "port": "core0", "mpls-enabled": true, "ipv4-address": ["10.100.1.1/24"]}},
       {"config": {"id": "core-up2", "type": "UPLINK", "user-plane": "up2", "port": "core0", "mpls-enabled": true, "ipv4-address": ["10.100.2.1/24"]}}]},
     "protocols": {"protocol": [
       {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
         "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]},
         "peer-groups": {"peer-group": [{"config": {"name": "core", "remote-as": 65000},
           "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}}, {"config": {"afi-safi": "IPV4_VPN", "next-hop-self": true}}, {"config": {"afi-safi": "IPV6_VPN", "next-hop-self": true}}]}}]}}},
       {"config": {"identifier": "LDP", "name": "ldp"}, "ldp": {
         "global": {"config": {"ordered-control": true, "hello-holdtime": 30, "hello-interval": 10}},
         "user-planes": {"user-plane": [
           {"config": {"user-plane": "up1", "router-id": "10.254.0.1", "ipv4-transport-interface": "lo-up1", "ipv6-transport-interface": "lo-up1"}},
           {"config": {"user-plane": "up2", "router-id": "10.254.0.2", "ipv4-transport-interface": "lo-up2"}}]},
         "address-families": {"address-family": [
           {"config": {"afi-safi": "IPV4_UNICAST"}, "interfaces": {"interface": [{"config": {"id": "core-up1"}}, {"config": {"id": "core-up2"}}]}},
           {"config": {"afi-safi": "IPV6_UNICAST"}, "interfaces": {"interface": [{"config": {"id": "core-up1"}}]}}]},
         "neighbors": {"neighbor": [{"config": {"address": "10.254.0.9", "password": "ldp-md5", "session-holdtime": 180}}]}}}]}},
    {"config": {"name": "customer-a", "type": "L3VRF"},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]},
       "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "65000:100", "export-route-target": ["65000:100"], "import-route-target": ["65000:100", "65000:200"]}},
                                               {"config": {"afi-safi": "IPV6_UNICAST", "route-distinguisher": "65000:100", "export-route-target": ["65000:100"], "import-route-target": ["65000:100"]}}]}}}]}}]}`

func fullMpls() string { return `{` + twoUPs + `, ` + mplsInstances + `}` }

// One LdpInstance per UP the process lists (ADR 0057 point 6): that
// UP's router id, the global knobs, the transport address of each
// family resolved from the UP's own loopback with the prefix length
// stripped (rfc5036 2.5.2), the uplink of that UP alone, every neighbor
// (MPLS-6, MPLS-7).
func TestRenderLdp(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), fullMpls()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ldp placed", func() bool {
		return p.get("up1", "ldp_instance/default") != nil && p.get("up2", "ldp_instance/default") != nil
	})
	l1 := p.get("up1", "ldp_instance/default").GetLdpInstance()
	if l1.GetRouterId() != "10.254.0.1" || !l1.GetOrderedControl() || l1.GetDualStackPreferIpv4() ||
		l1.GetDiscoveryHelloHoldtimeSeconds() != 30 || l1.GetDiscoveryHelloIntervalSeconds() != 10 {
		t.Fatalf("ldp on up1 %v", l1)
	}
	fams := l1.GetAddressFamilies()
	if len(fams) != 2 || fams[0].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST || fams[0].GetTransportAddress() != "10.254.0.1" ||
		len(fams[0].GetInterfaceIds()) != 1 || fams[0].GetInterfaceIds()[0] != "core-up1" {
		t.Fatalf("ipv4 family on up1 %v", fams)
	}
	if fams[1].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST || fams[1].GetTransportAddress() != "2001:db8::1" || len(fams[1].GetInterfaceIds()) != 1 {
		t.Fatalf("ipv6 family on up1 %v", fams[1])
	}
	if n := l1.GetNeighbors(); len(n) != 1 || n[0].GetAddress() != "10.254.0.9" || n[0].GetPassword() != "ldp-md5" || n[0].GetSessionHoldtimeSeconds() != 180 {
		t.Fatalf("neighbors on up1 %v", n)
	}
	l2 := p.get("up2", "ldp_instance/default").GetLdpInstance()
	f2 := l2.GetAddressFamilies()
	if l2.GetRouterId() != "10.254.0.2" || f2[0].GetTransportAddress() != "10.254.0.2" || len(f2[0].GetInterfaceIds()) != 1 || f2[0].GetInterfaceIds()[0] != "core-up2" {
		t.Fatalf("ldp on up2 holds the uplink of up1: %v", l2)
	}
	// No ipv6 transport interface on up2: the stack's default.
	if f2[1].GetTransportAddress() != "" || len(f2[1].GetInterfaceIds()) != 0 || len(l2.GetNeighbors()) != 1 {
		t.Fatalf("ipv6 family on up2 %v", f2[1])
	}
	waitFor(t, "converged", comp.Converged)
}

// Each VRF family carries its RD and route targets to the UP as given
// (rfc4364 4.1, 4.3.1; MPLS-11, MPLS-12; the IPv6 family since the
// ADR 0057 amendment for vbng #403, V6VPN-1, V6VPN-2); the default
// instance's carries none.
func TestRenderVpnExport(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), fullMpls()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "vrf placed", func() bool { return p.get("up2", "routing_instance/customer-a") != nil })
	af := p.get("up2", "routing_instance/customer-a").GetRoutingInstance().GetBgp().GetAddressFamilies()
	if len(af) != 2 || af[0].GetRouteDistinguisher() != "65000:100" || len(af[0].GetExportRouteTargets()) != 1 || af[0].GetExportRouteTargets()[0] != "65000:100" ||
		len(af[0].GetImportRouteTargets()) != 2 || af[0].GetImportRouteTargets()[1] != "65000:200" {
		t.Fatalf("vpn export %v", af)
	}
	if af[1].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST || af[1].GetRouteDistinguisher() != "65000:100" ||
		len(af[1].GetExportRouteTargets()) != 1 || len(af[1].GetImportRouteTargets()) != 1 {
		t.Fatalf("ipv6 vpn export %v", af[1])
	}
	if d := p.get("up1", "routing_instance/default").GetRoutingInstance().GetBgp().GetAddressFamilies(); len(d) != 0 {
		t.Fatalf("default instance exports %v", d)
	}
}

// The default instance's peer group activates IPV4_VPN and IPV6_VPN
// (rfc4760 8, MPLS-17; rfc4659 3.4, V6VPN-4), carried as the
// contract's families beside unicast.
func TestRenderVpnFamilies(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), fullMpls()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "peer group placed", func() bool { return p.get("up1", "bgp_peer_group/default/core") != nil })
	fams := p.get("up1", "bgp_peer_group/default/core").GetBgpPeerGroup().GetAddressFamilies()
	if len(fams) != 3 || fams[0].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST ||
		fams[1].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN || !fams[1].GetNextHopSelf() ||
		fams[2].GetFamily() != upv1.AddressFamily_ADDRESS_FAMILY_IPV6_VPN || !fams[2].GetNextHopSelf() {
		t.Fatalf("families %v", fams)
	}
}

// An LDP process needs the mpls capability beside the LDP protocol
// (ADR 0057 point 7): a UP advertising LDP without mpls is refused by
// name, one advertising both is placed, one advertising neither is
// refused for the protocol first.
func TestLdpNeedsTheMplsCapability(t *testing.T) {
	comp, p := start(t)
	p.advertise("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP)
	p.advertiseMpls("up2", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP)
	if err := commit(t, comp.Datastore(), fullMpls()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up2 placed", func() bool { return p.get("up2", "ldp_instance/default") != nil })
	time.Sleep(50 * time.Millisecond)
	if p.count("up1") != 0 {
		t.Fatal("routing placed on a UP that does not advertise mpls")
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: p}
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "up1 does not advertise MPLS") {
		t.Fatalf("gate error: %v", err)
	}
	p.advertiseMpls("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP)
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "up1 does not advertise LDP") {
		t.Fatalf("gate error without the protocol: %v", err)
	}
	p.advertiseMpls("up1", upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP)
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n == 0 || p.get("up1", "ldp_instance/default") == nil {
		t.Fatalf("after advertising: applied %d, err %v", n, err)
	}
}

// The VPN leaves are refused where FRR would export nothing or where
// the export is not the instance's to make (ADR 0057 points 1 and 3).
func TestVerifyVpnLeaves(t *testing.T) {
	comp, _ := start(t)
	ups := `"user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}`
	inst := func(name, kind, body string) string {
		return `{` + twoUPs + `, "network-instances": {"network-instance": [{"config": {"name": "` + name + `", "type": "` + kind + `"},
		  "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}}, ` + ups + `, ` + body + `}}]}}]}}`
	}
	cases := []struct{ name, js, want string }{
		{"export target without rd", inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "export-route-target": ["65000:1"]}}]}`), "network-instance blue: an export-route-target needs the route-distinguisher on the IPV4_UNICAST family"},
		{"export target without rd on the default instance", inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "export-route-target": ["65000:1"]}}]}`), "network-instance default: an export-route-target needs the route-distinguisher on the IPV6_UNICAST family"},
		{"vpn family on a vrf peer group", inst("blue", "L3VRF", `"peer-groups": {"peer-group": [{"config": {"name": "g", "remote-as": 1}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_VPN"}}]}}]}`), "network-instance blue: the VPN families are activated on the default instance's peers"},
		{"vpn family on a vrf neighbor", inst("blue", "L3VRF", `"neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up1", "remote-as": 1}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_VPN"}}]}}]}`), "the VPN families are activated on the default instance's peers"},
		{"ipv6 vpn without an ipv6 update-source", inst("default", "DEFAULT_INSTANCE", `"neighbors": {"neighbor": [{"config": {"address": "10.254.0.100", "user-plane": "up1", "remote-as": 65000}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_VPN"}}]}}]}`), "activates IPV6_VPN but its update-source carries no IPv6 address"},
		{"ipv6 vpn by the group without an ipv6 update-source", inst("default", "DEFAULT_INSTANCE", `"peer-groups": {"peer-group": [{"config": {"name": "core", "remote-as": 65000}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV6_VPN"}}]}}]}, "neighbors": {"neighbor": [{"config": {"address": "10.254.0.100", "user-plane": "up1", "peer-group": "core"}}]}`), "activates IPV6_VPN but its update-source carries no IPv6 address"},
		{"rd not as:nn or ip:nn", inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "blue"}}]}`), "does not match pattern"},
		{"target not as:nn or ip:nn", inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "192.0.2.1:7", "export-route-target": ["65000"]}}]}`), "does not match pattern"},
		// design/vxlan.md E4: one EVPN underlay instance, the default.
		{"evpn on a vrf", inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN"}}]}`), "network-instance blue: L2VPN_EVPN is the default instance's family, the EVPN underlay"},
		{"evpn on a vrf peer", inst("blue", "L3VRF", `"neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up1", "remote-as": 1}, "address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN"}}]}}]}`), "network-instance blue: L2VPN_EVPN is activated on the default instance's peers"},
		{"an rd on the evpn family", inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN", "route-distinguisher": "65000:1"}}]}`), "the L2VPN_EVPN family takes no route-distinguisher or route targets; a VNI's are on its vxlan-terminator"},
		{"a target on the evpn family", inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN", "import-route-target": ["65000:1"]}}]}`), "takes no route-distinguisher or route targets"},
		{"a redistribute into the evpn family", inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN", "redistribute": ["CONNECTED"]}}]}`), "the L2VPN_EVPN family has no routes to redistribute into"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := commit(t, comp.Datastore(), tc.js)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	// Both RD forms are accepted (rfc4364 4.2).
	if err := commit(t, comp.Datastore(), inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "192.0.2.1:7", "export-route-target": ["4200000000:4294967295"]}}]}`)); err != nil {
		t.Fatal(err)
	}
	// The default instance carries L2VPN_EVPN and activates it on a peer.
	if err := commit(t, comp.Datastore(), inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN"}}]},
	    "neighbors": {"neighbor": [{"config": {"address": "10.254.0.100", "user-plane": "up1", "remote-as": 65000}, "address-families": {"address-family": [{"config": {"afi-safi": "L2VPN_EVPN"}}]}}]}`)); err != nil {
		t.Fatalf("evpn on the default instance: %v", err)
	}
	// The IPv6 family exports as the IPv4 one does, with the same RD or
	// another (rfc4659 2, V6VPN-2; ADR 0057 amendment for vbng #403).
	if err := commit(t, comp.Datastore(), inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "65000:1", "export-route-target": ["65000:1"]}}, {"config": {"afi-safi": "IPV6_UNICAST", "route-distinguisher": "65000:2", "export-route-target": ["65000:1"]}}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV6_UNICAST", "route-distinguisher": "65000:1", "import-route-target": ["65000:1"]}}]}`)); err != nil {
		t.Fatal(err)
	}
	// A leak through the VPN RIB (rfc4364 4.3.6; ADR 0058 points 1 and
	// 2, LEAK-6): an import target needs no RD on a VRF or on the
	// default instance, and the default instance exports with the RD
	// and an export target as a VRF does.
	if err := commit(t, comp.Datastore(), inst("blue", "L3VRF", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "import-route-target": ["65000:1"]}}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "import-route-target": ["65000:100"]}}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), inst("default", "DEFAULT_INSTANCE", `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "route-distinguisher": "65000:1", "import-route-target": ["65000:100"], "export-route-target": ["65000:1"]}}, {"config": {"afi-safi": "IPV6_UNICAST", "route-distinguisher": "65000:1", "import-route-target": ["65000:100"], "export-route-target": ["65000:1"]}}]}`)); err != nil {
		t.Fatal(err)
	}
}

// refusingPlacer accepts nothing: the CP's placement store is down.
type refusingPlacer struct{ *fakePlacer }

func (refusingPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, errors.New("journal down")
}

func TestReconcileReportsAPlacementThatCannotBeStored(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), full()); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: refusingPlacer{newFakePlacer()}}
	if r.Name() != "sci-render" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	if n, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "place on") || n != 0 {
		t.Fatalf("applied %d, err %v", n, err)
	}
}

func TestVerifiersRefuse(t *testing.T) {
	comp, _ := start(t)
	ni := func(protocols string) string {
		return `{` + twoUPs + `, ` + policy + `, "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
		  "interfaces": {"interface": [{"config": {"id": "lo0", "type": "LOOPBACK"}}, {"config": {"id": "core-up1", "type": "UPLINK", "user-plane": "up1", "port": "core0"}}]},
		  "protocols": {"protocol": [` + protocols + `]}}]}}`
	}
	bgp := func(body string) string {
		return ni(`{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}}, ` + body + `}}`)
	}
	ups := `"user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}`
	// The LDP cases: a default instance with a loopback per UP (up1's
	// addressed, up2's not), an mpls-enabled uplink on up1, a plain
	// uplink on up2, and the LDP body under test.
	ldp := func(kind, body string) string {
		return `{` + twoUPs + `, "network-instances": {"network-instance": [{"config": {"name": "default", "type": "` + kind + `"},
		  "interfaces": {"interface": [
		    {"config": {"id": "lo-up1", "type": "LOOPBACK", "user-plane": "up1", "ipv4-address": ["10.254.0.1/32"]}},
		    {"config": {"id": "lo-up2", "type": "LOOPBACK", "user-plane": "up2"}},
		    {"config": {"id": "core-up1", "type": "UPLINK", "user-plane": "up1", "port": "core0", "mpls-enabled": true}},
		    {"config": {"id": "core-up2", "type": "UPLINK", "user-plane": "up2", "port": "core0"}}]},
		  "protocols": {"protocol": [{"config": {"identifier": "LDP", "name": "ldp"}, "ldp": {` + body + `}}]}}]}}`
	}
	ldpUP1 := `"user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}`
	ldpBoth := `"user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]}`
	ldpIfaces := func(ids ...string) string {
		var items []string
		for _, id := range ids {
			items = append(items, `{"config": {"id": "`+id+`"}}`)
		}
		return `"address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST"}, "interfaces": {"interface": [` + strings.Join(items, ", ") + `]}}]}`
	}
	cases := []struct{ name, js, want string }{
		{"ldp in a vrf", ldp("L3VRF", ldpUP1), "network-instance default: ldp runs in the default instance only"},
		{"ldp on no UP", ldp("DEFAULT_INSTANCE", `"global": {"config": {"hello-interval": 5}}`), "ldp runs on no user-plane"},
		{"ldp on unknown UP", ldp("DEFAULT_INSTANCE", `"user-planes": {"user-plane": [{"config": {"user-plane": "up9", "router-id": "1.1.1.1"}}]}`), "ldp names unknown user-plane \"up9\""},
		{"ldp transport interface elsewhere", ldp("DEFAULT_INSTANCE", `"user-planes": {"user-plane": [{"config": {"user-plane": "up2", "router-id": "10.254.0.2", "ipv4-transport-interface": "lo-up1"}}]}`), "ldp transport interface \"lo-up1\" is not an interface of the instance on user-plane up2"},
		{"ldp transport interface unaddressed", ldp("DEFAULT_INSTANCE", `"user-planes": {"user-plane": [{"config": {"user-plane": "up2", "router-id": "10.254.0.2", "ipv4-transport-interface": "lo-up2"}}]}`), "ldp transport interface \"lo-up2\" has no IPv4 address"},
		{"ldp ipv6 transport interface unaddressed", ldp("DEFAULT_INSTANCE", `"user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1", "ipv6-transport-interface": "lo-up1"}}]}`), "ldp transport interface \"lo-up1\" has no IPv6 address"},
		{"ldp vpn family", ldp("DEFAULT_INSTANCE", ldpUP1+`, "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_VPN"}}]}`), "ldp address-family IPV4_VPN is not IPV4_UNICAST or IPV6_UNICAST"},
		{"ldp interface elsewhere", ldp("DEFAULT_INSTANCE", ldpUP1+`, `+ldpIfaces("nope")), "ldp interface \"nope\" is not an interface of the instance"},
		{"ldp interface a loopback", ldp("DEFAULT_INSTANCE", ldpUP1+`, `+ldpIfaces("lo-up1")), "ldp interface \"lo-up1\" is not an UPLINK"},
		{"ldp interface on an unlisted UP", ldp("DEFAULT_INSTANCE", ldpUP1+`, `+ldpIfaces("core-up1", "core-up2")), "ldp interface \"core-up2\" lives on user-plane \"up2\", which ldp does not list"},
		{"ldp interface without mpls", ldp("DEFAULT_INSTANCE", ldpBoth+`, `+ldpIfaces("core-up1", "core-up2")), "ldp interface \"core-up2\" is not mpls-enabled"},
		{"two bgp instances", ni(`{"config": {"identifier": "BGP", "name": "a"}, "bgp": {"global": {"config": {"as": 1}}, ` + ups + `}}, {"config": {"identifier": "BGP", "name": "b"}, "bgp": {"global": {"config": {"as": 1}}, ` + ups + `}}`), "more than one BGP"},
		{"bgp on no UP", bgp(`"neighbors": {"neighbor": []}`), "bgp runs on no user-plane"},
		{"bgp without as", ni(`{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {` + ups + `}}`), "bgp needs an as"},
		{"bgp on unknown UP", bgp(`"user-planes": {"user-plane": [{"config": {"user-plane": "up9", "router-id": "1.1.1.1"}}]}`), "unknown user-plane \"up9\""},
		{"neighbor on an unlisted UP", bgp(ups + `, "neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up2", "remote-as": 1}}]}`), "which its bgp does not list"},
		{"neighbor unknown peer group", bgp(ups + `, "neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up1", "peer-group": "nope"}}]}`), "unknown peer-group"},
		{"neighbor update-source elsewhere", bgp(ups + `, "neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up1", "remote-as": 1, "update-source": "nope"}}]}`), "update-source"},
		{"ospf on no UP", ni(`{"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {"areas": {"area": []}}}`), "ospf runs on no user-plane"},
		{"ospf on unknown UP", ni(`{"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {"user-planes": {"user-plane": [{"config": {"user-plane": "up9", "router-id": "1.1.1.1"}}]}}}`), "ospf names unknown user-plane"},
		{"ospf interface elsewhere", ni(`{"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {` + ups + `, "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [{"config": {"id": "nope"}}]}}]}}}`), "not an interface of the instance"},
		{"ospfv3 on no UP", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {"areas": {"area": []}}}`), "ospfv3 runs on no user-plane"},
		{"ospfv3 on unknown UP", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {"user-planes": {"user-plane": [{"config": {"user-plane": "up9", "router-id": "1.1.1.1"}}]}}}`), "ospfv3 names unknown user-plane"},
		{"ospfv3 interface elsewhere", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {` + ups + `, "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [{"config": {"id": "nope"}}]}}]}}}`), "ospfv3 area 0.0.0.0 interface \"nope\" is not an interface of the instance"},
		{"ospfv3 key without an id", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {` + ups + `, "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [{"config": {"id": "core-up1", "authentication-key": "k"}}]}}]}}}`), "authentication-key-id and authentication-key go together"},
		{"ospfv3 id without a key", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {` + ups + `, "areas": {"area": [{"config": {"id": "0.0.0.0"}, "interfaces": {"interface": [{"config": {"id": "core-up1", "authentication-key-id": 1}}]}}]}}}`), "authentication-key-id and authentication-key go together"},
		{"ospfv3 redistribute policy unknown", ni(`{"config": {"identifier": "OSPFV3", "name": "ospfv3"}, "ospfv3": {"global": {"config": {"redistribute-policy": "nope"}}, ` + ups + `}}`), "ospfv3: unknown policy \"nope\""},
		{"static on unknown UP", ni(`{"config": {"identifier": "STATIC", "name": "s"}, "static-routes": {"static-route": [{"config": {"prefix": "10.0.0.0/8", "user-plane": "up9", "blackhole": true}}]}}`), "unknown user-plane \"up9\""},
		{"static with two next hops", ni(`{"config": {"identifier": "STATIC", "name": "s"}, "static-routes": {"static-route": [{"config": {"prefix": "10.0.0.0/8", "user-plane": "up1", "next-hop": "10.0.0.1", "blackhole": true}}]}}`), "exactly one of"},
		{"static via unknown interface", ni(`{"config": {"identifier": "STATIC", "name": "s"}, "static-routes": {"static-route": [{"config": {"prefix": "10.0.0.0/8", "user-plane": "up1", "interface": "nope"}}]}}`), "not an interface of the instance"},
		{"static without a UP", ni(`{"config": {"identifier": "STATIC", "name": "s"}, "static-routes": {"static-route": [{"config": {"prefix": "10.0.0.0/8", "blackhole": true}}]}}`), "without key user-plane"},
		{"redistribute policy unknown", bgp(ups + `, "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "redistribute-policy": "nope"}}]}`), "unknown policy \"nope\""},
		{"ospf redistribute policy unknown", ni(`{"config": {"identifier": "OSPF", "name": "ospf"}, "ospf": {"global": {"config": {"redistribute-policy": "nope"}}, ` + ups + `}}`), "unknown policy \"nope\""},
		{"peer group export policy unknown", bgp(ups + `, "peer-groups": {"peer-group": [{"config": {"name": "g"}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "export-policy": "nope"}}]}}]}`), "peer-group g: unknown policy"},
		{"neighbor import policy unknown", bgp(ups + `, "neighbors": {"neighbor": [{"config": {"address": "10.0.0.2", "user-plane": "up1", "remote-as": 1}, "address-families": {"address-family": [{"config": {"afi-safi": "IPV4_UNICAST", "import-policy": "nope"}}]}}]}`), "neighbor 10.0.0.2: unknown policy"},
		{"statement prefix set unknown", `{"routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "p"}, "statements": {"statement": [{"config": {"sequence": 10, "match-prefix-set": "nope"}}]}}]}}}`, "unknown prefix-set"},
		{"statement community set unknown", `{"routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "p"}, "statements": {"statement": [{"config": {"sequence": 10, "match-community-set": "nope"}}]}}]}}}`, "unknown community-set"},
		{"statement delete set unknown", `{"routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "p"}, "statements": {"statement": [{"config": {"sequence": 10, "set-community-delete": "nope"}}]}}]}}}`, "unknown community-set"},
		{"statement as-path set unknown", `{"routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "p"}, "statements": {"statement": [{"config": {"sequence": 10, "match-as-path-set": "nope"}}]}}]}}}`, "unknown as-path-set"},
		{"statement source instance unknown", `{"routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "p"}, "statements": {"statement": [{"config": {"sequence": 10, "match-source-network-instance": "nope"}}]}}]}}}`, "policy-definition p statement 10: unknown network-instance \"nope\""},
		{"mixed prefix set", `{"routing-policy": {"defined-sets": {"prefix-sets": {"prefix-set": [{"config": {"name": "m"}, "prefixes": {"prefix": [{"config": {"sequence": 10, "prefix": "10.0.0.0/8"}}, {"config": {"sequence": 20, "prefix": "2001:db8::/32"}}]}}]}}}}`, "mixes IPv4 and IPv6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := commit(t, comp.Datastore(), tc.js)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

// PolicyNames and BgpUserPlanes are what the ipam verifier reads.
func TestPolicyNamesAndBgpUserPlanes(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), full()); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	names, err := PolicyNames(tree)
	if err != nil || !names["pref-high"] || !names["pref-low"] || len(names) != 2 {
		t.Fatalf("policies %v %v", names, err)
	}
	ups, err := BgpUserPlanes(tree)
	if err != nil || len(ups["default"]) != 2 || ups["default"][0] != "up1" {
		t.Fatalf("bgp ups %v %v", ups, err)
	}
}

// The impact classes: an AS or router-id change (BGP, OSPF or LDP) and
// a protocol deletion recreate the process; a neighbor, a policy or an
// LDP knob applies in place.
func TestImpactClasses(t *testing.T) {
	const proto = "/network-instances/network-instance[name=blue]/protocols/protocol[identifier=BGP][name=bgp]"
	const ldp = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=LDP][name=ldp]"
	disruptive := []struct {
		path string
		op   config.ChangeOp
		want string
	}{
		{proto + "/bgp/global/config/as", config.ChangeUpdate, "bgp blue"},
		{proto + "/bgp/user-planes/user-plane[user-plane=up1]/config/router-id", config.ChangeUpdate, "bgp blue on up1"},
		{proto, config.ChangeDelete, "bgp blue"},
		{ldp + "/ldp/user-planes/user-plane[user-plane=up2]/config/router-id", config.ChangeUpdate, "ldp default on up2"},
		{ldp, config.ChangeDelete, "ldp default"},
		{"/network-instances/network-instance[name=default]/protocols/protocol[identifier=OSPFV3][name=ospfv3]/ospfv3/user-planes/user-plane[user-plane=up1]/config/router-id", config.ChangeUpdate, "ospfv3 default on up1"},
	}
	for _, d := range disruptive {
		impact, entity := classify(config.Change{Path: config.MustParsePath(d.path), Op: d.op})
		if impact != config.EntityDisruptive || entity != d.want {
			t.Fatalf("%s classified %v %q", d.path, impact, entity)
		}
	}
	for _, s := range []string{proto + "/bgp/neighbors/neighbor[user-plane=up1][address=10.0.0.2]/config/remote-as", proto + "/bgp/global/config/graceful-restart",
		proto + "/bgp/address-families/address-family[afi-safi=IPV4_UNICAST]/config/route-distinguisher",
		ldp + "/ldp/global/config/hello-interval", ldp + "/ldp/user-planes/user-plane[user-plane=up1]/config/ipv4-transport-interface",
		ldp + "/ldp/neighbors/neighbor[address=10.254.0.9]/config/password", ldp + "/ldp/address-families/address-family[afi-safi=IPV4_UNICAST]/interfaces/interface[id=core-up1]/config/id",
		"/routing-policy/policy-definitions/policy-definition[name=p]/config/name", "/network-instances/network-instance[name=blue]/config/description"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(s), Op: config.ChangeUpdate}); impact != config.Hitless {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
	if impact, _ := classify(config.Change{Path: config.MustParsePath(proto), Op: config.ChangeUpdate}); impact != config.Hitless {
		t.Fatal("creating a protocol is disruptive")
	}
}

// A policy's source instance reaches the UP in bgpd's naming (ADR 0058
// amendment of 2026-11-16): the default instance as "default" whatever
// the tree calls it, a VRF by its name.
func TestPolicySourceInstanceIsNamedForBgpd(t *testing.T) {
	comp, p := start(t)
	js := `{` + twoUPs + `, "network-instances": {"network-instance": [
	  {"config": {"name": "main", "type": "DEFAULT_INSTANCE"}, "protocols": {"protocol": [
	    {"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
	      "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}}}]}},
	  {"config": {"name": "blue", "type": "L3VRF"}}]},
	  "routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "leak-out"}, "statements": {"statement": [
	    {"config": {"sequence": 10, "action": "DENY", "match-source-network-instance": "main"}},
	    {"config": {"sequence": 20, "action": "DENY", "match-source-network-instance": "blue"}},
	    {"config": {"sequence": 30}}]}}]}}}`
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "policy placed", func() bool { return p.get("up1", "route_policy/leak-out") != nil })
	st := p.get("up1", "route_policy/leak-out").GetRoutePolicy().GetStatements()
	if len(st) != 3 || st[0].GetMatchSourceNetworkInstance() != "default" || st[1].GetMatchSourceNetworkInstance() != "blue" || st[2].GetMatchSourceNetworkInstance() != "" {
		t.Fatalf("statements %v", st)
	}
}
