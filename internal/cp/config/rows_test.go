// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// itemsProvider renders the test module's items through every verb a
// view has, so the same provider fills a tree and a page of rows.
type itemsProvider struct {
	fakeProvider
	ids []string
}

func (p *itemsProvider) ListEntries(list Path) ([]string, bool) {
	if list.String() != "/inventory/items/item" {
		return nil, false
	}
	return p.ids, true
}

func item(id string, rest ...Elem) Path {
	return append(Path{{Name: "inventory"}, {Name: "items"}, {Name: "item", Keys: map[string]string{"id": id}}}, rest...)
}

// A page of rows is what the tree encodes for the same entries
// (Component.Rows, osvbng #785), whichever verb of the view a provider
// writes with: a merge of an entry's state, a second merge into it, a
// merge at the entry, a leaf set from its text, a struct, and a delete
// of a leaf and of an entry. What is written outside the list's
// entries, and a value that is no object, are not a row's.
func TestRowsAreWhatTheTreeEncodes(t *testing.T) {
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(10)},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}})
	if err != nil {
		t.Fatal(err)
	}
	state := Elem{Name: "state"}
	fill := func(prefix Path, v *View) error {
		id := prefix[len(prefix)-1].Keys["id"]
		if id == "" {
			// A read of the whole list, as the tree's is.
			for _, each := range []string{"a", "b", "c", "gone"} {
				if err := v.Merge(item(each, state), map[string]any{"id": each, "up": each != "b"}); err != nil {
					return err
				}
			}
		} else if id != "none" {
			if err := v.Merge(item(id, state), map[string]any{"id": id, "up": id != "b"}); err != nil {
				return err
			}
		}
		if v.Entries(mustPath(t, "/inventory/items/item")) == nil && id == "" {
			t.Error("a tree's view lists no entry")
		}
		// a: a second merge into the state, and its leaves by text.
		if id == "a" || id == "" {
			if err := v.Merge(item("a", state), map[string]any{"tags": []string{"x", "y"}, "counters": map[string]any{"pkts": uint64(7)}}); err != nil {
				return err
			}
			if err := v.Merge(item("a", state), map[string]any{"counters": map[string]any{"pkts": uint64(9)}}); err != nil {
				return err
			}
		}
		// b: a merge at the entry, and a struct.
		if id == "b" || id == "" {
			if err := v.Merge(item("b"), map[string]any{"state": map[string]any{"tags": []string{"z"}}}); err != nil {
				return err
			}
			if err := v.Merge(item("b", state), struct {
				Up bool `json:"up"`
			}{true}); err != nil {
				return err
			}
		}
		// c: a leaf set from its text, and one deleted again.
		if id == "c" || id == "" {
			if err := v.Set(item("c", state, Elem{Name: "counters"}, Elem{Name: "pkts"}), "42"); err != nil {
				return err
			}
			if err := v.Merge(item("c", state), map[string]any{"tags": []string{"t"}}); err != nil {
				return err
			}
			if err := v.Delete(item("c", state, Elem{Name: "tags"})); err != nil {
				return err
			}
		}
		// gone: an entry written and then removed.
		if id == "gone" || id == "" {
			if err := v.Delete(item("gone")); err != nil {
				return err
			}
		}
		// The inventory's own state is outside the list.
		return v.Set(mustPath(t, "/inventory/state/count"), "3")
	}
	p := &itemsProvider{fakeProvider: fakeProvider{prefix: mustPath(t, "/inventory"), fill: fill}, ids: []string{"a", "b", "c", "gone", "none"}}
	if err := c.AddProviders(p); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-c.Ready()
	list := mustPath(t, "/inventory/items/item")
	keys, ok := c.Entries(list)
	if !ok || len(keys) != 5 {
		t.Fatalf("entries %v %v", keys, ok)
	}
	rows, ok := c.Rows(ctx, list, keys)
	if !ok || len(rows) != 3 {
		t.Fatalf("%d rows, %v: %v", len(rows), ok, rows)
	}
	tree, err := c.State(ctx, nil, []Path{list})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "c"} {
		want, err := tree.EncodeStateJSON(item(id), false, false)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := AppendJSON(nil, rows[i])
		if err != nil {
			t.Fatal(err)
		}
		var got, wanted any
		a, _ := json.Marshal(want)
		if json.Unmarshal(raw, &got) != nil || json.Unmarshal(a, &wanted) != nil {
			t.Fatalf("%s: %s and %s", id, raw, a)
		}
		b, _ := json.Marshal(got)
		c, _ := json.Marshal(wanted)
		if string(b) != string(c) {
			t.Fatalf("%s as a row\n %s\nand in the tree\n %s", id, b, c)
		}
	}
}

