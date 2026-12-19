// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// shortPack is the pack the docs ship, which every test here installs:
// a pack the documentation offers that the CLI refuses fails the build.
const shortPack = "../../docs/manage/packs/short.pack"

func writePack(t *testing.T, name, text string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

// ADR 0121's fourth amendment: a pack is installed from a file, kept
// where the next launch finds it, used by every command that takes
// words, and removed by name; the alias is replaced before the grammar
// reads the words, so what reaches the CP is the native path.
func TestAPackIsInstalledKeptAndUsed(t *testing.T) {
	t.Setenv("OSVBNG_PACKS", filepath.Join(t.TempDir(), "packs"))
	f := &fake{}
	addr := serve(t, f, nil)
	ctx := context.Background()
	run := func(args ...string) (string, string, int) {
		return run(t, ctx, append([]string{"-addr", addr}, args...)...)
	}
	lo := "/network-instances/network-instance[name=default]/interfaces/interface[id=lo-subs]"

	// Before any pack the word is the model's to refuse.
	if _, errw, code := run("set", "interface", "lo-subs", "mtu", "1400"); code != 1 || !strings.Contains(errw, `the top has no "interface"`) {
		t.Fatalf("an alias with no pack installed: %d %q", code, errw)
	}
	out, errw, code := run("pack", "install", shortPack)
	if code != 0 || !strings.Contains(out, "installed pack short: 8 aliases") {
		t.Fatalf("install: %d %q %s", code, out, errw)
	}
	// Each command is a new process to the operator: the pack is read
	// from where the install put it.
	if out, errw, code := run("set", "interface", "lo-subs", "mtu", "1400"); code != 0 || out != "set "+lo+"/config/mtu\n" {
		t.Fatalf("set through an alias: %d %q %s", code, out, errw)
	}
	if e := f.edits[0]; e.GetPath() != lo+"/config/mtu" || e.GetValue() != "1400" {
		t.Fatalf("the edit sent: %v", e)
	}
	if _, errw, code := run("delete", "interface", "lo-subs", "ipv4-address", "10.1.1.1/24"); code != 0 || f.deletes[0] != lo+"/config/ipv4-address[.=10.1.1.1/24]" {
		t.Fatalf("delete through an alias: %d %s %v", code, errw, f.deletes)
	}
	if _, errw, code := run("show", "user-plane", "up-9"); code != 1 || !strings.Contains(errw, "NotFound") {
		t.Fatalf("show through an alias: %d %q", code, errw)
	}
	if got := fromGNMI(nil, f.gets[len(f.gets)-1].Path[0]).String(); got != "/user-planes/user-plane[name=up-9]" {
		t.Fatalf("the show read %s", got)
	}
	f.actionOut = `{"dataplane-epoch":"2","pending-dataplane-restart":false}`
	if _, errw, code := run("request", "user-plane", "up-1", "restart-dataplane"); code != 0 || f.actions[0].GetPath() != "/user-planes/user-plane[name=up-1]/restart-dataplane" {
		t.Fatalf("request through an alias: %d %s", code, errw)
	}
	// The model's own words are untouched, and so is a path.
	if _, errw, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "mtu", "1400"); code != 0 {
		t.Fatalf("the native words with a pack installed: %d %s", code, errw)
	}
	// Only a first word is an alias: further down, the same word is a
	// list entry's key and is left alone.
	if _, errw, code := run("set", "user-planes", "user-plane", "interface"); code != 0 || f.edits[len(f.edits)-1].GetPath() != "/user-planes/user-plane[name=interface]" {
		t.Fatalf("an entry named as an alias: %d %s", code, errw)
	}

	// ? says what an alias is, what it still needs, and what follows it.
	if out, _, code := run("set", "?"); code != 0 || !strings.Contains(out, "interface <name>") || !strings.Contains(out, "alias (pack short)") || !strings.Contains(out, "network-instances") {
		t.Fatalf("? at the top: %d %q", code, out)
	}
	if out, _, code := run("set", "interface", "?"); code != 0 || !strings.Contains(out, "<name>") || !strings.Contains(out, "alias interface (pack short)") {
		t.Fatalf("? at an alias's argument: %d %q", code, out)
	}
	if out, _, code := run("set", "interface", "lo-subs", "?"); code != 0 || !strings.Contains(out, "mtu ") {
		t.Fatalf("? after an alias: %d %q", code, out)
	}
	if _, errw, code := run("set", "interface"); code != 1 || !strings.Contains(errw, "interface <name> (pack short) needs name") {
		t.Fatalf("an alias without its argument: %d %q", code, errw)
	}

	if out, _, code := run("pack", "list"); code != 0 || !strings.Contains(out, "short  8") {
		t.Fatalf("list: %d %q", code, out)
	}
	if out, _, code := run("pack", "show", "short"); code != 0 || !strings.Contains(out, "pool <name>") || !strings.Contains(out, "subscriber-management ipv4-pools ipv4-pool {name}") {
		t.Fatalf("show: %d %q", code, out)
	}
	if out, errw, code := run("pack", "remove", "short"); code != 0 || !strings.Contains(out, "removed pack short") {
		t.Fatalf("remove: %d %q %s", code, out, errw)
	}
	if _, errw, code := run("set", "interface", "lo-subs", "mtu", "1400"); code != 1 || !strings.Contains(errw, `the top has no "interface"`) {
		t.Fatalf("an alias after its pack was removed: %d %q", code, errw)
	}
}

