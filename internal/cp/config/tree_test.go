// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"strings"
	"testing"
)

func TestPathRoundTrip(t *testing.T) {
	for _, s := range []string{"/", "/system", "/ports/port[name=a]", "/ports/port[index=1][name=a]/vlan", "/t:system/t:mtu"} {
		p, err := ParsePath(s)
		if err != nil {
			t.Fatal(err)
		}
		if p.String() != s {
			t.Fatalf("%q round-tripped as %q", s, p.String())
		}
	}
	for _, s := range []string{"system", "/a//b", "/a[x]", "/a[=1]", "/a[k=1"} {
		if _, err := ParsePath(s); err == nil {
			t.Fatalf("%q parsed", s)
		}
	}
}

func TestMergeSetGetAndKeys(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	if err := tr.MergeJSON(Path{}, mustJSON(t, `{"t:system":{"hostname":"bng1","mtu":9000,"dns":["10.0.0.2","10.0.0.1"],"big":"18446744073709551615"},
	  "ports":{"port":[{"name":"access0","index":1,"vlan":100},{"name":"core0","index":2}]}}`), true); err != nil {
		t.Fatal(err)
	}
	if n, err := tr.Get(mustPath(t, "/system/mtu")); err != nil || n.Lexical() != "9000" {
		t.Fatalf("mtu: %v %v", n, err)
	}
	if n, _ := tr.Get(mustPath(t, "/system/dns")); strings.Join(n.Values(), ",") != "10.0.0.1,10.0.0.2" {
		t.Fatalf("dns not sorted ordered-by system: %v", n.Values())
	}
	if n, err := tr.Get(mustPath(t, "/ports/port[name=core0]/index")); err != nil || n.Lexical() != "2" {
		t.Fatalf("core0 index: %v %v", n, err)
	}
	if err := tr.SetLexical(mustPath(t, "/ports/port[name=core0]/vlan"), "0200"); err != nil {
		t.Fatal(err)
	}
	if n, _ := tr.Get(mustPath(t, "/ports/port[name=core0]/vlan")); n.Lexical() != "200" {
		t.Fatalf("lexical not canonical: %q", n.Lexical())
	}
	if n, _ := tr.Get(mustPath(t, "/ports/port[name=core0]")); n.Path().String() != "/ports/port[name=core0]" {
		t.Fatalf("entry path %s", n.Path())
	}
	if err := tr.SetLexical(mustPath(t, "/system/mtu"), "10"); err == nil {
		t.Fatal("out-of-range accepted")
	}
	if err := tr.SetLexical(mustPath(t, "/system/st/up"), "true"); err == nil {
		t.Fatal("state leaf accepted as configuration")
	}
	if err := tr.SetLexical(mustPath(t, "/ports/port[name=core0]/name"), "x"); err == nil {
		t.Fatal("key set as a leaf accepted (CFG-22)")
	}
	if _, err := tr.Get(mustPath(t, "/system/e")); !errors.Is(err, ErrNoNode) {
		t.Fatalf("want ErrNoNode, got %v", err)
	}
}

func TestMergeRefusesKeyConflictAndStateAndUnknown(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	if err := tr.MergeJSON(mustPath(t, "/ports/port[name=a]"), mustJSON(t, `{"name":"b"}`), true); err == nil {
		t.Fatal("key conflict accepted (CFG-22)")
	}
	if err := tr.MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"index":3}]}`), true); err == nil {
		t.Fatal("entry without key accepted")
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"st":{"up":true}}`), true); err == nil {
		t.Fatal("state subtree accepted")
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"nope":1}`), true); !errors.Is(err, ErrNoSchemaNode) {
		t.Fatalf("unknown member: %v", err)
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"wrong:mtu":1500}`), true); !errors.Is(err, ErrNoSchemaNode) {
		t.Fatalf("wrong module prefix: %v", err)
	}
}

