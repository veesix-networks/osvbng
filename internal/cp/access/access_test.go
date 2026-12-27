// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// fakePlacer is the shard's placed state in memory, with the group
// states its members would report.
type fakePlacer struct {
	mu      sync.Mutex
	placed  map[string]map[string]*upv1.Entity
	status  map[string]upv1.SrgStatus_OperationalState
	reports map[string]*upv1.StatusReport
	calls   int
	// hellos is the capabilities a UP associated with; absent, the UP
	// is not associated.
	hellos map[string]*upv1.Capabilities
	// batches is every ApplyTo in the order made.
	batches []fakeBatch
}

type fakeBatch struct {
	up      string
	upserts []*upv1.Entity
	dels    []*upv1.Deletion
}

func newFakePlacer() *fakePlacer {
	return &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, status: map[string]upv1.SrgStatus_OperationalState{}, reports: map[string]*upv1.StatusReport{},
		hellos: map[string]*upv1.Capabilities{}}
}

// The StateSource half (state.go): the last report per UP and one
// placed entity by key.
func (f *fakePlacer) UpStatus(up string) *upv1.StatusReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reports[up]
}

func (f *fakePlacer) PlacedEntity(up, typeName, id string) (*upv1.Entity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.placed[up][typeName+"/"+id]
	return e, ok
}

// reportStatus stages a UP's whole StatusReport for UpStatus.
func (f *fakePlacer) reportStatus(up string, r *upv1.StatusReport) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports[up] = r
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
	f.calls++
	f.batches = append(f.batches, fakeBatch{up: up, upserts: upserts, dels: dels})
	return uint64(f.calls), nil
}

func (f *fakePlacer) Capabilities(up string) (*upv1.Capabilities, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.hellos[up]
	return c, ok
}

func (f *fakePlacer) SrgOperational(up, id string) (upv1.SrgStatus_OperationalState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.status[up+"/"+id]
	return st, ok
}

func (f *fakePlacer) report(up, id string, st upv1.SrgStatus_OperationalState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[up+"/"+id] = st
}

func (f *fakePlacer) srg(up, id string) *upv1.Srg {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.placed[up]["srg/"+id]; e != nil {
		return e.GetSrg()
	}
	return nil
}

func (f *fakePlacer) circuit(up, id string) *upv1.AttachmentCircuit {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.placed[up]["attachment_circuit/"+id]; e != nil {
		return e.GetAttachmentCircuit()
	}
	return nil
}

// Two UPs holding access0, up1 holding core0 too, and a loopback on
// every UP for the circuits to borrow addressing from.
const twoUPs = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
    "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]}}]},
  "access": {
    "circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "ci-lo0"},
      "handover": {"config": {"parent-type": "PORT", "port": "access0"},
        "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01",
      "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}
  }}`

// The user-planes and loopback of twoUPs alone, for the refusal cases.
const oneUP = `"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]}`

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

// start builds the config component with the three modules access
// depends on: user-planes for the ports, network-instances for the
// unnumbered interfaces (its placer is a second fake, left alone).
func start(t *testing.T, extra ...config.Registration) (*config.Component, *fakePlacer) {
	t.Helper()
	p := newFakePlacer()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		append([]config.Registration{userplanes.Registration(nil), netinst.Registration(newFakePlacer()), Registration(p),
			routing.Registration(newFakePlacer()), pipeline.Registration(), ipam.Registration()}, extra...)...)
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

// TRS-3, SRG-2, SRG-15, SRG-17: a circuit on a shared port is placed on
// both members with the composed handover; the group is placed per
// member with its own requested state.
func TestRenderPlacesCircuitsAndGroupsPerUP(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool {
		return p.circuit("up1", "ac-1") != nil && p.circuit("up2", "ac-1") != nil &&
			p.srg("up1", "srg-1") != nil && p.srg("up2", "srg-1") != nil
	})
	ac := p.circuit("up1", "ac-1")
	h := ac.GetHandover()
	if h.GetPort() != "access0" || len(h.GetStack()) != 2 || h.GetStack()[0].GetVid() != 100 ||
		h.GetStack()[0].GetTpid() != upv1.Tpid_TPID_DOT1Q || h.GetStack()[1].GetVid() != 7 {
		t.Fatalf("handover %v", h)
	}
	if len(ac.GetPuntProtocols()) != 1 || !ac.GetEnabled() || ac.GetUnnumberedCoreInterfaceId() != "ci-lo0" {
		t.Fatalf("circuit %v", ac)
	}
	if p.srg("up1", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE ||
		p.srg("up2", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatalf("states up1=%v up2=%v", p.srg("up1", "srg-1").GetRequestedState(), p.srg("up2", "srg-1").GetRequestedState())
	}
	if s := p.srg("up2", "srg-1"); s.GetVirtualMac() != "02:00:5e:00:01:01" || len(s.GetLogicalPorts()) != 1 ||
		len(s.GetGatewayIpv4Addresses()) != 1 || s.GetBackupStrategy() != upv1.Srg_BACKUP_STRATEGY_FULL {
		t.Fatalf("group %v", s)
	}
	waitFor(t, "converged", comp.Converged)
}

