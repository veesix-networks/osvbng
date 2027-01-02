// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// A config false root in the ADR 0030 shape: a state container with a
// counters block and a sensitive leaf, a state-only list with a
// leaf-list; what a provider fills (design/operational-state.md).
const stateModule = `module ts {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:ts";
  prefix ts;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-10-25 { description "test"; reference "test"; }
  container inventory {
    config false;
    description "i";
    container state {
      description "s";
      leaf count { type uint32; description "c"; }
      leaf secret { type string; osvbng:sensitive; description "x"; }
      container counters { description "k"; leaf pkts { type uint64; description "p"; } }
    }
    container items {
      description "w";
      list item {
        key "id";
        description "e";
        leaf id { type leafref { path "../state/id"; } description "k"; }
        container state {
          description "s";
          leaf id { type vt:name; description "i"; }
          leaf up { type boolean; description "u"; }
          leaf-list tags { type string; description "t"; }
          container counters { description "k"; leaf pkts { type uint64; description "p"; } }
        }
      }
    }
  }
}`

type fakeProvider struct {
	prefix Path
	fill   func(prefix Path, v *View) error
	calls  atomic.Int32
}

func (f *fakeProvider) Prefix() Path { return f.prefix }
func (f *fakeProvider) Provide(_ context.Context, prefix Path, v *View) error {
	f.calls.Add(1)
	return f.fill(prefix, v)
}

// gatedReconciler applies nothing and fails while told to, so a
// generation stays unapplied for as long as a test needs (OS-19).
type gatedReconciler struct{ fail atomic.Bool }

func (g *gatedReconciler) Name() string  { return "gated" }
func (g *gatedReconciler) Priority() int { return 0 }
func (g *gatedReconciler) Reconcile(context.Context, *Tree) (int, error) {
	if g.fail.Load() {
		return 0, errors.New("held")
	}
	return 0, nil
}

