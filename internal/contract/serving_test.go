// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

type orderBook map[string]upv1.Srg_RequestedState

func (o orderBook) PlacedEntity(up, typeName, id string) (*upv1.Entity, bool) {
	st, ok := o[up+"/"+id]
	if !ok || typeName != "srg" {
		return nil, false
	}
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: id, RequestedState: st}}}, true
}

// ADR 0067 point 7 (SWR-18, SWR-19): the member that serves a group is
// the configured active member once the CP has requested it ACTIVE,
// else the member still requested ACTIVE, else the configured one. The
// answer comes from the placed orders alone, which a CP that takes
// over has from its journal before any member reports.
func TestServingIsTheMemberTheControlPlaneAsked(t *testing.T) {
	active, backup, track := upv1.Srg_REQUESTED_STATE_ACTIVE, upv1.Srg_REQUESTED_STATE_BACKUP, upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT
	members := []string{"up1", "up2", "up3"}
	for name, tc := range map[string]struct {
		orders     Orders
		configured string
		tracking   bool
		want       string
	}{
		"converged":                           {orderBook{"up1/g": active, "up2/g": backup}, "up1", false, "up1"},
		"a held switchover":                   {orderBook{"up1/g": active, "up2/g": backup}, "up2", false, "up1"},
		"held onto a member with nothing yet": {orderBook{"up1/g": active}, "up3", false, "up1"},
		"make before break, both asked":       {orderBook{"up1/g": active, "up2/g": active}, "up2", false, "up2"},
		"the switchover done":                 {orderBook{"up1/g": backup, "up2/g": active}, "up2", false, "up2"},
		"nothing placed yet":                  {orderBook{}, "up1", false, "up1"},
		"another group's order":               {orderBook{"up2/other": active}, "up1", false, "up1"},
		"no active member written yet":        {orderBook{"up1/g": backup, "up2/g": backup}, "", false, ""},
		"tracking":                            {orderBook{"up1/g": track, "up2/g": track}, "up1", true, "up1"},
		"tracking turned on over an order":    {orderBook{"up2/g": active}, "up1", true, "up1"},
		"a candidate tree, no orders":         {nil, "up2", false, "up2"},
	} {
		if got := Serving(tc.orders, "g", tc.configured, members, tc.tracking); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
