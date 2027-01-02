// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package yangtree renders YANG modules as the tree diagram of RFC 8340
// (the shape pyang -f tree prints), so a module can be read as a tree
// in any container the binaries ship in. ADR 0030 keeps pyang and its
// Python toolchain out of the tree; goyang, which the datastore already
// parses with, is enough for a tree.
//
// The renderer is deliberately generic: it parses with goyang alone and
// applies none of the datastore's module refusals, so the OpenConfig,
// BBF and vendor modules under context/research/specs/ print the same
// way ours do. Nodes print in source order, recovered from the
// statements goyang's maps were built from, because a tree that
// reorders a module's leaves alphabetically hides what its author
// grouped together.
package yangtree

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// Source is one module's text. Name is the file name the text came
// from, or the module name when it is embedded; it is what a model
// selector matches and what a parse error names.
type Source struct {
	Name string
	Text string
}

// ReadDirs collects every .yang file under the directories, recursing,
// in path order. Every file found is parsed so imports resolve; which
// modules print is the selector's business.
func ReadDirs(dirs []string) ([]Source, error) {
	var srcs []Source
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || filepath.Ext(path) != ".yang" {
				return nil
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			srcs = append(srcs, Source{Name: filepath.Base(path), Text: string(text)})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(srcs) == 0 {
		return nil, fmt.Errorf("no .yang files under %s", strings.Join(dirs, ", "))
	}
	return srcs, nil
}

// Render parses the sources together and writes the tree of each
// selected module: its own top-level nodes, then one section per
// augment it makes into another module. A selector is a module name
// or a source name with or without its .yang suffix; no selectors
// means every module, in name order. Submodules are parsed for their
// parents and never printed on their own.
func Render(w io.Writer, sources []Source, models []string) error {
	ms := yang.NewModules()
	for _, s := range sources {
		if err := ms.Parse(s.Text, s.Name); err != nil {
			return fmt.Errorf("parse %s: %w", s.Name, err)
		}
	}
	if errs := ms.Process(); len(errs) > 0 {
		return errors.Join(errs...)
	}
	// goyang indexes a module under its name and under name@revision;
	// the file name is recovered from the module statement's location.
	byName := map[string]*yang.Entry{}
	selector := map[string]string{}
	for _, m := range ms.Modules {
		if _, seen := byName[m.Name]; seen {
			continue
		}
		// Process already walked every module and returned its errors,
		// so the entry is the one it made: GetModule would run Process
		// again for every module asked (internal/cp/config Load).
		byName[m.Name] = yang.ToEntry(m)
		selector[m.Name] = m.Name
		selector[strings.TrimSuffix(fileOf(m), ".yang")] = m.Name
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	// Augments are merged into their targets at process time and the
	// augmenting module forgets them, so each module's augment
	// sections are found on the targets across every module loaded.
	augments := map[string][]*section{}
	for _, name := range names {
		collectAugments(byName[name], augments)
	}
	if len(models) > 0 {
		all := strings.Join(names, ", ")
		names = names[:0]
		for _, sel := range models {
			name, ok := selector[strings.TrimSuffix(sel, ".yang")]
			if !ok {
				return fmt.Errorf("no module %q; loaded: %s", sel, all)
			}
			names = append(names, name)
		}
	}
	for i, name := range names {
		if i > 0 {
			fmt.Fprintln(w)
		}
		r := renderer{w: w, module: name}
		fmt.Fprintf(w, "module: %s\n", name)
		r.children(byName[name], nil, "  ")
		secs := augments[name]
		sort.SliceStable(secs, func(i, j int) bool { return line(secs[i].aug.Node) < line(secs[j].aug.Node) })
		for _, s := range secs {
			fmt.Fprintf(w, "\n  augment %s:\n", s.aug.Name)
			r.children(s.target, s.aug, "    ")
		}
	}
	return nil
}

// fileOf is the name the module's text was parsed under; goyang
// reports a location as file:line:column.
func fileOf(m *yang.Module) string {
	loc := m.Statement().Location()
	loc = loc[:strings.LastIndex(loc, ":")]
	return loc[:strings.LastIndex(loc, ":")]
}

// line is the statement's line in its file, the order augments of one
// module print in.
func line(n yang.Node) int {
	loc := n.Statement().Location()
	loc = loc[:strings.LastIndex(loc, ":")]
	v, _ := strconv.Atoi(loc[strings.LastIndex(loc, ":")+1:])
	return v
}

// section is one augment statement as applied: the target entry it
// was merged into and the augment entry naming the nodes it added.
type section struct {
	target *yang.Entry
	aug    *yang.Entry
}

func collectAugments(e *yang.Entry, into map[string][]*section) {
	for _, a := range e.Augmented {
		from := yang.RootNode(a.Node).Name
		into[from] = append(into[from], &section{target: e, aug: a})
	}
	for _, c := range e.Dir {
		collectAugments(c, into)
	}
}

type renderer struct {
	w      io.Writer
	module string
}

// children prints the data nodes of a directory entry, each followed
// by its own subtree, with the RFC 8340 connectors. With only set, it
// prints just the nodes that augment added (an augment section).
func (r *renderer) children(dir, only *yang.Entry, indent string) {
	kids := kids(dir, only)
	width := 0
	for _, c := range kids {
		if n := len(r.label(c)); n > width {
			width = n
		}
	}
	for i, c := range kids {
		label := r.label(c)
		line := indent + "+--" + r.flags(c) + label
		if t := r.typeOf(c); t != "" {
			line += strings.Repeat(" ", width-len(label)) + "   " + t
		}
		fmt.Fprintln(r.w, line)
		if c.Dir != nil || c.RPC != nil {
			next := indent + "|  "
			if i == len(kids)-1 {
				next = indent + "   "
			}
			r.children(c, nil, next)
		}
	}
}

// Children is the entry's children in the order the tree diagram
// prints them, the module author's source order: the order the CLI
// renders a node's leaves and a table's columns in (see
// context/design/operational-state.md "The CLI").
func Children(e *yang.Entry) []*yang.Entry { return kids(e, nil) }

// kids is the entry's children in print order: an rpc's input then
// output (goyang keeps them beside the Dir map, not in it), otherwise
// the Dir entries in the order the statements declare them, with the
// ones no statement of the entry's own names (nodes an included
// submodule declares) last, by name. With only set, just the nodes
// that augment added.
func kids(dir, only *yang.Entry) []*yang.Entry {
	if dir.RPC != nil {
		var kids []*yang.Entry
		for _, io := range []*yang.Entry{dir.RPC.Input, dir.RPC.Output} {
			if io != nil {
				kids = append(kids, io)
			}
		}
		return kids
	}
	names := order(dir.Node)
	// goyang appends the augments it applied in its own map order, so
	// nodes several modules augment into one container printed in a
	// different order per run; by module name, then source line, is
	// stable.
	augs := slices.Clone(dir.Augmented)
	sort.SliceStable(augs, func(i, j int) bool {
		mi, mj := yang.RootNode(augs[i].Node).Name, yang.RootNode(augs[j].Node).Name
		if mi != mj {
			return mi < mj
		}
		return line(augs[i].Node) < line(augs[j].Node)
	})
	for _, a := range augs {
		names = append(names, order(a.Node)...)
	}
	var rest []string
	for name := range dir.Dir {
		if !slices.Contains(names, name) {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	var kids []*yang.Entry
	seen := map[string]bool{}
	for _, name := range append(names, rest...) {
		c := dir.Dir[name]
		if c == nil || seen[name] || (only != nil && only.Dir[name] == nil) {
			continue
		}
		seen[name] = true
		kids = append(kids, c)
	}
	return kids
}

// order is the data node names a statement declares, in source order,
// with each uses expanded in place to the names its grouping declares.
// This is the order the module's author chose and the order pyang
// prints; goyang keeps children in a map and loses it.
func order(n yang.Node) []string {
	var names []string
	for _, s := range n.Statement().SubStatements() {
		switch s.Keyword {
		case "container", "leaf", "leaf-list", "list", "choice", "case",
			"anydata", "anyxml", "notification", "action", "rpc":
			names = append(names, s.Argument)
		case "uses":
			if g := yang.FindGrouping(n, s.Argument, map[string]bool{}); g != nil {
				names = append(names, order(g)...)
			}
		}
	}
	return names
}

// flags is the node class and access column: rw or ro for data,
// -x for an rpc or action, -n for a notification, -w for an rpc
// input, and none for a case.
func (r *renderer) flags(e *yang.Entry) string {
	switch {
	case e.IsCase():
		return ":"
	case e.RPC != nil:
		return "-x "
	case e.Node.Kind() == "notification":
		return "-n "
	case e.Name == "input" && e.Parent != nil && e.Parent.RPC != nil:
		return "-w "
	case configOf(e):
		return "rw "
	}
	return "ro "
}

// configOf is the effective config statement: false once any ancestor
// says so (RFC 7950 7.21.1), and false under an rpc output or a
// notification, which hold no configuration.
func configOf(e *yang.Entry) bool {
	for ; e != nil; e = e.Parent {
		if e.Config == yang.TSFalse || e.Node.Kind() == "notification" || (e.Name == "output" && e.Parent != nil && e.Parent.RPC != nil) {
			return false
		}
	}
	return true
}

// label is the node name with its RFC 8340 decorations: a foreign
// module's prefix when the node was augmented in, ? for an optional
// leaf or choice, ! for a presence container, * and the keys for a
// list, * for a leaf-list, parentheses for a choice or case.
func (r *renderer) label(e *yang.Entry) string {
	name := e.Name
	if p := r.foreignPrefix(e); p != "" {
		name = p + ":" + name
	}
	switch {
	case e.IsChoice():
		name = "(" + name + ")"
		if e.Mandatory != yang.TSTrue {
			name += "?"
		}
	case e.IsCase():
		name = "(" + name + ")"
	case e.IsList():
		name += "* [" + e.Key + "]"
	case e.IsLeafList():
		name += "*"
	case e.IsLeaf():
		if e.Mandatory != yang.TSTrue && !isKey(e) {
			name += "?"
		}
	case e.IsContainer():
		if c, ok := e.Node.(*yang.Container); ok && c.Presence != nil {
			name += "!"
		}
	}
	return name
}

// foreignPrefix is the prefix of the module that augmented e into its
// parent, empty when e belongs to the module being printed. The parent
// records the augments merged into it by name (goyang merges copies,
// so the entries are not the same pointers), which is exact where the
// statement's own module would not be: a uses of a foreign grouping
// instantiates here and prints without a prefix.
func (r *renderer) foreignPrefix(e *yang.Entry) string {
	for _, a := range e.Parent.Augmented {
		if a.Dir[e.Name] == nil {
			continue
		}
		if m := yang.RootNode(a.Node); m.Name != r.module {
			return m.Prefix.Name
		}
	}
	return ""
}

func isKey(e *yang.Entry) bool {
	if e.Parent == nil || !e.Parent.IsList() {
		return false
	}
	for _, k := range strings.Fields(e.Parent.Key) {
		if k == e.Name {
			return true
		}
	}
	return false
}

// typeOf is the type column: the leafref target for a leafref, else
// the type as the module wrote it (with its prefix, which goyang's
// resolved type drops).
func (r *renderer) typeOf(e *yang.Entry) string {
	if e.Type == nil {
		return ""
	}
	if e.Type.Kind == yang.Yleafref {
		return "-> " + e.Type.Path
	}
	// goyang builds a leaf-list's entry from its statement cast to a
	// Leaf, so one assertion covers both.
	return e.Node.(*yang.Leaf).Type.Name
}
