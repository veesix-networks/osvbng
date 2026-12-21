// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"log/slog"
	"strings"
	"testing"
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
	if err := CheckStored(older, p); err != nil {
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
	if err := CheckStored(older, p); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("a running generation with a node the older schema lacks: %v", err)
	}
	if _, err := Open(slog.Default(), older, DatastoreOptions{Persistence: p}); err == nil {
		t.Fatal("a running generation the schema cannot read was opened")
	}
}