// What a view of rows refuses and drops: a set of a path the schema
// lacks, of a node that is no leaf and of a value the leaf's type
// refuses is the provider's error as it is in a tree; a write through
// a list inside an entry, a delete outside the list and a merge of a
// value that is no object leave the rows as they were. And Rows is
// only of a list: anything else is read through State.
func TestRowsRefusalsAndDrops(t *testing.T) {
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(10)},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}})
	if err != nil {
		t.Fatal(err)
	}
	state := Elem{Name: "state"}
	var errs []string
	fill := func(prefix Path, v *View) error {
		for _, bad := range []struct {
			p   Path
			lex string
		}{
			{item("a", state, Elem{Name: "no-such"}), "1"},
			{item("a", state), "1"},
			{item("a", state, Elem{Name: "up"}), "perhaps"},
		} {
			if err := v.Set(bad.p, bad.lex); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if err := v.Merge(item("a", state), make(chan int)); err != nil {
			errs = append(errs, err.Error())
		}
		for _, dropped := range []Path{
			item("a", Elem{Name: "inner", Keys: map[string]string{"k": "v"}}, state),
			mustPath(t, "/inventory/state"),
			{{Name: "inventory"}, {Name: "items"}, {Name: "item"}, state},
		} {
			if err := v.Merge(dropped, map[string]any{"up": true}); err != nil {
				return err
			}
		}
		if err := v.Merge(item("a", state, Elem{Name: "counters", Keys: map[string]string{"k": "v"}}), map[string]any{"pkts": uint64(1)}); err != nil {
			return err
		}
		if err := v.Merge(item("a", state), "not an object"); err != nil {
			return err
		}
		if err := v.Merge(item("a"), "nor this"); err != nil {
			return err
		}
		if err := v.Set(item("a", Elem{Name: "inner", Keys: map[string]string{"k": "v"}}, state, Elem{Name: "up"}), "true"); err == nil {
			errs = append(errs, "a set through a list the schema lacks was taken")
		}
		for _, outside := range []Path{mustPath(t, "/inventory/state/count"), item("a", Elem{Name: "inner", Keys: map[string]string{"k": "v"}}, state)} {
			if err := v.Delete(outside); err != nil {
				return err
			}
		}
		if err := v.Merge(item("a", state), map[string]any{"id": "a", "up": true}); err != nil {
			return err
		}
		// A provider's failure is logged and what it wrote is kept, as
		// in an assembly.
		return errors.New("the provider's own failure")
	}
	p := &itemsProvider{fakeProvider: fakeProvider{prefix: mustPath(t, "/inventory"), fill: fill}, ids: []string{"a"}}
	if err := c.AddProviders(p); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list := mustPath(t, "/inventory/items/item")
	rows, ok := c.Rows(ctx, list, []string{"a"})
	if !ok || len(rows) != 1 {
		t.Fatalf("%d rows, %v", len(rows), ok)
	}
	raw, _ := AppendJSON(nil, rows[0])
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	st, _ := got["state"].(map[string]any)
	if got["id"] != "a" || len(got) != 2 || len(st) != 2 || st["up"] != true || st["id"] != "a" {
		t.Fatalf("the row: %s", raw)
	}
	all := strings.Join(errs, "\n")
	for _, want := range []string{"no-such", "is not a leaf", "perhaps", "unsupported type"} {
		if !strings.Contains(all, want) {
			t.Errorf("no refusal naming %q in:\n%s", want, all)
		}
	}
	if len(errs) != 4 {
		t.Errorf("%d refusals:\n%s", len(errs), all)
	}
	for _, other := range []string{"/inventory/state", "/inventory/items", "/nope/list"} {
		op, err := ParsePath(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Rows(ctx, op, nil); ok {
			t.Errorf("%s was rendered as rows", other)
		}
		if _, ok := c.Entries(op); ok {
			t.Errorf("%s was listed", other)
		}
	}
}
