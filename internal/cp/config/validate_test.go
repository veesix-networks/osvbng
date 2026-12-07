// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"
)

func validTree(t *testing.T, s *Schema) *Tree {
	t.Helper()
	tr := NewTree(s)
	if err := tr.MergeJSON(Path{}, mustJSON(t, `{"system":{"hostname":"bng1"},
	  "ports":{"port":[{"name":"a","index":1,"uplink":"bng1","peer":"b"},{"name":"b","index":2}]}}`), false); err != nil {
		t.Fatal(err)
	}
	if err := tr.Validate(); err != nil {
		t.Fatalf("baseline tree invalid: %v", err)
	}
	return tr
}

func expectInvalid(t *testing.T, tr *Tree, want string) {
	t.Helper()
	err := tr.Validate()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
}

func TestValidateMandatoryAndPresence(t *testing.T) {
	s := loadTest(t)
	tr := validTree(t, s)
	if err := tr.Delete(mustPath(t, "/system/hostname")); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "/system/hostname: mandatory leaf missing")
	// A presence container absent is fine; present without its
	// mandatory child is not.
	tr = validTree(t, s)
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"pres":{}}`), false); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "/system/pres/need: mandatory leaf missing")
	// A non-presence container holding a mandatory node is itself
	// required (RFC 7950 7.5.1).
	np := `module np { yang-version 1.1; namespace "urn:np"; prefix np;
	  container box { container inner { leaf need { type string; mandatory true; } } } }`
	s2, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "np", YANG: np}))
	if err != nil {
		t.Fatal(err)
	}
	tr2 := NewTree(s2)
	if err := tr2.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"hostname":"h"}`), false); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr2, "/box: missing, and it holds a mandatory node")
	if err := tr2.MergeJSON(mustPath(t, "/box"), mustJSON(t, `{"inner":{"need":"x"}}`), false); err != nil {
		t.Fatal(err)
	}
	if err := tr2.Validate(); err != nil {
		t.Fatalf("valid after filling the mandatory node: %v", err)
	}
}

func TestValidateElementsChoiceUniqueLeafref(t *testing.T) {
	s := loadTest(t)
	tr := validTree(t, s)
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"dns":["1.1.1.1","2.2.2.2","3.3.3.3","4.4.4.4"]}`), false); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "/system/dns: allows at most 3 entries, has 4")

	tr = validTree(t, s)
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"x":1,"y":true}`), false); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, "of choice mode both present")

	tr = validTree(t, s)
	if err := tr.SetLexical(mustPath(t, "/ports/port[name=b]/index"), "1"); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, `share unique "index"`)

	tr = validTree(t, s)
	if err := tr.SetLexical(mustPath(t, "/ports/port[name=a]/peer"), "zz"); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, `"zz" refers to no existing ../../port/name`)

	tr = validTree(t, s)
	if err := tr.SetLexical(mustPath(t, "/ports/port[name=a]/uplink"), "other"); err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, tr, `"other" refers to no existing ../../../system/hostname`)

	// Every problem is reported at once.
	tr = validTree(t, s)
	_ = tr.Delete(mustPath(t, "/system/hostname"))
	_ = tr.SetLexical(mustPath(t, "/ports/port[name=a]/peer"), "zz")
	err := tr.Validate()
	if err == nil || !strings.Contains(err.Error(), "hostname") || !strings.Contains(err.Error(), "zz") {
		t.Fatalf("errors not joined: %v", err)
	}
}
