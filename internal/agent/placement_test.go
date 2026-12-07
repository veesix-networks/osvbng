// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func srgEntity(state upv1.Srg_RequestedState) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
		Id: "srg-1", VirtualMac: "02:00:5e:00:01:01", LogicalPorts: []string{"access0"},
		RequestedState: state,
	}}}
}

// Placement (ADR 0028): the shared entities reach every member of the
// group, the group itself is placed per UP with its own requested
// state, and a switchover is two placements that leave each UP with
// the state the CP chose for it. Two agents on different logical UPs
// against one CP, the way a two-UP group deploys.
func TestPlacementPerLogicalUp(t *testing.T) {
	h := newHarness(t)
	shared := testEntities()[:2]
	if _, err := h.server.Apply(shared, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.ApplyTo("up-a", []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.ApplyTo("up-b", []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)}, nil); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dps := map[string]*Mock{}
	for _, up := range []string{"up-a", "up-b"} {
		dp := NewMock()
		dps[up] = dp
		a := New(slog.Default(), "node-"+up, up, dp, testMirror(t))
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx, h.dial(t)) }()
		defer func() { cancel(); <-done }()
	}
	requested := func(up string) upv1.Srg_RequestedState {
		e := dps[up].Entity("srg", "srg-1")
		if e == nil {
			return upv1.Srg_REQUESTED_STATE_UNSPECIFIED
		}
		return e.GetSrg().GetRequestedState()
	}
	waitFor(t, "group active on up-a, backup on up-b, circuit on both", func() bool {
		return requested("up-a") == upv1.Srg_REQUESTED_STATE_ACTIVE &&
			requested("up-b") == upv1.Srg_REQUESTED_STATE_BACKUP &&
			dps["up-a"].Has("attachment_circuit", "ac-1") && dps["up-b"].Has("attachment_circuit", "ac-1") &&
			dps["up-a"].Has("vrf", "vrf-1") && dps["up-b"].Has("vrf", "vrf-1")
	})

	// Switchover: the CP re-places the group with the states swapped.
	if _, err := h.server.ApplyTo("up-b", []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.ApplyTo("up-a", []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "states swapped", func() bool {
		return requested("up-a") == upv1.Srg_REQUESTED_STATE_BACKUP &&
			requested("up-b") == upv1.Srg_REQUESTED_STATE_ACTIVE
	})

	// A member leaves the group: its placement is deleted on that UP
	// only; the other member and the shared circuit are untouched.
	if _, err := h.server.ApplyTo("up-a", nil, []*upv1.Deletion{{EntityType: "srg", EntityId: "srg-1"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "group gone from up-a only", func() bool {
		return !dps["up-a"].Has("srg", "srg-1") && dps["up-a"].Has("attachment_circuit", "ac-1") &&
			requested("up-b") == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	if ups := h.server.PlacedUPs(); len(ups) != 1 || ups[0] != "up-b" {
		t.Fatalf("placed UPs %v", ups)
	}
}
