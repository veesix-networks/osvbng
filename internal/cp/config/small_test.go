// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecodeJSONRefusals(t *testing.T) {
	if _, err := DecodeJSON([]byte(`{bad`)); err == nil || !strings.HasPrefix(err.Error(), "json: ") {
		t.Fatalf("malformed: %v", err)
	}
	if _, err := DecodeJSON([]byte(`{} {}`)); err == nil || !strings.Contains(err.Error(), "trailing data") {
		t.Fatalf("trailing: %v", err)
	}
	tr := NewTree(loadTest(t))
	if _, err := tr.JSONBytes(mustPath(t, "/system/hostname"), false, false); err == nil {
		t.Fatal("bytes of an absent leaf")
	}
}

func TestImpactNames(t *testing.T) {
	for i, want := range map[Impact]string{Hitless: "hitless", EntityDisruptive: "entity-disruptive", DataplaneRestart: "dataplane-restart", Impact(9): "?"} {
		if i.String() != want {
			t.Errorf("%d: %q", i, i.String())
		}
	}
	for s, want := range map[string]Impact{"hitless": Hitless, "entity-disruptive": EntityDisruptive, "dataplane-restart": DataplaneRestart} {
		if got, ok := ParseImpact(s); !ok || got != want {
			t.Errorf("%s: %v %v", s, got, ok)
		}
	}
	if _, ok := ParseImpact("catastrophic"); ok {
		t.Error("unknown impact parsed")
	}
}

func TestMemoryRetains(t *testing.T) {
	m := NewMemory(0)
	if m.Retain != 1 {
		t.Fatalf("retain %d", m.Retain)
	}
	m.Save(Record{Number: 1})
	m.Save(Record{Number: 2})
	recs, _ := m.Load()
	if len(recs) != 1 || recs[0].Number != 2 {
		t.Fatalf("records %v", recs)
	}
}

func TestFilePersistenceFailures(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gens")
	f, err := NewFile(slog.Default(), dir, 0)
	if err != nil || f.retain != 1 {
		t.Fatalf("new: %v retain %d", err, f.retain)
	}
	// Retention removes the oldest file.
	f.Save(Record{Number: 1})
	f.Save(Record{Number: 2})
	if names, _ := filepath.Glob(filepath.Join(dir, "gen-*.json")); len(names) != 1 {
		t.Fatalf("retained %v", names)
	}
	// A record that is not JSON cannot be confirmed; a directory in
	// its place cannot be read.
	os.WriteFile(f.path(2), []byte("{bad"), 0o600)
	if err := f.Confirm(2); err == nil {
		t.Fatal("confirmed a corrupt record")
	}
	os.Remove(f.path(2))
	os.Mkdir(f.path(2), 0o750)
	if err := f.Confirm(2); err == nil {
		t.Fatal("confirmed a directory")
	}
	// The directory going away fails the write.
	os.RemoveAll(dir)
	if err := f.Save(Record{Number: 3}); err == nil {
		t.Fatal("saved into a missing directory")
	}
	// A malformed glob pattern (a bracket in the directory name) fails
	// Load; Save's retention pass, listed the same way, is housekeeping
	// after the generation is written (Save) and is logged instead.
	var out bytes.Buffer
	bad, err := NewFile(slog.New(slog.NewTextHandler(&out, nil)), filepath.Join(t.TempDir(), "x["), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Save(Record{Number: 1}); err != nil {
		t.Fatalf("an unlistable directory failed a written generation: %v", err)
	}
	if _, err := os.Stat(bad.path(1)); err != nil || !strings.Contains(out.String(), "config generation not pruned") || !strings.Contains(out.String(), "saved=1") {
		t.Fatalf("generation %v, log:\n%s", err, out.String())
	}
	if _, err := bad.Load(); err == nil {
		t.Fatal("load with an unlistable directory")
	}
	if os.Getuid() != 0 {
		// A read-only directory refuses the generation's own write.
		ro := filepath.Join(t.TempDir(), "ro")
		g, _ := NewFile(slog.Default(), ro, 1)
		g.Save(Record{Number: 1})
		os.Chmod(ro, 0o500)
		defer os.Chmod(ro, 0o750)
		if err := g.Save(Record{Number: 3}); err == nil {
			t.Fatal("wrote into a read-only directory")
		}
	}
}

type failingPersistence struct {
	Memory
	loadErr, saveErr error
}

func (f *failingPersistence) Load() ([]Record, error) {
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.Memory.Load()
}

func (f *failingPersistence) Save(r Record) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	return f.Memory.Save(r)
}

func TestComponentConstructionRefusals(t *testing.T) {
	reg := func(name string, verifiers map[string]Verifier) Registration {
		return Registration{Component: name, Modules: []Module{{Name: "oc", YANG: ocModule}}, Verifiers: verifiers}
	}
	ok := map[string]Verifier{"hostname": func(*Tree) error { return nil }}
	if _, err := New(slog.Default(), nil, ComponentOptions{}, reg("a", ok), Registration{Component: "b", Verifiers: ok}); err == nil || !strings.Contains(err.Error(), "registered twice") {
		t.Fatalf("duplicate verifier: %v", err)
	}
	if _, err := New(slog.Default(), nil, ComponentOptions{}, Registration{Component: "a", Modules: []Module{{Name: "bad", YANG: "module bad { nope }"}}}); err == nil {
		t.Fatal("bad module accepted")
	}
	if _, err := New(slog.Default(), nil, ComponentOptions{}, reg("", ok)); err == nil || !strings.Contains(err.Error(), "without a component name") {
		t.Fatalf("empty name: %v", err)
	}
	if _, err := New(slog.Default(), nil, ComponentOptions{Persistence: &failingPersistence{loadErr: errors.New("disk")}}, reg("a", ok)); err == nil || !strings.Contains(err.Error(), "load generations") {
		t.Fatalf("persistence down: %v", err)
	}
	c, err := New(slog.Default(), nil, ComponentOptions{}, reg("a", ok))
	if err != nil || c.Schema() == nil {
		t.Fatalf("schema: %v", err)
	}
}

// A driver asked to run before it was ever signalled has nothing to
// reconcile; a reconciler that re-signals while running does not
// lose the follow-up run, it coalesces into the one slot.
func TestDriverRunOnceWithoutATreeAndCoalescedSignal(t *testing.T) {
	d := NewDriver(slog.Default(), "x", nil, 0)
	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	tree := NewTree(loadTest(t))
	r := &resignalling{}
	d = NewDriver(slog.Default(), "x", []Reconciler{r}, 0)
	r.d, r.tree = d, tree
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Signal(1, tree)
	waitUntil(t, "two runs", func() bool { return r.count() >= 2 })
}

type resignalling struct {
	fakeReconciler
	d    *Driver
	tree *Tree
}

func (r *resignalling) Reconcile(ctx context.Context, t *Tree) (int, error) {
	r.d.Signal(1, r.tree)
	r.fakeReconciler.Reconcile(ctx, t)
	if r.count() == 1 {
		return 1, nil // applied something: run again at once
	}
	return 0, nil
}

var _ = time.Second
