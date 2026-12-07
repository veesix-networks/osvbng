// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"strings"
	"testing"
)

// edgeModule holds the YANG shapes the main test module does not: a
// top-level list, a two-key list, the scalar types with refusals, a
// mandatory choice, min-elements, leaf-lists of leafrefs and unions, a
// shorthand case, an rpc and a notification. Everything that could
// make an empty tree invalid sits under a presence container.
const edgeModule = `module edge {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:edge";
  prefix edge;
  feature pf;
  list item { key "id"; leaf id { type string; } }
  container pairs {
    list pair {
      key "a b"; unique "sub/x";
      leaf a { type string; } leaf b { type uint8; } leaf v { type string; }
      container sub { leaf x { type string; } }
    }
  }
  container vals {
    leaf en { type enumeration { enum one; enum two; } }
    leaf bin { type binary { length "1..2"; } }
    leaf-list ul { type union { type uint16; type string; } }
    leaf ub { type union { type boolean; type string; } }
    leaf ue { type union { type empty; type string; } }
    leaf big { type uint64; }
    leaf-list plain { type string; }
    leaf pf { type string; if-feature "edge:pf"; }
    leaf ct { type string; config true; }
    leaf badd { type uint8; default "abc"; }
  }
  container opt {
    presence "on";
    container need {
      choice m { mandatory true; case a { leaf x { type string; } } case b { leaf y { type string; } } }
    }
    container minl { list l { key "k"; min-elements 2; leaf k { type string; } } }
    container needl { list l { key "k"; min-elements 1; leaf k { type string; } } }
  }
  container refs {
    leaf-list names { type string; }
    leaf-list lrefs { type leafref { path "../names"; } }
    choice c { case a { leaf r { type leafref { path "../names"; } } } }
    choice sh { leaf s1 { type string; } leaf s2 { type string; } }
  }
  rpc r { }
  notification n { }
}`

func edgeTree(t *testing.T) *Tree {
	t.Helper()
	return NewTree(loadTest(t, Module{Name: "edge", YANG: edgeModule}))
}

func merge(t *testing.T, tr *Tree, path, js string) error {
	t.Helper()
	return tr.MergeJSON(mustPath(t, path), mustJSON(t, js), false)
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
}

