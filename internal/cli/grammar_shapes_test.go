// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// shapes is a module with the node shapes the built-in modules do not
// have yet and the grammar must read all the same: a leaf of type
// empty, a list named by two keys, a container with nothing to write,
// and a leaf that holds several numbers.
const shapes = `module shapes {
  namespace "urn:shapes"; prefix sh;
  container box {
    container config {
      leaf name { type string; }
      leaf sealed { type empty; description "The box is sealed. More follows."; }
      leaf-list sizes { type uint16; }
    }
    container state { config false; leaf up { type boolean; } }
    container bare { }
    container pairs {
      list pair {
        key "left right";
        leaf left { type leafref { path "../config/left"; } }
        leaf right { type leafref { path "../config/right"; } }
        container config { leaf left { type string; } leaf right { type string; } leaf weight { type uint8; } }
      }
    }
  }
}`

func shapesSchema(t *testing.T) *config.Schema {
	t.Helper()
	s, err := config.Load([]config.Module{{Name: "shapes", YANG: shapes}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The grammar is the model's, whatever shapes a module brings (ADR
// 0121): an empty leaf is set with no value and says so to `?`, a list
// of two keys takes both or says how many it was given, a node with
// nothing to write says so, and a value that is not its leaf's type is
// refused before it is sent.
func TestTheGrammarReadsShapesTheBuiltInModulesDoNotHave(t *testing.T) {
	s := shapesSchema(t)
	words := strings.Fields

	p, e, value, err := setTarget(s, nil, words("box sealed"))
	if err != nil || p.String() != "/box/config/sealed" || value != "" {
		t.Fatalf("an empty leaf with no value: %s %q %v", p, value, err)
	}
	if js, err := jsonValue(s, e, value); err != nil || js != "[null]" {
		t.Fatalf("an empty leaf's JSON: %q %v", js, err)
	}
	if c, err := candidates(s, nil, false, words("box sealed")); err != nil || len(c) != 1 || c[0].what != "no value" || c[0].help != "The box is sealed." {
		t.Fatalf("? at an empty leaf: %+v %v", c, err)
	}

	p, _, value, err = setTarget(s, nil, words("box pairs pair a b weight 3"))
	if err != nil || p.String() != "/box/pairs/pair[left=a][right=b]/config/weight" || value != "3" {
		t.Fatalf("a list of two keys: %s %q %v", p, value, err)
	}
	if _, err := resolve(s, nil, false, words("box pairs pair a")); err == nil || err.Error() != "pair is named by left and right: 1 of 2 given" {
		t.Fatalf("one key of two: %v", err)
	}
	if _, err := resolve(s, nil, false, words("box bare lid")); err == nil || err.Error() != `box bare has no "lid": it takes nothing here` {
		t.Fatalf("a word under a node with nothing to write: %v", err)
	}

	_, sizes, _, err := setTarget(s, nil, words("box sizes 5"))
	if err != nil {
		t.Fatal(err)
	}
	if js, err := jsonValue(s, sizes, "5"); err != nil || js != "[5]" {
		t.Fatalf("one entry of a leaf that holds several: %q %v", js, err)
	}
	if _, err := jsonValue(s, sizes, "large"); err == nil || !strings.Contains(err.Error(), `sizes takes a number (uint16), not "large"`) {
		t.Fatalf("an entry that is no number: %v", err)
	}

	// ? after a leaf that has its value, and after a leaf of the state.
	if _, err := candidates(s, nil, false, words("box name crate")); err == nil || err.Error() != "box name already has its value" {
		t.Fatalf("? after a value: %v", err)
	}
	if c, err := candidates(s, nil, true, words("box up")); err != nil || c != nil {
		t.Fatalf("? after a leaf of the state: %+v %v", c, err)
	}

	// A place the model does not have, as the shell's edit mode would
	// hold after the schema changed under it, and a word it does not
	// have: both are the walk's error to every verb.
	nowhere := config.Path{{Name: "crate"}}
	if _, err := resolve(s, nowhere, false, words("name")); err == nil {
		t.Fatal("a place the model does not have resolved")
	}
	if _, err := deleteTarget(s, nil, words("box lid")); err == nil || !strings.Contains(err.Error(), `box has no "lid"`) {
		t.Fatalf("delete of a word the model does not have: %v", err)
	}
}

// YCLI-5 on the product's own model: `?` says a list is one and by
// what it is named, and a leaf by what its value may be: a reference
// by the entry it names, an enumeration by its values.
func TestTheModelsOwnWordsSayWhatTheyAre(t *testing.T) {
	s := builtinSchema(t)
	what := func(words ...string) map[string]string {
		t.Helper()
		cs, err := candidates(s, nil, false, words)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, c := range cs {
			out[c.word] = c.what
		}
		return out
	}
	if got := what("access", "circuits")["circuit"]; got != "list by id" {
		t.Errorf("a list under its container: %q", got)
	}
	at := what("access", "circuits", "circuit", "c1")
	if got := at["subscriber-profile"]; !strings.HasPrefix(got, "the name of an existing ") {
		t.Errorf("a reference: %q", got)
	}
	found := false
	for _, got := range at {
		found = found || strings.HasPrefix(got, "one of ") || strings.HasPrefix(got, "values: one of ")
	}
	if !found {
		t.Errorf("no leaf of a circuit says its values: %v", at)
	}
}

// A leaf of an enumeration says its values to `?`.
func TestAnEnumerationSaysItsValues(t *testing.T) {
	s, err := config.Load([]config.Module{{Name: "enum", YANG: `module enum {
  namespace "urn:enum"; prefix en;
  container box { container config { leaf colour { type enumeration { enum RED; enum GREEN; } } } }
}`}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := candidates(s, nil, false, []string{"box", "colour"})
	if err != nil || len(c) != 1 || c[0].what != "one of RED, GREEN" && c[0].what != "one of GREEN, RED" {
		t.Fatalf("? at an enumeration: %+v %v", c, err)
	}
}
