// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"strings"
	"testing"
)

// #866: the groups are read from the tree once a generation, and a
// commit's are read at the next look.
func TestRunningGroupsAreReadOnceAGeneration(t *testing.T) {
	comp, _ := start(t)
	r := runningGroups{ds: comp.Datastore()}
	if groups, err := r.get(); err != nil || len(groups) != 0 {
		t.Fatalf("an empty configuration: %v, %v", groups, err)
	}
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	first, err := r.get()
	if err != nil || len(first) == 0 || first[0].Config.ActiveMember != "up1" {
		t.Fatalf("after a commit: %+v, %v", first, err)
	}
	if again, _ := r.get(); &again[0] != &first[0] {
		t.Fatal("the same generation was decoded twice")
	}
	if err := commit(t, comp.Datastore(), strings.Replace(twoUPs, `"active-member": "up1"`, `"active-member": "up2"`, 1)); err != nil {
		t.Fatal(err)
	}
	if moved, _ := r.get(); moved[0].Config.ActiveMember != "up2" {
		t.Fatalf("the group's new member was not read: %+v", moved)
	}
}
