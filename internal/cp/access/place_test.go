// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"errors"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// refusingPlacer accepts nothing: the CP's placement store is down.
type refusingPlacer struct{ *fakePlacer }

func (refusingPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, errors.New("journal down")
}

func TestReconcileReportsAPlacementThatCannotBeStored(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: refusingPlacer{newFakePlacer()}}
	if r.Name() != "sci-render" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	n, err := r.Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "place on") || n != 0 {
		t.Fatalf("applied %d, err %v", n, err)
	}
}

// ADR 0149: there is no standalone mode. A circuit's port is a logical
// port of a resilience group on every user plane that holds it, a
// group of one member included, and the refusal names the circuit, the
// port, the user plane and what to add. A user plane that holds the
// port and is no member is refused the same way, which is a member
// committed out of its group with the circuits still on its port. A
// port with no circuit on it, a core port, is asked nothing.
func TestACircuitsPortIsInAResilienceGroupOnEveryUserPlaneThatHoldsIt(t *testing.T) {
	two := `"user-planes": {"user-plane": [
	  {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
	  {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]}`
	circuit := `"circuits": {"circuit": [{"config": {"id": "ac-1"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}`
	group := func(members string) string {
		return `"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"}, "members": {"member": [` + members + `]}}]}`
	}
	member := func(up string) string {
		return `{"config": {"user-plane": "` + up + `", "logical-port": ["access0"]}}`
	}
	for name, c := range map[string]struct{ doc, want string }{
		"no group at all":        {`{` + two + `, "access": {` + circuit + `}}`, `circuit ac-1: port "access0" of user-plane up1 is in no resilience-group: add the port to a member of one, a group of that one user plane included`},
		"one holder is a member": {`{` + two + `, "access": {` + circuit + `, ` + group(member("up1")) + `}}`, `circuit ac-1: port "access0" of user-plane up2 is in no resilience-group`},
		"both are members":       {`{` + two + `, "access": {` + circuit + `, ` + group(member("up1")+`, `+member("up2")) + `}}`, ""},
		"a group of one":         {`{` + oneUP + `, "access": {` + circuit + `, ` + group(member("up1")) + `}}`, ""},
		"no circuit, no group":   {`{` + two + `}`, ""},
	} {
		comp, _ := start(t)
		err := commit(t, comp.Datastore(), c.doc)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
	// A member committed out of its group while its port still carries
	// the group's circuits.
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), `{`+two+`, "access": {`+circuit+`, `+group(member("up1")+`, `+member("up2"))+`}}`); err != nil {
		t.Fatal(err)
	}
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up2]"))
	})
	if err == nil || !strings.Contains(err.Error(), `circuit ac-1: port "access0" of user-plane up2 is in no resilience-group`) {
		t.Fatalf("a member committed out of its group with the circuits on its port: %v", err)
	}
}

// A dot1ad tag renders with its TPID; an untagged circuit rides its
// parent with an empty stack.
func TestTagShapes(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), `{`+oneUP+`, "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
	    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}, "circuits": {"circuit": [
	  {"config": {"id": "ac-2"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 5, "tpid": "DOT1AD"}}]}}},
	  {"config": {"id": "ac-3"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "circuits placed", func() bool { return p.circuit("up1", "ac-2") != nil && p.circuit("up1", "ac-3") != nil })
	if stack := p.circuit("up1", "ac-2").GetHandover().GetStack(); len(stack) != 1 || stack[0].GetTpid() != upv1.Tpid_TPID_DOT1AD {
		t.Fatalf("stack %v", stack)
	}
	if stack := p.circuit("up1", "ac-3").GetHandover().GetStack(); len(stack) != 0 {
		t.Fatalf("untagged circuit has a stack: %v", stack)
	}
}
