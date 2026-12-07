// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// fakeReconciler counts runs and can fail a number of times; it
// records the generation it saw through the tree's hostname.
type fakeReconciler struct {
	name     string
	prio     int
	mu       sync.Mutex
	runs     int
	failTill int
	order    *[]string
	applied  int
}

func (f *fakeReconciler) Name() string  { return f.name }
func (f *fakeReconciler) Priority() int { return f.prio }
func (f *fakeReconciler) Reconcile(_ context.Context, _ *Tree) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	if f.order != nil {
		*f.order = append(*f.order, f.name)
	}
	if f.runs <= f.failTill {
		return 0, errors.New("not yet")
	}
	return f.applied, nil
}

func (f *fakeReconciler) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestDriverOrdersCoalescesAndReportsConvergence(t *testing.T) {
	var order []string
	a := &fakeReconciler{name: "a", prio: 20, order: &order}
	b := &fakeReconciler{name: "b", prio: 10, order: &order}
	d := NewDriver(slog.Default(), "x", []Reconciler{a, b}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := loadTest(t)
	tr := NewTree(s)
	// Three signals before the driver runs: only the latest matters.
	// Signal never blocks (the slot is one deep), so they are sent
	// before Run starts; sent after, the driver could consume each
	// one as it arrived and run three times, which is the race that
	// failed hosted CI.
	d.Signal(1, tr)
	d.Signal(2, tr)
	d.Signal(3, tr)
	go d.Run(ctx)
	waitUntil(t, "a run", func() bool { return d.Status().Generation == 3 })
	st := d.Status()
	if !st.Converged() || st.Runs > 2 {
		t.Fatalf("status %+v", st)
	}
	if len(order) < 2 || order[0] != "b" || order[1] != "a" {
		t.Fatalf("priority order %v", order)
	}
}

func TestDriverRetriesWithBackoffAndRecordsFailure(t *testing.T) {
	r := &fakeReconciler{name: "r", failTill: 2}
	d := NewDriver(slog.Default(), "x", []Reconciler{r}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Signal(1, NewTree(loadTest(t)))
	waitUntil(t, "first failure recorded", func() bool { return d.Status().Failures >= 1 })
	if st := d.Status(); st.LastError == "" || st.Generation != 0 {
		t.Fatalf("failure not recorded: %+v", st)
	}
	waitUntil(t, "retry success", func() bool { return d.Status().Generation == 1 })
	if st := d.Status(); st.LastError != "" || st.Failures != 2 || r.count() != 3 {
		t.Fatalf("after retries %+v runs=%d", st, r.count())
	}
}

func TestDriverPeriodicResync(t *testing.T) {
	r := &fakeReconciler{name: "r"}
	d := NewDriver(slog.Default(), "x", []Reconciler{r}, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Signal(1, NewTree(loadTest(t)))
	waitUntil(t, "resyncs", func() bool { return r.count() >= 3 })
}

func TestDriverNonzeroDiffIsNotConverged(t *testing.T) {
	r := &fakeReconciler{name: "r", applied: 2}
	d := NewDriver(slog.Default(), "x", []Reconciler{r}, 0)
	d.Signal(1, NewTree(loadTest(t)))
	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.Status().Converged() {
		t.Fatal("a run that applied changes reported converged")
	}
	r.applied = 0
	_ = d.RunOnce(context.Background())
	if !d.Status().Converged() {
		t.Fatal("empty diff not converged")
	}
}

// The component: schema from registrations, verifiers checked against
// osvbng:validate, commits signal every driver and publish the event.
func TestComponentCommitSignalsDriversAndBus(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	got := make(chan bus.Event, 4)
	b.Subscribe(bus.TopicConfigCommitted, func(ev bus.Event) { got <- ev })
	r := &fakeReconciler{name: "r"}
	c, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(5)}, Registration{
		Component:   "t",
		Modules:     []Module{{Name: "oc", YANG: ocModule}},
		Verifiers:   map[string]Verifier{"hostname": func(*Tree) error { return nil }},
		Reconcilers: []Reconciler{r},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-c.Ready()
	d := c.Datastore()
	cand, _ := d.Enter("op")
	_ = cand.Tree().SetLexical(mustPath(t, "/system/config/hostname"), "h")
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-got:
		if ev.Key != "1" || ev.Topic != bus.TopicConfigCommitted {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no config.committed event")
	}
	waitUntil(t, "driver converged", func() bool { return c.Converged() })
	if st := c.Statuses()["t"]; st.Generation != 1 {
		t.Fatalf("status %+v", st)
	}
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A reconciler that keeps applying changes never converges, whatever
// generation it reached, and the component says so.
func TestComponentNotConvergedWhileDiffsApply(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	r := &fakeReconciler{name: "r", applied: 1}
	c, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(5)}, Registration{
		Component:   "t",
		Modules:     []Module{{Name: "oc", YANG: ocModule}},
		Verifiers:   map[string]Verifier{"hostname": func(*Tree) error { return nil }},
		Reconcilers: []Reconciler{r},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-c.Ready()
	if c.Converged() {
		t.Fatal("converged before any run")
	}
	waitUntil(t, "driver ran", func() bool { return c.Statuses()["t"].Runs >= 1 })
	if st := c.Statuses()["t"]; st.LastDiff != 1 || c.Converged() {
		t.Fatalf("converged with a nonzero diff: %+v", st)
	}
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestComponentRefusesUndeclaredVerifierAndDuplicates(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	_, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(5)}, Registration{
		Component: "t", Modules: []Module{{Name: "oc", YANG: ocModule}},
	})
	if err == nil {
		t.Fatal("module names verifier hostname through osvbng:validate, nothing registered it, accepted")
	}
	_, err = New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(5)},
		Registration{Component: "t", Modules: []Module{{Name: "oc", YANG: ocModule}}, Verifiers: map[string]Verifier{"hostname": func(*Tree) error { return nil }}},
		Registration{Component: "t"})
	if err == nil {
		t.Fatal("duplicate component accepted")
	}
}

// A kick runs the generation the driver already has: a reconciler
// whose answer waits on something observed (the access reconciler's
// held switchover, ADR 0067 point 8) is run when that changes and not
// at its backoff.
func TestDriverKickRunsTheSameGenerationAgain(t *testing.T) {
	r := &fakeReconciler{name: "r"}
	d := NewDriver(slog.Default(), "x", []Reconciler{r}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Signal(1, NewTree(loadTest(t)))
	waitUntil(t, "the signalled run", func() bool { return d.Status().Generation == 1 })
	runs := r.count()
	d.Kick()
	waitUntil(t, "the kicked run", func() bool { return r.count() > runs })
	if st := d.Status(); st.Generation != 1 || st.Desired != 1 {
		t.Fatalf("a kick moved the generation: %+v", st)
	}
}