// SRG-16: switching the active member activates the new one first,
// keeps the old one active until the new one reports ACTIVE, then
// demotes it; with overlap both flip at once.
func TestSwitchoverOrder(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "new member requested active", func() bool {
		return p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	time.Sleep(50 * time.Millisecond)
	if p.srg("up1", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE {
		t.Fatal("old active demoted before the new one reported active")
	}
	if comp.Converged() {
		t.Fatal("converged while the switchover waits")
	}
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "old active demoted", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
	waitFor(t, "converged after switchover", comp.Converged)

	// Overlap: both flip without waiting.
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1", "overlap-switchover": true}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "overlap switchover", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE &&
			p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
}

// A circuit deleted from the configuration is deleted from every UP it
// was placed on.
func TestRemovalUnplaces(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.circuit("up2", "ac-1") != nil })
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=ac-1]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "circuit gone from both", func() bool {
		return p.circuit("up1", "ac-1") == nil && p.circuit("up2", "ac-1") == nil
	})
}

// Verifiers refuse what the reconciler could not place honestly.
func TestVerifiersRefuse(t *testing.T) {
	comp, _ := start(t)
	circuit := func(body string) string {
		return `{` + oneUP + `, "access": {"circuits": {"circuit": [{"config": {"id": "ac-9"}, "handover": ` + body + `}]}}}`
	}
	group := func(body string) string {
		return `{` + oneUP + `, "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "g", "virtual-mac": "02:00:5e:00:00:01", ` + body + `}]}}}`
	}
	cases := []struct{ name, js, want string }{
		{"unknown port", circuit(`{"config": {"parent-type": "PORT", "port": "access9"}}`), "not a port of any user-plane"},
		{"any outer", circuit(`{"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "any": true}}, {"config": {"position": 2, "vid": 7}}]}}`), "innermost"},
		{"tag without vid", circuit(`{"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1}}]}}`), "needs a vid or any"},
		{"outer type inside", circuit(`{"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 5}}, {"config": {"position": 2, "vid": 7, "tpid": "QINQ_9100"}}]}}`), "for the outermost tag"},
		{"two outer types on a port", `{` + oneUP + `, "access": {"circuits": {"circuit": [
		  {"config": {"id": "ac-8"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 5, "tpid": "QINQ_9100"}}, {"config": {"position": 2, "vid": 7}}]}}},
		  {"config": {"id": "ac-9"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 6}}, {"config": {"position": 2, "vid": 7}}]}}}]}}}`,
			"circuit ac-9: outer tpid DOT1AD on a port where circuit ac-8 has QINQ_9100"},
		{"unknown parent kind", circuit(`{"config": {"parent-type": "VXLAN", "port": "access0"}}`), "identity"},
		{"active not a member", group(`"active-member": "up9"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}`), "not a member"},
		{"member port missing", group(`"active-member": "up1"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access7"]}}]}`), "has no port"},
		{"unnumbered not a loopback", `{` + oneUP + `, "access": {"circuits": {"circuit": [{"config": {"id": "ac-9", "unnumbered-interface": "nope"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}}`, "not a LOOPBACK"},
		// An IPv4 address written as IPv6 is an ipv6-address to the
		// schema's type and no IPv6 gateway.
		{"an ipv4-mapped ipv6 gateway", group(`"gateway-ipv6-address": ["::ffff:10.1.1.1"], "active-member": "up1"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}`), `gateway-ipv6-address "::ffff:10.1.1.1" is not an IPv6 address`},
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

// ADR 0065 point 2 (LB-4, LB-5): a circuit names the groups its
// sessions may be placed in; one that spans the circuit's port is
// accepted, one that does not is refused at the commit, and a second
// group on the port is configuration the tree holds.
func TestCircuitResilienceGroupsVerifier(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	second := `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
	  {"config": {"name": "srg-core", "virtual-mac": "02:00:5e:00:01:03", "active-member": "up1"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["core0"]}}]}}]}}}`
	if err := commit(t, comp.Datastore(), second); err != nil {
		t.Fatalf("a second group on the port: %v", err)
	}
	name := func(groups string) string {
		return `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "resilience-groups": [` + groups + `]}}]}}}`
	}
	if err := commit(t, comp.Datastore(), name(`"srg-1", "srg-2"`)); err != nil {
		t.Fatalf("two groups that span the port: %v", err)
	}
	if err := commit(t, comp.Datastore(), name(`"srg-core"`)); err == nil || !strings.Contains(err.Error(), "does not span port") {
		t.Fatalf("a group off the port: want a refusal, got %v", err)
	}
	if err := commit(t, comp.Datastore(), name(`"srg-9"`)); err == nil || !strings.Contains(err.Error(), "refers to no existing") {
		t.Fatalf("an unknown group: want the leafref's refusal, got %v", err)
	}
}

// otherParent stands in for a transport's module that adds a
// HANDOVER_PARENT identity (the module's own description: "A new
// transport is one new HANDOVER_PARENT identity").
const otherParent = `module osvbng-test-parent { yang-version 1.1; namespace "urn:v6n:osvbng:test-parent"; prefix osvbng-tpa;
  import osvbng-extensions { prefix osvbng; } import osvbng-access { prefix osvbng-acc; }
  organization "t"; contact "t"; description "A handover parent that is not a port."; osvbng:version "0.1.0";
  revision 2026-12-04 { description "t"; reference "t"; }
  identity TUNNEL { base osvbng-acc:HANDOVER_PARENT; description "A parent with no port."; } }`

// ADR 0071 point 2, rule 9: a circuit whose parent is not a port names
// its groups with no port for them to span, and the commit takes it;
// a parent this module has no transport for is placed on no user plane
// by it (an L2TP parent is, TestATunnelGroupsCircuitIsPlacedOnEveryMemberOfItsGroup).
// A PORT circuit is held to the span rule as before
// (TestCircuitResilienceGroupsVerifier).
func TestCircuitGroupsOfAParentThatIsNotAPort(t *testing.T) {
	comp, p := start(t, config.Registration{Component: "test-parent", Modules: []config.Module{{Name: "osvbng-test-parent", YANG: otherParent}}})
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	tunnelled := `{"access": {"circuits": {"circuit": [{"config": {"id": "tg-1", "resilience-groups": ["srg-1"]}, "handover": {"config": {"parent-type": "osvbng-test-parent:TUNNEL"}}}]}}}`
	if err := commit(t, comp.Datastore(), tunnelled); err != nil {
		t.Fatalf("a circuit with no port naming its group: %v", err)
	}
	waitFor(t, "converged", comp.Converged)
	if p.circuit("up1", "tg-1") != nil || p.circuit("up2", "tg-1") != nil {
		t.Fatal("a circuit with no port was placed by its port")
	}
	if p.circuit("up1", "ac-1") == nil {
		t.Fatal("the port's circuit is no longer placed")
	}
}

// DPP-17: a port the group's members both name carries one MTU, an
// unset leaf counting as 1500; a port only one member names, or two
// different ports, are not compared.
func TestGroupPortMTUVerifier(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	port := func(up, port string, mtu int) string {
		return fmt.Sprintf(`{"user-planes": {"user-plane": [{"config": {"name": %q}, "ports": {"port": [{"config": {"name": %q, "mtu": %d}}]}}]}}`, up, port, mtu)
	}
	err := commit(t, comp.Datastore(), port("up2", "access0", 9000))
	if err == nil || !strings.Contains(err.Error(), `port "access0" has mtu 1500 on user-plane "up1" and 9000 on "up2"`) {
		t.Fatalf("differing mtu: %v", err)
	}
	if err := commit(t, comp.Datastore(), port("up1", "access0", 1500)); err != nil {
		t.Fatalf("an explicit 1500 is the unset 1500: %v", err)
	}
	// up1's core0 is in no group with up2: free to differ.
	if err := commit(t, comp.Datastore(), port("up1", "core0", 9000)); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), `{"user-planes": {"user-plane": [
	  {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 1600}}]}},
	  {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 1600}}]}}]}}`); err != nil {
		t.Fatalf("both members moved together: %v", err)
	}
}

