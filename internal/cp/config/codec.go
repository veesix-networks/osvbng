// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// DecodeJSON parses JSON text keeping numbers as json.Number, which
// the value parser needs to tell a JSON number from a JSON string
// (RFC 7951 6.10).
func DecodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("json: trailing data")
	}
	return v, nil
}

// EncodeJSON renders the subtree at p as a JSON value (RFC 7951
// sections 4 and 5): a bare value for a leaf (gNMI 2.3.1), an object
// for a container or list entry, an array for a list or leaf-list.
// With ietf, member names are module-qualified at the top level and
// wherever the module changes (RFC 7951 section 4). With defaults,
// leaves absent from an existing container report their schema
// default (RFC 7950 7.6.1), which is what Get returns per CFG-13.
func (t *Tree) EncodeJSON(p Path, ietf, defaults bool) (any, error) {
	return t.encode(p, ietf, defaults, encodeAll)
}

// encodeFilter selects which nodes an encoding carries (gNMI 3.3.1,
// OS-18): everything; the config false set with the keys of the list
// entries on the way, so an entry stays identifiable (STATE); or that
// set without the leaves a sibling config container also declares,
// which are derived from configuration (OPERATIONAL).
type encodeFilter int

const (
	encodeAll encodeFilter = iota
	encodeState
	encodeOperational
)

func (f encodeFilter) String() string {
	switch f {
	case encodeState:
		return "state"
	case encodeOperational:
		return "operational"
	}
	return "all" // covskip: the filtered encodings alone name themselves in an error
}

// EncodeStateJSON renders the config false nodes under p, with or
// without the re-exported configuration leaves. A container or an
// entry left with nothing but its keys is omitted, so a resource with
// no operational state (a UP not associated, OS-19) is absent from
// the answer rather than present and empty; the subtree at p itself
// reads as ErrNoNode when nothing is left.
func (t *Tree) EncodeStateJSON(p Path, ietf, operational bool) (any, error) {
	f := encodeState
	if operational {
		f = encodeOperational
	}
	v, err := t.encode(p, ietf, false, f)
	if err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok && keysOnly(t.s, p, m) {
		return nil, fmt.Errorf("%w: %s", ErrNoNode, p)
	}
	if arr, ok := v.([]any); ok && len(arr) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoNode, p)
	}
	return v, nil
}

func (t *Tree) encode(p Path, ietf, defaults bool, f encodeFilter) (any, error) {
	n, err := t.Get(p)
	if err != nil {
		return nil, err
	}
	if f != encodeAll && n.entry != nil && (n.entry.IsLeaf() || n.entry.IsLeafList()) && t.filtered(n.entry.Parent, n.entry, f) {
		// A configuration leaf asked for under STATE, or a re-export
		// under OPERATIONAL, is not of the type asked.
		return nil, fmt.Errorf("%w: %s is not %s", ErrNoNode, p, f)
	}
	parentMod := ""
	if n.entry != nil && n.parent != nil && n.parent.entry != nil {
		parentMod = t.s.moduleOf(n.parent.entry)
	}
	return t.encodeNode(n, parentMod, ietf, defaults, f), nil
}

// keysOnly reports whether an encoded object at p carries nothing but
// list keys: a list entry the filter emptied.
func keysOnly(s *Schema, p Path, m map[string]any) bool {
	if len(m) == 0 {
		return true
	}
	e, err := s.Resolve(p)
	if err != nil || e == nil || !e.IsList() || len(p) == 0 || len(p[len(p)-1].Keys) == 0 {
		return false
	}
	for name := range m {
		if !isKeyName(e, simpleName(name)) {
			return false
		}
	}
	return true
}

func isKeyName(list *yang.Entry, name string) bool {
	for _, k := range strings.Fields(list.Key) {
		if k == name {
			return true
		}
	}
	return false
}

// Decode reads the subtree at p as plain JSON (no module prefixes,
// defaults materialised) into a Go value, the way a component reads
// its own module from the running tree. A schema node with no data
// leaves into untouched, so a component sees an empty list, not an
// error, before its first commit.
func (t *Tree) Decode(p Path, into any) error {
	v, err := t.EncodeJSON(p, false, true)
	if errors.Is(err, ErrNoNode) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil { // covskip: a value the tree encoded always marshals back to JSON
		return err
	}
	return json.Unmarshal(raw, into)
}

