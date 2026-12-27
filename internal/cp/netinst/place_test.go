// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netinst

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
	if err := commit(t, comp.Datastore(), cfg); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	r := &reconciler{placer: refusingPlacer{&fakePlacer{placed: map[string]map[string]*upv1.Entity{}}}}
	if r.Name() != "sci-render" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	n, err := r.Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "place on") || n != 0 {
		t.Fatalf("applied %d, err %v", n, err)
	}
}

// onlyUpserts stores what is placed and refuses to take anything away.
type onlyUpserts struct{ *fakePlacer }

func (o onlyUpserts) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	if len(dels) > 0 {
		return 0, errors.New("journal down")
	}
	return o.fakePlacer.ApplyTo(up, upserts, dels)
}

// The removals are a second pass, after every user plane has what it
// is to hold: one that cannot be stored is reported with what the
// first pass applied.
func TestReconcileReportsARemovalThatCannotBeStored(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), cfg); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	// A store of the test's own: the component's reconciler runs beside
	// the test and would take the stray away first.
	placer := newFakePlacer()
	if _, err := (&reconciler{placer: placer}).Reconcile(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	// A VRF no configuration names, left in the shard-wide set, where
	// the VRFs are.
	const up = ""
	if len(placer.placed[up]) == 0 {
		t.Fatal("the configuration placed no VRF")
	}
	placer.mu.Lock()
	placer.placed[up]["vrf/ghost"] = &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "ghost"}}}
	placer.mu.Unlock()
	r := &reconciler{placer: onlyUpserts{placer}}
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "journal down") {
		t.Fatalf("err %v", err)
	}
	placer.mu.Lock()
	_, still := placer.placed[up]["vrf/ghost"]
	placer.mu.Unlock()
	if !still {
		t.Fatal("the refused removal took the entity from the store")
	}
}
