// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"
)

func loadConventions(t *testing.T, name, text string) error {
	t.Helper()
	_, err := Load(append(BaseModules(), Module{Name: name, YANG: text}), WithConventions())
	return err
}

// A module in the ADR 0030 shape loads with the conventions on; the
// datastore's own test module, which exercises choice, presence and
// if-feature on purpose, loads only without them.
func TestConventionsAcceptTheShape(t *testing.T) {
	if err := loadConventions(t, "oc", ocModule); err != nil {
		t.Fatal(err)
	}
	if err := loadConventions(t, "t", testModule); err == nil {
		t.Fatal("the construct-exercising test module passed the conventions")
	}
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule})); err != nil {
		t.Fatal(err)
	}
}

// One breach per rule, each refused with the rule's id (YM-24).
func TestConventionsRefuseEachBreach(t *testing.T) {
	head := `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b;
	  import osvbng-extensions { prefix osvbng; } import osvbng-types { prefix vt; }
	  organization "t"; contact "t"; description "t";
	  osvbng:version "0.1.0"; revision 2026-10-17 { description "t"; reference "t"; }`
	cases := []struct{ name, body, want string }{
		{"no description", `container a { container config { description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } }`, "YM-1"},
		{"top-level mandatory", `container a { description "a"; container config { description "c"; leaf x { type string; mandatory true; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } }`, "YM-2"},
		{"choice", `container a { description "a"; choice k { description "k"; leaf x { type string; description "x"; } } }`, "YM-14"},
		{"presence", `container a { description "a"; presence "on"; }`, "YM-14"},
		{"if-feature", `feature f; container a { description "a"; if-feature f; }`, "YM-14"},
		{"lowercase enum", `container a { description "a"; container config { description "c"; leaf x { type enumeration { enum lower { description "l"; } } description "x"; } } container state { config false; description "s"; leaf x { type enumeration { enum lower { description "l"; } } description "x"; } } }`, "YM-13"},
		{"lowercase identity", `identity lower { description "l"; }`, "YM-13"},
		{"unwrapped list", `container a { description "a"; container other { description "o"; } list port { key "name"; description "p"; leaf name { type leafref { path "../config/name"; } description "n"; } container config { description "c"; leaf name { type vt:name; description "n"; } } container state { config false; description "s"; leaf name { type vt:name; description "n"; } } } }`, "YM-10"},
		{"list name clashes with wrapper sibling", `container a { description "a"; container port { description "x"; } container ports { description "p"; list port { key "name"; description "p"; leaf name { type leafref { path "../config/name"; } description "n"; } container config { description "c"; leaf name { type vt:name; description "n"; } } container state { config false; description "s"; leaf name { type vt:name; description "n"; } } } } }`, "YM-10"},
		{"key not a leafref", `container ports { description "p"; list port { key "name"; description "p"; leaf name { type vt:name; description "n"; } container config { description "c"; leaf name { type vt:name; description "n"; } } container state { config false; description "s"; leaf name { type vt:name; description "n"; } } } }`, "YM-11"},
		{"list without config", `container ports { description "p"; list port { key "name"; description "p"; leaf name { type vt:name; description "n"; } } }`, "YM-11"},
		{"bare leaf in list entry", `container ports { description "p"; list port { key "name"; description "p"; leaf name { type leafref { path "../config/name"; } description "n"; } leaf stray { type string; description "s"; } container config { description "c"; leaf name { type vt:name; description "n"; } } container state { config false; description "s"; leaf name { type vt:name; description "n"; } } } }`, "YM-11"},
		{"bare leaf in container", `container a { description "a"; leaf stray { type string; description "s"; } container config { description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } }`, "YM-11"},
		{"config without state", `container a { description "a"; container config { description "c"; leaf x { type string; description "x"; } } }`, "YM-11"},
		{"state not re-exporting", `container a { description "a"; container config { description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf y { type string; description "y"; } } }`, "YM-11"},
		{"state config true", `container a { description "a"; container config { description "c"; leaf x { type string; description "x"; } } container state { description "s"; leaf x { type string; description "x"; } } }`, "YM-11"},
		{"structure inside config", `container a { description "a"; container config { description "c"; container deep { description "d"; } } container state { config false; description "s"; } }`, "YM-11"},
		{"config container config false", `container a { description "a"; container config { config false; description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } }`, "config container is config false"},
		{"structure inside config", `container a { description "a"; container config { description "c"; container deep { description "d"; } } container state { config false; description "s"; container deep { description "d"; } } }`, "config holds leaves only"},
		{"camel case identifier", `container a { description "a"; container config { description "c"; leaf myLeaf { type string; description "x"; } } container state { config false; description "s"; leaf myLeaf { type string; description "x"; } } }`, "YM-3"},
		{"state-only list keyed to config", `container sessions { config false; description "p"; list session { key "id"; description "s"; leaf id { type leafref { path "../config/id"; } description "i"; } container config { description "c"; leaf id { type string; description "i"; } } container state { description "s"; leaf id { type string; description "i"; } } } }`, "a config false list has no config container"},
		{"state-only list without state", `container sessions { config false; description "p"; list session { key "id"; description "s"; leaf id { type string; description "i"; } } }`, "list entry without a state container"},
		{"state-only key not a leafref to state", `container sessions { config false; description "p"; list session { key "id"; description "s"; leaf id { type string; description "i"; } container state { description "s"; leaf id { type string; description "i"; } } } }`, "must be a leafref to ../state/id"},
	}
	for _, c := range cases {
		err := loadConventions(t, "b", head+"\n"+c.body+"\n}")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %s, got %v", c.name, c.want, err)
		}
	}
	noVersion := `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b;
	  import osvbng-extensions { prefix osvbng; } revision 2026-10-17 { description "t"; } }`
	if err := loadConventions(t, "b", noVersion); err == nil || !strings.Contains(err.Error(), "YM-17") {
		t.Errorf("no version: %v", err)
	}
	headers := []struct{ name, text, want string }{
		{"prefix", `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix B_x; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; organization "o"; contact "c"; description "d"; revision 2026-10-17 { description "t"; reference "r"; } }`, "YM-3"},
		{"namespace", `module b { yang-version 1.1; namespace "urn:other:b"; prefix b; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; organization "o"; contact "c"; description "d"; revision 2026-10-17 { description "t"; reference "r"; } }`, "YM-3"},
		{"no organization", `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; contact "c"; description "d"; revision 2026-10-17 { description "t"; reference "r"; } }`, "YM-4"},
		{"no contact", `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; organization "o"; description "d"; revision 2026-10-17 { description "t"; reference "r"; } }`, "YM-4"},
		{"undescribed revision", `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; organization "o"; contact "c"; description "d"; revision 2026-10-17 { reference "r"; } }`, "YM-4"},
		{"unreferenced revision", `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b; import osvbng-extensions { prefix osvbng; } osvbng:version "0.1.0"; organization "o"; contact "c"; description "d"; revision 2026-10-17 { description "t"; } }`, "YM-4"},
	}
	for _, h := range headers {
		if err := loadConventions(t, "b", h.text); err == nil || !strings.Contains(err.Error(), h.want) {
			t.Errorf("%s: want %s, got %v", h.name, h.want, err)
		}
	}
}

