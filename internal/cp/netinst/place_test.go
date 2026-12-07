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
