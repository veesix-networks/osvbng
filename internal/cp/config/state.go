// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/openconfig/goyang/pkg/yang"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// StateProvider serves one config false subtree at read time from the
// memory its component already holds (ADR 0044 point 1: no second
// tree, nothing stored; design/operational-state.md "The provider
// contract"). A component registers its providers beside its modules
// (Registration.State).
type StateProvider interface {
	// Prefix is the subtree the provider answers for, a path with no
	// keys (/user-planes, /system, /subscriber-management/subscribers).
	Prefix() Path
	// Provide fills the view with the state under prefix, which is
	// Prefix() or a path below it (an entry, a state container, one
	// leaf); a provider may fill more than asked and the frontend
	// encodes what the request named. It runs on the reader's
	// goroutine and must take no lock a packet path waits on (OS-35).
	Provide(ctx context.Context, prefix Path, v *View) error
}

// EntryLister is a StateProvider that can say which entries a list of
// its holds without rendering one: what lets a reader take a large
// list a page at a time, each page a read narrowed to its entries, so
// the list is never assembled whole (YCLI-9, osvbng #785;
// context/design/cli-grammar.md "A show that is bounded"). A provider
// of a list that is small by nature (the pools, the user planes) does
// not implement it and is read whole.
type EntryLister interface {
	// ListEntries is the key of every entry of the list at list, a
	// path with no keys on its last element, in the order the entries
	// are read in; false for a list the provider does not page. The
	// key's value alone, so a list of one key: 50,000 of them are a
	// few megabytes where as many paths were sixty. Under the same
	// rule as Provide: no lock a packet path waits on.
	ListEntries(list Path) ([]string, bool)
}

// Entries is the keys of the entries of the state list at list as the
// provider that pages it names them, false when none does.
func (c *Component) Entries(list Path) ([]string, bool) {
	for _, sp := range c.providers {
		if l, ok := sp.(EntryLister); ok && list.HasPrefix(sp.Prefix()) {
			if entries, ok := l.ListEntries(list); ok {
				return entries, true
			}
		}
	}
	return nil, false
}

// View is the only writer of operational state: it wraps the tree an
// assembly builds and what the config component knows that state may
// need. The configuration verbs keep refusing writes into state; a
// view's writes reach the tree's unexported state side, so nothing but
// a provider in an assembly creates a state node, and the result lives
// for one read (RS-7, rfc8342 5.3 "does not persist").
type View struct {
	t *Tree
	c *Component
}

// Set sets one config false leaf from its lexical value, creating the
// path. A value the leaf's type refuses is an error and the leaf stays
// absent (OS-20): the same parser a Set goes through.
func (v *View) Set(p Path, lex string) error { return v.t.setState(p, lex) }

// Merge writes a JSON-shaped Go value (a map, a slice, a struct with
// json tags, plain names) at p with update semantics; the config true
// structure on the way (entries and their keys) is created, a config
// true leaf is refused.
func (v *View) Merge(p Path, obj any) error {
	dec, ok := normalize(obj)
	if !ok {
		// A struct or another shape the fast path does not know takes
		// the round trip through JSON.
		raw, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		if dec, err = DecodeJSON(raw); err != nil { // covskip: what json.Marshal produced always decodes
			return err
		}
	}
	return v.t.mergeState(p, dec)
}

// normalize turns the plain shapes the providers render (maps of
// strings, booleans, the integer kinds the records and the reports
// carry, and string lists) into what the JSON decoder would have
// produced, without the encode and decode: a provider over 50k
// sessions spent most of its time in that round trip (the benchmark of
// design/operational-state.md "The subscribers tree"). False for a
// shape it does not know (a struct), which Merge sends through JSON.
func normalize(v any) (any, bool) {
	switch x := v.(type) {
	case nil, string, bool, json.Number:
		return x, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			n, ok := normalize(val)
			if !ok {
				return nil, false
			}
			out[k] = n
		}
		return out, true
	case []string:
		out := make([]any, 0, len(x))
		for _, s := range x {
			out = append(out, s)
		}
		return out, true
	case uint64:
		return json.Number(strconv.FormatUint(x, 10)), true
	case uint32:
		return json.Number(strconv.FormatUint(uint64(x), 10)), true
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), true
	case int:
		return json.Number(strconv.FormatInt(int64(x), 10)), true
	}
	return nil, false
}

// Delete removes the subtree at p: a resource that is absent has no
// state (OS-19, rfc8342 5.3.2).
func (v *View) Delete(p Path) error { return v.t.Delete(p) }

