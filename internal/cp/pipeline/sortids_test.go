// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// The subscriber list's ids are in order whatever their number: a few
// sorted as one, tens of thousands as four parts merged, with ids
// that repeat a neighbour's beginning and sizes that do not divide by
// the parts.
func TestSortIDsIsInOrderAtEverySize(t *testing.T) {
	for _, n := range []int{0, 1, 5, 8191, 8192, 8195, 50001} {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("sess-ac-%d-02000000%04x", i%7, i)
		}
		want := slices.Clone(ids)
		slices.Sort(want)
		rand.New(rand.NewSource(int64(n))).Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
		if got := sortIDs(ids); !slices.Equal(got, want) {
			t.Fatalf("%d ids are not in order", n)
		}
	}
}
