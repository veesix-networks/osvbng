// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMustParsePathPanicsOnATypo(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	MustParsePath("/ports/port[name=a")
}

func TestNodeAccessorsAndNames(t *testing.T) {
	tr := NewTree(loadTest(t))
	if err := tr.SetLexical(mustPath(t, "/system/hostname"), "h"); err != nil {
		t.Fatal(err)
	}
	sys := tr.Root().Child("system")
	if sys == nil || sys.Entry().Name != "system" || sys.Child("hostname").Entry().Name != "hostname" {
		t.Fatalf("accessors: %v", sys)
	}
	if ChangeOp(9).String() != "?" {
		t.Fatal("unknown op name")
	}
	var out []Change
	diffNodes(nil, nil, nil, &out)
	if len(out) != 0 {
		t.Fatal("diff of nothing")
	}
	if dataParentNode(nil) != nil {
		t.Fatal("parent of nil")
	}
	for _, bad := range []string{"", "+", "-x", "0x10"} {
		if _, err := parseYANGInt(bad); err == nil {
			t.Errorf("%q parsed as an integer", bad)
		}
	}
}

func TestFileWriteAndRetentionFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := NewFile(slog.Default(), filepath.Join(file, "sub"), 1); err == nil {
		t.Fatal("directory created under a file without error")
	}
	dir := t.TempDir()
	var out bytes.Buffer
	f, err := NewFile(slog.New(slog.NewTextHandler(&out, nil)), dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The target name taken by a non-empty directory: the rename fails
	// and the temporary file is cleaned up.
	os.Mkdir(f.path(7), 0o750)
	os.WriteFile(filepath.Join(f.path(7), "x"), nil, 0o600)
	if err := f.write(Record{Number: 7}); err == nil {
		t.Fatal("renamed over a directory")
	}
	if tmps, _ := filepath.Glob(filepath.Join(dir, "gen-*.tmp")); len(tmps) != 0 {
		t.Fatalf("temporary files left: %v", tmps)
	}
	// Retention cannot remove a generation that is a non-empty
	// directory; it sorts first and is the one to go. The generation
	// written is the commit all the same (Save): the refusal is logged,
	// and the next save, once the entries can go, trims to the
	// retention.
	os.Mkdir(f.path(0), 0o750)
	os.WriteFile(filepath.Join(f.path(0), "x"), nil, 0o600)
	if err := f.Save(Record{Number: 8}); err != nil {
		t.Fatalf("an undeletable entry failed a written generation: %v", err)
	}
	if r, err := f.read(f.path(8)); err != nil || r.Number != 8 {
		t.Fatalf("generation 8 after the refused trim: %+v %v", r, err)
	}
	if !strings.Contains(out.String(), "config generation not pruned") || !strings.Contains(out.String(), "file=gen-00000000000000000000.json") {
		t.Fatalf("log:\n%s", out.String())
	}
	os.Remove(filepath.Join(f.path(0), "x"))
	os.Remove(filepath.Join(f.path(7), "x"))
	if err := f.Save(Record{Number: 9}); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Load(); err != nil || len(got) != 1 || got[0].Number != 9 {
		t.Fatalf("after the next save %+v %v", got, err)
	}
}
