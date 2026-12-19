// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// `request` runs any action of the model (ADR 0121's third amendment;
// context/design/cli-grammar.md, "Actions"): the words down to the
// node, the action's name, then its input as leaf and value pairs.
//
//	osvbng request user-planes user-plane up-1 restart-dataplane acknowledge-disruption true -m "new launch settings"
//
// It is the grammar's rule applied to rfc7950 7.15: an action is a
// node of the schema like any other, so a module's new action is a
// command with no CLI code (YCLI-2). `clear`, `announce` and `nat
// reverse` stay as the short names they are (action.go); before this
// they were the only actions the CLI could run, and restarting a
// dataplane or clearing a tunnel took NETCONF or the Action RPC.

// request is a `request` resolved: the action's keyed path, its schema
// entry and its input as a JSON object.
type request struct {
	path   config.Path
	action *yang.Entry
	input  string
}

// actionsAt is the names of the actions of the node at the path, by
// the schema's own list of them.
func actionsAt(s *config.Schema, node config.Path) []string {
	var out []string
	for _, a := range s.Actions() {
		if len(a) != len(node)+1 {
			continue
		}
		same := true
		for i := range node {
			if a[i].Name != node[i].Name {
				same = false
				break
			}
		}
		if same {
			out = append(out, a[len(a)-1].Name)
		}
	}
	sort.Strings(out)
	return out
}

// leadsToAction reports whether an action lies at or below the schema
// path, so that `request ... ?` offers the words that reach one and
// not the whole model.
func leadsToAction(s *config.Schema, p config.Path) bool {
	for _, a := range s.Actions() {
		if len(a) <= len(p) {
			continue
		}
		under := true
		for i := range p {
			if a[i].Name != p[i].Name {
				under = false
				break
			}
		}
		if under {
			return true
		}
	}
	return false
}

// walkToAction takes the words down to a node and stops at the first
// word the node does not offer, which is the action's name if it is
// one. State is walked as `show` walks it: a subscriber's clear is
// under a node no configuration names, and its accounting's clear is
// under the entry's `state`, which is in the path and not typed.
func walkToAction(s *config.Schema, place config.Path, words []string) (node config.Path, cur *yang.Entry, rest []string, err error) {
	cur, err = s.Resolve(place)
	if err != nil {
		return nil, nil, nil, err
	}
	node = append(config.Path{}, place...)
	for len(words) > 0 {
		at, _ := offers(s, cur, true)
		o, ok := at[words[0]]
		if !ok || !o.entry.IsDir() {
			break
		}
		if o.via != "" {
			node = append(node, config.Elem{Name: o.via})
		}
		el := config.Elem{Name: words[0]}
		words = words[1:]
		if o.entry.IsList() && len(words) > 0 {
			names := strings.Fields(o.entry.Key)
			if len(words) < len(names) {
				return nil, nil, nil, fmt.Errorf("%s is named by %s: %d of %d given", el.Name, strings.Join(names, " and "), len(words), len(names))
			}
			el.Keys = map[string]string{}
			for i, k := range names {
				el.Keys[k] = words[i]
			}
			words = words[len(names):]
		}
		node = append(node, el)
		cur = o.entry
	}
	return node, cur, words, nil
}

