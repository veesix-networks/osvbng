// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netinst

import "testing"

// A tree with no network-instances yet is an empty configuration, not
// an error: the first reconcile after Start sees exactly this. The
// component tests reach it only when that reconcile wins the race
// with their commit, so it is pinned down here (ADR 0027).
func TestDecodeOfAnUnconfiguredTreeIsEmpty(t *testing.T) {
	comp, _ := start(t)
	tree, _ := comp.Datastore().Running()
	cfg, err := decode(tree)
	if err != nil || len(cfg.NetworkInstance) != 0 {
		t.Fatalf("decode of an empty tree: %+v %v", cfg, err)
	}
	kinds, err := Interfaces(tree)
	if err != nil || len(kinds) != 0 {
		t.Fatalf("interfaces of an empty tree: %v %v", kinds, err)
	}
}
