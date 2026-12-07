// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// OS-38 (ADR 0044 point 7): the frontend's closed set is the schema's
// counters block, read through the assembly by the names the code
// counts; the open-ended refusals and drops are the drops list.
func TestPppoeCountersAndDrops(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-chap", 7)
	c.open()
	// A PADI without a Service-Name tag is malformed (rfc2516 5.1).
	l.punt("ac-chap", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADI, 0, nil))
	if err := l.comp.AddProviders(l.fe.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, l.comp)
	tree, err := l.comp.State(context.Background(), nil, []config.Path{pppoeRoot})
	if err != nil {
		t.Fatal(err)
	}
	counters := "/subscriber-management/pppoe/statistics/state/counters/"
	for p, want := range map[string]string{
		counters + "pado-sent": "1", counters + "pads-sent": "1", counters + "padt-sent": "<absent>",
		"/subscriber-management/pppoe/drops/drop[reason=dropped: malformed padi]/state/count": "1",
	} {
		if got := leafOf(tree, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	counts, _ := l.fe.snapshot()
	for name, n := range counts {
		if got := leafOf(tree, counters+name); got != strconv.FormatUint(n, 10) {
			t.Errorf("counted %q reads %q in the tree, want %d", name, got, n)
		}
	}
}

// Every counter literal the package's source counts is a leaf of
// pppoe/statistics/state/counters.
func TestEveryCountedNameIsALeaf(t *testing.T) {
	names := countedNames(t, ".", "count")
	comp := startComponent(t)
	obj := map[string]any{}
	for _, n := range names {
		obj[n] = uint64(1)
	}
	if err := comp.AddProviders(literalProvider{obj}); err != nil {
		t.Fatal(err)
	}
	tree, err := comp.State(context.Background(), nil, []config.Path{pppoeRoot})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if got := leafOf(tree, "/subscriber-management/pppoe/statistics/state/counters/"+n); got != "1" {
			t.Errorf("counted name %q is not a leaf of the counters block", n)
		}
	}
}

type literalProvider struct{ obj map[string]any }

func (literalProvider) Prefix() config.Path { return pppoeRoot }
func (lp literalProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	return v.Merge(config.MustParsePath("/subscriber-management/pppoe/statistics/state"), map[string]any{"counters": lp.obj})
}

// waitConverged waits for every driver to apply the running
// generation, which the re-exports come from.
// waitConverged waits for every driver to apply the running generation.
// The lab never converges in the component's sense: the network
// instances reconciler places its entities on the fake placer, which
// remembers nothing, so every run places them again. The applied
// generation is the signal that matters, the state read re-exports
// from it.
func waitConverged(t *testing.T, comp *config.Component) {
	t.Helper()
	_, gen := comp.Datastore().Running()
	applied := func() bool {
		for _, st := range comp.Statuses() {
			if st.Generation != gen {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(3 * time.Second); !applied(); {
		if time.Now().After(deadline) {
			t.Fatalf("the drivers did not apply generation %d", gen)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// leafOf is a leaf's lexical in the tree, "<absent>" for none.
func leafOf(tree *config.Tree, p string) string {
	n, err := tree.Get(config.MustParsePath(p))
	if err != nil {
		return "<absent>"
	}
	return n.Lexical()
}

// countedNames is every string literal passed to a method named sel in
// the package's non-test sources, sorted and deduplicated. A
// Frame.count(tag) call takes no string, so the discovery codec's own
// count never matches.
func countedNames(t *testing.T, dir, sel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					return true
				}
				s, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || s.Sel.Name != sel {
					return true
				}
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					name, _ := strconv.Unquote(lit.Value)
					seen[name] = true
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
		t.Fatalf("no %s literal found under %s", sel, dir)
	}
	return names
}