// requestTarget resolves the words of a `request`. The message, the
// action's own input leaf of that name where it has one, is given as
// -m by the caller and is not among the words.
func requestTarget(s *config.Schema, place config.Path, words []string, message string) (request, error) {
	node, _, rest, err := walkToAction(s, place, words)
	if err != nil {
		return request{}, err
	}
	names := actionsAt(s, node)
	if len(rest) == 0 {
		return request{}, fmt.Errorf("%s: name an action (%s)", where(node), orNone(names))
	}
	path := append(append(config.Path{}, node...), config.Elem{Name: rest[0]})
	_, action, err := s.Action(path, true)
	if err != nil {
		return request{}, fmt.Errorf("%s has no action %q: it has %s", where(node), rest[0], orNone(names))
	}
	pairs := rest[1:]
	if len(pairs)%2 != 0 {
		return request{}, fmt.Errorf("%s takes its input as a leaf and its value, in pairs: %q has no value", rest[0], pairs[len(pairs)-1])
	}
	var members []string
	add := func(name, value string) error {
		var leaf *yang.Entry
		if action.RPC != nil && action.RPC.Input != nil {
			leaf = action.RPC.Input.Dir[name]
		}
		if leaf == nil {
			return fmt.Errorf("%s has no input %q: it takes %s", rest[0], name, orNone(inputNames(action)))
		}
		js, err := scalarJSON(s, leaf, value)
		if err != nil {
			return err
		}
		members = append(members, fmt.Sprintf("%q: %s", name, js))
		return nil
	}
	for i := 0; i < len(pairs); i += 2 {
		if err := add(pairs[i], pairs[i+1]); err != nil {
			return request{}, err
		}
	}
	if message != "" {
		if err := add("message", message); err != nil {
			return request{}, err
		}
	}
	return request{path: path, action: action, input: "{" + strings.Join(members, ", ") + "}"}, nil
}

func inputNames(action *yang.Entry) []string {
	var out []string
	if action.RPC != nil && action.RPC.Input != nil {
		for name := range action.RPC.Input.Dir {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// requestCandidates is what may follow the words of a `request`: the
// node's actions and the words below it that lead to one, or, after
// an action, its input leaves.
func requestCandidates(s *config.Schema, place config.Path, words []string) ([]candidate, error) {
	node, cur, rest, err := walkToAction(s, place, words)
	if err != nil {
		return nil, err
	}
	if len(rest) > 0 {
		path := append(append(config.Path{}, node...), config.Elem{Name: rest[0]})
		_, action, err := s.Action(path, true)
		if err != nil {
			return nil, fmt.Errorf("%s has no action %q: it has %s", where(node), rest[0], orNone(actionsAt(s, node)))
		}
		var out []candidate
		for _, name := range inputNames(action) {
			leaf := action.RPC.Input.Dir[name]
			out = append(out, candidate{word: name, what: typeHint(s, leaf), help: firstSentence(leaf.Description)})
		}
		return out, nil
	}
	if n := len(node); n > 0 && cur.IsList() && len(node[n-1].Keys) == 0 {
		names := strings.Fields(cur.Key)
		return []candidate{{word: "<" + strings.Join(names, "> <") + ">", what: "the entry's " + strings.Join(names, " and "), help: firstSentence(cur.Description)}}, nil
	}
	var out []candidate
	for _, name := range actionsAt(s, node) {
		path := append(append(config.Path{}, node...), config.Elem{Name: name})
		if _, action, err := s.Action(path, false); err == nil {
			out = append(out, candidate{word: name, what: "action", help: firstSentence(action.Description)})
		}
	}
	at, _ := offers(s, cur, true)
	for name, o := range at {
		if !o.entry.IsDir() {
			continue
		}
		below := append(config.Path{}, node...)
		if o.via != "" {
			below = append(below, config.Elem{Name: o.via})
		}
		if leadsToAction(s, append(below, config.Elem{Name: name})) {
			what := "container"
			if o.entry.IsList() {
				what = "list by " + strings.Join(strings.Fields(o.entry.Key), ", ")
			}
			out = append(out, candidate{word: name, what: what, help: firstSentence(o.entry.Description)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].word < out[j].word })
	return out, nil
}

// runRequest sends the action and prints its output as a tree.
func runRequest(ctx context.Context, c miv1.ManagementServiceClient, s *config.Schema, r request, w io.Writer) error {
	resp, err := c.Action(ctx, &miv1.ActionRequest{Path: r.path.String(), Input: r.input})
	if err != nil {
		return err
	}
	out, err := decodeJSON([]byte(resp.GetOutput()))
	if err != nil {
		return fmt.Errorf("the CP's output: %w", err)
	}
	if r.action.RPC != nil && r.action.RPC.Output != nil {
		writeTree(w, s, r.action.RPC.Output, out, "")
	}
	return nil
}
