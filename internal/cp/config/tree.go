// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// Path addresses a data node: element names (simple or module
// qualified) with list keys in canonical lexical form. It is the
// in-memory form of a gNMI path and of the CLI's path syntax.
type Path []Elem

type Elem struct {
	Name string
	Keys map[string]string
}

func (p Path) String() string {
	if len(p) == 0 {
		return "/"
	}
	var b strings.Builder
	for _, el := range p {
		b.WriteByte('/')
		b.WriteString(el.Name)
		names := make([]string, 0, len(el.Keys))
		for k := range el.Keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(&b, "[%s=%s]", k, keyEscaper.Replace(el.Keys[k]))
		}
	}
	return b.String()
}

// HasPrefix reports whether prefix covers p: every element of prefix
// matches p's by simple name, and every key prefix names matches; a
// prefix element with no keys covers every entry. Module qualifiers
// on either side are ignored, as Resolve accepts them.
func (p Path) HasPrefix(prefix Path) bool {
	if len(prefix) > len(p) {
		return false
	}
	for i, el := range prefix {
		if simpleName(p[i].Name) != simpleName(el.Name) {
			return false
		}
		for k, v := range el.Keys {
			if p[i].Keys[k] != v {
				return false
			}
		}
	}
	return true
}

// ParsePath reads the string form: /name[key=value]/name, as gNMI
// writes a path (openconfig/reference rpc/gnmi/gnmi-path-strings.md).
// A key's value runs to its closing bracket and may hold a "/" or a
// "[" as it is ("/interfaces/interface[name=Ethernet1/2/3]/state" is
// the document's own example); "Only ] and \ characters must be
// escaped", each by a backslash before it. The elements were split on
// every "/" before the brackets were read, so a value with a "/" in
// it, a prefix, could not be written at all. A backslash before any
// other character is kept as written: a value that held one before
// escaping was read still means what it did.
//
// One entry of a leaf-list is named as YANG names it in an
// instance-identifier, the predicate on "." (rfc7950 section 9.13.4,
// "/ex:system/ex:services/ex:ssh/ex:cipher[.='blowfish-cbc']"; the
// ABNF's leaf-list-predicate-expr in section 14), in the bracket form
// above and so without the quotes: /a/b[.=value].
//
// MustParsePath is ParsePath for package-level paths a component owns;
// a typo fails at init, where a test catches it, not at commit.
func MustParsePath(s string) Path {
	p, err := ParsePath(s)
	if err != nil {
		panic(err)
	}
	return p
}

func ParsePath(s string) (Path, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "/" {
		return Path{}, nil
	}
	if !strings.HasPrefix(s, "/") {
		return nil, fmt.Errorf("path %q must start with /", s)
	}
	var p Path
	i := 1
	for i <= len(s) {
		// The name runs to the next "/" or "[".
		start := i
		for i < len(s) && s[i] != '/' && s[i] != '[' {
			i++
		}
		if i == start {
			return nil, fmt.Errorf("path %q has an empty element", s)
		}
		el := Elem{Name: s[start:i]}
		for i < len(s) && s[i] == '[' {
			keyStart := i + 1
			eq := strings.IndexByte(s[keyStart:], '=')
			if end := strings.IndexByte(s[keyStart:], ']'); end >= 0 && (eq < 0 || end < eq) {
				return nil, fmt.Errorf("path %q: bad key %q", s, s[keyStart:keyStart+end])
			}
			if eq <= 0 {
				return nil, fmt.Errorf("path %q: unterminated key in %q", s, s[start:])
			}
			k := s[keyStart : keyStart+eq]
			var v strings.Builder
			j := keyStart + eq + 1
			closed := false
			for j < len(s) {
				c := s[j]
				if c == '\\' && j+1 < len(s) && (s[j+1] == ']' || s[j+1] == '\\') {
					v.WriteByte(s[j+1])
					j += 2
					continue
				}
				if c == ']' {
					closed = true
					break
				}
				v.WriteByte(c)
				j++
			}
			if !closed {
				return nil, fmt.Errorf("path %q: unterminated key in %q", s, s[start:])
			}
			if el.Keys == nil {
				el.Keys = map[string]string{}
			}
			el.Keys[k] = v.String()
			i = j + 1
		}
		p = append(p, el)
		if i == len(s) {
			break
		}
		if s[i] != '/' {
			return nil, fmt.Errorf("path %q: %q after a key", s, s[i:])
		}
		i++
		if i == len(s) {
			return nil, fmt.Errorf("path %q has an empty element", s)
		}
	}
	return p, nil
}

