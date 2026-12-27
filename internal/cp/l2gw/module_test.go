// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2gw

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// L2GW-14: a handoff group's outer tag is the contract's TPID its leaf
// names, and 802.1ad for a group that names none.
func TestAHandoffGroupsOuterTagType(t *testing.T) {
	for leaf, want := range map[string]upv1.Tpid{
		"":          upv1.Tpid_TPID_DOT1AD,
		"DOT1AD":    upv1.Tpid_TPID_DOT1AD,
		"DOT1Q":     upv1.Tpid_TPID_DOT1Q,
		"QINQ_9100": upv1.Tpid_TPID_QINQ_9100,
		"QINQ_9200": upv1.Tpid_TPID_QINQ_9200,
	} {
		if got := (handoffGroup{OuterTpid: leaf}).tpid(); got != want {
			t.Errorf("outer-tpid %q is %v, want %v", leaf, got, want)
		}
	}
}
