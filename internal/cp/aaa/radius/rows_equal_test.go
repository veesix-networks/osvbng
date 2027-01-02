// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// rowsAreTheTree holds what a page of rows renders for the subscribers
// of those ids (config Component.Rows, what a show of the list reads,
// osvbng #785) to what the state tree encodes for the same entries,
// which is what gNMI and NETCONF answer. The rows are built with no
// tree and put no value through its leaf's type, so this package's
// blocks are held to the tree's rendering here.
func rowsAreTheTree(t *testing.T, comp *config.Component, ids ...string) {
	t.Helper()
	ctx := context.Background()
	list := append(append(config.Path(nil), pipeline.SubscribersPath...), config.Elem{Name: "subscriber"})
	rows, ok := comp.Rows(ctx, list, ids)
	if !ok {
		t.Fatal("the subscriber list is not rendered as rows")
	}
	got := map[string]any{}
	for _, r := range rows {
		got[r.(map[string]any)["id"].(string)] = r
	}
	tree, err := comp.State(ctx, nil, []config.Path{list})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		want, err := tree.EncodeStateJSON(pipeline.SubscriberEntry(id), false, false)
		if errors.Is(err, config.ErrNoNode) {
			if got[id] != nil {
				t.Fatalf("%s is a row and no entry of the tree: %v", id, got[id])
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(got[id])
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("%s as a row\n %s\nand in the tree\n %s", id, a, b)
		}
	}
}
