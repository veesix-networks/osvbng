// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// A committed tree outlives the process: reopen on the same directory
// restores running at the same generation (the cp_kill case of
// tests/02-recovery depends on this now that configuration places
// entities).
func TestFilePersistenceSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	p, err := NewFile(slog.Default(), dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	d := openTest(t, p)
	for _, host := range []string{"a", "b", "c", "d", "e"} {
		setHost(t, d, "op", host)
		if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "gen-*")); len(names) != 3 {
		t.Fatalf("retain not applied: %v", names)
	}

	p2, err := NewFile(slog.Default(), dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	d2 := openTest(t, p2)
	tree, gen := d2.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 5 || n.Lexical() != "e" {
		t.Fatalf("reopen restored generation %d hostname %v", gen, n)
	}
}

func TestFilePersistenceConfirm(t *testing.T) {
	dir := t.TempDir()
	p, err := NewFile(slog.Default(), dir, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Save(Record{Number: 1, Tree: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(Record{Number: 2, Tree: []byte(`{}`), Unconfirmed: true, RevertTo: 1}); err != nil {
		t.Fatal(err)
	}
	// Confirming a pruned or unknown generation is not an error: the
	// datastore confirms by number after its own retention ran.
	if err := p.Confirm(9); err != nil {
		t.Fatal(err)
	}
	if err := p.Confirm(2); err != nil {
		t.Fatal(err)
	}
	records, err := p.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[1].Number != 2 || records[1].Unconfirmed {
		t.Fatalf("records %+v", records)
	}
}

func TestFilePersistenceErrors(t *testing.T) {
	dir := t.TempDir()
	p, err := NewFile(slog.Default(), dir, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gen-00000000000000000001.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Load(); err == nil {
		t.Fatal("corrupt generation loaded")
	}
	if err := p.Confirm(1); err == nil {
		t.Fatal("corrupt generation confirmed")
	}
	if _, err := NewFile(slog.Default(), filepath.Join(dir, "gen-00000000000000000001.json", "x"), 1); err == nil {
		t.Fatal("directory under a file created")
	}
	ro, err := NewFile(slog.Default(), filepath.Join(dir, "ro"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "ro"), 0o700) })
	if os.Getuid() != 0 {
		if err := ro.Save(Record{Number: 1}); err == nil {
			t.Fatal("saved into a read-only directory")
		}
	}
}
