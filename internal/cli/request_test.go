// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// ADR 0121's third amendment (YCLI-2 for rfc7950 7.15): every action of
// every built-in module is run by `request` with the words to its node
// and its name, a list entry by its keys, and nothing is written per
// action. The words are made here from each action's schema path, so a
// module's new action is held to the rule the day it is added.
func TestEveryActionIsRequestedByItsWords(t *testing.T) {
	s := builtinSchema(t)
	actions := s.Actions()
	if len(actions) < 6 {
		t.Fatalf("only %d actions in the model: the list is not being read", len(actions))
	}
	for _, a := range actions {
		var words []string
		want := config.Path{}
		for i, el := range a {
			// config and state are not typed, on the way to an action
			// as anywhere.
			if el.Name != "config" && el.Name != "state" {
				words = append(words, el.Name)
			}
			keyed := config.Elem{Name: el.Name}
			if i < len(a)-1 {
				// A list on the way is named by its keys, here each by
				// its own name.
				node, err := s.Resolve(append(append(config.Path{}, want...), config.Elem{Name: el.Name}))
				if err == nil && node.IsList() {
					keyed.Keys = map[string]string{}
					for _, k := range strings.Fields(node.Key) {
						keyed.Keys[k] = k
						words = append(words, k)
					}
				}
			}
			want = append(want, keyed)
		}
		r, err := requestTarget(s, nil, words, "")
		if err != nil {
			t.Errorf("request %s: %v", strings.Join(words, " "), err)
			continue
		}
		if r.path.String() != want.String() || r.input != "{}" {
			t.Errorf("request %s resolved to %s with %s, want %s", strings.Join(words, " "), r.path, r.input, want)
		}
	}
}

// A request over the wire: the keyed path, the input typed by the
// schema with the message among it, the output printed as a tree; `?`
// at each place; and what is refused before the call.
func TestRequest(t *testing.T) {
	f := &fake{actionOut: `{"dataplane-epoch":"2","pending-dataplane-restart":false}`}
	addr := serve(t, f, nil)
	ctx := context.Background()
	run := func(args ...string) (string, string, int) {
		return run(t, ctx, append([]string{"-addr", addr}, args...)...)
	}
	out, errw, code := run("request", "user-planes", "user-plane", "up-1", "restart-dataplane", "acknowledge-disruption", "true", "-m", "new launch settings")
	if code != 0 || out != "dataplane-epoch: 2\npending-dataplane-restart: false\n" {
		t.Fatalf("request: %d %q %s", code, out, errw)
	}
	if a := f.actions[0]; a.GetPath() != "/user-planes/user-plane[name=up-1]/restart-dataplane" ||
		a.GetInput() != `{"acknowledge-disruption": true, "message": "new launch settings"}` {
		t.Fatalf("the action sent: %v", a)
	}
	// An action with no input and a state node on its way.
	f.actionOut = `{"sessions-ended":2}`
	if _, errw, code := run("request", "subscriber-management", "l2tp", "tunnels", "tunnel", "l2tp-1", "clear"); code != 0 {
		t.Fatalf("a tunnel's clear: %d %s", code, errw)
	}
	if a := f.actions[1]; a.GetPath() != "/subscriber-management/l2tp/tunnels/tunnel[id=l2tp-1]/clear" || a.GetInput() != "{}" {
		t.Fatalf("the action sent: %v", a)
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"request", "?"}, "user-planes"},
		{[]string{"request", "user-planes", "user-plane", "?"}, "<name>"},
		{[]string{"request", "user-planes", "user-plane", "up-1", "?"}, "restart-dataplane  action"},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart-dataplane", "?"}, "acknowledge-disruption  true or false"},
	} {
		if out, errw, code := run(c.args...); code != 0 || !strings.Contains(out, c.want) {
			t.Errorf("%v: %d %q %s, want %q", c.args, code, out, errw, c.want)
		}
	}
	// `request ?` offers only what leads to an action.
	if out, _, _ := run("request", "?"); strings.Contains(out, "routing-policy") || strings.Contains(out, "system") {
		t.Errorf("request ? offers words that reach no action: %q", out)
	}

	sent := len(f.actions)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"request", "user-planes", "user-plane", "up-1"}, "name an action (restart-dataplane)"},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart"}, `has no action "restart": it has restart-dataplane`},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart-dataplane", "acknowledge-disruption"}, "in pairs"},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart-dataplane", "acknowledge-disruption", "maybe"}, "takes true or false"},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart-dataplane", "force", "true"}, `has no input "force": it takes acknowledge-disruption, message`},
		{[]string{"request", "system", "frob"}, `has no action "frob": it has none`},
		{[]string{"request", "user-planes", "user-plane", "up-1", "restart-dataplane", "-m"}, "-m needs its text"},
	} {
		_, errw, code := run(c.args...)
		if code == 0 || !strings.Contains(errw, c.want) {
			t.Errorf("%v: %d %q, want %q", c.args, code, errw, c.want)
		}
	}
	if len(f.actions) != sent {
		t.Fatal("a refused request reached the CP")
	}
}
