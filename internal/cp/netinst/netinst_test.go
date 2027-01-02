// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netinst

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

type fakePlacer struct {
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
	caps   map[string]*upv1.Capabilities
	sent   []string
}

func newFakePlacer() *fakePlacer {
	return &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{}}
}

func (f *fakePlacer) Capabilities(up string) (*upv1.Capabilities, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.caps[up]
	return c, ok
}

// advertise is the UP's association: what it says it can hold.
func (f *fakePlacer) advertise(up string, mpls bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps[up] = &upv1.Capabilities{Mpls: mpls}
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
		if up != "" {
			out = append(out, up)
		}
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
		f.sent = append(f.sent, "+"+up+":"+t+"/"+id)
	}
	for _, d := range dels {
		delete(f.placed[up], d.GetEntityType()+"/"+d.GetEntityId())
		f.sent = append(f.sent, "-"+up+":"+d.GetEntityType()+"/"+d.GetEntityId())
	}
	return 1, nil
}

// order is every change sent so far, in the order of the batches: "+"
// or "-", the set it went to (empty for the shard-wide one) and the
// entity.
func (f *fakePlacer) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func (f *fakePlacer) get(up, key string) *upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up][key]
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

func commit(t *testing.T, ds *config.Datastore, js string) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

func start(t *testing.T) (*config.Component, *fakePlacer) {
	t.Helper()
	p := newFakePlacer()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), Registration(p))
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

const ups = `"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "core0"}}]}}]}`

// The uplink below is untagged and sets the port's own 9000 (its mtu
// may only repeat its port's).
const cfg = `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "core0", "mtu": 9000}}]}}]}, "network-instances": {"network-instance": [
  {"config": {"name": "internet", "type": "L3VRF"}, "interfaces": {"interface": [
    {"config": {"id": "ci-lo0", "user-plane": "up1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
    {"config": {"id": "ci-core0", "user-plane": "up1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.0.1/24"], "mtu": 9000, "mpls-enabled": true}}
  ]}}]}}`

// VRFs go to every UP; interfaces to the UP that owns them, with
// their kind, binding, addresses, MTU and MPLS leaf (ADR 0057 point 5:
// the uplink carries it, the loopback that did not ask does not).
func TestRenderPlacesVrfsEverywhereAndInterfacesPerUP(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool {
		return p.get("", "vrf/internet") != nil && p.get("up1", "core_interface/ci-lo0") != nil && p.get("up1", "core_interface/ci-core0") != nil
	})
	lo := p.get("up1", "core_interface/ci-lo0").GetCoreInterface()
	if lo.GetLoopback() == nil || lo.GetVrfId() != "internet" || len(lo.GetIpv4Addresses()) != 1 || !lo.GetEnabled() {
		t.Fatalf("loopback %v", lo)
	}
	core := p.get("up1", "core_interface/ci-core0").GetCoreInterface()
	if core.GetUplink().GetPort() != "core0" || core.GetMtu() != 9000 || !core.GetMplsEnabled() || lo.GetMplsEnabled() {
		t.Fatalf("uplink %v, loopback %v", core, lo)
	}
	// ADR 0038 point 7: both are mirrored for the routing stack.
	if !lo.GetLoopback().GetKernelMirror() || !core.GetUplink().GetKernelMirror() {
		t.Fatalf("not mirrored: %v %v", lo, core)
	}
	waitFor(t, "converged", comp.Converged)

	// Removing the interfaces unplaces them from up1 and leaves the
	// shard-wide VRF alone; up1 stays a placed UP the reconciler
	// visits with nothing desired.
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/network-instances/network-instance[name=internet]/interfaces"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "interfaces unplaced", func() bool {
		return p.get("up1", "core_interface/ci-lo0") == nil && p.get("up1", "core_interface/ci-core0") == nil
	})
	if p.get("", "vrf/internet") == nil {
		t.Fatal("vrf unplaced with the interfaces")
	}
	waitFor(t, "converged after removal", comp.Converged)
}