// loadOC loads the ADR 0030 shaped test modules (the loader's
// conventions on), without module t, whose roots clash with oc's.
func loadOC(t *testing.T, mods ...Module) *Schema {
	t.Helper()
	s, err := Load(append(BaseModules(), mods...), WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func commitHostname(t *testing.T, d *Datastore, name string) {
	t.Helper()
	cand, err := d.Enter("op")
	if err != nil {
		t.Fatal(err)
	}
	if err := cand.Tree().SetLexical(mustPath(t, "/system/config/hostname"), name); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
}

func leafAt(t *testing.T, tree *Tree, p string) string {
	t.Helper()
	n, err := tree.Get(mustPath(t, p))
	if err != nil {
		return "<absent>"
	}
	if vals := n.Values(); len(vals) > 0 {
		return strings.Join(vals, " ")
	}
	return n.Lexical()
}

// OS-1, OS-19, OS-21, OS-22: the assembly renders every state
// container's re-exports from the generation its owner has applied,
// defaults in use, then calls the providers whose prefix the request
// covers or lies under; nothing is kept between two reads.
func TestStateAssemblyReExportsAndProviders(t *testing.T) {
	gate := &gatedReconciler{}
	items := map[string]bool{"a": true}
	inv := &fakeProvider{prefix: mustPath(t, "/inventory"), fill: func(prefix Path, v *View) error {
		if err := v.Set(mustPath(t, "/inventory/state/count"), "2"); err != nil {
			return err
		}
		for id, up := range items {
			if err := v.Merge(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": id}}, {Name: "state"}},
				map[string]any{"id": id, "up": up, "tags": []string{"x", "y"}, "counters": map[string]any{"pkts": uint64(7)}}); err != nil {
				return err
			}
		}
		return nil
	}}
	failing := &fakeProvider{prefix: mustPath(t, "/system"), fill: func(Path, *View) error { return errors.New("no memory today") }}
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(100)},
		Registration{Component: "oc", Modules: []Module{{Name: "oc", YANG: ocModule}},
			Verifiers: map[string]Verifier{"hostname": func(*Tree) error { return nil }}, Reconcilers: []Reconciler{gate}, State: []StateProvider{failing}},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}, State: []StateProvider{inv}})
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

	// Before any commit: nothing applied, so no re-exports; the
	// providers still answer.
	st, err := c.State(ctx, nil, []Path{{}})
	if err != nil {
		t.Fatal(err)
	}
	if leafAt(t, st, "/system/state/hostname") != "<absent>" || leafAt(t, st, "/inventory/state/count") != "2" {
		t.Fatalf("before any commit: %v", st.Root())
	}

	cand, _ := d.Enter("op")
	_ = cand.Tree().SetLexical(mustPath(t, "/system/config/hostname"), "h")
	if err := cand.Tree().MergeJSON(mustPath(t, "/system/config/dns"), mustJSON(t, `["10.0.0.1","10.0.0.2"]`), false); err != nil {
		t.Fatal(err)
	}
	if err := cand.Tree().MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"name":"a","config":{"name":"a","vlan":100}}]}`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "generation 1 applied", func() bool { return c.Statuses()["oc"].Generation == 1 })
	st, err = c.State(ctx, nil, []Path{{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := leafAt(t, st, "/system/state/hostname"); got != "h" {
		t.Fatalf("hostname re-export %q", got)
	}
	if got := leafAt(t, st, "/system/state/mtu"); got != "1500" {
		t.Fatalf("default in use %q", got)
	}
	if got := leafAt(t, st, "/system/state/dns"); got != "10.0.0.1 10.0.0.2" {
		t.Fatalf("leaf-list re-export %q", got)
	}
	if got := leafAt(t, st, "/ports/port[name=a]/state/vlan"); got != "100" {
		t.Fatalf("entry re-export %q", got)
	}
	if got := leafAt(t, st, "/inventory/items/item[id=a]/state/tags"); got != "x y" {
		t.Fatalf("leaf-list %q", got)
	}
	if got := leafAt(t, st, "/inventory/items/item[id=a]/state/counters/pkts"); got != "7" {
		t.Fatalf("counter %q", got)
	}
	// The config leaf itself is not in a state-only assembly, and the
	// key the walk created is.
	if leafAt(t, st, "/system/config/hostname") != "<absent>" || leafAt(t, st, "/ports/port[name=a]/name") != "a" {
		t.Fatalf("state-only base carries configuration: %v", st.Root())
	}

	// OS-19: a generation the owner has not applied is not in use.
	gate.fail.Store(true)
	commitHostname(t, d, "h2")
	waitUntil(t, "driver failed on generation 2", func() bool { return c.Statuses()["oc"].Failures >= 1 })
	st, _ = c.State(ctx, nil, []Path{mustPath(t, "/system")})
	if got := leafAt(t, st, "/system/state/hostname"); got != "h" {
		t.Fatalf("re-export moved ahead of the applied generation: %q", got)
	}
	gate.fail.Store(false)
	waitUntil(t, "generation 2 applied", func() bool { return c.Statuses()["oc"].Generation == 2 })
	running, _ := d.Running()
	st, _ = c.State(ctx, running, []Path{mustPath(t, "/system")})
	if leafAt(t, st, "/system/state/hostname") != "h2" || leafAt(t, st, "/system/config/hostname") != "h2" {
		t.Fatalf("configuration and state together: %v", st.Root())
	}

	// A read of a list, no keys on its last element, is every entry
	// (gNMI 2.2.2.1), each entry's re-export rendered as for a read
	// above it; the list node is not an entry.
	st, _ = c.State(ctx, nil, []Path{mustPath(t, "/ports/port")})
	if got := leafAt(t, st, "/ports/port[name=a]/state/vlan"); got != "100" {
		t.Fatalf("entry re-export under a list read %q", got)
	}

	// A request under a provider's prefix narrows the call; a request
	// above it calls it with its own prefix; one outside skips it.
	inv.calls.Store(0)
	narrow := Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "a"}}, {Name: "state"}, {Name: "up"}}
	if _, err := c.State(ctx, nil, []Path{narrow}); err != nil || inv.calls.Load() != 1 {
		t.Fatalf("narrow request: %v calls=%d", err, inv.calls.Load())
	}
	if _, err := c.State(ctx, nil, []Path{mustPath(t, "/ports")}); err != nil || inv.calls.Load() != 1 {
		t.Fatalf("unrelated request called the provider: calls=%d", inv.calls.Load())
	}
	if _, err := c.State(ctx, nil, []Path{mustPath(t, "/nope")}); err == nil {
		t.Fatal("unknown prefix accepted")
	}
	// A list entry removed from the provider's memory is gone from the
	// next read: nothing is stored between reads (OS-21).
	delete(items, "a")
	st, _ = c.State(ctx, nil, []Path{mustPath(t, "/inventory")})
	if leafAt(t, st, "/inventory/items/item[id=a]/state/up") != "<absent>" {
		t.Fatal("a removed entry survived a read")
	}

	// An applied generation the history no longer retains renders no
	// re-export: fifty commits past a held reconciler.
	gate.fail.Store(true)
	for i := 0; i < 51; i++ {
		commitHostname(t, d, "h3")
		commitHostname(t, d, "h4")
	}
	waitUntil(t, "driver still failing", func() bool { return c.Statuses()["oc"].Failures >= 2 })
	if _, err := d.Generation(2); !errors.Is(err, ErrNoSuchGen) {
		t.Fatalf("generation 2 still retained: %v", err)
	}
	st, _ = c.State(ctx, nil, []Path{mustPath(t, "/system")})
	if got := leafAt(t, st, "/system/state/hostname"); got != "<absent>" {
		t.Fatalf("re-export from an unretained generation: %q", got)
	}
	gate.fail.Store(false)
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// OS-20: a provider's value goes through the schema's parser; what
// configuration would refuse, state refuses, and a provider cannot
// write configuration.
func TestViewRefusesWhatTheSchemaRefuses(t *testing.T) {
	s := loadOC(t, Module{Name: "oc", YANG: ocModule}, Module{Name: "ts", YANG: stateModule})
	tree := NewTree(s)
	v := &View{t: tree}
	for _, c := range []struct {
		what string
		err  error
	}{
		{"config leaf", v.Set(mustPath(t, "/system/config/hostname"), "h")},
		{"bad value", v.Set(mustPath(t, "/inventory/state/count"), "many")},
		{"not a leaf", v.Set(mustPath(t, "/inventory/state"), "x")},
		{"unknown path", v.Set(mustPath(t, "/inventory/state/nope"), "x")},
		{"merge a config leaf", v.Merge(mustPath(t, "/system/config/hostname"), "h")},
		{"merge into config", v.Merge(mustPath(t, "/system"), map[string]any{"config": map[string]any{"hostname": "h"}})},
		{"merge a config leaf by object", v.Merge(mustPath(t, "/ports/port[name=a]"), map[string]any{"config": map[string]any{"vlan": 1}})},
		{"merge a bad value", v.Merge(mustPath(t, "/inventory/state"), map[string]any{"count": "many"})},
		{"merge unmarshalable", v.Merge(mustPath(t, "/inventory/state"), map[string]any{"count": func() {}})},
		{"merge unknown path", v.Merge(mustPath(t, "/nope"), map[string]any{})},
		{"set under a refused key", v.Set(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "bad id"}}, {Name: "state"}, {Name: "up"}}, "true")},
		{"merge a leaf under a refused key", v.Merge(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "bad id"}}, {Name: "state"}, {Name: "up"}}, true)},
		{"merge under a refused key", v.Merge(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "bad id"}}, {Name: "state"}}, map[string]any{"up": true})},
	} {
		if c.err == nil {
			t.Errorf("%s accepted", c.what)
		}
	}
	if leafAt(t, tree, "/inventory/state/count") != "<absent>" {
		t.Fatal("a refused value left a leaf behind")
	}
	// What the schema admits lands, keys included, and a state entry's
	// key leaf is structure a provider may write.
	entry := Path{{Name: "ports"}, {Name: "port", Keys: map[string]string{"name": "a"}}}
	if err := v.Merge(entry, map[string]any{"name": "a", "state": map[string]any{"vlan": 7, "kind": "LOOPBACK"}}); err != nil {
		t.Fatal(err)
	}
	if leafAt(t, tree, "/ports/port[name=a]/state/vlan") != "7" || leafAt(t, tree, "/ports/port[name=a]/state/kind") != "oc:LOOPBACK" {
		t.Fatalf("merged state: %v", tree.Root())
	}
	if err := v.Merge(mustPath(t, "/inventory/items"), map[string]any{"item": []any{map[string]any{"id": "b", "state": map[string]any{"id": "b", "up": true}}}}); err != nil {
		t.Fatal(err)
	}
	entries := v.Entries(mustPath(t, "/inventory/items/item"))
	if len(entries) != 1 || entries[0][len(entries[0])-1].Keys["id"] != "b" {
		t.Fatalf("entries %v", entries)
	}
	if v.Entries(mustPath(t, "/ports/port/state")) != nil || v.Entries(mustPath(t, "/nope")) != nil {
		t.Fatal("entries of a non-list or an unknown path")
	}
	if err := v.Delete(entry); err != nil || v.Entries(mustPath(t, "/ports/port")) != nil {
		t.Fatalf("delete: %v", err)
	}
}

// OS-16, OS-13: DiffAt reports one entry's changes with one delete at
// a removed entry; Graft takes a re-read subtree into a view.
func TestTreeDiffAtAndGraft(t *testing.T) {
	s := loadOC(t, Module{Name: "ts", YANG: stateModule})
	fill := func(items map[string]bool) *Tree {
		tree := NewTree(s)
		v := &View{t: tree}
		for id, up := range items {
			if err := v.Merge(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": id}}, {Name: "state"}},
				map[string]any{"id": id, "up": up}); err != nil {
				t.Fatal(err)
			}
		}
		return tree
	}
	a := fill(map[string]bool{"x": true, "y": true})
	b := fill(map[string]bool{"x": false})
	entryX := Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "x"}}}
	entryY := Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "y"}}}
	changes, err := a.DiffAt(b, entryX)
	if err != nil || len(changes) != 1 || changes[0].Op != ChangeUpdate || changes[0].New != "false" {
		t.Fatalf("diff at x: %v %v", changes, err)
	}
	changes, err = a.DiffAt(b, entryY)
	if err != nil || len(changes) != 1 || changes[0].Op != ChangeDelete || changes[0].Path.String() != entryY.String() {
		t.Fatalf("diff at a removed entry: %v %v", changes, err)
	}
	if changes, err := a.DiffAt(b, mustPath(t, "/inventory/state")); err != nil || len(changes) != 0 {
		t.Fatalf("diff at a path absent on both sides: %v %v", changes, err)
	}
	if _, err := a.DiffAt(b, mustPath(t, "/nope")); err == nil {
		t.Fatal("diff at an unknown path")
	}
	if _, err := a.DiffAt(b, Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "bad id"}}}); err == nil {
		t.Fatal("diff at an entry whose key the schema refuses")
	}
	// Graft x's new value and y's absence into a; a then equals b.
	if err := a.Graft(entryX, b); err != nil {
		t.Fatal(err)
	}
	if err := a.Graft(entryY, b); err != nil {
		t.Fatal(err)
	}
	if d := a.Diff(b); len(d) != 0 {
		t.Fatalf("after grafts: %v", d)
	}
	// Graft into a tree that has no list yet, a container, the root,
	// and refusals.
	empty := NewTree(s)
	if err := empty.Graft(entryX, b); err != nil || leafAt(t, empty, "/inventory/items/item[id=x]/state/up") != "false" {
		t.Fatalf("graft into an empty tree: %v", err)
	}
	if err := empty.Graft(mustPath(t, "/inventory/items"), a); err != nil || len(a.Diff(empty)) != 0 {
		t.Fatalf("graft a container: %v %v", err, a.Diff(empty))
	}
	if err := empty.Graft(Path{}, NewTree(s)); err != nil || len(empty.Root().Entries()) != 0 || empty.Root().Child("inventory") != nil {
		t.Fatalf("graft the root: %v", err)
	}
	if err := empty.Graft(mustPath(t, "/nope"), b); err == nil {
		t.Fatal("graft an unknown path")
	}
	if err := empty.Graft(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "bad id"}}}, b); err == nil {
		t.Fatal("graft an entry whose key the schema refuses")
	}
}

// OS-18: the three encodings of one tree: everything, the config false
// set with the keys on the way, and that set without the re-exports.
func TestEncodeStateJSONFilters(t *testing.T) {
	s := loadOC(t, Module{Name: "oc", YANG: ocModule}, Module{Name: "ts", YANG: stateModule})
	tree := NewTree(s)
	if err := tree.MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"name":"a","config":{"name":"a","vlan":1}},{"name":"b","config":{"name":"b"}}]}`), false); err != nil {
		t.Fatal(err)
	}
	if err := tree.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"config":{"hostname":"h"}}`), false); err != nil {
		t.Fatal(err)
	}
	v := &View{t: tree}
	if err := v.Merge(mustPath(t, "/system/state"), map[string]any{"hostname": "h", "mtu": 1500, "up": true}); err != nil {
		t.Fatal(err)
	}
	if err := v.Merge(Path{{Name: "ports"}, {Name: "port", Keys: map[string]string{"name": "a"}}, {Name: "state"}}, map[string]any{"name": "a", "vlan": 1}); err != nil {
		t.Fatal(err)
	}
	all, err := tree.JSONBytes(mustPath(t, "/system"), false, true)
	if err != nil || !strings.Contains(string(all), `"config":{"hostname":"h"`) || !strings.Contains(string(all), `"up":true`) {
		t.Fatalf("all: %s %v", all, err)
	}
	state, err := tree.EncodeStateJSON(mustPath(t, "/system"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	m := state.(map[string]any)
	if _, has := m["config"]; has || m["state"].(map[string]any)["hostname"] != "h" || m["state"].(map[string]any)["up"] != true {
		t.Fatalf("state: %v", state)
	}
	oper, err := tree.EncodeStateJSON(mustPath(t, "/system"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	st := oper.(map[string]any)["state"].(map[string]any)
	if _, has := st["hostname"]; has || st["up"] != true || len(st) != 1 {
		t.Fatalf("operational: %v", oper)
	}
	// Port b has no state: the filtered list drops it; port a keeps its
	// key beside its state.
	ports, err := tree.EncodeStateJSON(mustPath(t, "/ports"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	list := ports.(map[string]any)["port"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "a" || fmt.Sprint(list[0].(map[string]any)["state"].(map[string]any)["vlan"]) != "1" {
		t.Fatalf("ports state: %v", ports)
	}
	entryA := Path{{Name: "ports"}, {Name: "port", Keys: map[string]string{"name": "a"}}}
	if v, err := tree.EncodeStateJSON(entryA, false, false); err != nil || v.(map[string]any)["name"] != "a" || v.(map[string]any)["state"] == nil {
		t.Fatalf("an entry with state: %v %v", v, err)
	}
	// Operational of the port list: a's state is all re-exports, so
	// nothing is left and the list reads absent.
	if _, err := tree.EncodeStateJSON(mustPath(t, "/ports"), false, true); !errors.Is(err, ErrNoNode) {
		t.Fatalf("operational of pure re-exports: %v", err)
	}
	if _, err := tree.EncodeStateJSON(Path{{Name: "ports"}, {Name: "port", Keys: map[string]string{"name": "b"}}}, false, false); !errors.Is(err, ErrNoNode) {
		t.Fatalf("entry with keys only: %v", err)
	}
	if _, err := tree.EncodeStateJSON(mustPath(t, "/system/config/hostname"), false, false); !errors.Is(err, ErrNoNode) {
		t.Fatalf("a config leaf under STATE: %v", err)
	}
	if val, err := tree.EncodeStateJSON(mustPath(t, "/system/state/up"), false, false); err != nil || val != true {
		t.Fatalf("a state leaf: %v %v", val, err)
	}
	if _, err := tree.EncodeStateJSON(mustPath(t, "/inventory"), false, false); !errors.Is(err, ErrNoNode) {
		t.Fatalf("an absent root: %v", err)
	}
	// An empty list under STATE reads absent.
	if err := tree.Delete(Path{{Name: "ports"}, {Name: "port", Keys: map[string]string{"name": "a"}}, {Name: "state"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.EncodeStateJSON(mustPath(t, "/ports/port"), false, false); !errors.Is(err, ErrNoNode) {
		t.Fatalf("a list with no state: %v", err)
	}
}

func TestPathHasPrefix(t *testing.T) {
	a := MustParsePath("/ports/port[name=a]/vlan")
	if MustParsePath("/ports").HasPrefix(a) {
		t.Fatal("a shorter path matched a longer prefix")
	}
	if a.HasPrefix(MustParsePath("/ports/port[name=b]")) {
		t.Fatal("a different key matched")
	}
	if !a.HasPrefix(MustParsePath("/t:ports/t:port[name=a]")) || !a.HasPrefix(MustParsePath("/ports/port")) || !a.HasPrefix(Path{}) {
		t.Fatal("prefix did not match")
	}
}

// CFG-45: the staged dataplane-restart changes of a retained
// generation survive a reload of the history.
func TestStagedSurvivesReload(t *testing.T) {
	s := loadOC(t, Module{Name: "oc", YANG: ocModule})
	mem := NewMemory(10)
	classify := func(c Change) (Impact, string) {
		if strings.HasSuffix(c.Path.String(), "/mtu") {
			return DataplaneRestart, "the dataplane"
		}
		return Hitless, ""
	}
	open := func() *Datastore {
		d, err := Open(slog.Default(), s, DatastoreOptions{Persistence: mem, Classifiers: []Classifier{classify}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := open()
	commitHostname(t, d, "h")
	cand, _ := d.Enter("op")
	_ = cand.Tree().SetLexical(mustPath(t, "/system/config/mtu"), "9000")
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test", Acknowledge: []Impact{DataplaneRestart}}); err != nil {
		t.Fatal(err)
	}
	g, err := d.Generation(2)
	if err != nil || len(g.Staged) != 1 || g.Staged[0].Impact != DataplaneRestart {
		t.Fatalf("staged %+v %v", g, err)
	}
	again, err := open().Generation(2)
	if err != nil || len(again.Staged) != 1 || again.Staged[0].Impact != DataplaneRestart {
		t.Fatalf("staged after reload %+v %v", again, err)
	}
}

// ADR 0044 point 3: the driver's status moves the component's entry
// and the instance's convergence; an applied generation moves every
// root the component's modules touch.
func TestComponentPublishesStateChangedFromDriverStatus(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 64)
	defer b.Close()
	got := make(chan string, 64)
	b.Subscribe(bus.TopicStateChanged, func(ev bus.Event) { got <- ev.Key + " " + ev.Msg.(*eventsv1.StateChanged).GetPath() })
	c, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(5)}, Registration{
		Component: "oc", Modules: []Module{{Name: "oc", YANG: ocModule}},
		Verifiers: map[string]Verifier{"hostname": func(*Tree) error { return nil }}, Reconcilers: []Reconciler{&fakeReconciler{name: "r"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if roots := c.roots["oc"]; len(roots) != 2 || roots[0].String() != "/ports" || roots[1].String() != "/system" {
		t.Fatalf("roots %v", roots)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-c.Ready()
	commitHostname(t, c.Datastore(), "h")
	waitUntil(t, "generation 1 applied", func() bool { return c.Statuses()["oc"].Generation == 1 })
	seen := map[string]bool{}
	deadline := 0
	for len(seen) < 4 && deadline < 64 {
		select {
		case s := <-got:
			seen[s] = true
		case <-ctx.Done():
		}
		deadline++
	}
	for _, want := range []string{"system /system/components/component[name=oc]", "system /system/state", "oc /ports", "oc /system"} {
		if !seen[want] {
			t.Errorf("no state.changed %q in %v", want, seen)
		}
	}
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Without a bus nothing is published and nothing panics.
	(&Component{}).statusChanged("x", Status{}, Status{})
}

func TestComponentRefusesABadProviderPrefix(t *testing.T) {
	for _, prefix := range []string{"/nope", "/system/config"} {
		_, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(5)}, Registration{
			Component: "oc", Modules: []Module{{Name: "oc", YANG: ocModule}},
			Verifiers: map[string]Verifier{"hostname": func(*Tree) error { return nil }},
			State:     []StateProvider{&fakeProvider{prefix: MustParsePath(prefix)}},
		})
		if err == nil {
			t.Errorf("provider prefix %s accepted", prefix)
		}
	}
}

// Merge takes the plain shapes the providers render without a JSON
// round trip (the fast path the 50k-session benchmark asked for) and
// lands the same leaves a JSON decode would; a shape it does not know
// (a struct, or a map holding one) still goes through JSON.
func TestViewMergeNormalizesPlainShapes(t *testing.T) {
	s := loadOC(t, Module{Name: "oc", YANG: ocModule}, Module{Name: "ts", YANG: stateModule})
	tree := NewTree(s)
	v := &View{t: tree}
	entry := Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": "a"}}, {Name: "state"}}
	if err := v.Merge(entry, map[string]any{"id": "a", "up": true, "tags": []string{"x", "y"}, "counters": map[string]any{"pkts": uint64(7)}}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"/inventory/items/item[id=a]/state/id": "a", "/inventory/items/item[id=a]/state/up": "true",
		"/inventory/items/item[id=a]/state/tags": "x y", "/inventory/items/item[id=a]/state/counters/pkts": "7",
	} {
		if got := leafAt(t, tree, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	for _, c := range []struct {
		val  any
		want string
	}{{uint32(2), "2"}, {int64(3), "3"}, {int(4), "4"}, {json.Number("5"), "5"},
		{struct {
			Count uint32 `json:"count"`
		}{6}, "6"}} {
		obj := c.val
		if _, isStruct := c.val.(struct {
			Count uint32 `json:"count"`
		}); !isStruct {
			obj = map[string]any{"count": c.val}
		}
		if err := v.Merge(mustPath(t, "/inventory/state"), obj); err != nil {
			t.Fatalf("%T: %v", c.val, err)
		}
		if got := leafAt(t, tree, "/inventory/state/count"); got != c.want {
			t.Errorf("%T: count = %q, want %q", c.val, got, c.want)
		}
	}
	// A map holding a struct takes the JSON path as a whole.
	if err := v.Merge(mustPath(t, "/inventory/state"), map[string]any{"counters": struct {
		Pkts uint64 `json:"pkts"`
	}{9}}); err != nil {
		t.Fatal(err)
	}
	if got := leafAt(t, tree, "/inventory/state/counters/pkts"); got != "9" {
		t.Fatalf("pkts = %q", got)
	}
}

// AddProviders takes the providers built after the component (they
// need its datastore), checked as the registrations' are: a prefix the
// schema does not know is refused, a good one answers reads.
func TestAddProvidersAfterConstruction(t *testing.T) {
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(10)},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddProviders(&fakeProvider{prefix: mustPath(t, "/nope")}); err == nil {
		t.Fatal("a provider for an unknown prefix was added")
	}
	late := &fakeProvider{prefix: mustPath(t, "/inventory"), fill: func(prefix Path, v *View) error {
		return v.Set(mustPath(t, "/inventory/state/count"), "3")
	}}
	if err := c.AddProviders(late); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-c.Ready()
	st, err := c.State(ctx, nil, []Path{mustPath(t, "/inventory")})
	if err != nil {
		t.Fatal(err)
	}
	if got := leafAt(t, st, "/inventory/state/count"); got != "3" {
		t.Fatalf("count = %q", got)
	}
}

// listingProvider is a provider that pages one list of its own.
type listingProvider struct {
	fakeProvider
	list string
	keys []string
}

func (l *listingProvider) ListEntries(list Path) ([]string, bool) {
	if list.String() != l.list {
		return nil, false
	}
	return l.keys, true
}

// A list's entries are named by the provider that pages it
// (EntryLister, osvbng #785): by none for a list no provider pages, by
// the one whose prefix covers the list and which answers for it.
func TestEntriesOfAPagedList(t *testing.T) {
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(10)},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}})
	if err != nil {
		t.Fatal(err)
	}
	fill := func(Path, *View) error { return nil }
	list := mustPath(t, "/inventory/items/item")
	if _, ok := c.Entries(list); ok {
		t.Fatal("a list no provider pages was listed")
	}
	if err := c.AddProviders(
		&fakeProvider{prefix: mustPath(t, "/inventory"), fill: fill},
		&listingProvider{fakeProvider: fakeProvider{prefix: mustPath(t, "/inventory/state"), fill: fill}, list: list.String(), keys: []string{"no"}},
		&listingProvider{fakeProvider: fakeProvider{prefix: mustPath(t, "/inventory"), fill: fill}, list: "/inventory/other", keys: []string{"no"}},
		&listingProvider{fakeProvider: fakeProvider{prefix: mustPath(t, "/inventory"), fill: fill}, list: list.String(), keys: []string{"a", "b"}},
	); err != nil {
		t.Fatal(err)
	}
	if keys, ok := c.Entries(list); !ok || len(keys) != 2 || keys[0] != "a" {
		t.Fatalf("entries %v %v", keys, ok)
	}
}
