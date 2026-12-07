// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSeed(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "seed.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// HLM-7: the seed commits as generation 1 on an empty store, by the
// bootstrap principal, and is ignored once a generation exists, across
// a restart on the same store.
func TestSeedCommitsOnceOnAnEmptyStore(t *testing.T) {
	p := NewMemory(10)
	d := openTest(t, p)
	seed := writeSeed(t, `{"t:system":{"hostname":"seeded"}}`)
	g, err := d.SeedFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	if g == nil || g.Number != 1 || g.Principal != SeedPrincipal || g.Frontend != "seed" {
		t.Fatalf("seed generation %+v", g)
	}
	d2 := openTest(t, p)
	other := writeSeed(t, `{"t:system":{"hostname":"other"}}`)
	if g, err := d2.SeedFile(other); g != nil || err != nil {
		t.Fatalf("seed on a store with generations: %v %v", g, err)
	}
	tree, gen := d2.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 1 || n.Lexical() != "seeded" {
		t.Fatalf("running %d %v", gen, n)
	}
	// Ignored without reading: a seed file gone after the first start
	// is not an error.
	if g, err := d2.SeedFile(filepath.Join(t.TempDir(), "gone.json")); g != nil || err != nil {
		t.Fatalf("missing seed on a full store: %v %v", g, err)
	}
}

// vbng #485 (ADR 0065 point 5): a leaf that a module revision made a
// leaf-list is read from where it was stored as a one-entry list, in a
// seed file and in a stored generation alike, and the next commit
// stores the current shape; a frontend's write of a bare value to a
// leaf-list is refused as before.
func TestStoredSingleValueIsUpgradedToAOneEntryLeafList(t *testing.T) {
	dns := func(d *Datastore) []string {
		tree, _ := d.Running()
		n, err := tree.Get(mustPath(t, "/system/dns"))
		if err != nil {
			t.Fatal(err)
		}
		return n.Values()
	}
	// The seed in the earlier revision's shape.
	p := NewMemory(10)
	d := openTest(t, p)
	if _, err := d.SeedFile(writeSeed(t, `{"t:system":{"hostname":"seeded","dns":"192.0.2.1"}}`)); err != nil {
		t.Fatalf("seed with a single value: %v", err)
	}
	if got := dns(d); len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("dns after the seed %v", got)
	}
	// What the commit stored is the current shape.
	records, _ := p.Load()
	if !strings.Contains(string(records[0].Tree), `"dns":["192.0.2.1"]`) {
		t.Fatalf("stored tree %s", records[0].Tree)
	}
	// A generation stored in the earlier shape opens.
	old := NewMemory(10)
	if err := old.Save(Record{Number: 7, Principal: "test", Tree: []byte(`{"t:system":{"hostname":"stored","dns":"192.0.2.2"}}`)}); err != nil {
		t.Fatal(err)
	}
	d2 := openTest(t, old)
	if got := dns(d2); len(got) != 1 || got[0] != "192.0.2.2" {
		t.Fatalf("dns after the open %v", got)
	}
	// A frontend's write is held to the schema.
	v, _ := DecodeJSON([]byte(`{"t:system":{"dns":"192.0.2.3"}}`))
	_, err := d2.Transaction(CommitRequest{Principal: "test", Frontend: "test"}, func(tree *Tree) error { return tree.MergeJSON(Path{}, v, true) })
	if err == nil || !strings.Contains(err.Error(), "a leaf-list takes an array") {
		t.Fatalf("a bare value from a frontend: %v", err)
	}
}

// vbng #554 (ADR 0082): an identity that a module revision moved to
// another module is read from a stored generation under the module
// that held it, by its name under the leaf's base, and the next commit
// stores the current qualification; a name no module derives is
// refused as before, and so is the old qualification from a frontend.
func TestStoredIdentityOfAnEarlierModuleIsReadByName(t *testing.T) {
	old := NewMemory(10)
	if err := old.Save(Record{Number: 7, Principal: "test", Tree: []byte(`{"t:system":{"hostname":"stored","id":"earlier:a1"}}`)}); err != nil {
		t.Fatal(err)
	}
	d := openTest(t, old)
	tree, _ := d.Running()
	if n, err := tree.Get(mustPath(t, "/system/id")); err != nil || n.lex != "t:a1" {
		t.Fatalf("id after the open: %v %v", n, err)
	}
	if _, err := d.Transaction(CommitRequest{Principal: "test", Frontend: "test"}, func(tree *Tree) error {
		return tree.SetLexical(mustPath(t, "/system/mtu"), "1400")
	}); err != nil {
		t.Fatal(err)
	}
	records, _ := old.Load()
	if last := string(records[len(records)-1].Tree); !strings.Contains(last, `"id":"t:a1"`) {
		t.Fatalf("stored tree %s", last)
	}
	// A name the base does not derive is no identity of any revision.
	gone := NewMemory(10)
	if err := gone.Save(Record{Number: 7, Principal: "test", Tree: []byte(`{"t:system":{"hostname":"stored","id":"earlier:a9"}}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(slog.Default(), loadTest(t), DatastoreOptions{Persistence: gone}); err == nil || !strings.Contains(err.Error(), "not an identity derived from") {
		t.Fatalf("open on an unknown stored identity: %v", err)
	}
	// A frontend's write is held to the schema.
	v, _ := DecodeJSON([]byte(`{"t:system":{"id":"earlier:a2"}}`))
	_, err := d.Transaction(CommitRequest{Principal: "test", Frontend: "test"}, func(tree *Tree) error { return tree.MergeJSON(Path{}, v, true) })
	if err == nil || !strings.Contains(err.Error(), "not an identity derived from") {
		t.Fatalf("the earlier qualification from a frontend: %v", err)
	}
}

// A seed is validated like any commit and refused by name; nothing
// becomes running.
func TestSeedRefusals(t *testing.T) {
	d := openTest(t, NewMemory(10))
	for _, c := range []struct{ path, want string }{
		{filepath.Join(t.TempDir(), "gone.json"), "config seed: open"},
		{writeSeed(t, `{`), "json"},
		{writeSeed(t, `{"t:nope":{}}`), "config seed"},
		{writeSeed(t, `{"t:system":{}}`), "hostname"},
	} {
		if _, err := d.SeedFile(c.path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.path, err)
		}
	}
	if _, gen := d.Running(); gen != 0 {
		t.Fatalf("a refused seed moved running to %d", gen)
	}
	if _, err := d.SeedFile(writeSeed(t, `{"t:system":{}}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid seed is not ErrInvalid: %v", err)
	}
}

func TestOpenStore(t *testing.T) {
	if p, err := OpenStore(slog.Default(), "file", t.TempDir(), "cp", 5, nil); err != nil {
		t.Fatal(err)
	} else if _, ok := p.(*File); !ok {
		t.Fatalf("file store %T", p)
	}
	if p, err := OpenStore(slog.Default(), "journal", "", "cp", 5, nil); err != nil {
		t.Fatal(err)
	} else if _, ok := p.(*Journal); !ok {
		t.Fatalf("journal store %T", p)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := OpenStore(slog.Default(), "kubernetes", "", "cp", 5, nil); err == nil || !strings.Contains(err.Error(), "only from a pod") {
		t.Fatalf("kubernetes outside a pod: %v", err)
	}
	if _, err := OpenStore(slog.Default(), "etcd", "", "cp", 5, nil); err == nil || !strings.Contains(err.Error(), "file, kubernetes or journal") {
		t.Fatalf("unknown store: %v", err)
	}
}