func TestReplaceAndDeleteSemantics(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	if err := tr.MergeJSON(Path{}, mustJSON(t, `{"system":{"hostname":"bng1","mtu":9000,"b":true},
	  "ports":{"port":[{"name":"a","index":1},{"name":"b","index":2}]}}`), false); err != nil {
		t.Fatal(err)
	}
	// Replace on a container drops omitted leaves (CFG-19).
	if err := tr.ReplaceJSON(mustPath(t, "/system"), mustJSON(t, `{"hostname":"bng2"}`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Get(mustPath(t, "/system/mtu")); !errors.Is(err, ErrNoNode) {
		t.Fatal("mtu survived a replace that omitted it")
	}
	// Replace on a collection removes entries not supplied (CFG-19).
	if err := tr.ReplaceJSON(mustPath(t, "/ports/port"), mustJSON(t, `[{"name":"c","index":3}]`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Get(mustPath(t, "/ports/port[name=a]")); !errors.Is(err, ErrNoNode) {
		t.Fatal("entry a survived a list replace")
	}
	// {} on a list entry is refused (CFG-20); null is refused.
	if err := tr.ReplaceJSON(mustPath(t, "/ports/port[name=c]"), mustJSON(t, `{}`), false); err == nil {
		t.Fatal("replace with {} accepted")
	}
	if err := tr.ReplaceJSON(mustPath(t, "/system/hostname"), nil, false); err == nil {
		t.Fatal("replace with null accepted")
	}
	// Update cannot delete (CFG-21): merging {} changes nothing.
	if err := tr.MergeJSON(mustPath(t, "/ports/port[name=c]"), mustJSON(t, `{}`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Get(mustPath(t, "/ports/port[name=c]/index")); err != nil {
		t.Fatal("update with {} deleted a leaf")
	}
	// Delete: missing silently accepted, keyed, partial-key wildcard, whole list (CFG-23).
	if err := tr.Delete(mustPath(t, "/system/mtu")); err != nil {
		t.Fatal(err)
	}
	if err := tr.MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"name":"d","index":3},{"name":"e","index":4}]}`), false); err != nil {
		t.Fatal(err)
	}
	if err := tr.Delete(mustPath(t, "/ports/port[name=d]")); err != nil {
		t.Fatal(err)
	}
	if n, _ := tr.Get(mustPath(t, "/ports/port")); len(n.Entries()) != 2 {
		t.Fatalf("entries after keyed delete: %d", len(n.Entries()))
	}
	if err := tr.Delete(mustPath(t, "/ports/port")); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Get(mustPath(t, "/ports/port")); !errors.Is(err, ErrNoNode) {
		t.Fatal("list survived delete")
	}
	if err := tr.Delete(mustPath(t, "/nope")); !errors.Is(err, ErrNoSchemaNode) {
		t.Fatalf("delete of an invalid path: %v", err)
	}
}

func TestDiffAndClone(t *testing.T) {
	s := loadTest(t)
	a := NewTree(s)
	if err := a.MergeJSON(Path{}, mustJSON(t, `{"system":{"hostname":"bng1","mtu":1500,"dns":["10.0.0.1"]},
	  "ports":{"port":[{"name":"a","index":1},{"name":"b","index":2}]}}`), false); err != nil {
		t.Fatal(err)
	}
	b := a.Clone()
	if err := b.SetLexical(mustPath(t, "/system/mtu"), "9000"); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(mustPath(t, "/ports/port[name=a]")); err != nil {
		t.Fatal(err)
	}
	if err := b.MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"name":"c","index":3}]}`), false); err != nil {
		t.Fatal(err)
	}
	if err := b.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"dns":["10.0.0.2"],"b":true}`), false); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.Get(mustPath(t, "/system/mtu")); n.Lexical() != "1500" {
		t.Fatal("clone shares state with the original")
	}
	got := []string{}
	for _, c := range a.Diff(b) {
		got = append(got, c.Op.String()+" "+c.Path.String())
	}
	want := []string{
		"delete /ports/port[name=a]",
		"create /ports/port[name=c]",
		"create /system/b",
		"update /system/dns",
		"update /system/mtu",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("diff\n got %v\nwant %v", got, want)
	}
	if len(b.Diff(b)) != 0 {
		t.Fatal("self diff not empty")
	}
}

// RFC 7950 7.8.7: a list that is ordered-by user keeps the order its
// entries were created in (a RADIUS group's failover order), through
// a clone and on encode; a list ordered by system sorts by key.
func TestUserOrderedListKeepsCreationOrder(t *testing.T) {
	const ord = `module tord {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:tord";
  prefix tord;
  revision 2026-10-19 { description "test"; }
  container servers {
    list server { key "address"; ordered-by user; leaf address { type string; } leaf w { type uint8; } }
    list sorted { key "address"; leaf address { type string; } }
  }
}`
	s := loadTest(t, Module{Name: "tord", YANG: ord})
	tr := NewTree(s)
	js := `{"tord:servers":{"server":[{"address":"b","w":1},{"address":"a","w":2}],"sorted":[{"address":"b"},{"address":"a"}]}}`
	if err := tr.MergeJSON(Path{}, mustJSON(t, js), true); err != nil {
		t.Fatal(err)
	}
	order := func(tr *Tree, list string) string {
		n, err := tr.Get(mustPath(t, "/servers/"+list))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, en := range n.Entries() {
			names = append(names, en.Child("address").Lexical())
		}
		return strings.Join(names, ",")
	}
	if order(tr, "server") != "b,a" || order(tr, "sorted") != "a,b" {
		t.Fatalf("orders %s %s", order(tr, "server"), order(tr, "sorted"))
	}
	// A later merge adds to the end and keeps what exists in place.
	if err := tr.MergeJSON(Path{}, mustJSON(t, `{"tord:servers":{"server":[{"address":"a","w":3},{"address":"c","w":4}]}}`), true); err != nil {
		t.Fatal(err)
	}
	if order(tr, "server") != "b,a,c" || order(tr.Clone(), "server") != "b,a,c" {
		t.Fatalf("after the merge %s, clone %s", order(tr, "server"), order(tr.Clone(), "server"))
	}
	b, err := tr.JSONBytes(mustPath(t, "/servers/server"), false, false)
	if err != nil || !strings.HasPrefix(string(b), `[{"address":"b"`) || !strings.Contains(string(b), `{"address":"c"`) {
		t.Fatalf("encoded %s %v", b, err)
	}
}
