// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dataformat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestANewDirectoryIsStampedAndAcceptedAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, File))
	if err != nil || string(got) != "1\n" {
		t.Fatalf("stamp %q, %v", got, err)
	}
	if err := Check(dir); err != nil {
		t.Fatalf("the stamped directory was refused: %v", err)
	}
}

func TestAStampThisCPDoesNotKnowIsRefused(t *testing.T) {
	for stamp, want := range map[string]string{
		"2\n":   "written by a later osvbng",
		"two\n": "not a data format",
		"0\n":   "not a data format",
		"":      "not a data format",
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, File), []byte(stamp), 0o644)
		if err := Check(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("stamp %q: %v", stamp, err)
		}
	}
}

func TestADirectoryThatCannotBeUsedIsAnError(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o644)
	if err := Check(filepath.Join(file, "data")); err == nil {
		t.Error("a directory under a file was accepted")
	}
	// The stamp's name taken by a directory: it cannot be read.
	os.Mkdir(filepath.Join(dir, File), 0o755)
	if err := Check(dir); err == nil {
		t.Error("a stamp that is a directory was accepted")
	}
}
