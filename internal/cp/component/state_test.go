// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package component

import (
	"context"
	"log/slog"
	"testing"
)

func TestStateNames(t *testing.T) {
	for s, want := range map[State]string{
		StateNotReady: "not_ready", StateRestoring: "restoring", StateReady: "ready",
		StateDraining: "draining", State(99): "unknown",
	} {
		if s.String() != want {
			t.Errorf("%d: %q, want %q", s, s.String(), want)
		}
	}
}

// bare is a component with no readiness to report: a lifecycle and a
// name, nothing else.
type bare struct{ name string }

func (b bare) Name() string                { return b.name }
func (b bare) Start(context.Context) error { return nil }
func (b bare) Stop(context.Context) error  { return nil }

func TestWaitReadySkipsComponentsThatNeverSignal(t *testing.T) {
	o := NewOrchestrator(slog.Default())
	if err := o.Register(bare{"plain"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := o.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := o.WaitReady(ctx); err != nil {
		t.Fatalf("waiting on a component with no readiness: %v", err)
	}
	if err := o.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}