// Entries lists the entries of the list at p present in the view, the
// ones the re-export pass created from the applied generation, so a
// provider iterates what is applied rather than what is running.
func (v *View) Entries(list Path) []Path {
	n, _, err := v.t.walk(list, false)
	if err != nil || n == nil || n.entries == nil {
		return nil
	}
	out := make([]Path, 0, len(n.entries))
	for _, en := range n.Entries() {
		out = append(out, append(append(Path(nil), list[:len(list)-1]...), Elem{Name: n.entry.Name, Keys: entryKeys(en)}))
	}
	return out
}

// Components is every registered component's driver status (CFG-46),
// what system/components renders.
func (v *View) Components() map[string]Status { return v.c.Statuses() }

// Converged is the instance's convergence: every component at the
// running generation with an empty diff.
func (v *View) Converged() bool { return v.c.Converged() }

// State assembles the operational state under every prefix into base
// (nil for a state-only read; a clone of running for a read that
// returns configuration and state together) and returns it: first the
// configuration leaves every state container re-exports, rendered
// from the generation the owning component reports applied (ADR 0044
// point 2, OS-19), then the providers whose prefix covers the request
// or lies under it, each with the narrower path. A provider's failure
// is logged and the other providers still answer; a prefix the schema
// does not know is the one error.
func (c *Component) State(ctx context.Context, base *Tree, prefixes []Path) (*Tree, error) {
	if base == nil {
		base = NewTree(c.schema)
	}
	v := &View{t: base, c: c}
	done := map[reexported]bool{}
	for _, p := range prefixes {
		if _, err := c.schema.Resolve(p); err != nil {
			return nil, err
		}
		c.reexport(p, base, done)
		for _, sp := range c.providers {
			var at Path
			switch {
			case p.HasPrefix(sp.Prefix()):
				at = p
			case sp.Prefix().HasPrefix(p):
				at = sp.Prefix()
			default:
				continue
			}
			if err := sp.Provide(ctx, at, v); err != nil {
				c.log.Warn("state provider failed", "prefix", sp.Prefix(), "at", at, "err", err)
			}
		}
	}
	return base, nil
}

// reexport renders, for every component, the config leaves of every
// node it owns under p from the tree of the generation it has applied.
// A component that has applied nothing, or whose applied generation
// the history no longer retains, contributes nothing: nothing of its
// is in use that the datastore can still name.
//
// done is what one assembly has rendered already, by component and
// anchor. The prefixes of a page of a large list's entries (gnmi
// Rows) are below state the configuration tree does not hold, so all
// of them anchor at the same node above the list; rendering that
// node's subtree once a prefix made a read of one subscriber entry
// cost five times its own state, two thirds of a page's work (osvbng
// #785).
func (c *Component) reexport(p Path, into *Tree, done map[reexported]bool) {
	for name, d := range c.drivers {
		gen := d.Status().Generation
		if gen == 0 {
			continue
		}
		tree := c.store.generationTree(gen)
		if tree == nil {
			continue
		}
		n, at := anchor(tree, p)
		if done[reexported{name, n}] {
			continue
		}
		done[reexported{name, n}] = true
		c.renderReexports(n, at, into, name)
	}
}

// reexported names one render of the re-export pass: a component's
// leaves under one node of the generation it has applied.
type reexported struct {
	owner string
	at    *Node
}

// anchor is the deepest node along p that exists in tree, with its
// path: a prefix below a state container (which no configuration tree
// holds) anchors at the entry above it, and a prefix that names
// nothing yet anchors above, where its parent still exists.
func anchor(tree *Tree, p Path) (*Node, Path) {
	for i := len(p); i > 0; i-- {
		if n, _, err := tree.walk(p[:i], false); err == nil && n != nil {
			return n, p[:i]
		}
	}
	return tree.root, nil
}

