// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// noPlacer is the netinst and access modules' placer in a test of the
// schema alone: nothing is placed, no UP has associated.
type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

const tree = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access1"}}, {"config": {"name": "core0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
    "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]}}]},
  "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]},
    "circuits": {"circuit": [{"config": {"id": "ac-1", "unnumbered-interface": "ci-lo0"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}
}`

func commitDoc(t *testing.T, ds *config.Datastore, doc string, ack ...config.Impact) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

// ADR 0062 point 13 (design/cgnat.md, the fourth section): a CGNAT
// profile on a user plane holding a port an access circuit rides is
// refused at commit naming the circuit; on a user plane without one it
// is a launch setting like the others (dataplane-restart, staged with
// the acknowledgement); the circuit gone, the first user plane takes it
// too.
func TestDataplaneProfileRefusedUnderACircuit(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(10)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), pipeline.Registration())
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
	if err := commitDoc(t, ds, tree); err != nil {
		t.Fatal(err)
	}
	cgnat := func(up string) string {
		return `{"user-planes": {"user-plane": [{"config": {"name": "` + up + `"}, "dataplane": {"config": {"profile": "CGNAT"}}}]}}`
	}
	if err := commitDoc(t, ds, cgnat("up1"), config.DataplaneRestart); err == nil || !strings.Contains(err.Error(), `circuit ac-1 rides its port "access0"`) {
		t.Fatalf("a circuit's user plane: %v", err)
	}
	if err := commitDoc(t, ds, cgnat("up2")); err == nil || !strings.Contains(err.Error(), "dataplane-restart") {
		t.Fatalf("unacknowledged: %v", err)
	}
	if err := commitDoc(t, ds, cgnat("up2"), config.DataplaneRestart); err != nil {
		t.Fatalf("a user plane without a circuit: %v", err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=ac-1]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := commitDoc(t, ds, cgnat("up1"), config.DataplaneRestart); err != nil {
		t.Fatalf("after the circuit left: %v", err)
	}
	running, _ := ds.Running()
	n, err := running.Get(config.MustParsePath("/user-planes/user-plane[name=up1]/dataplane/config/profile"))
	if err != nil || n.Lexical() != "CGNAT" {
		t.Fatalf("profile %v %v", n, err)
	}
}

// design/vxlan.md "The CP render": a circuit inside a VXLAN terminator
// rides every member of the terminator's group, as a port's circuit
// rides every user plane holding the port, so a CGNAT profile on a
// member is refused naming the circuit and the terminator.
func TestDataplaneProfileRefusedUnderATerminatorsCircuit(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(10)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), routing.Registration(noPlacer{}), pipeline.Registration())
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
	if err := commitDoc(t, ds, `{
	  "user-planes": {"user-plane": [{"config": {"name": "up1"}}, {"config": {"name": "up2"}}]},
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
	  "access": {
	    "vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx1", "vni": 100, "resilience-group": "g", "local-address": "192.0.2.1", "remote-address": "203.0.113.9"}}]},
	    "circuits": {"circuit": [{"config": {"id": "ac-vx"}, "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1"}}}]},
	    "resilience-groups": {"resilience-group": [{"config": {"name": "g", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
	      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["vx1"]}}]},
	      "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	err = commitDoc(t, ds, `{"user-planes": {"user-plane": [{"config": {"name": "up2"}, "dataplane": {"config": {"profile": "CGNAT"}}}]}}`, config.DataplaneRestart)
	if err == nil || !strings.Contains(err.Error(), `user-plane up2: profile CGNAT loads no session plugin and circuit ac-vx rides its port "vx1"`) {
		t.Fatalf("a member of the terminator's group: %v", err)
	}
}
