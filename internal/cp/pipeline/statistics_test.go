// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// OS-38 (ADR 0044 point 7): the core's closed set is the schema's
// counters block under subscriber-management/statistics, the events
// and reports it could not act on its drops list, both read through
// the assembly; a read of the subscribers list reaches the provider
// and it answers nothing there.
func TestCoreCountersAndDrops(t *testing.T) {
	sr := newStateRig(t)
	if err := sr.comp.AddProviders(sr.p.StatisticsProvider()); err != nil {
		t.Fatal(err)
	}
	sr.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: "sess-nobody", Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	sr.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: "sess-nobody", Type: upv1.SessionEvent_TYPE_QUOTA_EXHAUSTED}})
	sr.p.count("keepalive-timeouts")
	leaf := sr.read(t, "/subscriber-management")
	counters := "/subscriber-management/statistics/state/counters/"
	for p, want := range map[string]string{
		counters + "keepalive-timeouts": "1", counters + "baseline-folds": "<absent>",
		"/subscriber-management/drops/drop[reason=keepalive timeout for a session not on record]/state/count":  "1",
		"/subscriber-management/drops/drop[reason=keepalive timeout for a session not on record]/state/reason": "keepalive timeout for a session not on record",
		"/subscriber-management/drops/drop[reason=session event ignored: TYPE_QUOTA_EXHAUSTED]/state/count":    "1",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if got := sr.read(t, "/subscriber-management/subscribers")(counters + "keepalive-timeouts"); got != "<absent>" {
		t.Fatalf("a read of the subscribers rendered the core's counters: %q", got)
	}
}

// ADR 0010 (CPRi discipline, counters in both directions): the frames
// the CPRi server shed on their way to a UP are a reason of the drops
// list once there is one, and no entry while there is none.
func TestInjectDropsAreInTheDropsList(t *testing.T) {
	sr := newStateRig(t)
	if err := sr.comp.AddProviders(sr.p.StatisticsProvider()); err != nil {
		t.Fatal(err)
	}
	var shed uint64
	sr.p.CountInjectDrops(func() uint64 { return shed })
	at := "/subscriber-management/drops/drop[reason=frame to the user plane dropped: send queue full]/state/count"
	if got := sr.read(t, "/subscriber-management")(at); got != "<absent>" {
		t.Fatalf("nothing shed, and the drops list holds %q", got)
	}
	shed = 7
	if got := sr.read(t, "/subscriber-management")(at); got != "7" {
		t.Fatalf("seven frames shed, the drops list holds %q", got)
	}
}

// Every counter literal the core's source counts, by p.count or by a
// p.counts index under the mutex, is a leaf of the counters block.
func TestEveryCountedNameIsALeaf(t *testing.T) {
	names := countedNames(t, ".")
	comp := startComponent(t)
	obj := map[string]any{}
	for _, n := range names {
		obj[n] = uint64(1)
	}
	if err := comp.AddProviders(literalProvider{obj}); err != nil {
		t.Fatal(err)
	}
	tree, err := comp.State(context.Background(), nil, []config.Path{smRoot})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		node, err := tree.Get(config.MustParsePath("/subscriber-management/statistics/state/counters/" + n))
		if err != nil || node.Lexical() != "1" {
			t.Errorf("counted name %q is not a leaf of the counters block", n)
		}
	}
}

type literalProvider struct{ obj map[string]any }

func (literalProvider) Prefix() config.Path { return smRoot }
func (lp literalProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	return v.Merge(StatisticsPath(smRoot), map[string]any{"counters": lp.obj})
}

// countedNames is every string literal the non-test sources pass to a
// method named count or index a field named counts by.
func countedNames(t *testing.T, dir string) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	literal := func(e ast.Expr) {
		if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			name, _ := strconv.Unquote(lit.Value)
			seen[name] = true
		}
	}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "count" && len(x.Args) == 1 {
						literal(x.Args[0])
					}
				case *ast.IndexExpr:
					if s, ok := x.X.(*ast.SelectorExpr); ok && s.Sel.Name == "counts" {
						literal(x.Index)
					}
				}
				return true
			})
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no counted literal found under %s", dir)
	}
	return names
}

// OS-36 (ADR 0044 point 9; design/operational-state.md "The session
// counts in the model"): the counts list is a group-by of the
// subscribers list over status, access-protocol, resilience-group and
// forwarding-member, with a session, an admission in flight and an
// ending whose Stop is pending side by side, and the counts sum to the
// list's length. A read that does not cover the counts never walks
// the records for them.
func TestSessionCountsGroupTheList(t *testing.T) {
	sr := newStateRig(t)
	if err := sr.comp.AddProviders(sr.p.StateProvider(), sr.p.StatisticsProvider()); err != nil {
		t.Fatal(err)
	}
	sr.online(t, "ac-1", key1, AuthResult{Username: "alice"})
	sr.online(t, "ac-g", "ac-g/02:00:00:00:00:07", AuthResult{Username: "carol"})
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	if _, err := sr.fe.fctx.Admit("ac-g/02:00:00:00:00:09", "02:00:00:00:00:09", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	keyT := "ac-timed/02:00:00:00:00:02"
	sr.online(t, "ac-timed", keyT, AuthResult{Username: "bob"})
	if err := sr.p.Terminate(keyT, userRequest); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list, err := sr.comp.State(ctx, nil, []config.Path{SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	subs, err := list.Get(config.MustParsePath("/subscriber-management/subscribers/subscriber"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{}
	leaf := func(n *config.Node, name string) string {
		if c := n.Child(name); c != nil {
			return c.Lexical()
		}
		return ""
	}
	for _, en := range subs.Entries() {
		st := en.Child("state")
		// The identityref reads module-qualified; the count carries the
		// identity's name, what a label wants.
		_, proto, _ := strings.Cut(leaf(st, "access-protocol"), ":")
		want[strings.Join([]string{leaf(st, "status"), proto, leaf(st, "resilience-group"), leaf(st, "forwarding-member")}, "|")]++
	}
	if len(subs.Entries()) != 4 || len(want) < 3 {
		t.Fatalf("the rig holds %d entries in %d combinations: %v", len(subs.Entries()), len(want), want)
	}
	tree, err := sr.comp.State(ctx, nil, []config.Path{sessionsPath})
	if err != nil {
		t.Fatal(err)
	}
	counts, err := tree.Get(config.MustParsePath("/subscriber-management/statistics/sessions/session-count"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, en := range counts.Entries() {
		st := en.Child("state")
		n, err := strconv.Atoi(leaf(st, "count"))
		if err != nil {
			t.Fatal(err)
		}
		k := strings.Join([]string{leaf(st, "status"), leaf(st, "access-protocol"), leaf(st, "resilience-group"), leaf(st, "user-plane")}, "|")
		got[k] += n
		// The entry is addressable by its keys, the empty ones included,
		// which is how a gNMI path names it.
		if _, err := tree.Get(en.Path()); err != nil {
			t.Fatalf("entry %s: %v", en.Path(), err)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("counts %v, want the list's group-by %v", got, want)
	}
	if v := sr.read(t, "/subscriber-management/drops"); v("/subscriber-management/statistics/sessions/session-count") != "<absent>" {
		t.Fatal("a read of the drops rendered the session counts")
	}
}
