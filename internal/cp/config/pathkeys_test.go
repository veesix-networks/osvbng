// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"strings"
	"testing"
)

// gnmi-path-strings.md: a key's value runs to its closing bracket and
// may hold a "/" or a "[" as it is; "Only ] and \ characters must be
// escaped". The elements were split on every "/" first, so a value
// with one in it (a prefix, "Ethernet1/2/3") was an unterminated key.
func TestAKeyValueMayHoldASlashAndEscapesItsBracket(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"/ports/port[name=Ethernet1/2/3]/vlan": {"name": "Ethernet1/2/3"},
		"/ports/port[name=10.0.0.0/24]":        {"name": "10.0.0.0/24"},
		"/ports/port[name=[]":                  {"name": "["},
		`/ports/port[name=\]]`:                 {"name": "]"},
		`/ports/port[name=[\\\]]`:              {"name": `[\]`},
		`/ports/port[name=a\b]`:                {"name": `a\b`},
		"/ports/port[index=1][name=a/b]/vlan":  {"index": "1", "name": "a/b"},
	} {
		p, err := ParsePath(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		el := p[1]
		if len(el.Keys) != len(want) {
			t.Fatalf("%s: keys %v, want %v", in, el.Keys, want)
		}
		for k, v := range want {
			if el.Keys[k] != v {
				t.Fatalf("%s: key %s is %q, want %q", in, k, el.Keys[k], v)
			}
		}
		// What is printed parses back to the same keys.
		again, err := ParsePath(p.String())
		if err != nil {
			t.Fatalf("%s printed as %s, which does not parse: %v", in, p.String(), err)
		}
		for k, v := range want {
			if again[1].Keys[k] != v {
				t.Fatalf("%s printed as %s: key %s came back %q", in, p.String(), k, again[1].Keys[k])
			}
		}
	}
	for _, bad := range []string{"/a[k=v", "/a[k=v]x", "/a[k=v]/", "/a[]", "/a[k=v][", "/a/"} {
		if _, err := ParsePath(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
}

// rfc7950 9.13.4 names one entry of a leaf-list by a predicate on ".";
// ADR 0121 point 6: that entry is deleted and the others stay, the
// value compared in its canonical form, an absent one is done, and the
// last one takes the leaf-list with it.
func TestOneEntryOfALeafListIsDeleted(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	if err := tr.MergeJSON(Path{}, mustJSON(t, `{"t:system":{"hostname":"bng1","dns":["10.0.0.1","10.0.0.2","10.0.0.3"]}}`), true); err != nil {
		t.Fatal(err)
	}
	values := func() string {
		n, err := tr.Get(mustPath(t, "/system/dns"))
		if err != nil {
			return "gone"
		}
		return strings.Join(n.Values(), ",")
	}
	if err := tr.Delete(mustPath(t, "/system/dns[.=10.0.0.2]")); err != nil {
		t.Fatal(err)
	}
	if got := values(); got != "10.0.0.1,10.0.0.3" {
		t.Fatalf("after one entry was deleted: %s", got)
	}
	if err := tr.Delete(mustPath(t, "/system/dns[.=10.0.0.9]")); err != nil || values() != "10.0.0.1,10.0.0.3" {
		t.Fatalf("an absent entry: %v, %s", err, values())
	}
	if err := tr.Delete(mustPath(t, "/system/dns[.=not-an-address]")); err == nil {
		t.Fatal("a value the type refuses was taken for an entry")
	}
	for _, v := range []string{"10.0.0.1", "10.0.0.3"} {
		if err := tr.Delete(mustPath(t, "/system/dns[.="+v+"]")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tr.Get(mustPath(t, "/system/dns")); !errors.Is(err, ErrNoNode) {
		t.Fatalf("the leaf-list outlived its last entry: %s", values())
	}
	// The predicate names an entry of a leaf-list and nothing else.
	for _, bad := range []string{"/system/hostname[.=bng1]", "/system/dns[.=10.0.0.1][x=1]", "/ports/port[.=a]"} {
		if _, err := s.Resolve(mustPath(t, bad)); err == nil {
			t.Fatalf("%s resolved", bad)
		}
	}
}

// A commit that changes nothing makes no generation and answers with
// the one running; the next commit that does change something is the
// next number, with no gap.
func TestACommitWithNoChangeMakesNoGeneration(t *testing.T) {
	d := openTest(t, NewMemory(10))
	set := func(host string) *Generation {
		t.Helper()
		g, err := d.Transaction(CommitRequest{Principal: "gnmi"}, func(tr *Tree) error {
			return tr.SetLexical(mustPath(t, "/system/hostname"), host)
		})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	first := set("bng1")
	again := set("bng1")
	if again.Number != first.Number || d.RunningGeneration() != first.Number || len(d.History()) != 1 {
		t.Fatalf("the same configuration committed twice: generations %d then %d, %d in the history", first.Number, again.Number, len(d.History()))
	}
	if next := set("bng2"); next.Number != first.Number+1 {
		t.Fatalf("the next change is generation %d, want %d", next.Number, first.Number+1)
	}
}