// renderReexports walks n's subtree in the applied tree and, for every
// node the component owns that pairs a config container with a state
// one (YM-11), copies the config leaves into state, defaults
// materialised (rfc8342 5.3: the value in use is the default when
// nothing is set), creating the entries on the way in into.
func (c *Component) renderReexports(n *Node, at Path, into *Tree, owner string) {
	if n.entries != nil {
		// A read of a list (no keys on its last element, every entry,
		// gNMI 2.2.2.1) anchors at the list node: its schema entry
		// pairs config with state as an entry's does, but it holds
		// entries, not leaves, so each entry renders under its keys.
		for _, en := range n.Entries() {
			c.renderReexports(en, append(append(Path(nil), at[:len(at)-1]...), Elem{Name: n.entry.Name, Keys: entryKeys(en)}), into, owner)
		}
		return
	}
	e := n.entry
	if e != nil && e.Dir["config"] != nil && e.Dir["state"] != nil && c.owner[c.schema.moduleOf(e)] == owner {
		cfgE, stE := e.Dir["config"], e.Dir["state"]
		cfgN := n.children["config"]
		statePath := append(append(Path(nil), at...), Elem{Name: "state"})
		for name, leaf := range cfgE.Dir {
			dst := stE.Dir[name]
			if dst == nil { // covskip: the loader refuses a state container that does not re-export a config leaf (YM-11)
				continue
			}
			lp := append(append(Path(nil), statePath...), Elem{Name: name})
			if cfgN != nil && cfgN.children[name] != nil {
				into.copyLeaf(lp, cfgN.children[name], dst)
				continue
			}
			if def, ok := leaf.SingleDefaultValue(); ok && leaf.IsLeaf() {
				_ = into.setState(lp, def) // covskip: a schema default always parses as its own leaf's type
			}
		}
	}
	names := make([]string, 0, len(n.children))
	for name := range n.children {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child := n.children[name]
		if child.entry == nil || child.entry.IsLeaf() || child.entry.IsLeafList() {
			continue
		}
		if child.entries != nil {
			for _, en := range child.Entries() {
				c.renderReexports(en, append(append(Path(nil), at...), Elem{Name: child.entry.Name, Keys: entryKeys(en)}), into, owner)
			}
			continue
		}
		c.renderReexports(child, append(append(Path(nil), at...), Elem{Name: name}), into, owner)
	}
}

// copyLeaf places a copy of a config leaf's value under the state leaf
// dst at lp: the state leaf shares the config leaf's grouping, so the
// canonical value needs no second parse.
func (t *Tree) copyLeaf(lp Path, src *Node, dst *yang.Entry) {
	parent, _, err := t.walk(lp[:len(lp)-1], true)
	if err != nil { // covskip: the path was built from an entry the applied tree holds, so its keys parse
		return
	}
	n := &Node{entry: dst, parent: parent, name: dst.Name, lex: src.lex, member: src.member}
	if src.values != nil {
		n.values = append([]string(nil), src.values...)
	}
	parent.children[dst.Name] = n
}

// AddProviders registers providers whose components are built after
// the config component because they need its datastore (the pipeline
// core and the modules that fill the subscribers tree), checked as
// Registration.State is. Before Start, where every reader is still
// to come; the order is the order they answer in, and a provider that
// fills an entry another created follows it.
func (c *Component) AddProviders(sps ...StateProvider) error {
	for _, sp := range sps {
		if err := c.checkProvider(sp); err != nil {
			return err
		}
		c.providers = append(c.providers, sp)
	}
	return nil
}

// checkProvider refuses a provider whose prefix the schema does not
// know or under which nothing is config false: a typo there would
// otherwise leave a component's state unserved in silence.
func (c *Component) checkProvider(sp StateProvider) error {
	p := sp.Prefix()
	e, err := c.schema.Resolve(p)
	if err != nil {
		return fmt.Errorf("state provider prefix %s: %w", p, err)
	}
	if !c.schema.hasConfigFalse(e) {
		return fmt.Errorf("state provider prefix %s names no config false node", p)
	}
	return nil
}

// hasConfigFalse reports whether e or any descendant is config false;
// nil is the root.
func (s *Schema) hasConfigFalse(e *yang.Entry) bool {
	if e != nil && !s.configTrue(e) {
		return true
	}
	for _, ch := range s.Children(e) {
		if s.hasConfigFalse(ch) {
			return true
		}
	}
	return false
}

// touchedRoots lists the top-level nodes under which a set of modules
// instantiates any node: a component's roots, the prefixes its
// state.changed names when its applied generation moves and every
// re-export it owns changes with it.
func (s *Schema) touchedRoots(modules map[string]bool) []Path {
	var out []Path
	names := make([]string, 0, len(s.top))
	for name := range s.top {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if s.touches(s.top[name], modules) {
			out = append(out, Path{{Name: name}})
		}
	}
	return out
}

func (s *Schema) touches(e *yang.Entry, modules map[string]bool) bool {
	if modules[s.moduleOf(e)] {
		return true
	}
	for _, ch := range s.Children(e) {
		if s.touches(ch, modules) {
			return true
		}
	}
	return false
}

// statusChanged is the driver's hook (ADR 0044 point 3): the
// component's own entry and the instance's convergence changed, and
// when the applied generation moved so did every re-export the
// component owns.
func (c *Component) statusChanged(name string, prev, cur Status) {
	if c.bus == nil {
		return
	}
	c.bus.Publish(bus.StateChanged("system", Path{{Name: "system"}, {Name: "components"}, {Name: "component", Keys: map[string]string{"name": name}}}.String()))
	c.bus.Publish(bus.StateChanged("system", Path{{Name: "system"}, {Name: "state"}}.String()))
	if prev.Generation != cur.Generation {
		for _, r := range c.roots[name] {
			c.bus.Publish(bus.StateChanged(name, r.String()))
		}
	}
}
