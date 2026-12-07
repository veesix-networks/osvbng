// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package system

import (
	"context"
	"errors"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func treeOf(t *testing.T, yang string) *config.Tree {
	t.Helper()
	s, err := config.Load([]config.Module{{Name: "s", YANG: yang}})
	if err != nil {
		t.Fatal(err)
	}
	return config.NewTree(s)
}

// The reconciler reads two leaves of its own module; a tree whose
// schema lacks either is a programming error it reports rather than
// treats as unset, unlike a leaf that exists and is empty.
func TestReconcilerReportsAMissingSchemaLeaf(t *testing.T) {
	r := &reconciler{id: &Identity{}}
	if r.Name() != "identity" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	noSystem := `module s { yang-version 1.1; namespace "urn:s"; prefix s; container other { leaf x { type string; } } }`
	if _, err := r.Reconcile(context.Background(), treeOf(t, noSystem)); !errors.Is(err, config.ErrNoSchemaNode) {
		t.Fatalf("no system container: %v", err)
	}
	nameOnly := `module s { yang-version 1.1; namespace "urn:s"; prefix s; container system { container config { leaf name { type string; } } } }`
	if _, err := r.Reconcile(context.Background(), treeOf(t, nameOnly)); !errors.Is(err, config.ErrNoSchemaNode) {
		t.Fatalf("no description leaf: %v", err)
	}
	both := `module s { yang-version 1.1; namespace "urn:s"; prefix s; container system { container config { leaf name { type string; } leaf description { type string; } } } }`
	if n, err := r.Reconcile(context.Background(), treeOf(t, both)); err != nil || n != 0 {
		t.Fatalf("empty leaves: applied %d, %v", n, err)
	}
}