// Several packs are used together, and two that give one word are
// refused: at the install, naming both, and at every command that
// takes words when the second was put there by hand. Nothing chooses
// between them; a command that takes no words still runs, so an open
// candidate is not stranded.
func TestTwoPacksThatGiveOneWordAreRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "packs")
	t.Setenv("OSVBNG_PACKS", dir)
	f := &fake{}
	addr := serve(t, f, nil)
	ctx := context.Background()
	run := func(args ...string) (string, string, int) {
		return run(t, ctx, append([]string{"-addr", addr}, args...)...)
	}
	if _, errw, code := run("pack", "install", shortPack); code != 0 {
		t.Fatalf("install: %d %s", code, errw)
	}
	second := writePack(t, "mine.pack", "name mine\nalias nat-pool {name} = nat pools pool {name}\nalias sys = system\n")
	if _, errw, code := run("pack", "install", second); code != 0 {
		t.Fatalf("a second pack with words of its own: %d %s", code, errw)
	}
	if _, errw, code := run("set", "sys", "name", "bng-1"); code != 0 {
		t.Fatalf("the second pack's alias: %d %s", code, errw)
	}
	if _, errw, code := run("set", "pool", "homes", "description", "x"); code != 0 {
		t.Fatalf("the first pack's alias beside it: %d %s", code, errw)
	}
	// The same pack again replaces itself.
	if _, errw, code := run("pack", "install", second); code != 0 {
		t.Fatalf("installing a pack again: %d %s", code, errw)
	}
	clash := writePack(t, "clash.pack", "name clash\nalias pool {name} = nat pools pool {name}\n")
	if _, errw, code := run("pack", "install", clash); code != 1 || !strings.Contains(errw, "packs clash and short both define alias pool") &&
		!strings.Contains(errw, "packs short and clash both define alias pool") {
		t.Fatalf("a pack that gives a word another has: %d %q", code, errw)
	}
	if _, err := os.Stat(filepath.Join(dir, "clash.pack")); err == nil {
		t.Fatal("a refused pack was kept")
	}
	// Put there by hand, it stops every command that takes words.
	text, _ := os.ReadFile(clash)
	if err := os.WriteFile(filepath.Join(dir, "clash.pack"), text, 0o644); err != nil {
		t.Fatal(err)
	}
	edits := len(f.edits)
	for _, args := range [][]string{
		{"set", "sys", "name", "bng-2"},
		{"set", "system", "name", "bng-2"},
		{"show", "system", "converged"},
		{"set", "?"},
		{"pack", "list"},
	} {
		if _, errw, code := run(args...); code != 1 || !strings.Contains(errw, "both define alias pool") {
			t.Errorf("%v with two packs clashing: %d %q", args, code, errw)
		}
	}
	if len(f.edits) != edits {
		t.Fatal("a command reached the CP past clashing packs")
	}
	if _, errw, code := run("diff"); code != 0 {
		t.Fatalf("a command that takes no words: %d %s", code, errw)
	}
	if _, errw, code := run("set", "/system/config/name", "bng-2"); code != 0 {
		t.Fatalf("a path with two packs clashing: %d %s", code, errw)
	}
	if _, errw, code := run("pack", "remove", "clash"); code != 0 {
		t.Fatalf("removing the clash: %d %s", code, errw)
	}
	if _, errw, code := run("set", "sys", "name", "bng-2"); code != 0 {
		t.Fatalf("after the clash was removed: %d %s", code, errw)
	}
}