func TestEdgeSchemaLoadsAndPrunes(t *testing.T) {
	s := loadTest(t, Module{Name: "edge", YANG: edgeModule})
	if _, err := s.Resolve(mustPath(t, "/r")); err == nil {
		t.Fatal("rpc survived as a data node")
	}
	if _, err := s.Resolve(mustPath(t, "/vals/pf")); err == nil {
		t.Fatal("feature-gated leaf present without the feature")
	}
	if _, err := s.Resolve(mustPath(t, "/refs/s1")); err != nil {
		t.Fatalf("shorthand case: %v", err)
	}
	if _, err := s.Resolve(mustPath(t, "/ports/port[name=a][index=1]")); err == nil {
		t.Fatal("too many keys accepted")
	}
	tr := NewTree(s)
	if err := merge(t, tr, "/item", `[{"id":"1"}]`); err != nil {
		t.Fatal(err)
	}
	var paths []string
	tr.Leaves(mustPath(t, "/item"), func(p Path, _ *Node) { paths = append(paths, p.String()) })
	if len(paths) != 1 || paths[0] != "/item[id=1]/id" {
		t.Fatalf("top-level list entry path: %v", paths)
	}
	if en, err := tr.Get(mustPath(t, "/item[id=1]")); err != nil || en.Path().String() != "/item[id=1]" {
		t.Fatalf("entry path: %v %v", en, err)
	}
	// Diffs name leaf-list values and leave containers without text.
	before := tr.Clone()
	if err := merge(t, tr, "/vals", `{"plain":["a","b"]}`); err != nil {
		t.Fatal(err)
	}
	changes := before.Diff(tr)
	found := false
	for _, c := range changes {
		if c.Path.String() == "/vals/plain" && c.New == "a b" {
			found = true
		}
	}
	if !found {
		t.Fatalf("leaf-list change not described: %+v", changes)
	}
	// A default no value parser accepts is left out rather than
	// reported.
	if err := merge(t, tr, "/vals", `{"en":"one"}`); err != nil {
		t.Fatal(err)
	}
	v, err := tr.EncodeJSON(mustPath(t, "/vals"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v.(map[string]any)["badd"]; ok {
		t.Fatal("unparseable default reported")
	}
}

func TestSchemaRefusals(t *testing.T) {
	head := `module r { yang-version 1.1; namespace "urn:r"; prefix r; `
	cases := map[string]string{
		"missing import":     head + `import nope { prefix n; } leaf a { type string; } }`,
		"leafref in union":   head + `leaf a { type string; } leaf b { type union { type leafref { path "../a"; } type string; } } }`,
		"bad union member":   head + `leaf b { type union { type instance-identifier; type string; } } }`,
		"leafref above root": head + `leaf b { type leafref { path "../../a"; } } }`,
		"leafref to a node":  head + `container c { leaf a { type string; } } leaf b { type leafref { path "../c"; } } }`,
		"leafref to leafref": head + `leaf a { type string; } leaf b { type leafref { path "../a"; } } leaf c { type leafref { path "../b"; } } }`,
		"unknown prefix":     head + `leaf x { type string; nope:e "v"; } }`,
		"augment min list":   head + `import t { prefix t; } augment "/t:system" { list l { key "k"; min-elements 1; leaf k { type string; } } } }`,
	}
	for name, text := range cases {
		mods := append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "r", YANG: text})
		if _, err := Load(mods); !errors.Is(err, ErrSchema) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Load([]Module{{Name: "x", YANG: `module y { yang-version 1.1; namespace "urn:y"; prefix y; }`}}); err == nil || !strings.Contains(err.Error(), "declares another name") {
		t.Fatalf("name mismatch: %v", err)
	}
	// A module may use its own extension under its own prefix.
	own := head + `extension e { argument a; } leaf x { type string; r:e "v"; } }`
	if _, err := Load(append(BaseModules(), Module{Name: "r", YANG: own})); err != nil {
		t.Fatalf("own extension: %v", err)
	}
	// The feature turned on keeps the leaf.
	s, err := Load(append(BaseModules(), Module{Name: "edge", YANG: edgeModule}), WithFeatures("pf"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(mustPath(t, "/vals/pf")); err != nil {
		t.Fatalf("feature on: %v", err)
	}
}

func TestTreeRefusalsOnPathsAndShapes(t *testing.T) {
	tr := edgeTree(t)
	if err := merge(t, tr, "/pairs/pair", `[{"a":"x","b":1,"v":"p"},{"a":"x","b":2},{"a":"y","b":1}]`); err != nil {
		t.Fatal(err)
	}
	bad := "/pairs/pair[a=x][b=bad]"
	if _, err := tr.Get(mustPath(t, bad)); err == nil {
		t.Fatal("get with a key that is not a uint8")
	}
	wantErr(t, tr.SetLexical(mustPath(t, "/nope"), "x"), "no such schema node")
	wantErr(t, tr.SetLexical(mustPath(t, "/vals"), "x"), "not a leaf")
	wantErr(t, tr.SetLexical(mustPath(t, bad+"/v"), "x"), "not a valid uint8")
	wantErr(t, merge(t, tr, "/system/st", `{"up":true}`), "state, not configuration")
	wantErr(t, merge(t, tr, bad, `{"v":"x"}`), "not a valid uint8")
	wantErr(t, tr.MergeJSON(Path{}, "str", false), "root takes an object")
	wantErr(t, merge(t, tr, "/vals/plain", `"x"`), "leaf-list takes an array")
	wantErr(t, merge(t, tr, "/pairs/pair", `{}`), "list takes an array")
	wantErr(t, merge(t, tr, "/pairs/pair", `["x"]`), "list entries are objects")
	wantErr(t, merge(t, tr, "/pairs/pair", `[{"a":"z","b":1,"v":7}]`), "needs a JSON string")
	wantErr(t, merge(t, tr, "/pairs/pair", `[{"a":"z","b":"many"}]`), "not a valid uint8")
	wantErr(t, merge(t, tr, "/vals", `"x"`), "container takes an object")
	if err := tr.MergeJSON(mustPath(t, "/pairs/pair"), mustJSON(t, `[{"edge:a":"q","edge:b":3}]`), true); err != nil {
		t.Fatalf("module-qualified keys: %v", err)
	}
	wantErr(t, tr.ReplaceJSON(mustPath(t, "/nope"), nil, false), "no such schema node")
	wantErr(t, tr.ReplaceJSON(mustPath(t, "/pairs/pair"), mustJSON(t, `{}`), false), "takes an array")
	wantErr(t, tr.ReplaceJSON(mustPath(t, bad), mustJSON(t, `{"v":"x"}`), false), "not a valid uint8")

	// Deletes: a subset of keys removes every matching entry, an
	// unknown key name or a bad value is refused, the root resets.
	if err := tr.Delete(mustPath(t, "/pairs/pair[a=x]")); err != nil {
		t.Fatal(err)
	}
	// Entries z and q arrived with the refused merges above (the entry
	// is created before its bad leaf is seen; a transaction's clone
	// absorbs that), so y, z and q remain.
	n, _ := tr.Get(mustPath(t, "/pairs/pair"))
	if len(n.Entries()) != 3 {
		t.Fatalf("entries after subset delete: %d", len(n.Entries()))
	}
	for _, en := range n.Entries() {
		if en.Child("a").Lexical() == "x" {
			t.Fatal("an entry with a=x survived the subset delete")
		}
	}
	wantErr(t, tr.Delete(mustPath(t, "/pairs/pair[c=1]")), "has no key c")
	wantErr(t, tr.Delete(mustPath(t, "/pairs/pair[b=bad]")), "not a valid uint8")
	wantErr(t, tr.Delete(mustPath(t, bad)), "not a valid uint8")
	wantErr(t, tr.Delete(mustPath(t, bad+"/v")), "not a valid uint8")
	wantErr(t, tr.Delete(mustPath(t, "/nope/x")), "no such schema node")
	if err := tr.Delete(Path{}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Get(mustPath(t, "/pairs")); !errors.Is(err, ErrNoNode) {
		t.Fatalf("root delete left %v", err)
	}
}

func TestScalarRefusalsAndForms(t *testing.T) {
	tr := edgeTree(t)
	wantErr(t, merge(t, tr, "/system/mtu", `true`), "needs a number")
	wantErr(t, merge(t, tr, "/system/dec", `true`), "decimal64 needs a number")
	wantErr(t, merge(t, tr, "/system/hostname", `1`), "needs a JSON string")
	wantErr(t, tr.SetLexical(mustPath(t, "/system/b"), "maybe"), "not a boolean")
	wantErr(t, tr.SetLexical(mustPath(t, "/vals/en"), "three"), "is not one of")
	wantErr(t, merge(t, tr, "/vals/en", `1`), "is not one of")
	wantErr(t, merge(t, tr, "/system/flags", `1`), "bits needs a string")
	wantErr(t, merge(t, tr, "/vals/bin", `1`), "needs a base64 string")
	wantErr(t, merge(t, tr, "/vals/bin", `"!!"`), "is not base64")
	wantErr(t, merge(t, tr, "/vals/bin", `"AAAA"`), "length 3 is outside")
	if err := merge(t, tr, "/vals/bin", `"AQ=="`); err != nil {
		t.Fatal(err)
	}
	wantErr(t, tr.SetLexical(mustPath(t, "/system/e"), "x"), "empty takes no value")
	if err := tr.SetLexical(mustPath(t, "/system/e"), ""); err != nil {
		t.Fatal(err)
	}
	wantErr(t, merge(t, tr, "/system/id", `1`), "identityref needs a string")
	wantErr(t, merge(t, tr, "/system/u", `{}`), "no union member accepts")
	wantErr(t, tr.SetLexical(mustPath(t, "/system/mtu"), "+"), "not a valid uint16")
	wantErr(t, tr.SetLexical(mustPath(t, "/system/mtu"), "-x"), "not a valid uint16")
	if err := merge(t, tr, "/vals", `{"ub":true,"ue":[null],"big":"5","ul":["7","x"]}`); err != nil {
		t.Fatal(err)
	}
	if err := merge(t, tr, "/system/id", `"a1"`); err != nil {
		t.Fatal(err)
	}
	// Plain JSON renders identities unqualified and a leaf-list of
	// unions member by member.
	v, err := tr.EncodeJSON(mustPath(t, "/system/id"), false, false)
	if err != nil || v != "a1" {
		t.Fatalf("identityref plain: %v %v", v, err)
	}
	v, err = tr.EncodeJSON(mustPath(t, "/vals/ul"), false, false)
	if err != nil || len(v.([]any)) != 2 || v.([]any)[1] != "x" {
		t.Fatalf("union leaf-list: %v %v", v, err)
	}
}

func TestValidationOfChoicesCountsAndLeafrefLists(t *testing.T) {
	s := loadTest(t, Module{Name: "edge", YANG: edgeModule})
	tr := validTree(t, s)
	if err := merge(t, tr, "/opt", `{}`); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "need: missing, and it holds a mandatory node")
	expectInvalid(t, tr, "needl: missing, and it holds a mandatory node")
	expectInvalid(t, tr, "minl: missing, and it holds a mandatory node")
	if err := merge(t, tr, "/opt", `{"need":{},"needl":{},"minl":{"l":[{"k":"a"}]}}`); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "mandatory choice m has no case")
	expectInvalid(t, tr, "needs at least 2 entries, has 1")
	expectInvalid(t, tr, "needl/l: needs at least 1 entries, has 0")
	if err := merge(t, tr, "/opt/needl", `{"l":[{"k":"a"}]}`); err != nil {
		t.Fatal(err)
	}
	// A unique constraint through a container ignores entries that
	// lack the leaf, and one on a missing leaf is skipped.
	if err := merge(t, tr, "/pairs/pair", `[{"a":"x","b":1,"sub":{"x":"u"}},{"a":"x","b":2},{"a":"y","b":1,"sub":{}}]`); err != nil {
		t.Fatal(err)
	}
	if err := merge(t, tr, "/ports/port", `[{"name":"c"}]`); err != nil {
		t.Fatal(err)
	}
	if err := merge(t, tr, "/opt", `{"need":{"x":"1"},"minl":{"l":[{"k":"b"}]}}`); err != nil {
		t.Fatal(err)
	}
	if err := merge(t, tr, "/vals/plain", `["p"]`); err != nil {
		t.Fatal(err)
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("satisfied: %v", err)
	}
	// Leafrefs in a leaf-list and inside a case resolve against a
	// leaf-list of names; a value with no instance is refused, and a
	// reference with no names at all cannot resolve.
	if err := merge(t, tr, "/refs", `{"lrefs":["ghost"],"r":"ghost"}`); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, `lrefs: "ghost" refers to no existing`)
	expectInvalid(t, tr, `r: "ghost" refers to no existing`)
	if err := merge(t, tr, "/refs", `{"names":["ghost"]}`); err != nil {
		t.Fatal(err)
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("resolved: %v", err)
	}
}
