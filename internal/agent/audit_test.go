// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// UPS-16: the periodic audit is clean after a sync; a mirror that
// drifts from the CP's view is found by the next audit and the resync
// it triggers brings the mirror back, including removing what the CP
// never asserted (UPS-6, the mirror-aware sweep).
func TestAuditFindsDriftAndResyncRepairsIt(t *testing.T) {
	h := newHarness(t)
	h.server.AuditInterval = 50 * time.Millisecond
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	dp := NewMock()
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a.Run(ctx, h.dial(t))
		}
	}()
	defer func() { cancel(); <-done }()

	waitFor(t, "first clean audit", func() bool {
		at, bad := h.server.LastAudit("up-lab-1")
		return !at.IsZero() && len(bad) == 0
	})

	// Drift: a record the CP never asserted appears in the mirror.
	stray := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-stray", Name: "x"}}}
	if err := m.Put("vrf", "vrf-stray", stray, 1, 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "stray swept by the resync", func() bool {
		recs, _, _ := m.List()
		for _, r := range recs {
			if r.ID == "vrf-stray" {
				return false
			}
		}
		return len(recs) == 3
	})
	waitFor(t, "audit clean again", func() bool {
		at, bad := h.server.LastAudit("up-lab-1")
		return !at.IsZero() && len(bad) == 0
	})

	// On demand works the same way.
	before, _ := h.server.LastAudit("up-lab-1")
	h.server.RequestAudit("up-lab-1")
	waitFor(t, "on-demand audit", func() bool {
		at, _ := h.server.LastAudit("up-lab-1")
		return at.After(before)
	})
}
