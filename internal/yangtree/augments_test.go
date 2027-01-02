// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// An external test: the built-in modules come from a package that
// reads its state through internal/cp/config, which orders a table's
// columns with this one.
package yangtree_test

import (
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/yangtree"
)

// Nodes several modules augment into one container (the circuit's
// config takes the core's, ipoe's and pppoe's) print in one order
// every run; goyang's own order followed a map.
func TestRenderOrdersAugmentsFromSeveralModulesStably(t *testing.T) {
	var srcs []yangtree.Source
	for _, m := range builtin.Modules() {
		srcs = append(srcs, yangtree.Source{Name: m.Name, Text: m.YANG})
	}
	var first string
	for i := 0; i < 8; i++ {
		var b strings.Builder
		if err := yangtree.Render(&b, srcs, []string{"osvbng-access"}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = b.String()
		} else if b.String() != first {
			t.Fatalf("run %d printed a different tree", i)
		}
	}
	if !strings.Contains(first, "osvbng-ipoe:untrusted") || strings.Index(first, "osvbng-ipoe:untrusted") > strings.Index(first, "osvbng-pppoe:pppoe-profile") {
		t.Errorf("augments not by module name:\n%s", first)
	}
}
