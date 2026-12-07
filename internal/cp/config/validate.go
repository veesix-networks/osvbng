// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// Validate checks the tree against the schema rules a valid
// configuration data tree must satisfy (RFC 7950 8.1, CFG-37, CFG-38)
// beyond the per-value checks done on the way in: mandatory nodes,
// min and max elements, one case per choice, unique, and leafref
// instances. Type restrictions, keys and feature pruning were applied
// at set time; must and when do not exist in osvbng modules. Errors are
// joined so a commit reports every problem at once.
func (t *Tree) Validate() error {
	var errs []error
	t.validateChildren(t.root, nil, Path{}, &errs)
	return errors.Join(errs...)
}

func (t *Tree) validateChildren(n *Node, e *yang.Entry, at Path, errs *[]error) {
	kids := t.s.Children(e)
	// One case per choice (RFC 7950 7.9, 8.1): group present children
	// by the choice their nearest case belongs to.
	chosen := map[*yang.Entry]*yang.Entry{}
	for name := range n.children {
		child := kids[name]
		if child == nil { // covskip: a tree only holds nodes its schema has
			continue
		}
		cs := t.s.caseOf[child]
		if cs == nil {
			continue
		}
		choice := cs.Parent
		if prev, ok := chosen[choice]; ok && prev != cs {
			*errs = append(*errs, fmt.Errorf("%s: cases %s and %s of choice %s both present", at, prev.Name, cs.Name, choice.Name))
		}
		chosen[choice] = cs
	}
	if e != nil {
		for _, c := range e.Dir {
			if c.IsChoice() && c.Mandatory == yang.TSTrue && chosen[c] == nil {
				*errs = append(*errs, fmt.Errorf("%s: mandatory choice %s has no case", at, c.Name))
			}
		}
	}
	for name, child := range kids {
		if !t.s.IsConfig(child) {
			continue
		}
		cn := n.children[name]
		childPath := append(append(Path(nil), at...), Elem{Name: name})
		if cn == nil {
			t.validateAbsent(child, childPath, chosen, errs)
			continue
		}
		switch {
		case child.IsLeaf():
			t.validateLeafrefs(cn, child, childPath, errs)
		case child.IsLeafList():
			t.validateCount(len(cn.values), child, childPath, errs)
			t.validateLeafrefs(cn, child, childPath, errs)
		case child.IsList():
			t.validateCount(len(cn.entries), child, childPath, errs)
			t.validateUnique(cn, child, childPath, errs)
			for _, en := range cn.Entries() {
				t.validateChildren(en, child, append(append(Path(nil), at...), Elem{Name: name, Keys: entryKeys(en)}), errs)
			}
		default:
			t.validateChildren(cn, child, childPath, errs)
		}
	}
}

// validateAbsent applies the rules an absent node can break: a
// mandatory leaf or choice, a list or leaf-list with min-elements, or
// a non-presence container that holds such a node (RFC 7950 7.5.1:
// such a container is implicitly mandatory). A node under a choice is
// only required when its case is the one chosen.
func (t *Tree) validateAbsent(child *yang.Entry, at Path, chosen map[*yang.Entry]*yang.Entry, errs *[]error) {
	if cs := t.s.caseOf[child]; cs != nil {
		if chosen[cs.Parent] != cs {
			return
		}
	}
	switch {
	case child.IsLeaf() && child.Mandatory == yang.TSTrue:
		*errs = append(*errs, fmt.Errorf("%s: mandatory leaf missing", at))
	case (child.IsList() || child.IsLeafList()) && child.ListAttr != nil && child.ListAttr.MinElements > 0:
		*errs = append(*errs, fmt.Errorf("%s: needs at least %d entries, has 0", at, child.ListAttr.MinElements))
	case child.IsContainer() && len(child.Extra["presence"]) == 0 && t.containsRequired(child):
		*errs = append(*errs, fmt.Errorf("%s: missing, and it holds a mandatory node", at))
	}
}

// containsRequired reports whether a non-presence container holds a
// mandatory node that is not under a choice (a choice's cases are
// optional until one is chosen, unless the choice is mandatory).
func (t *Tree) containsRequired(e *yang.Entry) bool {
	for _, c := range e.Dir {
		switch {
		case c.IsChoice():
			if c.Mandatory == yang.TSTrue {
				return true
			}
		case c.IsLeaf():
			if c.Mandatory == yang.TSTrue {
				return true
			}
		case c.IsList() || c.IsLeafList():
			if c.ListAttr != nil && c.ListAttr.MinElements > 0 {
				return true
			}
		case c.IsContainer():
			if len(c.Extra["presence"]) == 0 && t.containsRequired(c) {
				return true
			}
		}
	}
	return false
}

