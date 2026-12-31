// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/openconfig/goyang/pkg/yang"
)

// #860: a release older than the one that wrote the store. A history
// generation with a node the older schema lacks is left out of its
// history and the CP opens on the running one; CheckStored refuses a
// running generation that has such a node, naming it, so `osvbng
// update` can refuse the release before installing it.
func TestAnOlderSchemaOpensOnAHistoryItCannotReadAndChecksTheRunningOne(t *testing.T) {
	p := NewMemory(10)
	later, err := Open(slog.Default(), loadTest(t, Module{Name: "taug", YANG: augModule}), DatastoreOptions{Persistence: p})
	if err != nil {
		t.Fatal(err)
	}
	commit := func(set map[string]string, del ...string) {
		t.Helper()
		c, err := later.Enter("op")
		if err != nil {
			t.Fatal(err)
		}
		for path, v := range set {
			if err := c.Tree().SetLexical(mustPath(t, path), v); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range del {
			if err := c.Tree().Delete(mustPath(t, path)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := later.Commit(CommitRequest{Principal: "op"}); err != nil {
			t.Fatal(err)
		}
	}
	commit(map[string]string{"/system/hostname": "bng1"})
	commit(map[string]string{"/system/extra": "only-later"})
	commit(nil, "/system/extra")

	older := loadTest(t)
	if err := CheckStored(older, nil, p); err != nil {
		t.Fatalf("the running generation has nothing the older schema lacks: %v", err)
	}
	d, err := Open(slog.Default(), older, DatastoreOptions{Persistence: p})
	if err != nil {
		t.Fatalf("an unreadable history generation stopped the open: %v", err)
	}
	var gens []uint64
	for _, g := range d.History() {
		gens = append(gens, g.Number)
	}
	tree, gen := d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 3 || n.Lexical() != "bng1" || len(gens) != 2 || gens[0] != 1 || gens[1] != 3 {
		t.Fatalf("running %d, history %v", gen, gens)
	}

	commit(map[string]string{"/system/extra": "again"})
	if err := CheckStored(older, nil, p); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("a running generation with a node the older schema lacks: %v", err)
	}
	if _, err := Open(slog.Default(), older, DatastoreOptions{Persistence: p}); err == nil {
		t.Fatal("a running generation the schema cannot read was opened")
	}
}

// CheckStored answers for a store before anything is started on it: a
// store that holds no generation, or a generation with no tree, has
// nothing a schema could fail to read, and one that cannot be loaded
// is said as that.
func TestCheckStoredOnAStoreWithNothingToCheck(t *testing.T) {
	s := loadTest(t)
	if err := CheckStored(s, nil, NewMemory(10)); err != nil {
		t.Fatalf("an empty store: %v", err)
	}
	p := NewMemory(10)
	if err := p.Save(Record{Number: 1, Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := CheckStored(s, nil, p); err != nil {
		t.Fatalf("a generation with no tree: %v", err)
	}
	if err := CheckStored(s, nil, unreadable{}); err == nil || !strings.Contains(err.Error(), "load generations: disk gone") {
		t.Fatalf("a store that cannot be loaded: %v", err)
	}
}

// #1072: the check holds the running configuration to the release's
// rules as well, a verifier's and the schema's, for the store and for
// a document read from a control plane that is up, and names what
// fails.
func TestTheCheckHoldsTheRunningConfigurationToTheVerifiers(t *testing.T) {
	s := loadTest(t)
	p := NewMemory(10)
	d, err := Open(slog.Default(), s, DatastoreOptions{Persistence: p})
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.Enter("op")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Tree().SetLexical(mustPath(t, "/system/hostname"), "bng1"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	rule := map[string]Verifier{"named": func(tr *Tree) error {
		if n, _ := tr.Get(mustPath(t, "/system/hostname")); n != nil && n.Lexical() == "bng1" {
			return errors.New("hostname bng1 is refused")
		}
		return nil
	}}
	if err := CheckStored(s, rule, p); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "named: hostname bng1 is refused") {
		t.Fatalf("a stored configuration a verifier refuses: %v", err)
	}
	tree, _ := d.Running()
	doc, err := tree.JSONBytes(Path{}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDocument(s, rule, doc); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "named: hostname bng1 is refused") {
		t.Fatalf("a document a verifier refuses: %v", err)
	}
	if err := CheckDocument(s, nil, doc); err != nil {
		t.Fatalf("a document nothing refuses: %v", err)
	}
	if err := CheckDocument(s, nil, []byte(`{"osvbng-nowhere:thing":1}`)); err == nil {
		t.Fatal("a document the schema cannot read was passed")
	}
}

// unreadable is a store whose generations cannot be loaded.
type unreadable struct{ Persistence }

func (unreadable) Load() ([]Record, error) { return nil, errors.New("disk gone") }

// A type named through another module's prefix is known by its own
// name: the structure of an address is checked whichever module the
// leaf that uses it is in.
func TestAPrefixedTypeNameIsCheckedAsItsOwn(t *testing.T) {
	typ := &yang.YangType{Name: "vt:ipv6-address"}
	if err := structure(typ, "2001:db8::1"); err != nil {
		t.Fatal(err)
	}
	if err := structure(typ, "1:::2"); err == nil || !strings.Contains(err.Error(), "is not an IPv6 address") {
		t.Fatalf("err %v", err)
	}
}
