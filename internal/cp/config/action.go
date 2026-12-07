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
)

// The operator's actions (ADR 0044 point 8; design/operational-state.md
// "The operator's actions (#230)"): an rfc7950 7.15 `action` on the
// node it acts on, kept beside the data tree by the loader, served by
// the component that owns the module through an ActionHandler, and
// invoked in the context of the operational state (rfc8342 6.2) by
// the mi service's Action RPC. The schema is the one description: the
// CLI derives the verb from it and NETCONF at M2 invokes it natively.

// ActionHandler runs one action of the schema.
type ActionHandler interface {
	// Action is the schema path of the action, keys omitted
	// (/access/circuits/circuit/clear-sessions).
	Action() Path
	// Invoke runs the action on the node the call's path names. The
	// caller resolved the path, checked the node exists in the
	// operational state (rfc8342 6.2) and decoded the input against
	// the action's input leaves; the output is encoded against its
	// output leaves. An error that carries a gRPC status is returned
	// as it is; any other is Internal.
	Invoke(ctx context.Context, call ActionCall) (map[string]any, error)
}

// ActionCall is one invocation: the keyed path of the action, the
// input as plain JSON-shaped values (RFC 7951 names, scalars as Go
// strings, numbers and booleans) and the principal, for the log line
// a handler writes of its own.
type ActionCall struct {
	Path      Path
	Input     map[string]any
	Principal string
}

// Action resolves a keyed path onto an action: the node's path (every
// element but the last, keys as given, resolved as a data path) and
// the action entry under it. A path whose last element names no
// action of the node is ErrNoSchemaNode. A keyless path (a handler's
// Action()) resolves the schema; an invocation's path carries the
// entry's keys, which keyed says.
func (s *Schema) Action(p Path, keyed bool) (node Path, action *yang.Entry, err error) {
	if len(p) < 2 {
		return nil, nil, fmt.Errorf("%w: %s names no action", ErrNoSchemaNode, p)
	}
	node = p[:len(p)-1]
	var e *yang.Entry
	if keyed {
		e, err = s.Resolve(node)
	} else {
		e, err = s.resolveSchema(node)
	}
	if err != nil {
		return nil, nil, err
	}
	if keyed && e.IsList() && len(node[len(node)-1].Keys) == 0 {
		return nil, nil, fmt.Errorf("%w: %s: an action on a list entry needs its keys", ErrNoSchemaNode, p)
	}
	last := p[len(p)-1]
	if len(last.Keys) > 0 {
		return nil, nil, fmt.Errorf("%w: %s: an action takes no keys", ErrNoSchemaNode, p)
	}
	a := s.actions[e][simpleName(last.Name)]
	if a == nil {
		return nil, nil, fmt.Errorf("%w: %s has no action %s", ErrNoSchemaNode, node, last.Name)
	}
	return node, a, nil
}

// resolveSchema walks a keyless path by name alone, through lists
// without their keys: the schema node, not an entry.
func (s *Schema) resolveSchema(p Path) (*yang.Entry, error) {
	var cur *yang.Entry
	for i, el := range p {
		next := s.Children(cur)[simpleName(el.Name)]
		if next == nil {
			return nil, fmt.Errorf("%w: %s", ErrNoSchemaNode, p[:i+1])
		}
		cur = next
	}
	return cur, nil
}