// JSONBytes is EncodeJSON serialized.
func (t *Tree) JSONBytes(p Path, ietf, defaults bool) ([]byte, error) {
	v, err := t.EncodeJSON(p, ietf, defaults)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

func (t *Tree) encodeNode(n *Node, parentMod string, ietf, defaults bool, f encodeFilter) any {
	e := n.entry
	switch {
	case e == nil:
		return t.encodeChildren(n, nil, "", ietf, defaults, f)
	case e.IsLeaf():
		return t.s.encodeValue(e, e.Type, n.lex, n.member, ietf)
	case e.IsLeafList():
		out := make([]any, 0, len(n.values))
		for _, v := range n.values {
			out = append(out, t.s.encodeValue(e, e.Type, v, 0, ietf))
		}
		return out
	case e.IsList() && n.entries != nil:
		out := make([]any, 0, len(n.entries))
		for _, en := range n.Entries() {
			obj := t.encodeChildren(en, e, t.s.moduleOf(e), ietf, defaults, f)
			if f != encodeAll && keysOnlyObject(e, obj) {
				continue
			}
			out = append(out, obj)
		}
		return out
	default:
		return t.encodeChildren(n, e, t.s.moduleOf(e), ietf, defaults, f)
	}
}

// keysOnlyObject: an encoded list entry carrying nothing but its keys,
// which a filtered encoding drops (EncodeStateJSON).
func keysOnlyObject(list *yang.Entry, obj map[string]any) bool {
	for name := range obj {
		if !isKeyName(list, simpleName(name)) {
			return false
		}
	}
	return true
}

// filtered reports whether the filter drops child, a child of e: a
// configuration node other than a list key under STATE and
// OPERATIONAL, and under OPERATIONAL also a state leaf that re-exports
// a sibling config leaf of the same name.
func (t *Tree) filtered(e, child *yang.Entry, f encodeFilter) bool {
	if f == encodeAll {
		return false
	}
	if t.s.IsConfig(child) {
		// Configuration leaves go, but for a list entry's keys; the
		// config container goes; the containers and lists on the way
		// to state stay, and the caller prunes the ones left empty.
		if child.IsLeaf() || child.IsLeafList() {
			return !(child.IsLeaf() && e != nil && e.IsList() && isKeyName(e, child.Name))
		}
		return child.Name == "config" && child.IsContainer()
	}
	if f == encodeOperational && e != nil && e.Name == "state" && e.Parent != nil {
		if cfg := e.Parent.Dir["config"]; cfg != nil && cfg.Dir[child.Name] != nil {
			return true
		}
	}
	return false
}

func (t *Tree) encodeChildren(n *Node, e *yang.Entry, mod string, ietf, defaults bool, f encodeFilter) map[string]any {
	out := map[string]any{}
	kids := t.s.Children(e)
	names := make([]string, 0, len(kids))
	for name := range kids {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child := kids[name]
		if t.filtered(e, child, f) {
			continue
		}
		cn := n.children[name]
		var val any
		switch {
		case cn != nil:
			val = t.encodeNode(cn, mod, ietf, defaults, f)
			if f != encodeAll {
				// A container the filter emptied is not state.
				if m, ok := val.(map[string]any); ok && len(m) == 0 {
					continue
				}
				if arr, ok := val.([]any); ok && len(arr) == 0 && child.IsList() {
					continue
				}
			}
		case defaults && child.IsLeaf() && t.s.IsConfig(child):
			def, ok := child.SingleDefaultValue()
			if !ok {
				continue
			}
			lex, member, err := t.s.parseLexical(child, def)
			if err != nil {
				continue
			}
			val = t.s.encodeValue(child, child.Type, lex, member, ietf)
		default:
			continue
		}
		key := name
		if ietf {
			cm := t.s.moduleOf(child)
			if e == nil || cm != mod {
				key = cm + ":" + name
			}
		}
		out[key] = val
	}
	return out
}
