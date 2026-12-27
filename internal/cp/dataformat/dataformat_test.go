// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dataformat

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func stamp(t *testing.T, dir string) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, File))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func TestANewDirectoryIsStampedAndAcceptedAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	if got := stamp(t, dir); got != "2\n" {
		t.Fatalf("stamp %q", got)
	}
	if err := Check(dir); err != nil {
		t.Fatalf("the stamped directory was refused: %v", err)
	}
}

// Format 1 is read as it is (ADR 0103 point 5): the stamp moves to
// this CP's format, which is what it writes from then on.
func TestAnEarlierFormatIsReadAndStampedForward(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, File), []byte("1\n"), 0o644)
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	if got := stamp(t, dir); got != "2\n" {
		t.Fatalf("stamp %q after a format 1 directory was opened", got)
	}
}

func TestAStampThisCPDoesNotKnowIsRefused(t *testing.T) {
	for s, want := range map[string]string{
		"3\n":   "written by a later osvbng",
		"two\n": "not a data format",
		"0\n":   "not a data format",
		"":      "not a data format",
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, File), []byte(s), 0o644)
		if err := Check(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("stamp %q: %v", s, err)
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
	if err := Back(dir, 1, func(int) error { return nil }); err == nil {
		t.Error("a stamp that is a directory was converted")
	}
}

// The way back (ADR 0098 point 7): one step a format, the stamp
// behind each; a step that fails leaves the stamp where the data is;
// data never stamped has nothing to convert; a format this CP does
// not convert to, and a stamp it does not know, are refused.
func TestBackConvertsOneFormatAtATimeAndStampsBehindEachStep(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, File)
	os.WriteFile(path, []byte("2\n"), 0o644)
	var steps []int
	if err := Back(dir, 1, func(from int) error { steps = append(steps, from); return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(steps, []int{2}) || stamp(t, dir) != "1\n" {
		t.Fatalf("steps %v, stamp %q", steps, stamp(t, dir))
	}
	// Already there: nothing runs.
	if err := Back(dir, 1, func(int) error { t.Error("a step ran on format 1 data"); return nil }); err != nil {
		t.Fatal(err)
	}

	os.WriteFile(path, []byte("2\n"), 0o644)
	if err := Back(dir, 1, func(int) error { return errors.New("journal closed") }); err == nil || !strings.Contains(err.Error(), "data format 2 to 1: journal closed") {
		t.Fatalf("a failed step: %v", err)
	}
	if got := stamp(t, dir); got != "2\n" {
		t.Fatalf("stamp %q after a failed step", got)
	}

	// A step that converted and a stamp that cannot follow it: the
	// error is the stamp's, since the data is no longer what it says.
	if err := Back(dir, 1, func(int) error { os.Remove(path); return os.Mkdir(path, 0o755) }); err == nil || !strings.Contains(err.Error(), File) {
		t.Fatalf("a stamp that could not be written: %v", err)
	}
	os.Remove(path)

	for _, to := range []int{0, 3} {
		if err := Back(dir, to, func(int) error { return nil }); err == nil || !strings.Contains(err.Error(), "converts to formats 1 to 2") {
			t.Errorf("to format %d: %v", to, err)
		}
	}
	os.WriteFile(path, []byte("9\n"), 0o644)
	if err := Back(dir, 1, func(int) error { return nil }); err == nil || !strings.Contains(err.Error(), "not a data format this osvbng converts") {
		t.Errorf("a stamp of a later release: %v", err)
	}
	if err := Back(t.TempDir(), 1, func(int) error { t.Error("a step ran on data never stamped"); return nil }); err != nil {
		t.Fatal(err)
	}
}

// A release knows no way back from a format past its own steps: the
// convert path refuses it rather than stamping data it never changed.
func TestAReleaseHasNoWayBackFromAFormatItDoesNotKnow(t *testing.T) {
	if err := StepBack(Current + 1); err == nil || !strings.Contains(err.Error(), "no way back") {
		t.Fatalf("got %v", err)
	}
}
