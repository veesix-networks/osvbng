// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package component

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

// fake records lifecycle calls into a shared trace so order is
// observable across components.
type fake struct {
	*Base
	trace    *[]string
	startErr error
	stopErr  error
	async    bool
}

func newFake(name string, trace *[]string) *fake {
	return &fake{Base: NewBase(name, StateReady), trace: trace}
}

func (f *fake) Start(context.Context) error {
	*f.trace = append(*f.trace, "start "+f.Name())
	if f.startErr != nil {
		return f.startErr
	}
	if !f.async {
		f.SignalReady()
	}
	return nil
}

func (f *fake) Stop(context.Context) error {
	*f.trace = append(*f.trace, "stop "+f.Name())
	return f.stopErr
}

func TestStartOrderAndReverseStop(t *testing.T) {
	var trace []string
	o := NewOrchestrator(slog.Default())
	for _, n := range []string{"a", "b", "c"} {
		if err := o.Register(newFake(n, &trace)); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := o.WaitReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := o.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"start a", "start b", "start c", "stop c", "stop b", "stop a"}
	if len(trace) != len(want) {
		t.Fatalf("trace %v, want %v", trace, want)
	}
	for i := range want {
		if trace[i] != want[i] {
			t.Fatalf("trace %v, want %v", trace, want)
		}
	}
}

// A start failure must unwind what already started, in reverse, and
// never leave the orchestrator believing anything is running.
func TestStartFailureUnwinds(t *testing.T) {
	var trace []string
	o := NewOrchestrator(slog.Default())
	a := newFake("a", &trace)
	b := newFake("b", &trace)
	b.startErr = errors.New("boom")
	c := newFake("c", &trace)
	for _, f := range []*fake{a, b, c} {
		if err := o.Register(f); err != nil {
			t.Fatal(err)
		}
	}
	err := o.Start(context.Background())
	if err == nil || !errors.Is(err, b.startErr) {
		t.Fatalf("want start error, got %v", err)
	}
	want := []string{"start a", "start b", "stop a"}
	if len(trace) != len(want) {
		t.Fatalf("trace %v, want %v", trace, want)
	}
	if len(o.started) != 0 {
		t.Fatal("started list not cleared after unwind")
	}
}

func TestDuplicateNameRefused(t *testing.T) {
	var trace []string
	o := NewOrchestrator(slog.Default())
	if err := o.Register(newFake("a", &trace)); err != nil {
		t.Fatal(err)
	}
	if err := o.Register(newFake("a", &trace)); err == nil {
		t.Fatal("duplicate name accepted")
	}
}

func TestWaitReadyHonorsContext(t *testing.T) {
	var trace []string
	o := NewOrchestrator(slog.Default())
	f := newFake("slow", &trace)
	f.async = true // never signals
	if err := o.Register(f); err != nil {
		t.Fatal(err)
	}
	if err := o.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := o.WaitReady(ctx); err == nil {
		t.Fatal("WaitReady returned without readiness")
	}
}

// Stop keeps going past a failing component so every component gets
// its chance to release resources, and reports all failures.
func TestStopJoinsErrors(t *testing.T) {
	var trace []string
	o := NewOrchestrator(slog.Default())
	a := newFake("a", &trace)
	a.stopErr = errors.New("a failed")
	b := newFake("b", &trace)
	for _, f := range []*fake{a, b} {
		if err := o.Register(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := o.Stop(context.Background())
	if !errors.Is(err, a.stopErr) {
		t.Fatalf("want a's stop error, got %v", err)
	}
	if trace[len(trace)-1] != "stop a" || trace[len(trace)-2] != "stop b" {
		t.Fatalf("trace %v: b must stop before a and a must still be stopped", trace)
	}
}

func TestBaseStateAndSignalReady(t *testing.T) {
	b := NewBase("x", StateNotReady)
	if b.State() != StateNotReady {
		t.Fatal("initial state")
	}
	b.SetState(StateRestoring)
	b.SignalReady()
	if b.State() != StateReady {
		t.Fatalf("state after SignalReady: %s", b.State())
	}
	select {
	case <-b.Ready():
	default:
		t.Fatal("Ready channel not closed")
	}
	b.SignalReady() // idempotent
	d := NewBase("y", StateDraining)
	d.SignalReady()
	if d.State() != StateDraining {
		t.Fatal("SignalReady must not undo Draining")
	}
	if StateDraining.String() != "draining" {
		t.Fatal("String")
	}
}