// The impact classes the datastore gates on (CFG-45): a handover or a
// virtual MAC change is disruptive, a switchover is not. The handover
// is the parent and the tag stack: a leaf or a list another
// transport's module augments onto it is that module's to classify.
func TestImpactClasses(t *testing.T) {
	disruptive := []string{
		"/access/circuits/circuit[id=ac-1]/handover/tags/tag[position=1]/config/vid",
		"/access/circuits/circuit[id=ac-1]/handover/config/port",
		"/access/circuits/circuit[id=ac-1]/handover/config/parent-type",
		"/access/circuits/circuit[id=ac-1]/handover/config",
		"/access/circuits/circuit[id=ac-1]/handover",
		"/access/resilience-groups/resilience-group[name=g]/config/virtual-mac",
	}
	for _, s := range disruptive {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(s), Op: config.ChangeUpdate}); impact != config.EntityDisruptive {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
	circuit := config.MustParsePath("/access/circuits/circuit[id=ac-1]")
	if impact, what := classify(config.Change{Path: circuit, Op: config.ChangeDelete}); impact != config.EntityDisruptive || what != "circuit ac-1" {
		t.Fatalf("a circuit's deletion classified %v %q", impact, what)
	}
	if impact, _ := classify(config.Change{Path: circuit, Op: config.ChangeCreate}); impact != config.Hitless {
		t.Fatalf("a new circuit classified %v", impact)
	}
	for _, s := range []string{"/access/resilience-groups/resilience-group[name=g]/config/active-member", "/access/circuits/circuit[id=ac-1]/config/punt-protocol",
		"/access/circuits/circuit[id=ac-1]/handover/config/setup-rate", "/access/circuits/circuit[id=ac-1]/handover/peers"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(s), Op: config.ChangeUpdate}); impact != config.Hitless {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
}