// Actions lists every action's schema path, sorted, for a reader that
// wants to know what the schema offers (the CLI, a test).
func (s *Schema) Actions() []Path {
	var out []Path
	for _, byName := range s.actions {
		for _, a := range byName {
			out = append(out, s.schemaPath(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// schemaPath is the keyless path of an entry: its data ancestors'
// names down from the top, the entry's own name last.
func (s *Schema) schemaPath(e *yang.Entry) Path {
	var names []string
	// No choice or case to skip: the conventions refuse both (YM-14), and
	// an action under one outside them gets a path no handler names,
	// which AddActions refuses.
	for x := e; x != nil && x.Parent != nil; x = x.Parent {
		names = append(names, x.Name)
	}
	p := make(Path, 0, len(names))
	for i := len(names) - 1; i >= 0; i-- {
		p = append(p, Elem{Name: names[i]})
	}
	return p
}

// ActionInput decodes a JSON object (RFC 7951 names, plain or ietf
// scalars) against the action's input leaves: an unknown name or a
// value the leaf's type refuses is an error naming it. The values
// come back canonical (a leaf's lexical, a leaf-list's lexicals).
func (s *Schema) ActionInput(action *yang.Entry, in map[string]any) (map[string]any, error) {
	return s.actionObject(action.RPC.Input, in, "input")
}

// ActionInputLexical is ActionInput for an input given as XML text
// (rfc7950 7.15.2, the NETCONF frontend's action): one text per leaf,
// any number per leaf-list, each parsed by its type.
func (s *Schema) ActionInputLexical(action *yang.Entry, in map[string][]string) (map[string]any, error) {
	res := map[string]any{}
	for name, texts := range in {
		var leaf *yang.Entry
		if action.RPC.Input != nil {
			leaf = action.RPC.Input.Dir[name]
		}
		if leaf == nil {
			return nil, fmt.Errorf("input has no input leaf %s", name)
		}
		if leaf.IsLeafList() {
			lexs := []any{}
			for _, text := range texts {
				lex, _, err := s.parseLexical(leaf, text)
				if err != nil {
					return nil, fmt.Errorf("input %s: %w", name, err)
				}
				lexs = append(lexs, lex)
			}
			res[name] = lexs
			continue
		}
		if len(texts) != 1 {
			return nil, fmt.Errorf("input %s is a leaf and takes one value", name)
		}
		lex, _, err := s.parseLexical(leaf, texts[0])
		if err != nil {
			return nil, fmt.Errorf("input %s: %w", name, err)
		}
		res[name] = lex
	}
	return res, nil
}

// ActionOutput checks a handler's output against the action's output
// leaves the same way (Go strings, numbers, booleans and slices, as a
// handler renders them), so a handler can never answer with a leaf
// the schema does not describe or a value its type refuses.
func (s *Schema) ActionOutput(action *yang.Entry, out map[string]any) (map[string]any, error) {
	return s.actionObject(action.RPC.Output, out, "output")
}

func (s *Schema) actionObject(dir *yang.Entry, obj map[string]any, what string) (map[string]any, error) {
	res := map[string]any{}
	for name, v := range obj {
		var leaf *yang.Entry
		if dir != nil {
			leaf = dir.Dir[simpleName(name)]
		}
		if leaf == nil {
			return nil, fmt.Errorf("%s has no %s leaf %s", what, what, name)
		}
		switch {
		case leaf.IsLeafList():
			var items []any
			switch vs := v.(type) {
			case []any:
				items = vs
			case []string:
				for _, x := range vs {
					items = append(items, x)
				}
			default:
				return nil, fmt.Errorf("%s %s is a leaf-list and needs a list", what, name)
			}
			lexs := []any{}
			for _, item := range items {
				lex, _, err := s.parseJSONValue(leaf, jsonShaped(item), false)
				if err != nil {
					return nil, fmt.Errorf("%s %s: %w", what, name, err)
				}
				lexs = append(lexs, lex)
			}
			res[leaf.Name] = lexs
		case leaf.IsLeaf():
			lex, _, err := s.parseJSONValue(leaf, jsonShaped(v), false)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", what, name, err)
			}
			res[leaf.Name] = lex
		default:
			return nil, fmt.Errorf("%s %s is not a leaf", what, name)
		}
	}
	return res, nil
}

// jsonShaped turns the integers a handler renders (uint32 counts,
// uint64 epochs) into what the JSON parser takes; the rest passes.
func jsonShaped(v any) any {
	switch x := v.(type) {
	case uint32:
		return json.Number(strconv.FormatUint(uint64(x), 10))
	case uint64:
		return json.Number(strconv.FormatUint(x, 10))
	}
	return v
}

// EncodeActionOutput renders checked output values (ActionOutput's
// lexicals) as RFC 7951 JSON values: numbers as numbers, booleans as
// booleans, the rest as strings.
func (s *Schema) EncodeActionOutput(action *yang.Entry, out map[string]any, ietf bool) map[string]any {
	res := map[string]any{}
	dir := action.RPC.Output
	for name, v := range out {
		leaf := dir.Dir[name]
		if lexs, ok := v.([]any); ok {
			vals := make([]any, 0, len(lexs))
			for _, lex := range lexs {
				vals = append(vals, s.encodeValue(leaf, leaf.Type, lex.(string), 0, ietf))
			}
			res[name] = vals
			continue
		}
		res[name] = s.encodeValue(leaf, leaf.Type, v.(string), 0, ietf)
	}
	return res
}

// checkAction applies the conventions to an action node: described
// and lowercase like a data node, its input and output holding
// described leaves and leaf-lists only, enums UPPER_CASE (YM-1, YM-3,
// YM-13). Grouping, typedef and the rest of rfc7950 7.15.1 are the
// parser's business.
func (s *Schema) checkAction(a *yang.Entry) error {
	if a.Description == "" {
		return fmt.Errorf("%w: %s: action without a description (RFC 8407 4.14, YM-1)", ErrSchema, a.Path())
	}
	if !lowerName.MatchString(a.Name) {
		return fmt.Errorf("%w: %s: identifiers are lowercase with hyphens (YM-3)", ErrSchema, a.Path())
	}
	for _, dir := range []*yang.Entry{a.RPC.Input, a.RPC.Output} {
		if dir == nil {
			continue
		}
		for _, leaf := range sortedEntries(dir.Dir) {
			if !leaf.IsLeaf() && !leaf.IsLeafList() {
				return fmt.Errorf("%w: %s: an action's %s holds leaves only", ErrSchema, leaf.Path(), dir.Name)
			}
			if err := s.checkNode(leaf); err != nil {
				return err
			}
		}
	}
	return nil
}
