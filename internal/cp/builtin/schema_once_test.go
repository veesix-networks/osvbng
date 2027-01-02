// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package builtin

import "testing"

// The schema is built once a load. The loader asked goyang for each
// module through Modules.GetModule, which converts every module again
// on each call, so forty modules were built forty-one times: 3.9
// million allocations and 300 ms at every start of the CLI and of the
// CP, where one build is 260,000 (osvbng #785). The bound is between
// the two, far from either: a load that converts the modules twice is
// already past it.
func TestTheSchemaIsBuiltOnceALoad(t *testing.T) {
	allocs := testing.AllocsPerRun(1, func() {
		if _, err := Schema(); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 500000 {
		t.Fatalf("%.0f allocations to load the schema, which one build of the modules does in about 260,000", allocs)
	}
}
