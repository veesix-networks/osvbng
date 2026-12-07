// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
)

// OS-38 (ADR 0044 point 7): the frontend's closed set is the schema's
// counters block, read through the assembly by the names the code
// counts; the open-ended refusals are the drops list, one entry per
// reason with its count; a reason embeds no name.
func TestFrontendCountersAndDrops(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	l.punt(t, "ac-unknown", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-unknown", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	tree, err := l.state(t, ipoeRoot)
	if err != nil {
		t.Fatal(err)
	}
	counters := "/subscriber-management/ipoe/statistics/state/counters/"
	for p, want := range map[string]string{
		counters + "dhcpv4-offers": "1", counters + "dhcpv4-acks": "1", counters + "dhcpv4-naks": "<absent>",
		"/subscriber-management/ipoe/drops/drop[reason=refused: circuit is not configured]/state/count":  "2",
		"/subscriber-management/ipoe/drops/drop[reason=refused: circuit is not configured]/state/reason": "refused: circuit is not configured",
	} {
		if got := leafOf(tree, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// Every name the frontend counted is a leaf the schema declares
	// (a miscounted name would be refused by the view and logged).
	counts, drops, _ := l.fe.snapshot()
	for name, n := range counts {
		if got := leafOf(tree, counters+name); got != strconv.FormatUint(n, 10) {
			t.Errorf("counted %q reads %q in the tree, want %d", name, got, n)
		}
	}
	for reason := range drops {
		if strings.Contains(reason, "ac-unknown") {
			t.Errorf("drop reason %q embeds a circuit", reason)
		}
	}
}

// Every counter literal the package's source counts is a leaf of
// ipoe/statistics/state/counters, so a name the schema does not know
// cannot sit unexercised in a branch no unit test reaches.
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
	tree, err := comp.State(context.Background(), nil, []config.Path{ipoeRoot})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if got := leafOf(tree, "/subscriber-management/ipoe/statistics/state/counters/"+n); got != "1" {
			t.Errorf("counted name %q is not a leaf of the counters block", n)
		}
	}
}

// literalProvider merges the given counters under the ipoe statistics.
type literalProvider struct{ obj map[string]any }

func (literalProvider) Prefix() config.Path { return ipoeRoot }
func (lp literalProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	return v.Merge(config.MustParsePath("/subscriber-management/ipoe/statistics/state"), map[string]any{"counters": lp.obj})
}

// countedNames is every string literal passed to a method named sel
// in the package's non-test sources ("dhcpv4-offers" in
// f.count("dhcpv4-offers")), sorted and deduplicated.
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

var _ = fmt.Sprint