// What a pack may not be: an alias that is a command of the CLI, a view
// or a word of the model, one that stands for nothing the model has,
// and a file that is not a pack.
func TestAPackIsCheckedBeforeItIsKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "packs")
	t.Setenv("OSVBNG_PACKS", dir)
	for name, c := range map[string]struct{ text, want string }{
		"a verb":             {"name p\nalias delete = system\n", "alias delete is a command of the CLI"},
		"commit":             {"name p\nalias commit = system\n", "alias commit is a command of the CLI"},
		"a view":             {"name p\nalias pools = subscriber-management ipv4-pools\n", "alias pools is a view of show"},
		"a model word":       {"name p\nalias system = user-planes\n", "alias system is a word the model has at its top"},
		"nothing":            {"name p\nalias thing = nowhere at all\n", `stands for "nowhere at all", which the model does not have`},
		"a verb inside":      {"name p\nalias thing = delete system\n", "which the model does not have"},
		"no name":            {"alias thing = system\n", "the pack has no name line"},
		"no alias":           {"name p\n", "pack p defines no alias"},
		"a bad name":         {"name ../p\nalias thing = system\n", "a pack's name is lower-case letters"},
		"twice":              {"name p\nalias a = system\nalias a = user-planes\n", "alias a is defined twice"},
		"an unused argument": {"name p\nalias a {x} = system\n", "takes {x} and does not use it"},
		"an unknown one":     {"name p\nalias a = user-planes user-plane {x}\n", "stands for {x}, which it does not take"},
		"two words":          {"name p\nalias show interface = system\n", "after alias show come its arguments"},
		"not a pack":         {"hello world\n", `"hello" is not name, description or alias`},
	} {
		_, errw, code := run(t, context.Background(), "pack", "install", writePack(t, "p.pack", c.text))
		if code != 1 || !strings.Contains(errw, c.want) {
			t.Errorf("%s: %d %q, want %q", name, code, errw, c.want)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 0 {
		t.Fatalf("a refused pack was kept: %v", files)
	}
	for _, args := range [][]string{{"pack", "frob"}, {"pack", "show"}, {"pack", "remove", "nope"}, {"pack", "show", "nope"}, {"pack", "install"}} {
		if _, _, code := run(t, context.Background(), args...); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// The pack the documentation prints is the pack the documentation
// ships: the page's block and the file beside it are one text.
func TestTheDocumentedPackIsTheShippedOne(t *testing.T) {
	page, err := os.ReadFile("../../docs/manage/cli-packs.md")
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(shortPack)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```pack\n(.*?)```").FindSubmatch(page)
	if m == nil || string(m[1]) != string(file) {
		t.Fatal("docs/manage/cli-packs.md does not print docs/manage/packs/short.pack as it is")
	}
}
