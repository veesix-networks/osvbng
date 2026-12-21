// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// launchDP is a dataplane that takes launch settings, as the VPP
// driver does, over the conformance double: it records what it was
// handed and reports the pending bit a test sets.
type launchDP struct {
	*Mock
	mu      sync.Mutex
	held    *upv1.DataplaneLaunch
	pending bool
}

func (d *launchDP) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if typeName == launchType {
		d.mu.Lock()
		d.held = e.GetDataplaneLaunch()
		d.mu.Unlock()
		return nil
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *launchDP) RestartPending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending
}

func launchEntity(workers uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_DataplaneLaunch{DataplaneLaunch: &upv1.DataplaneLaunch{Id: "up-lab-1", Workers: workers}}}
}

// ULS-8: the conformance double has no process to start and refuses
// the settings by name; it is never pending.
func TestMockRefusesLaunchSettings(t *testing.T) {
	m := NewMock()
	if err := m.ApplyEntity(launchType, "up-lab-1", launchEntity(2)); !errors.Is(err, ErrNoLaunchSettings) {
		t.Fatalf("got %v", err)
	}
	if m.Has(launchType, "up-lab-1") || m.RestartPending() {
		t.Fatal("a refused entity is neither held nor pending")
	}
}

// ULS-4: the mirrored settings reach the dataplane in New, before the
// caller first runs it, so a VPP this agent life launches with the CP
// away takes them.
func TestMirroredLaunchSettingsReachTheFirstLaunch(t *testing.T) {
	m := testMirror(t)
	if err := m.Put(launchType, "up-lab-1", launchEntity(2), 5, 1); err != nil {
		t.Fatal(err)
	}
	dp := &launchDP{Mock: NewMock()}
	New(slog.Default(), "node-1", "up-lab-1", dp, m)
	if dp.held.GetWorkers() != 2 {
		t.Fatalf("held before the first run = %v", dp.held)
	}
	// The mock refusing a mirrored entity (a driver whose launch was
	// turned off) logs and starts anyway.
	New(slog.Default(), "node-1", "up-lab-1", NewMock(), m)
}

// ADR 0048 point 9: a never-synced mirror holds the dataplane's start
// until the first full sync; a mirror that was synced lets it start
// at once, CP or no CP.
func TestSyncedAfterTheFirstSync(t *testing.T) {
	h := newHarness(t)
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), m)
	select {
	case <-a.Synced():
		t.Fatal("a fresh mirror reads synced before any sync")
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	waitFor(t, "the first sync", func() bool {
		select {
		case <-a.Synced():
			return true
		default:
			return false
		}
	})
	cancel()
	<-done
	if err := m.SetApplied(3); err != nil {
		t.Fatal(err)
	}
	select {
	case <-New(slog.Default(), "node-1", "up-lab-1", NewMock(), m).Synced():
	default:
		t.Fatal("a synced mirror holds the dataplane back")
	}
}

// ULS-3: the dataplane's pending bit rides the StatusReport.
func TestRestartPendingRidesTheStatusReport(t *testing.T) {
	h := newHarness(t)
	dp := &launchDP{Mock: NewMock(), pending: true}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "status with the restart pending", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && st.GetDataplaneRestartPending()
	})
	dp.mu.Lock()
	dp.pending = false
	dp.mu.Unlock()
	a.RequestStatus()
	waitFor(t, "status with nothing pending", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && !st.GetDataplaneRestartPending()
	})
}

// A dataplane run that ends is kept for the StatusReport and asks for
// one, so the CP shows why a dataplane that keeps dying does; a run
// the agent's own context ended is no dataplane exit.
func TestRunDataplaneReportsHowItEnded(t *testing.T) {
	m, err := OpenMirror(slog.Default(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// Two ports in the mirror, one naming its devices (ADR 0127): the
	// dataplane is handed that one's before the life starts.
	for _, p := range []*upv1.DataplanePort{{Id: "access0", Name: "access0", Devices: []string{"0000:41:00.0", "0000:41:00.1"}},
		{Id: "core0", Name: "core0"}} {
		if err := m.Put("dataplane_port", p.Id, &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: p}}, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := NewMock()
	a := &Agent{statusReq: make(chan struct{}, 1), dp: dp, mirror: m, log: slog.Default(), pending: map[[2]string]*pendingEntity{}}
	// core0 moved to a device the running dataplane lacks: refused by
	// it, so pending and not mirrored; the next life binds it all the
	// same.
	a.pending[[2]string{"dataplane_port", "core0"}] = &pendingEntity{entity: &upv1.Entity{Kind: &upv1.Entity_DataplanePort{
		DataplanePort: &upv1.DataplanePort{Id: "core0", Name: "core0", Devices: []string{"ens9"}}}}}
	died := errors.New("vpp api /run/vpp/api.sock not answering: vpp died (signal: aborted)")
	var heldAtRun map[string][]string
	if err := a.RunDataplane(context.Background(), func(context.Context) error {
		dp.mu.Lock()
		heldAtRun = dp.Held
		dp.mu.Unlock()
		return died
	}); !errors.Is(err, died) {
		t.Fatalf("run returned %v", err)
	}
	if len(heldAtRun) != 2 || strings.Join(heldAtRun["access0"], "+") != "0000:41:00.0+0000:41:00.1" || heldAtRun["core0"][0] != "ens9" {
		t.Fatalf("held at the run %v", heldAtRun)
	}
	if got := a.lastDataplaneExit(); got != died.Error() {
		t.Fatalf("last exit %q", got)
	}
	select {
	case <-a.statusReq:
	default:
		t.Fatal("no status report asked for")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = a.RunDataplane(ctx, func(context.Context) error { return context.Canceled })
	if got := a.lastDataplaneExit(); got != died.Error() {
		t.Fatalf("the agent's own stop overwrote the last exit: %q", got)
	}
}
