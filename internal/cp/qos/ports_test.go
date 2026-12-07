// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package qos_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// portTree is one UP with one port carrying the qos container given.
func portTree(up, port, qosJSON string) string {
	return `{"user-planes": {"user-plane": [{"config": {"name": "` + up + `"}, "ports": {"port": [{"config": {"name": "` + port + `"}, "qos": ` + qosJSON + `}]}}]}}`
}

const threeTiers = `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [
  {"config": {"name": "olt-100", "svids": ["100"], "rate": 6000000, "burst": 16000, "weight": 2}},
  {"config": {"name": "olt-200", "svids": ["200", "210-219"], "rate": 3000000, "burst": 16000}},
  {"config": {"name": "olt-300", "svids": ["300"]}}]}}`

// QOS-23, QOS-24 (TR-101 R-196 to R-203; ADR 0060 point 5): the
// verifier refuses a tree that could not be built as written and
// allows oversubscription (the groups above sum to 12 Mbit/s under an
// 8 Mbit/s port).
func TestPortSchedulerVerifier(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"three tiers, oversubscribed", portTree("up1", "access0", threeTiers), ""},
		{"a rate alone", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 1500}}`), ""},
		{"no tree", portTree("up1", "access0", `{"config": {}}`), ""},
		{"groups without a rate", portTree("up1", "access0", `{"svlan-groups": {"svlan-group": [{"config": {"name": "g", "svids": ["100"]}}]}}`), "svlan-groups without a qos rate"},
		{"burst without a rate", portTree("up1", "access0", `{"config": {"burst": 16000}}`), "qos burst without a rate"},
		{"rate without a burst", portTree("up1", "access0", `{"config": {"rate": 8000000}}`), "qos rate needs a burst"},
		{"burst below the mtu", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 1499}}`), "qos burst 1499 bytes is below the port MTU 1500"},
		{"a jumbo port raises the bound", `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 9000}, "qos": {"config": {"rate": 8000000, "burst": 8000}}}]}}]}}`, "burst 8000 bytes is below the port MTU 9000"},
		{"a group above its port", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "g", "svids": ["100"], "rate": 8000001, "burst": 16000}}]}}`), "svlan-group g: rate 8000001 is above the port's 8000000"},
		{"a group rate without a burst", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "g", "svids": ["100"], "rate": 1000000}}]}}`), "svlan-group g: rate and burst go together"},
		{"a group burst below the mtu", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "g", "svids": ["100"], "rate": 1000000, "burst": 100}}]}}`), "svlan-group g: burst 100 bytes is below the port MTU 1500"},
		{"two groups sharing an svid", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "a", "svids": ["100-110"]}}, {"config": {"name": "b", "svids": ["105"]}}]}}`), "svlan-group b: svid 105 is also in svlan-group a"},
		{"a range out of order", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "a", "svids": ["200-100"]}}]}}`), `svid "200-100" is not a value or range within 1 to 4094 in order`},
		{"a vid above 4094", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "a", "svids": ["4095"]}}]}}`), `svid "4095"`},
		{"no svid", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "a"}}]}}`), "svids"},
		{"a zero weight", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "a", "svids": ["1"], "weight": 0}}]}}`), "weight"},
	}
	for _, c := range cases {
		ds := start(t)
		err := commit(t, ds, c.doc)
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// QOS-24, QOS-42 (ADR 0060 point 8): the tree as the contract carries
// it, keyed by UP and port name, bits per second and bytes as the tree
// holds them, the S-VIDs as ranges, the default weight filled in; a
// port without a rate has no entry.
func TestPortSchedulersDecode(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, portTree("up1", "access0", threeTiers)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, portTree("up2", "access0", `{"config": {}}`)); err != nil {
		t.Fatal(err)
	}
	tree, _ := ds.Running()
	trees, err := qos.PortSchedulers(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := &upv1.PortScheduler{Id: "access0", RateBps: 8000000, BurstBytes: 16000, Groups: []*upv1.SvlanGroup{
		{Name: "olt-100", Svids: []*upv1.VlanRange{{Low: 100, High: 100}}, RateBps: 6000000, BurstBytes: 16000, Weight: 2},
		{Name: "olt-200", Svids: []*upv1.VlanRange{{Low: 200, High: 200}, {Low: 210, High: 219}}, RateBps: 3000000, BurstBytes: 16000, Weight: 1},
		{Name: "olt-300", Svids: []*upv1.VlanRange{{Low: 300, High: 300}}, Weight: 1}}}
	if got := trees["up1"]["access0"]; !proto.Equal(got, want) {
		t.Fatalf("up1 access0: %v", got)
	}
	if len(trees["up2"]) != 0 || len(trees) != 1 {
		t.Fatalf("a port without a rate has a tree: %v", trees)
	}
}

func (f *fakePlacer) portTree(up, id string) *upv1.PortScheduler {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up][id].GetPortScheduler()
}