// keyEscaper writes a key's value as ParsePath reads it.
var keyEscaper = strings.NewReplacer(`\`, `\\`, `]`, `\]`)

// Node is one instance in the data tree. Exactly one of children,
// entries, the leaf value or the leaf-list values is in use, by the
// schema node's kind.
type Node struct {
	entry    *yang.Entry
	parent   *Node
	name     string // simple name, or the key string for a list entry
	children map[string]*Node
	entries  map[string]*Node
	lex      string
	member   int // union member the leaf value was parsed as
	values   []string
	// The order a list's entries were created in, for a list that is
	// ordered-by user (RFC 7950 7.8.7: the order is the operator's,
	// a RADIUS group's failover order): seq on the list counts up,
	// each entry keeps the value it was born with.
	seq uint64
}

// Entry is the schema node this instance belongs to.
func (n *Node) Entry() *yang.Entry { return n.entry }

// Lexical is the canonical value of a leaf.
func (n *Node) Lexical() string { return n.lex }

// Values are the canonical values of a leaf-list.
func (n *Node) Values() []string { return append([]string(nil), n.values...) }

// Child returns a container's or list entry's child by simple name.
func (n *Node) Child(name string) *Node { return n.children[name] }

// Entries returns a list's entries sorted by key string, or in the
// order they were created for a list that is ordered-by user.
func (n *Node) Entries() []*Node {
	out := make([]*Node, 0, len(n.entries))
	for _, en := range n.entries {
		out = append(out, en)
	}
	if n.entry != nil && n.entry.ListAttr != nil && n.entry.ListAttr.OrderedByUser {
		sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	} else {
		sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	}
	return out
}

// Leaves calls fn for every leaf and leaf-list instance under p, in
// path order; a leaf path visits itself. Frontends that report values
// per leaf (gNMI updates, CFG-32) walk with it.
func (t *Tree) Leaves(p Path, fn func(Path, *Node)) error {
	n, err := t.Get(p)
	if err != nil {
		return err
	}
	walkLeaves(n, fn)
	return nil
}

func walkLeaves(n *Node, fn func(Path, *Node)) {
	e := n.entry
	switch {
	case e != nil && (e.IsLeaf() || e.IsLeafList()):
		fn(n.Path(), n)
	case n.entries != nil:
		for _, en := range n.Entries() {
			walkLeaves(en, fn)
		}
	default:
		names := make([]string, 0, len(n.children))
		for name := range n.children {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			walkLeaves(n.children[name], fn)
		}
	}
}

// Path reconstructs the node's path.
func (n *Node) Path() Path {
	var p Path
	for x := n; x != nil && x.parent != nil; x = x.parent {
		if x.entry.IsList() && x.entries == nil {
			// A list entry: its keys come from its key leaves.
			keys := map[string]string{}
			for _, k := range strings.Fields(x.entry.Key) {
				if kl := x.children[k]; kl != nil {
					keys[k] = kl.lex
				}
			}
			p = append(Path{{Name: x.entry.Name, Keys: keys}}, p...)
			x = x.parent  // skip the list node itself
			if x == nil { // covskip: an entry always hangs off its list node
				break
			}
			continue
		}
		p = append(Path{{Name: x.name}}, p...)
	}
	return p
}

// Tree is a configuration data tree bound to a schema. The root holds
// the top-level nodes. Trees are values: Clone before mutating a
// shared one, which is how a candidate is opened from running.
type Tree struct {
	s    *Schema
	root *Node
	// stored is set while MergeStored reads a document written under
	// an earlier revision of a module.
	stored bool
}

func NewTree(s *Schema) *Tree {
	return &Tree{s: s, root: &Node{children: map[string]*Node{}}}
}

// Schema returns the schema the tree is bound to.
func (t *Tree) Schema() *Schema { return t.s }

// Root returns the root node, whose children are the top-level nodes.
func (t *Tree) Root() *Node { return t.root }

func (t *Tree) Clone() *Tree {
	return &Tree{s: t.s, root: cloneNode(t.root, nil)}
}

func cloneNode(n *Node, parent *Node) *Node {
	c := &Node{entry: n.entry, parent: parent, name: n.name, lex: n.lex, member: n.member}
	if n.values != nil {
		c.values = append([]string(nil), n.values...)
	}
	if n.children != nil {
		c.children = make(map[string]*Node, len(n.children))
		for k, v := range n.children {
			c.children[k] = cloneNode(v, c)
		}
	}
	if n.entries != nil {
		c.entries = make(map[string]*Node, len(n.entries))
		for k, v := range n.entries {
			c.entries[k] = cloneNode(v, c)
		}
	}
	c.seq = n.seq
	return c
}

// ErrNoNode is returned when a path names a schema node that has no
// instance in the tree.
var ErrNoNode = errors.New("no such node")

// Get returns the instance at p: a leaf, leaf-list, container, list
// entry, or the list itself when the last element carries no keys.
func (t *Tree) Get(p Path) (*Node, error) {
	if _, err := t.s.Resolve(p); err != nil {
		return nil, err
	}
	n, _, err := t.walk(p, false)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoNode, p)
	}
	return n, nil
}

// walk descends p. With create, missing containers, lists and list
// entries are created on the way (an update to a non-existent valid
// path MUST create it, CFG-18). It returns the node and its schema
// entry; nil node without error means absent.
func (t *Tree) walk(p Path, create bool) (*Node, *yang.Entry, error) {
	cur := t.root
	var se *yang.Entry
	for _, el := range p {
		child := t.s.Children(se)[simpleName(el.Name)]
		if child == nil { // covskip: every caller resolves the path against the schema first
			return nil, nil, fmt.Errorf("%w: %s", ErrNoSchemaNode, p)
		}
		se = child
		name := child.Name
		n := cur.children[name]
		if n == nil {
			if !create {
				return nil, se, nil
			}
			n = t.newNode(child, cur, name)
			cur.children[name] = n
		}
		if child.IsList() {
			if len(el.Keys) == 0 {
				cur = n
				continue
			}
			ks, err := t.keyString(child, el.Keys)
			if err != nil {
				return nil, nil, err
			}
			entry := n.entries[ks]
			if entry == nil {
				if !create {
					return nil, se, nil
				}
				n.seq++
				entry = &Node{entry: child, parent: n, name: ks, children: map[string]*Node{}, seq: n.seq}
				for k, v := range el.Keys {
					kl := child.Dir[k]
					lex, member, err := t.s.parseLexical(kl, v)
					if err != nil { // covskip: keyString parsed the same values a moment ago
						return nil, nil, err
					}
					entry.children[k] = &Node{entry: kl, parent: entry, name: k, lex: lex, member: member}
					// The OpenConfig key pattern (ADR 0030, YM-11): the
					// key leaf is a leafref to config/<key>, so the entry
					// is born with both, one value.
					if ck := ocKeyLeaf(child, k); ck != nil {
						cfg := entry.children["config"]
						if cfg == nil {
							cfg = t.newNode(child.Dir["config"], entry, "config")
							entry.children["config"] = cfg
						}
						cfg.children[k] = &Node{entry: ck, parent: cfg, name: k, lex: lex, member: member}
					}
				}
				n.entries[ks] = entry
			}
			n = entry
		}
		cur = n
	}
	return cur, se, nil
}

func (t *Tree) newNode(e *yang.Entry, parent *Node, name string) *Node {
	n := &Node{entry: e, parent: parent, name: name}
	switch {
	case e.IsList():
		n.entries = map[string]*Node{}
	case e.IsLeaf():
	case e.IsLeafList():
	default:
		n.children = map[string]*Node{}
	}
	return n
}

// keyString canonicalizes the key values of a list entry, in key
// order, so "01" and "1" name the same entry when the key is numeric.
func (t *Tree) keyString(list *yang.Entry, keys map[string]string) (string, error) {
	parts := make([]string, 0, len(keys))
	for _, k := range strings.Fields(list.Key) {
		v, ok := keys[k]
		if !ok { // covskip: Resolve refuses a path whose list element lacks a key
			return "", fmt.Errorf("list %s: key %s missing", list.Name, k)
		}
		kl := list.Dir[k]
		if kl == nil { // covskip: goyang refuses a list whose key names no leaf
			return "", fmt.Errorf("list %s: key %s is not a leaf", list.Name, k)
		}
		lex, _, err := t.s.parseLexical(kl, v)
		if err != nil {
			return "", err
		}
		parts = append(parts, lex)
	}
	return strings.Join(parts, "\x00"), nil
}

// SetLexical sets a leaf from a lexical value, creating the path.
func (t *Tree) SetLexical(p Path, lex string) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if !e.IsLeaf() {
		return fmt.Errorf("%s is not a leaf", p)
	}
	if !t.s.IsConfig(e) {
		return fmt.Errorf("%s is state, not configuration", p)
	}
	canon, member, err := t.s.parseLexical(e, lex)
	if err != nil {
		return err
	}
	if e.Parent != nil && e.Parent.IsList() && isKey(e) {
		return fmt.Errorf("%s: a list key is set by the entry's path, not as a leaf (CFG-22)", p)
	}
	parent, _, err := t.walk(p[:len(p)-1], true)
	if err != nil {
		return err
	}
	if _, mirror := isOCKeyMirror(e); mirror {
		if cur := parent.children[e.Name]; cur != nil && cur.lex != canon {
			return fmt.Errorf("%s: config key differs from the entry's path (YM-11)", p)
		}
	}
	parent.children[e.Name] = &Node{entry: e, parent: parent, name: e.Name, lex: canon, member: member}
	return nil
}

func isKey(e *yang.Entry) bool {
	for _, k := range strings.Fields(e.Parent.Key) {
		if k == e.Name {
			return true
		}
	}
	return false
}

// ocKeyLeaf returns the config/<key> leaf of a list whose key leaf
// is a leafref to it (the OpenConfig pattern), nil otherwise.
func ocKeyLeaf(list *yang.Entry, key string) *yang.Entry {
	kl := list.Dir[key]
	if kl == nil || kl.Type == nil || kl.Type.Kind != yang.Yleafref || strings.TrimSpace(kl.Type.Path) != "../config/"+key {
		return nil
	}
	cfg := list.Dir["config"]
	if cfg == nil { // covskip: the key leafref resolved to ../config/<key> at load, so config exists
		return nil
	}
	return cfg.Dir[key]
}

// isOCKeyMirror reports whether e is the config/<key> leaf mirroring
// its list entry's key, and returns the list.
func isOCKeyMirror(e *yang.Entry) (*yang.Entry, bool) {
	if e.Parent == nil || e.Parent.Name != "config" || e.Parent.Parent == nil || !e.Parent.Parent.IsList() {
		return nil, false
	}
	list := e.Parent.Parent
	return list, ocKeyLeaf(list, e.Name) == e
}

// MergeJSON applies a decoded JSON value at p with update semantics
// (CFG-21): only the members present change, nothing is deleted.
// A leaf path takes a bare value; a container or list entry takes an
// object; a list path takes an array of entries.
func (t *Tree) MergeJSON(p Path, v any, ietf bool) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if e != nil && !t.s.IsConfig(e) {
		return fmt.Errorf("%s is state, not configuration", p)
	}
	n, _, err := t.walk(p, true)
	if err != nil {
		return err
	}
	return t.mergeNode(n, e, v, ietf, p, false)
}

// MergeStored is MergeJSON at the root for a JSON_IETF document read
// back from where it was kept, a stored generation or a seed file,
// which may have been written under an earlier revision of a module.
// The two upgrades it applies: a bare value where the schema now has a
// leaf-list is a one-entry list (vbng #485: the subscriber profile's
// pool leaves became leaf-lists, ADR 0065 point 5; a leaf turned
// leaf-list is not a compatible revision, rfc7950 sec 11, so the
// stored form is read rather than refused and the CP starts on the
// configuration it had), and an identityref qualified by a module that
// no longer holds the identity is the one of that name under the
// leaf's base (vbng #554, ADR 0082; value.go). The next commit stores the tree in the
// current shape. A management frontend's write never comes here: gNMI,
// NETCONF and the CLI send what the schema says.
func (t *Tree) MergeStored(v any) error {
	t.stored = true
	defer func() { t.stored = false }()
	return t.MergeJSON(Path{}, v, true)
}

// setState sets a config false leaf from a lexical value, creating
// the path: the state side of SetLexical, reachable only through a
// View in an assembly (ADR 0044 point 1: nothing but a provider
// creates a state node, and the configuration verbs keep refusing
// them). The value goes through the same parser a Set does, so a
// provider cannot emit what the schema would refuse (OS-20).
func (t *Tree) setState(p Path, lex string) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if !e.IsLeaf() {
		return fmt.Errorf("%s is not a leaf", p)
	}
	if t.s.IsConfig(e) {
		return fmt.Errorf("%s is configuration, not state", p)
	}
	parent, _, err := t.walk(p[:len(p)-1], true)
	if err != nil {
		return err
	}
	canon, member, err := t.s.parseLexical(e, lex)
	if err != nil {
		return err
	}
	parent.children[e.Name] = &Node{entry: e, parent: parent, name: e.Name, lex: canon, member: member}
	return nil
}

// mergeState merges a JSON-shaped value at p with update semantics on
// the state side: config false leaves are set, the config true
// structure on the way (containers, lists and their keys) is created,
// and a config true leaf is refused. The View is its only caller.
func (t *Tree) mergeState(p Path, v any) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if e != nil && (e.IsLeaf() || e.IsLeafList()) {
		// A leaf is merged through its parent so a refused value
		// creates nothing (mergeObject attaches a leaf after it parsed).
		parent, _, err := t.walk(p[:len(p)-1], true)
		if err != nil {
			return err
		}
		pe, _ := t.s.Resolve(p[:len(p)-1])
		return t.mergeObject(parent, pe, map[string]any{e.Name: v}, false, p[:len(p)-1], true)
	}
	n, _, err := t.walk(p, true)
	if err != nil {
		return err
	}
	return t.mergeNode(n, e, v, false, p, true)
}

// ReplaceJSON applies replace semantics (CFG-19): the subtree at p is
// removed, then the value is merged, so members not supplied are gone
// and leaves with defaults fall back to them.
func (t *Tree) ReplaceJSON(p Path, v any, ietf bool) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if e != nil && e.IsList() && len(p) > 0 && len(p[len(p)-1].Keys) == 0 {
		// Replacing a collection removes the entries not supplied.
		if _, ok := v.([]any); !ok {
			return fmt.Errorf("%s: replacing a list takes an array", p)
		}
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 && e != nil && e.IsList() {
		return fmt.Errorf("%s: replacing a list entry with {} would delete its keys (CFG-20)", p)
	}
	if v == nil {
		return fmt.Errorf("%s: replace with null is not a delete (CFG-20)", p)
	}
	if err := t.Delete(p); err != nil {
		return err
	}
	return t.MergeJSON(p, v, ietf)
}

// mergeNode merges v into n. With state, the merge is a provider's
// (mergeState): config false nodes are written and the config true
// structure on the way is created; without it, the merge is a Set's
// and state nodes are refused.
func (t *Tree) mergeNode(n *Node, e *yang.Entry, v any, ietf bool, at Path, state bool) error {
	switch {
	case e == nil:
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: the root takes an object", at)
		}
		return t.mergeObject(n, nil, obj, ietf, at, state)
	case e.IsLeaf():
		lex, member, err := t.s.parseJSONValue(e, v, t.stored)
		if err != nil {
			return err
		}
		if e.Parent != nil && e.Parent.IsList() && isKey(e) && n.parent != nil {
			if cur := n.parent.children[e.Name]; cur != nil && cur.lex != lex {
				return fmt.Errorf("%s: key value conflicts with the entry's path (CFG-22)", at)
			}
		}
		if _, mirror := isOCKeyMirror(e); mirror && n.parent != nil {
			if cur := n.parent.children[e.Name]; cur != nil && cur.lex != lex {
				return fmt.Errorf("%s: config key differs from the entry's path (YM-11)", at)
			}
		}
		n.lex, n.member = lex, member
		return nil
	case e.IsLeafList():
		arr, ok := v.([]any)
		if !ok {
			if !t.stored {
				return fmt.Errorf("%s: a leaf-list takes an array", at)
			}
			// A leaf of an earlier revision (MergeStored).
			arr = []any{v}
		}
		return t.setLeafList(n, e, arr)
	case e.IsList() && n.entries != nil:
		arr, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: a list takes an array of entries", at)
		}
		for _, item := range arr {
			obj, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: list entries are objects", at)
			}
			keys, err := t.keysFromObject(e, obj)
			if err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
			// at ends with the list element itself; the entry path
			// carries the keys on that element.
			entryPath := append(append(Path(nil), at[:len(at)-1]...), Elem{Name: e.Name, Keys: keys})
			en, _, err := t.walk(entryPath, true)
			if err != nil { // covskip: keysFromObject parsed the same key values a moment ago
				return err
			}
			if err := t.mergeObject(en, e, obj, ietf, entryPath, state); err != nil {
				return err
			}
		}
		return nil
	default:
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: a container takes an object", at)
		}
		return t.mergeObject(n, e, obj, ietf, at, state)
	}
}

func (t *Tree) keysFromObject(list *yang.Entry, obj map[string]any) (map[string]string, error) {
	keys := map[string]string{}
	for _, k := range strings.Fields(list.Key) {
		raw, ok := obj[k]
		if !ok {
			for name, val := range obj {
				if simpleName(name) == k {
					raw, ok = val, true
					break
				}
			}
		}
		if !ok {
			// The OpenConfig pattern: a body that carries the key only
			// inside config names the entry just as well.
			if cfg, isObj := obj["config"].(map[string]any); isObj && ocKeyLeaf(list, k) != nil {
				raw, ok = cfg[k]
			}
		}
		if !ok {
			return nil, fmt.Errorf("list %s entry without key %s (RFC 7950 8.3.1)", list.Name, k)
		}
		lex, _, err := t.s.parseJSONValue(list.Dir[k], raw, t.stored)
		if err != nil {
			return nil, err
		}
		keys[k] = lex
	}
	return keys, nil
}

func (t *Tree) mergeObject(n *Node, e *yang.Entry, obj map[string]any, ietf bool, at Path, state bool) error {
	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names)
	kids := t.s.Children(e)
	for _, name := range names {
		child := kids[simpleName(name)]
		if child == nil {
			return fmt.Errorf("%w: %s/%s", ErrNoSchemaNode, at, name)
		}
		if mod, _, ok := strings.Cut(name, ":"); ok && mod != t.s.moduleOf(child) {
			return fmt.Errorf("%w: %s/%s is not in module %s", ErrNoSchemaNode, at, name, mod)
		}
		switch {
		case !state && !t.s.IsConfig(child):
			return fmt.Errorf("%s/%s is state, not configuration", at, child.Name)
		case state && t.s.IsConfig(child) && (child.IsLeaf() || child.IsLeafList()) && !(e != nil && e.IsList() && isKey(child)):
			// A provider writes state; the list keys on its way are
			// structure and pass, every other configuration leaf is
			// the re-export pass's or a Set's.
			return fmt.Errorf("%s/%s is configuration, not state", at, child.Name)
		case state && child.Name == "config" && child.IsContainer():
			return fmt.Errorf("%s/%s is configuration, not state", at, child.Name)
		}
		childPath := append(append(Path(nil), at...), Elem{Name: child.Name})
		val := obj[name]
		cn := n.children[child.Name]
		created := cn == nil
		if created {
			cn = t.newNode(child, n, child.Name)
			// Structure is attached before the merge, which walks into
			// it from the root; a new leaf is attached only once its
			// value parsed, so a refused value leaves nothing behind
			// (OS-20: never a leaf without a valid value).
			if !child.IsLeaf() && !child.IsLeafList() {
				n.children[child.Name] = cn
			}
		}
		if err := t.mergeNode(cn, child, val, ietf, childPath, state); err != nil {
			return err
		}
		if created {
			n.children[child.Name] = cn
		}
	}
	return nil
}

func (t *Tree) setLeafList(n *Node, e *yang.Entry, arr []any) error {
	vals := make([]string, 0, len(arr))
	for _, item := range arr {
		lex, _, err := t.s.parseJSONValue(e, item, t.stored)
		if err != nil {
			return err
		}
		vals = append(vals, lex)
	}
	// Update semantics add to the collection (CFG-19, CFG-21).
	seen := map[string]bool{}
	for _, v := range n.values {
		seen[v] = true
	}
	for _, v := range vals {
		if !seen[v] {
			n.values = append(n.values, v)
			seen[v] = true
		}
	}
	if e.ListAttr == nil || !e.ListAttr.OrderedByUser {
		sort.Strings(n.values)
	}
	return nil
}

// Delete removes the subtree at p. A missing instance is silently
// accepted (CFG-23). A list element without keys removes the whole
// list; with a subset of its keys, every entry matching the subset.
func (t *Tree) Delete(p Path) error {
	if len(p) == 0 {
		t.root = &Node{children: map[string]*Node{}}
		return nil
	}
	last := p[len(p)-1]
	parentPath := p[:len(p)-1]
	if _, err := t.s.Resolve(parentPath); err != nil {
		return err
	}
	parent, pe, err := t.walk(parentPath, false)
	if err != nil {
		return err
	}
	child := t.s.Children(pe)[simpleName(last.Name)]
	if child == nil {
		return fmt.Errorf("%w: %s", ErrNoSchemaNode, p)
	}
	if parent == nil {
		return nil
	}
	n := parent.children[child.Name]
	if n == nil {
		return nil
	}
	if value, entry := last.Keys["."]; entry && child.IsLeafList() {
		// One entry: the value in its canonical form, as the list
		// holds it, so 10.0.0.1/32 written another way is the same
		// entry. One that is not there is done; the last one takes
		// the leaf-list with it, as a list's last entry does.
		lex, _, err := t.s.parseLexical(child, value)
		if err != nil {
			return err
		}
		n.values = slices.DeleteFunc(n.values, func(v string) bool { return v == lex })
		if len(n.values) == 0 {
			delete(parent.children, child.Name)
		}
		return nil
	}
	if !child.IsList() || len(last.Keys) == 0 {
		delete(parent.children, child.Name)
		return nil
	}
	want := strings.Fields(child.Key)
	if len(last.Keys) == len(want) {
		ks, err := t.keyString(child, last.Keys)
		if err != nil {
			return err
		}
		delete(n.entries, ks)
	} else {
		for ks, en := range n.entries {
			match := true
			for k, v := range last.Keys {
				kl := child.Dir[k]
				if kl == nil {
					return fmt.Errorf("list %s has no key %s", child.Name, k)
				}
				lex, _, err := t.s.parseLexical(kl, v)
				if err != nil {
					return err
				}
				if en.children[k] == nil || en.children[k].lex != lex {
					match = false
					break
				}
			}
			if match {
				delete(n.entries, ks)
			}
		}
	}
	if len(n.entries) == 0 {
		delete(parent.children, child.Name)
	}
	return nil
}

// ChangeOp is the kind of difference between two trees at one path.
type ChangeOp int

const (
	ChangeCreate ChangeOp = iota
	ChangeUpdate
	ChangeDelete
)

func (o ChangeOp) String() string {
	switch o {
	case ChangeCreate:
		return "create"
	case ChangeUpdate:
		return "update"
	case ChangeDelete:
		return "delete"
	}
	return "?"
}

// Change is one difference. Leaves carry Old and New; a container,
// list or list entry present on one side only is one Create or Delete
// at its own path, and reconcilers read the tree for its content.
type Change struct {
	Path Path
	Op   ChangeOp
	Old  string
	New  string
	// entry is the list entry a Create or Delete is of, for Content.
	entry *Node
}

// Content lists what a list entry's Create or Delete brings or takes,
// a leaf or a nested entry at a time, as a change to an entry that
// stays would have it. Any other change has none. A classifier asks
// where an entry's own path does not say what its going or coming
// disturbs.
func (c Change) Content() []Change {
	if c.entry == nil {
		return nil
	}
	none := &Node{entry: c.entry.entry, children: map[string]*Node{}}
	var out []Change
	if c.Op == ChangeCreate {
		diffNodes(none, c.entry, c.Path, &out)
	} else {
		diffNodes(c.entry, none, c.Path, &out)
	}
	return out
}

// Diff lists the changes that turn t into o, in path order.
func (t *Tree) Diff(o *Tree) []Change {
	var out []Change
	diffNodes(t.root, o.root, nil, &out)
	return out
}

// DiffAt lists the changes under p alone: what a stream emits when an
// owner's state.changed names p (ADR 0044 point 3), one entry's cost
// for one entry's change (OS-16). A path absent on both sides is no
// change; an unknown path is an error.
func (t *Tree) DiffAt(o *Tree, p Path) ([]Change, error) {
	if _, err := t.s.Resolve(p); err != nil {
		return nil, err
	}
	a, _, err := t.walk(p, false)
	if err != nil {
		return nil, err
	}
	b, _, err := o.walk(p, false)
	if err != nil { // covskip: both trees share the schema, so a path one walks the other walks
		return nil, err
	}
	var out []Change
	diffNodes(a, b, p, &out)
	return out, nil
}

// Graft replaces the subtree at p in t with a copy of from's subtree
// at p; absent in from, it is deleted in t. A stream's view takes a
// re-read prefix this way (design/operational-state.md "Subscribe").
func (t *Tree) Graft(p Path, from *Tree) error {
	if len(p) == 0 {
		t.root = cloneNode(from.root, nil)
		return nil
	}
	if _, err := t.s.Resolve(p); err != nil {
		return err
	}
	src, _, err := from.walk(p, false)
	if err != nil {
		return err
	}
	if src == nil {
		return t.Delete(p)
	}
	parent, _, err := t.walk(p[:len(p)-1], true)
	if err != nil { // covskip: the path resolved and from walked it, so the same keys parse here
		return err
	}
	e := src.entry
	if e.IsList() && len(p[len(p)-1].Keys) > 0 {
		list := parent.children[e.Name]
		if list == nil {
			list = t.newNode(e, parent, e.Name)
			parent.children[e.Name] = list
		}
		c := cloneNode(src, list)
		list.entries[src.name] = c
		return nil
	}
	parent.children[src.name] = cloneNode(src, parent)
	return nil
}

func diffNodes(a, b *Node, at Path, out *[]Change) {
	if a == nil && b == nil {
		return
	}
	if a == nil || b == nil {
		src := a
		op := ChangeDelete
		if a == nil {
			src, op = b, ChangeCreate
		}
		e := src.entry
		switch {
		case e != nil && (e.IsLeaf() || e.IsLeafList()):
			c := Change{Path: at, Op: op}
			if op == ChangeCreate {
				c.New = leafText(src)
			} else {
				c.Old = leafText(src)
			}
			*out = append(*out, c)
			return
		case e != nil && e.IsList() && src.entries == nil:
			// A list entry present on one side only is one change at
			// its own path; reconcilers read the tree for its content.
			*out = append(*out, Change{Path: at, Op: op, entry: src})
			return
		default:
			// A container or list node is structure, not a value: the
			// changes are its leaves and entries, so recurse with the
			// absent side as empty.
			empty := &Node{entry: e}
			if src.entries != nil {
				empty.entries = map[string]*Node{}
			} else {
				empty.children = map[string]*Node{}
			}
			if a == nil {
				a = empty
			} else {
				b = empty
			}
		}
	}
	e := a.entry
	switch {
	case e != nil && e.IsLeaf():
		if a.lex != b.lex || a.member != b.member {
			*out = append(*out, Change{Path: at, Op: ChangeUpdate, Old: a.lex, New: b.lex})
		}
	case e != nil && e.IsLeafList():
		if strings.Join(a.values, "\x00") != strings.Join(b.values, "\x00") {
			*out = append(*out, Change{Path: at, Op: ChangeUpdate,
				Old: strings.Join(a.values, " "), New: strings.Join(b.values, " ")})
		}
	case e != nil && e.IsList() && a.entries != nil:
		keys := unionKeys(a.entries, b.entries)
		for _, ks := range keys {
			var ea, eb *Node
			if x := a.entries[ks]; x != nil {
				ea = x
			}
			if x := b.entries[ks]; x != nil {
				eb = x
			}
			src := ea
			if src == nil {
				src = eb
			}
			diffNodes(ea, eb, append(append(Path(nil), at[:len(at)-1]...), Elem{Name: e.Name, Keys: entryKeys(src)}), out)
		}
	default:
		names := unionKeys(a.children, b.children)
		for _, name := range names {
			diffNodes(a.children[name], b.children[name], append(append(Path(nil), at...), Elem{Name: name}), out)
		}
	}
}

func leafText(n *Node) string {
	if n.entry != nil && n.entry.IsLeaf() {
		return n.lex
	}
	if n.entry != nil && n.entry.IsLeafList() {
		return strings.Join(n.values, " ")
	}
	return "" // covskip: Diff asks for text on leaves and leaf-lists only
}

func entryKeys(en *Node) map[string]string {
	keys := map[string]string{}
	for _, k := range strings.Fields(en.entry.Key) {
		if kl := en.children[k]; kl != nil {
			keys[k] = kl.lex
		}
	}
	return keys
}

func unionKeys(a, b map[string]*Node) []string {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