// A Vrf is shard-wide and an interface is a user plane's, two batches
// on the wire. A network instance created with its interfaces sends
// the Vrf first; one removed with its interfaces still in it sends
// their deletions first and the Vrf's last, or the user plane refuses
// a Vrf an interface is still bound into.
func TestAnInstanceGoesAfterItsInterfacesAndComesBeforeThem(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "converged", comp.Converged)
	index := func(sent []string, entry string) int {
		i := slices.Index(sent, entry)
		if i < 0 {
			t.Fatalf("%s not sent: %v", entry, sent)
		}
		return i
	}
	created := p.order()
	if vrf := index(created, "+:vrf/internet"); vrf > index(created, "+up1:core_interface/ci-lo0") || vrf > index(created, "+up1:core_interface/ci-core0") {
		t.Fatalf("an interface was sent before its vrf: %v", created)
	}
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/network-instances/network-instance[name=internet]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the instance unplaced", func() bool { return p.get("", "vrf/internet") == nil })
	removed := p.order()[len(created):]
	if vrf := index(removed, "-:vrf/internet"); vrf < index(removed, "-up1:core_interface/ci-lo0") || vrf < index(removed, "-up1:core_interface/ci-core0") {
		t.Fatalf("the vrf's deletion was sent before its interfaces': %v", removed)
	}
}

// The default instance renders no VRF and binds its interfaces to the
// global table; a loopback with no UP is placed shard-wide, the shape
// a resilience group's gateway address needs on every member (TR-459
// 4.4.6).
func TestDefaultInstanceAndShardWideLoopback(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), `{`+ups+`, "network-instances": {"network-instance": [
	  {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
	    {"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]}}]}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "shard-wide loopback", func() bool { return p.get("", "core_interface/ci-lo0") != nil })
	if lo := p.get("", "core_interface/ci-lo0").GetCoreInterface(); lo.GetVrfId() != "" {
		t.Fatalf("default instance interface bound to %q", lo.GetVrfId())
	}
	if p.get("", "vrf/default") != nil {
		t.Fatal("default instance rendered a vrf")
	}
}

// Verifiers refuse what the reconciler could not place honestly.
func TestVerifiersRefuse(t *testing.T) {
	comp, _ := start(t)
	cases := []struct{ name, js, want string }{
		{"two defaults", `{"network-instances": {"network-instance": [{"config": {"name": "a", "type": "DEFAULT_INSTANCE"}}, {"config": {"name": "b", "type": "DEFAULT_INSTANCE"}}]}}`, "at most one"},
		{"uplink without up", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "u", "type": "UPLINK", "port": "core0"}}]}}]}}`, "names its user-plane"},
		{"uplink on a port the up lacks", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "u", "type": "UPLINK", "user-plane": "up1", "port": "core9"}}]}}]}}`, "not a port of"},
		{"loopback with a port", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "l", "type": "LOOPBACK", "port": "core0"}}]}}]}}`, "no port or vlan"},
		{"duplicate id", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "d", "type": "LOOPBACK"}}]}}, {"config": {"name": "y", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "d", "type": "LOOPBACK"}}]}}]}}`, "more than one"},
		{"unknown type", `{"network-instances": {"network-instance": [{"config": {"name": "a", "type": "L2VSI"}}]}}`, "identity"},
		{"tagged uplink above its port", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "u", "type": "UPLINK", "user-plane": "up1", "port": "core0", "vlan": 10, "mtu": 9000}}]}}]}}`, "mtu 9000 is above its port's 1500"},
		{"untagged uplink differing from its port", `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [{"config": {"id": "u", "type": "UPLINK", "user-plane": "up1", "port": "core0", "mtu": 1400}}]}}]}}`, "must be the port's 1500 or unset"},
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