// A state-only list keyed to ../state/<key> and a container of
// operational leaves inside state (OpenConfig's counters shape, the
// subscribers tree's shape) pass the conventions (YM-11).
func TestConventionsAcceptStateOnlyLists(t *testing.T) {
	head := `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b;
	  import osvbng-extensions { prefix osvbng; }
	  organization "t"; contact "t"; description "t";
	  osvbng:version "0.1.0"; revision 2026-10-17 { description "t"; reference "t"; }`
	body := `container sessions { config false; description "p"; list session { key "id"; description "s";
	  leaf id { type leafref { path "../state/id"; } description "i"; }
	  container state { description "s"; leaf id { type string; description "i"; }
	    container counters { description "c"; leaf in-octets { type uint64; description "o"; } } } } }`
	if err := loadConventions(t, "b", head+"\n"+body+"\n}"); err != nil {
		t.Fatal(err)
	}
}

// The OpenConfig key pattern in the tree: an entry created by path
// carries config/<key>; a body keyed only inside config names the
// entry; a mismatching config key is refused (YM-11).
func TestOpenConfigKeyPattern(t *testing.T) {
	s, err := Load(append(BaseModules(), Module{Name: "oc", YANG: ocModule}), WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	tree := NewTree(s)
	if err := tree.SetLexical(mustPath(t, "/ports/port[name=p1]/config/vlan"), "7"); err != nil {
		t.Fatal(err)
	}
	n, err := tree.Get(mustPath(t, "/ports/port[name=p1]/config/name"))
	if err != nil || n.Lexical() != "p1" {
		t.Fatalf("config/name not born with the entry: %v %v", n, err)
	}
	if err := tree.Validate(); err != nil {
		t.Fatalf("key leafref unsatisfied: %v", err)
	}
	v, _ := DecodeJSON([]byte(`{"ports": {"port": [{"config": {"name": "p2", "vlan": 8}}]}}`))
	if err := tree.MergeJSON(Path{}, v, false); err != nil {
		t.Fatal(err)
	}
	if n, err := tree.Get(mustPath(t, "/ports/port[name=p2]/name")); err != nil || n.Lexical() != "p2" {
		t.Fatalf("entry keyed from config/name: %v %v", n, err)
	}
	v, _ = DecodeJSON([]byte(`{"ports": {"port": [{"name": "p3", "config": {"name": "other"}}]}}`))
	if err := tree.MergeJSON(Path{}, v, false); err == nil || !strings.Contains(err.Error(), "YM-11") {
		t.Fatalf("mismatching config key accepted: %v", err)
	}
	if err := tree.SetLexical(mustPath(t, "/ports/port[name=p1]/config/name"), "zz"); err == nil {
		t.Fatal("config key changed under the entry")
	}
	if err := tree.SetLexical(mustPath(t, "/ports/port[name=p1]/config/name"), "p1"); err != nil {
		t.Fatalf("same value refused: %v", err)
	}

	// An absolute leafref across roots resolves against the whole
	// tree: dangling until the target leaf exists.
	if err := tree.SetLexical(mustPath(t, "/ports/port[name=p1]/config/uplink"), "host1"); err != nil {
		t.Fatal(err)
	}
	if err := tree.Validate(); err == nil || !strings.Contains(err.Error(), "host1") {
		t.Fatalf("dangling absolute leafref accepted: %v", err)
	}
	if err := tree.SetLexical(mustPath(t, "/system/config/hostname"), "host1"); err != nil {
		t.Fatal(err)
	}
	if err := tree.Validate(); err != nil {
		t.Fatalf("satisfied absolute leafref refused: %v", err)
	}
}
