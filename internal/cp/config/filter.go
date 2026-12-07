// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"encoding/xml"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// Subtree filtering (rfc6241 section 6; ledger NC-38), the mandatory
// filter of get and get-config. A filter is a set of element subtrees;
// at each level the sibling set is one of containment nodes (children),
// selection nodes (empty) and content match nodes (text), processed by
// 6.2.5's rules: every content match node must match or the sibling
// set selects nothing; then each content match node is included, each
// containment node is processed further, each selection node is
// included whole, and with neither selection nor containment nodes the
// whole level is returned. An element without a namespace matches the
// node of that name in any module (6.2.1, the wildcard; top-level names
// are unique by the loader's rule, so it is unambiguous). YANG data
// carries no attributes, so an attribute match expression (6.2.2) on
// anything but a namespace declaration matches nothing. The output
// holds every selected node with its ancestors and every list entry's
// keys (6.3; 6.2.5's MAY on the instance identifier components, taken).

// Filter is a parsed subtree filter.
type Filter struct {
	nodes []*filterNode
}

type filterNode struct {
	name     string
	ns       string // "" is the wildcard
	text     string // a content match node's text, trimmed
	children []*filterNode
	attr     bool // an attribute match expression, which matches nothing here
}

// ParseFilter reads the content of a filter element, zero or more
// element subtrees, from the tokens a frontend read out of its message
// (as DecodeXML). An element with both text and child elements is
// refused (6.2.5: a content match node MUST NOT contain nested
// elements); a DTD is refused.
func ParseFilter(toks []xml.Token) (*Filter, error) {
	return parseFilter(&tokenSlice{toks: toks})
}

func parseFilter(dec *tokenSlice) (*Filter, error) {
	f := &Filter{}
	type frame struct {
		n    *filterNode
		text strings.Builder
	}
	var stack []*frame
	for {
		tok, ok := dec.next()
		if !ok {
			break
		}
		switch tk := tok.(type) {
		case xml.Directive:
			return nil, &XMLError{Kind: XMLMalformed, Msg: "document type declarations are not allowed (rfc6241 3.2)"}
		case xml.StartElement:
			n := &filterNode{name: tk.Name.Local, ns: tk.Name.Space}
			for _, a := range tk.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					continue
				}
				n.attr = true
			}
			if len(stack) == 0 {
				f.nodes = append(f.nodes, n)
			} else {
				p := stack[len(stack)-1].n
				p.children = append(p.children, n)
			}
			stack = append(stack, &frame{n: n})
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(tk)
			}
		case xml.EndElement:
			fr := stack[len(stack)-1]
			fr.n.text = strings.TrimSpace(fr.text.String())
			if fr.n.text != "" && len(fr.n.children) > 0 {
				return nil, &XMLError{Kind: XMLBadElement, At: fr.n.name, Msg: "a content match node must not contain elements (rfc6241 6.2.5)"}
			}
			stack = stack[:len(stack)-1]
		}
	}
	return f, nil
}

// Empty reports a filter with no element at all, which selects nothing
// (6.4.2).
func (f *Filter) Empty() bool { return len(f.nodes) == 0 }

// Roots are the names of the filter's top-level nodes, each once, in
// order: the top-level data nodes a selection reaches, which is what a
// datastore subscription assembles and watches (rfc8641 3.6).
func (f *Filter) Roots() []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range f.nodes {
		if !seen[n.name] {
			seen[n.name] = true
			out = append(out, n.name)
		}
	}
	return out
}

// Filter returns a new tree holding what f selects from t.
func (t *Tree) Filter(f *Filter) *Tree {
	dst := NewTree(t.s)
	t.filterSet(dst, t.root, nil, f.nodes, Path{})
	return dst
}

// resolved is a filter node matched to a schema child of the level.
type resolved struct {
	fn    *filterNode
	child *yang.Entry
}

// filterSet applies one sibling set of filter nodes to n, a container,
// a list entry or the root, writing what it selects into dst; it
// reports whether anything at or below this level was selected.
func (t *Tree) filterSet(dst *Tree, n *Node, e *yang.Entry, fns []*filterNode, at Path) bool {
	kids := t.s.Children(e)
	var content, selection, containment []resolved
	for _, fn := range fns {
		child := kids[fn.name]
		if child == nil || fn.attr {
			continue
		}
		if fn.ns != "" && fn.ns != t.s.nsOf[t.s.moduleOf(child)] {
			continue
		}
		r := resolved{fn: fn, child: child}
		switch {
		case fn.text != "":
			if !(child.IsLeaf() || child.IsLeafList()) {
				// 6.2.5: content match is on a leaf's content; text on
				// a container matches nothing.
				return false
			}
			content = append(content, r)
		case len(fn.children) > 0:
			if child.IsLeaf() || child.IsLeafList() {
				// A leaf with nested elements names nothing in the
				// model (6.2.5); the node selects nothing.
				continue
			}
			containment = append(containment, r)
		default:
			selection = append(selection, r)
		}
	}
	// 6.2.5: every content match node must be true, else the sibling
	// set selects nothing.
	for _, r := range content {
		if !t.contentMatches(n, r) {
			return false
		}
	}
	if len(selection) == 0 && len(containment) == 0 {
		if len(content) == 0 {
			// An empty sibling set (an empty filter, or a containment
			// node whose children all named nothing) selects nothing.
			return false
		}
		// Only content match nodes, all true: the whole level.
		dst.Graft(at, t) //nolint:errcheck // at is a path of t and resolves
		return true
	}
	selected := false
	for _, r := range content {
		dst.Graft(append(append(Path(nil), at...), Elem{Name: r.child.Name}), t) //nolint:errcheck // as above
		selected = true
	}
	for _, r := range selection {
		cn := n.children[r.child.Name]
		if cn == nil {
			continue
		}
		dst.Graft(append(append(Path(nil), at...), Elem{Name: r.child.Name}), t) //nolint:errcheck // as above
		selected = true
	}
	for _, r := range containment {
		cn := n.children[r.child.Name]
		if cn == nil {
			continue
		}
		childPath := append(append(Path(nil), at...), Elem{Name: r.child.Name})
		if r.child.IsList() {
			for _, en := range cn.Entries() {
				ep := append(append(Path(nil), at...), Elem{Name: r.child.Name, Keys: entryKeys(en)})
				if t.filterSet(dst, en, r.child, r.fn.children, ep) {
					selected = true
				}
			}
			continue
		}
		if t.filterSet(dst, cn, r.child, r.fn.children, childPath) {
			selected = true
		}
	}
	return selected
}

// contentMatches compares a content match node's text, canonicalized
// by the leaf's type, with the leaf's value (any value, for a
// leaf-list); an absent leaf or a text the type refuses is false.
func (t *Tree) contentMatches(n *Node, r resolved) bool {
	cn := n.children[r.child.Name]
	if cn == nil {
		return false
	}
	lex, _, err := t.s.parseLexical(r.child, r.fn.text)
	if err != nil {
		return false
	}
	if r.child.IsLeaf() {
		return cn.lex == lex
	}
	for _, v := range cn.values {
		if v == lex {
			return true
		}
	}
	return false
}