// An L3VRF's name is as long as the schema takes and is its id on
// every user plane: what a kernel device is called there is the user
// plane's own (osvbng #1097; 1.3.1 refused a name past 15 bytes).
func TestAnL3VRFKeepsALongName(t *testing.T) {
	const long = "CUSTOMER-MPLS-MGMT-A"
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), `{"network-instances": {"network-instance": [{"config": {"name": "`+long+`", "type": "L3VRF"}}]}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "vrf placed", func() bool { return p.get("", "vrf/"+long) != nil })
	if v := p.get("", "vrf/"+long).GetVrf(); v.GetId() != long || v.GetName() != long {
		t.Fatalf("the vrf is not placed under its name: %v", v)
	}
}

// The MPLS gate (ADR 0057 point 7): a UP that advertised no mpls gets
// none of its interfaces placed and the component reports why; once it
// advertises mpls the placement follows; a UP that has not associated
// is placed and its apply result decides.
func TestMplsGateRefusesAnInterfaceTheUPCannotHold(t *testing.T) {
	comp, p := start(t)
	p.advertise("up1", false)
	if err := commit(t, comp.Datastore(), cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "vrf placed", func() bool { return p.get("", "vrf/internet") != nil })
	time.Sleep(50 * time.Millisecond)
	if p.get("up1", "core_interface/ci-core0") != nil || p.get("up1", "core_interface/ci-lo0") != nil {
		t.Fatal("interfaces placed on a UP that does not advertise mpls")
	}
	if comp.Converged() {
		t.Fatal("converged with a refused placement")
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: p}
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "user-plane up1 does not advertise mpls; its interfaces are not placed") {
		t.Fatalf("gate error: %v", err)
	}
	p.advertise("up1", true)
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n == 0 || !p.get("up1", "core_interface/ci-core0").GetCoreInterface().GetMplsEnabled() {
		t.Fatalf("after advertising: applied %d, err %v", n, err)
	}
	// A UP the CP has not heard from is placed; a UP without mpls keeps
	// its plain interfaces (the gate reads the leaf, not the capability
	// alone).
	p.advertise("up3", false)
	js := `{"user-planes": {"user-plane": [{"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "core0"}}]}}, {"config": {"name": "up3"}, "ports": {"port": [{"config": {"name": "core0"}}]}}]},
	  "network-instances": {"network-instance": [{"config": {"name": "internet", "type": "L3VRF"}, "interfaces": {"interface": [
	    {"config": {"id": "ci-core0-up2", "user-plane": "up2", "type": "UPLINK", "port": "core0", "mpls-enabled": true}},
	    {"config": {"id": "ci-core0-up3", "user-plane": "up3", "type": "UPLINK", "port": "core0"}}]}}]}}`
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up2 placed unknown", func() bool { return p.get("up2", "core_interface/ci-core0-up2") != nil })
	waitFor(t, "up3 placed without mpls", func() bool { return p.get("up3", "core_interface/ci-core0-up3") != nil })
	waitFor(t, "converged", comp.Converged)
}

// An uplink's mtu at or below its port's, or an untagged one repeating
// it, is accepted (ADR 0052 point 4).
func TestUplinkMTUWithinItsPort(t *testing.T) {
	comp, _ := start(t)
	js := `{` + ups + `, "network-instances": {"network-instance": [{"config": {"name": "x", "type": "L3VRF"}, "interfaces": {"interface": [
	  {"config": {"id": "t", "type": "UPLINK", "user-plane": "up1", "port": "core0", "vlan": 10, "mtu": 1400}},
	  {"config": {"id": "u", "type": "UPLINK", "user-plane": "up1", "port": "core0", "mtu": 1500}}]}}]}}`
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
}

func TestImpactClasses(t *testing.T) {
	ni := "/network-instances/network-instance[name=x]/interfaces/interface[id=ci-1]"
	for _, s := range []string{ni + "/config/type", ni + "/config/vlan", ni + "/config/user-plane", ni + "/config"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(s), Op: config.ChangeUpdate}); impact != config.EntityDisruptive {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
	for _, s := range []string{ni + "/config/mtu", "/network-instances/network-instance[name=x]/config/description"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(s), Op: config.ChangeUpdate}); impact != config.Hitless {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
}

// The reconciler's identity is what the config component logs and
// orders by; a renamed reconciler would silently change the
// convergence lines the lab suites wait on.
func TestReconcilerIdentity(t *testing.T) {
	r := &reconciler{}
	if r.Name() != "sci-render" || r.Priority() != 0 {
		t.Fatalf("reconciler %q priority %d", r.Name(), r.Priority())
	}
}
