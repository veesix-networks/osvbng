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

// A dot1ad tag renders with its TPID; an untagged circuit rides its
// parent with an empty stack.
func TestTagShapes(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), `{`+oneUP+`, "access": {"circuits": {"circuit": [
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
