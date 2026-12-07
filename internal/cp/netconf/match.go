// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"strings"
)

// node is one element of an event record the server builds (rfc6470's
// events, rfc8639's subscription state notifications, the YANG-push
// records): its name and namespace, raw extra attributes, text and
// children. It is what a stream filter is matched against and what is
// rendered into the notification element.
type node struct {
	name  string
	ns    string
	attrs string // raw, already escaped: xmlns:p="..." declarations
	text  string
	kids  []*node
}

func elt(ns, name string, kids ...*node) *node { return &node{name: name, ns: ns, kids: kids} }

func leaf(ns, name, text string) *node { return &node{name: name, ns: ns, text: text} }

func (n *node) add(kids ...*node) *node {
	n.kids = append(n.kids, kids...)
	return n
}

// write renders the element, declaring its namespace where it differs
// from the enclosing one (rfc7950 7.16.2: a top-level notification's
// element is in its module's namespace).
func (n *node) write(b *bytes.Buffer, parentNS string) {
	b.WriteString("<" + n.name)
	if n.ns != parentNS {
		b.WriteString(` xmlns="` + n.ns + `"`)
	}
	b.WriteString(n.attrs)
	if n.text == "" && len(n.kids) == 0 {
		b.WriteString("/>")
		return
	}
	b.WriteString(">")
	if n.text != "" {
		// Character content needs &, < and > escaped and nothing else;
		// an instance-identifier's quotes stay readable.
		b.WriteString(strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(n.text))
	}
	for _, k := range n.kids {
		k.write(b, n.ns)
	}
	b.WriteString("</" + n.name + ">")
}

func (n *node) String() string {
	var b bytes.Buffer
	n.write(&b, "")
	return b.String()
}

// matches applies a subtree filter (rfc6241 6) to an event record as a
// boolean (rfc5277 3.6, rfc8639 2.2: a non-empty node set is a match,
// nothing is stripped). fns are the filter's top-level nodes, applied
// to the record's element as the siblings of one level: namespace
// selection with the empty namespace as the wildcard (6.2.1),
// containment nodes recursing (6.2.3), selection nodes present or not
// (6.2.4), content match nodes compared by trimmed text and all
// required (6.2.5); attribute match expressions select nothing (6.2.2:
// no record element carries attributes). Sibling filter nodes that
// name the same element are alternatives (6.4.x).
func matches(fns []*elem, rec *node) bool {
	return matchLevel(fns, []*node{rec})
}

// matchLevel evaluates one sibling set of filter nodes against the
// elements of one level (the record itself at the top, an element's
// children below).
func matchLevel(fns []*elem, level []*node) bool {
	var content, others []*elem
	for _, fn := range fns {
		if fn.attrs != nil && hasNonNamespaceAttr(fn) {
			// 6.2.2: an attribute the element does not carry selects
			// nothing, and record elements carry none.
			continue
		}
		if strings.TrimSpace(fn.text) != "" {
			content = append(content, fn)
		} else {
			others = append(others, fn)
		}
	}
	// 6.2.5: every content match node must match an element of the
	// level, else the sibling set selects nothing.
	for _, fn := range content {
		found := false
		for _, n := range level {
			if sameName(fn, n) && len(n.kids) == 0 && n.text == strings.TrimSpace(fn.text) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if len(others) == 0 {
		return len(content) > 0
	}
	for _, fn := range others {
		for _, n := range level {
			if !sameName(fn, n) {
				continue
			}
			if len(fn.children) == 0 {
				// 6.2.4: a selection node matches the element's presence.
				return true
			}
			// 6.2.3: a containment node matches when its children
			// select something in this element.
			if matchLevel(fn.children, n.kids) {
				return true
			}
		}
	}
	return false
}

func sameName(fn *elem, n *node) bool {
	return fn.name.Local == n.name && (fn.name.Space == "" || fn.name.Space == n.ns)
}

func hasNonNamespaceAttr(fn *elem) bool {
	for _, a := range fn.attrs {
		if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
			continue
		}
		return true
	}
	return false
}