func (t *Tree) validateCount(n int, e *yang.Entry, at Path, errs *[]error) {
	if e.ListAttr == nil { // covskip: goyang attaches ListAttr to every list and leaf-list
		return
	}
	if uint64(n) < e.ListAttr.MinElements {
		*errs = append(*errs, fmt.Errorf("%s: needs at least %d entries, has %d", at, e.ListAttr.MinElements, n))
	}
	if e.ListAttr.MaxElements > 0 && uint64(n) > e.ListAttr.MaxElements {
		*errs = append(*errs, fmt.Errorf("%s: allows at most %d entries, has %d", at, e.ListAttr.MaxElements, n))
	}
}

// validateUnique applies each unique statement (RFC 7950 7.8.3): the
// tuple of the named descendant leaves must differ between entries;
// an entry missing any of them does not participate.
func (t *Tree) validateUnique(list *Node, e *yang.Entry, at Path, errs *[]error) {
	for _, raw := range e.Extra["unique"] {
		v, ok := raw.(*yang.Value)
		if !ok { // covskip: goyang stores unique as a Value
			continue
		}
		descendants := strings.Fields(v.Name)
		seen := map[string]string{}
		for ks, en := range list.entries {
			var parts []string
			complete := true
			for _, d := range descendants {
				leaf := descend(en, d)
				if leaf == nil {
					complete = false
					break
				}
				parts = append(parts, leaf.lex)
			}
			if !complete {
				continue
			}
			tuple := strings.Join(parts, "\x00")
			if other, dup := seen[tuple]; dup {
				*errs = append(*errs, fmt.Errorf("%s: entries %s and %s share unique %q",
					at, keyText(e, other), keyText(e, ks), v.Name))
				continue
			}
			seen[tuple] = ks
		}
	}
}

func keyText(list *yang.Entry, ks string) string {
	keys := strings.Fields(list.Key)
	vals := strings.Split(ks, "\x00")
	parts := make([]string, 0, len(keys))
	for i, k := range keys {
		if i < len(vals) {
			parts = append(parts, k+"="+vals[i])
		}
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func descend(n *Node, rel string) *Node {
	cur := n
	for _, seg := range strings.Split(rel, "/") {
		if cur == nil || cur.children == nil {
			return nil
		}
		cur = cur.children[simpleName(seg)]
	}
	if cur == nil || cur.entry == nil || !cur.entry.IsLeaf() {
		return nil
	}
	return cur
}

// validateLeafrefs checks referential integrity (RFC 7950 9.9.3): a
// leafref value must equal the value of an existing instance of the
// target leaf, unless require-instance false.
func (t *Tree) validateLeafrefs(n *Node, e *yang.Entry, at Path, errs *[]error) {
	if e.Type.Kind != yang.Yleafref || e.Type.OptionalInstance {
		return
	}
	targets := t.leafrefInstances(n, e.Type.Path)
	check := func(v string) {
		if !targets[v] {
			*errs = append(*errs, fmt.Errorf("%s: %q refers to no existing %s", at, v, e.Type.Path))
		}
	}
	if e.IsLeaf() {
		check(n.lex)
		return
	}
	for _, v := range n.values {
		check(v)
	}
}

// leafrefInstances collects the values of every instance the leafref
// path can reach from the referring node: ".." climbs data parents, a
// list step without predicates fans out over all entries.
func (t *Tree) leafrefInstances(from *Node, path string) map[string]bool {
	path = strings.TrimSpace(path)
	// Context node is the referring leaf (RFC 7950 9.9.2); the first
	// ".." climbs to its entry or container.
	cur := []*Node{from}
	if strings.HasPrefix(path, "/") {
		cur = []*Node{t.root}
	}
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		var next []*Node
		for _, c := range cur {
			if c == nil { // covskip: the schema refuses a leafref that climbs above the root, the only way to a nil step
				continue
			}
			if seg == ".." {
				next = append(next, dataParentNode(c))
				continue
			}
			ch := c.children[simpleName(seg)]
			if ch == nil {
				continue
			}
			if ch.entries != nil {
				for _, en := range ch.entries {
					next = append(next, en)
				}
			} else {
				next = append(next, ch)
			}
		}
		cur = next
	}
	out := map[string]bool{}
	for _, c := range cur {
		if c == nil || c.entry == nil { // covskip: the schema requires a leafref to end on a leaf, never the root or above
			continue
		}
		if c.entry.IsLeaf() {
			out[c.lex] = true
		}
		for _, v := range c.values {
			out[v] = true
		}
	}
	return out
}

// dataParentNode is the enclosing container or list entry; a list
// entry's parent is the list node, which is skipped because a leafref
// ".." from inside an entry refers to the entry's container in YANG
// terms (the list node has no instance of its own).
func dataParentNode(n *Node) *Node {
	if n == nil {
		return nil
	}
	p := n.parent
	if p != nil && p.entries != nil {
		p = p.parent
	}
	return p
}
