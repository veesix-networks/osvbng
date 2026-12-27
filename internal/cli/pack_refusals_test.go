// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// packRun is `osvbng <args>` with no CP to reach: the pack commands
// read and write the machine's own directories.
func packRun(t *testing.T, args ...string) (string, string) {
	t.Helper()
	out, errw, code := run(t, context.Background(), args...)
	if (code == 0) != (errw == "") {
		t.Fatalf("%v: exit %d with %q", args, code, errw)
	}
	return out, errw
}

// A pack's alias line is `alias <word> [{argument}...] = <words>`, its
// word in the CLI's own letters, and what it stands for a place of the
// model, never a leaf with its value: each line that is not is refused
// at the install, by its number where the file is at fault.
func TestAPackWhoseAliasLinesAreMalformedIsRefused(t *testing.T) {
	t.Setenv("OSVBNG_PACKS", filepath.Join(t.TempDir(), "packs"))
	for text, want := range map[string]string{
		"name mine\nalias sys system\n":                    "line 2: an alias is `alias <word> [{argument}...] = <words>`",
		"name mine\nalias = system\n":                      "line 2: an alias is `alias <word> [{argument}...] = <words>`",
		"name mine\nalias sys =\n":                         "line 2: an alias is `alias <word> [{argument}...] = <words>`",
		"name mine\nalias Sys = system\n":                  `line 2: an alias is one word of lower-case letters, digits and hyphens, not "Sys"`,
		"name mine\nalias box = system name bng-1\n":       "which the model does not have: it ends at a leaf's value",
		"name mine\nalias nowhere = system no-such-leaf\n": "which the model does not have",
	} {
		if _, errw := packRun(t, "pack", "install", writePack(t, "mine.pack", text)); !strings.Contains(errw, want) {
			t.Errorf("%q: %q, want %q", text, errw, want)
		}
	}
}

// ADR 0121's fourth amendment: a pack is kept whole or not used. An
// installed file that cannot be read, does not parse or no longer fits
// the model stops every pack command that reads the directory, by the
// file's name, and so does a second file with an installed pack's
// name; nothing is installed beside it.
func TestAnInstalledPackThatIsBrokenStopsThePackCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "packs")
	t.Setenv("OSVBNG_PACKS", dir)
	good := writePack(t, "mine.pack", "name mine\nalias sys = system\n")
	if out, errw := packRun(t, "pack", "install", good); !strings.Contains(out, "installed pack mine: 1 aliases") {
		t.Fatalf("install: %q %s", out, errw)
	}
	// No description is a dash in the list.
	if out, _ := packRun(t, "pack"); !strings.Contains(out, "mine  1") || !strings.HasSuffix(strings.TrimSpace(out), "-") {
		t.Fatalf("pack with no argument lists: %q", out)
	}
	if _, errw := packRun(t, "pack", "list", "mine"); !strings.Contains(errw, "pack list takes no argument") {
		t.Fatalf("list with an argument: %q", errw)
	}
	// A second pack, shown by its name past the first.
	other := writePack(t, "other.pack", "name other\ndescription the user planes\nalias ups = user-planes\n")
	packRun(t, "pack", "install", other)
	if out, errw := packRun(t, "pack", "show", "other"); !strings.Contains(out, "ups") || strings.Contains(out, "sys") {
		t.Fatalf("show of the second pack: %q %s", out, errw)
	}

	broken := filepath.Join(dir, "broken.pack")
	for name, c := range map[string]struct {
		put  func()
		want string
	}{
		"a directory by a pack's name": {func() { os.Mkdir(broken, 0o755) }, broken + ": read"},
		"a file that does not parse":   {func() { os.WriteFile(broken, []byte("name broken\n"), 0o644) }, broken + ": pack broken defines no alias"},
		"a file the model has left":    {func() { os.WriteFile(broken, []byte("name broken\nalias gone = no-such-top\n"), 0o644) }, broken + ": pack broken: alias gone stands for"},
		"a second file named mine":     {func() { os.WriteFile(broken, []byte("name mine\nalias sys2 = system\n"), 0o644) }, "two installed packs are named mine"},
	} {
		c.put()
		for _, args := range [][]string{{"pack", "list"}, {"pack", "show", "mine"}, {"pack", "install", other}} {
			_, errw := packRun(t, args...)
			// show reads the packs and stops at the first it is asked
			// for: two files of one name are the list's and the
			// install's to refuse.
			if args[1] == "show" && strings.HasPrefix(c.want, "two installed") {
				continue
			}
			if !strings.Contains(errw, c.want) {
				t.Errorf("%s, %v: %q, want %q", name, args, errw, c.want)
			}
		}
		if err := os.RemoveAll(broken); err != nil {
			t.Fatal(err)
		}
	}
}

// A pack is installed in the user's directory, or the machine's after
// -site, and the commands say so when there is none, when the file
// cannot be read, and when the directory cannot be made or written.
func TestAPackThatCannotBeKeptOrRemovedSaysWhy(t *testing.T) {
	good := writePack(t, "mine.pack", "name mine\nalias sys = system\n")

	// Nowhere to keep a user's packs: no OSVBNG_PACKS and no home.
	t.Setenv("OSVBNG_PACKS", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	if _, errw := packRun(t, "pack", "install", good); !strings.Contains(errw, "no directory to keep packs in: set OSVBNG_PACKS") {
		t.Fatalf("install with no directory: %q", errw)
	}
	if out, errw := packRun(t, "pack", "list"); !strings.HasPrefix(out, "name") {
		t.Fatalf("list with no user directory: %q %s", out, errw)
	}
	if _, errw := packRun(t, "pack", "remove", "mine"); !strings.Contains(errw, "no pack named mine is installed") {
		t.Fatalf("remove with no user directory: %q", errw)
	}
	// -site names the machine's directory; the file is read first.
	if _, errw := packRun(t, "pack", "install", "-site", filepath.Join(t.TempDir(), "absent.pack")); !strings.Contains(errw, "absent.pack: no such file") {
		t.Fatalf("install -site of an absent file: %q", errw)
	}
	if _, errw := packRun(t, "pack", "remove", "Not_A_Name"); !strings.Contains(errw, "pack remove takes a pack's name") {
		t.Fatalf("remove of what is no name: %q", errw)
	}

	// The directory's place is taken by a file.
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "taken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OSVBNG_PACKS", filepath.Join(base, "taken", "packs"))
	if _, errw := packRun(t, "pack", "install", good); !strings.Contains(errw, "not a directory") {
		t.Fatalf("install under a file: %q", errw)
	}

	// A directory that takes no write keeps what it has: the install
	// and the removal both say so.
	dir := filepath.Join(base, "packs")
	t.Setenv("OSVBNG_PACKS", dir)
	packRun(t, "pack", "install", good)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	other := writePack(t, "other.pack", "name other\nalias ups = user-planes\n")
	if _, errw := packRun(t, "pack", "install", other); !strings.Contains(errw, "permission denied") {
		t.Fatalf("install into a directory that takes no write: %q", errw)
	}
	if _, errw := packRun(t, "pack", "remove", "mine"); !strings.Contains(errw, "permission denied") {
		t.Fatalf("remove from a directory that takes no write: %q", errw)
	}
	if out, _ := packRun(t, "pack", "list"); !strings.Contains(out, "mine  1") || strings.Contains(out, "other") {
		t.Fatalf("the directory after both refusals: %q", out)
	}
}
