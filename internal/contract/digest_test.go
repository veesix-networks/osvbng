// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func sample() []*upv1.Entity {
	return []*upv1.Entity{
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-2", Name: "b"}}},
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1", Name: "a"}}},
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: "s-1", AcId: "ac-1"}}},
	}
}

// UPS-16: the digest depends on content, not on order, and every
// difference in content shows up on its type only.
func TestDigestsAreOrderIndependentAndTyped(t *testing.T) {
	a := Digests(sample(), 3)
	s := sample()
	s[0], s[1] = s[1], s[0]
	b := Digests(s, 9)
	if bad := CompareDigests(a, b); len(bad) != 0 {
		t.Fatalf("order or generation changed the digest: %v", bad)
	}
	if len(a) != 2 || a[0].GetEntityType() != "ipoe_session" || a[1].GetEntityType() != "vrf" || a[1].GetEntityCount() != 2 {
		t.Fatalf("digests %v", a)
	}

	s = sample()
	s[1].GetVrf().Name = "changed"
	if bad := CompareDigests(a, Digests(s, 3)); len(bad) != 1 || bad[0] != "vrf" {
		t.Fatalf("content change: %v", bad)
	}
	s = sample()[:2]
	if bad := CompareDigests(a, Digests(s, 3)); len(bad) != 1 || bad[0] != "ipoe_session" {
		t.Fatalf("missing type: %v", bad)
	}
	if bad := CompareDigests(nil, nil); len(bad) != 0 {
		t.Fatalf("empty: %v", bad)
	}
}
