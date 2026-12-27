// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// What a `request` cannot be resolved to is said before anything is
// sent: a place the model does not have, a list of several keys given
// too few, an action the node does not have asked about with `?`, and
// a message for an action that takes none. `?` says a list on the way
// to an action is one, and by what it is named.
func TestARequestThatCannotBeResolvedIsRefused(t *testing.T) {
	s := builtinSchema(t)
	words := strings.Fields
	nowhere := config.Path{{Name: "crate"}}
	if _, _, _, err := walkToAction(s, nowhere, nil); err == nil {
		t.Error("a walk from a place the model does not have")
	}
	if _, err := requestTarget(s, nowhere, words("restart-dataplane"), ""); err == nil {
		t.Error("a request from a place the model does not have")
	}
	if _, err := requestCandidates(s, nowhere, nil); err == nil {
		t.Error("? from a place the model does not have")
	}
	if _, err := requestTarget(s, nil, words("user-planes user-plane up-1 load receive-spreads receive-spread access0"), ""); err == nil ||
		!strings.Contains(err.Error(), "receive-spread is named by") || !strings.Contains(err.Error(), "1 of 2 given") {
		t.Errorf("one key of two: %v", err)
	}
	if _, err := requestCandidates(s, nil, words("user-planes user-plane up-1 relaunch")); err == nil ||
		!strings.Contains(err.Error(), `user-planes user-plane up-1 has no action "relaunch": it has`) {
		t.Errorf("? after what is no action: %v", err)
	}
	if _, err := requestTarget(s, nil, words("subscriber-management l2tp tunnels tunnel t-1 clear"), "why"); err == nil ||
		!strings.Contains(err.Error(), `clear has no input "message": it takes none`) {
		t.Errorf("a message for an action that takes none: %v", err)
	}
	cs, err := requestCandidates(s, nil, words("user-planes"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cs {
		found = found || c.word == "user-plane" && c.what == "list by name"
	}
	if !found {
		t.Errorf("? at user-planes: %+v", cs)
	}
}

// An action the CP refuses, or answers with what is no JSON, is the
// command's error.
func TestARequestTheCPRefusesFails(t *testing.T) {
	f := &fake{actionErr: status.Error(codes.FailedPrecondition, "the user plane is not associated")}
	addr := serve(t, f, nil)
	args := []string{"-addr", addr, "request", "user-planes", "user-plane", "up-1", "restart-dataplane"}
	if _, errw, code := run(t, context.Background(), args...); code != 1 || !strings.Contains(errw, "the user plane is not associated") {
		t.Errorf("a refused action: %d %q", code, errw)
	}
	f.mu.Lock()
	f.actionErr, f.actionOut = nil, "{"
	f.mu.Unlock()
	if _, errw, code := run(t, context.Background(), args...); code != 1 || !strings.Contains(errw, "the CP's output") {
		t.Errorf("an output that is no JSON: %d %q", code, errw)
	}
}