// QOS-6, QOS-7, QOS-41 (ADR 0060 point 5): a port's tree reaches the
// one UP whose port it is as a PortScheduler named by the port; an
// unchanged tree places nothing again, a rate change is one upsert, a
// port that loses its rate is one deletion, and the other UP's port
// is untouched.
func TestPortSchedulersAreProjectedPerUP(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{
		"up1": {QosHierarchy: true}, "up2": {QosHierarchy: true}}}
	ds := startWith(t)
	r := qos.Registration(p).Reconcilers[1]
	if r.Name() != "port-schedulers" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	commitJSON(t, ds, `{"user-planes": {"user-plane": [
	  {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}, "qos": `+threeTiers+`}, {"config": {"name": "core0"}}]}},
	  {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]}}`)
	tree, _ := ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 1 || p.calls != 1 {
		t.Fatalf("first: %d %v calls %d", n, err, p.calls)
	}
	got := p.portTree("up1", "access0")
	if got.GetRateBps() != 8000000 || len(got.GetGroups()) != 3 || got.GetGroups()[0].GetWeight() != 2 {
		t.Fatalf("up1: %v", got)
	}
	if len(p.placed["up2"]) != 0 {
		t.Fatalf("up2 got a tree it has none of: %v", p.placed["up2"])
	}
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || p.calls != 1 {
		t.Fatalf("unchanged: %d %v calls %d", n, err, p.calls)
	}
	commitJSON(t, ds, portTree("up1", "access0", `{"config": {"rate": 10000000}}`))
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 1 || p.portTree("up1", "access0").GetRateBps() != 10000000 {
		t.Fatalf("rate change: %d %v %v", n, err, p.portTree("up1", "access0"))
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/user-planes/user-plane[name=up1]/ports/port[name=access0]/qos"))
	}); err != nil {
		t.Fatal(err)
	}
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 1 || len(p.placed["up1"]) != 0 {
		t.Fatalf("delete: %d %v %v", n, err, p.placed["up1"])
	}
}

// ADR 0060 point 8, ADR 0032 point 5: a UP that associated without
// qos_hierarchy receives no tree and the component stays unconverged
// naming it; one without a tree is converged whatever it advertises;
// one that has not associated is placed.
func TestPortSchedulersSkipAUPWithoutTheBit(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{
		"up1": {QosScheduler: true}, "up2": {}}}
	ds := startWith(t)
	r := qos.Registration(p).Reconcilers[1]
	commitJSON(t, ds, `{"user-planes": {"user-plane": [
	  {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}, "qos": `+threeTiers+`}]}},
	  {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
	  {"config": {"name": "up3"}, "ports": {"port": [{"config": {"name": "access0"}, "qos": `+threeTiers+`}]}}]}}`)
	tree, _ := ds.Running()
	n, err := r.Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "user-plane up1 does not advertise qos_hierarchy; its port schedulers are not placed") {
		t.Fatalf("err %v", err)
	}
	if n != 1 || len(p.placed["up1"]) != 0 || len(p.placed["up2"]) != 0 || p.portTree("up3", "access0") == nil {
		t.Fatalf("placed %d: %v", n, p.placed)
	}
}

// A port rate or a group rate of zero is refused by name (the leaf
// admits the value, the tree has no meaning for it).
func TestPortSchedulerVerifierRefusesZeroRates(t *testing.T) {
	for _, c := range []struct{ name, doc, want string }{
		{"a zero port rate", portTree("up1", "access0", `{"config": {"rate": 0, "burst": 16000}}`), "qos rate must be above zero"},
		{"a zero group rate", portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "g", "svids": ["1"], "rate": 0, "burst": 16000}}]}}`), "svlan-group g: rate and burst must be above zero"},
	} {
		err := commit(t, start(t), c.doc)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// A placement the store refuses is the port reconciler's error, named
// by the UP, and the component stays unconverged.
func TestPortSchedulersReportAPlacementThatCannotBeStored(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{}}
	ds := startWith(t)
	commitJSON(t, ds, portTree("up1", "access0", threeTiers))
	tree, _ := ds.Running()
	r := qos.Registration(refusingPlacer{p}).Reconcilers[1]
	if n, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), `place on "up1": journal down`) || n != 0 {
		t.Fatalf("applied %d, err %v", n, err)
	}
}

// vxlanGroup is two UPs with access0, the group g of both with the
// terminator vx1 (mtu 9000) as its logical port and the terminator's
// local address in the default instance.
const vxlanGroup = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "access": {
    "vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx1", "vni": 100, "resilience-group": "g", "local-address": "192.0.2.1", "remote-address": "203.0.113.9", "mtu": 9000}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "g", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["vx1"]}}]},
      "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]}}]}}}`

// design/vxlan.md T7 (ADR 0091 point 6, VXL-12): a port tree on the
// name of a VXLAN terminator is refused where the tree is verified, by
// its own reason beside osvbng-access's T4, which refuses the port of
// that name; and a terminator's mtu is a logical port's MTU for the
// bound every burst must reach.
func TestAPortTreeOnATerminatorIsRefused(t *testing.T) {
	// The group's local address is verified against the routing
	// policies, so the schema carries osvbng-routing-policy too.
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), routing.Registration(noPlacer{}),
		pipeline.Registration(), qos.Registration(noPlacer{}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	ds := comp.Datastore()
	if err := commit(t, ds, vxlanGroup); err != nil {
		t.Fatal(err)
	}
	err = commit(t, ds, portTree("up1", "vx1", `{"config": {"rate": 8000000, "burst": 16000}}`))
	if err == nil || !strings.Contains(err.Error(), "user-plane up1 port vx1: a port tree on the name of vxlan-terminator vx1; a terminator carries no tree") ||
		!strings.Contains(err.Error(), "design/vxlan.md T4") {
		t.Fatalf("a tree on a terminator: %v", err)
	}
	err = commit(t, ds, policers(`{"config": {"name": "a", "cir": 1000, "pir": 1000, "bc": 8000, "be": 9000}}`))
	if err == nil || !strings.Contains(err.Error(), "bc 8000 bytes is below the largest port MTU 9000") {
		t.Fatalf("a burst below the terminator's mtu: %v", err)
	}
	if err := commit(t, ds, portTree("up1", "access0", `{"config": {"rate": 8000000, "burst": 16000}}`)); err != nil {
		t.Fatalf("a tree on a port: %v", err)
	}
}
