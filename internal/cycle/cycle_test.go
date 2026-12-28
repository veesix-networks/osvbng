// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cycle

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tree is a commit as the tests write one: path to content. Its
// object names are the contents, which is all a digest needs of them.
type tree map[string]string

func (t tree) Tree() ([]Entry, error) {
	var out []Entry
	for p, body := range t {
		out = append(out, Entry{Mode: "100644", Type: "blob", Object: body, Path: p})
	}
	return out, nil
}

func (t tree) Read(p string) ([]byte, error) {
	body, ok := t[p]
	if !ok {
		return nil, errors.New("no " + p)
	}
	return []byte(body), nil
}

// release is a small tree with every kind of path a release has.
func release() tree {
	return tree{
		"cmd/osvbng-cp/main.go":             "cp",
		"Makefile":                          "make",
		"scripts/lab-all.sh":                "skip=\" 23-hw-x520 44-hw-mlx5 60-acceptance 55-scale-mlx5 66-load-mlx5 67-load-steady $* \"\n",
		"coverage-baseline.txt":             "baseline",
		"docs/index.md":                     "docs",
		"README.md":                         "readme",
		".github/workflows/lab.yml":         "lab workflow",
		".github/workflows/hw.yml":          "env:\n  HW_SUITES_X520: 22-dpdk-vdev 23-hw-x520\n  HW_SUITES_CX5: 44-hw-mlx5\n",
		"tests/common.robot":                "common",
		"tests/lib/peer.sh":                 "peer",
		"tests/01-ipoe-punt/01.robot":       "one",
		"tests/01-ipoe-punt/config/cp.json": "../09-not-read/ is data, not a case",
		"tests/02-recovery/02.robot":        "${CURDIR}/../01-ipoe-punt/01.clab.yml, ${CURDIR}/../01-ipoe-punt/config and ${CURDIR}/../99-gone/x",
		"tests/22-dpdk-vdev/22.robot":       "twenty-two",
		"tests/23-hw-x520/23.robot":         "x520",
		"tests/44-hw-mlx5/44.robot":         "mlx5",
		"tests/60-acceptance/60.robot":      "acceptance",
		"tests/67-load-steady/67.robot":     "steady",
		"tests/55-scale-mlx5/55.robot":      "scale",
		"tests/66-load-mlx5/66.robot":       "limits",
	}
}

func digests(t *testing.T, r tree, load string) map[string]string {
	t.Helper()
	units, err := Units(r, load)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, u := range units {
		out[u.Name()] = u.Digest
	}
	return out
}

func TestTheProductDigestMovesWithTheProductAlone(t *testing.T) {
	base := release()
	entries, _ := base.Tree()
	want := Product(entries)
	for _, p := range []string{"tests/01-ipoe-punt/01.robot", "docs/index.md", "README.md", ".github/workflows/lab.yml",
		"coverage-baseline.txt", "scripts/release-gate.sh", "scripts/lab-all.sh", "internal/cycle/cycle.go", "cmd/cycle/main.go",
		"internal/cp/replica/followers_test.go",
		"release-notes/1.2.0.md", ".claude/settings.json", "context", "mkdocs.yml"} {
		r := release()
		r[p] = "changed"
		entries, _ := r.Tree()
		if got := Product(entries); got != want {
			t.Errorf("a change to %s moved the product digest", p)
		}
	}
	for _, p := range []string{"cmd/osvbng-cp/main.go", "Makefile", "scripts/cover.sh", "vpp", "a/path/nobody/thought/of"} {
		r := release()
		r[p] = "changed"
		entries, _ := r.Tree()
		if got := Product(entries); got == want {
			t.Errorf("a change to %s left the product digest as it was", p)
		}
	}
}

func TestAUnitsDigestMovesWithTheFilesItRuns(t *testing.T) {
	base := digests(t, release(), "full")
	for _, name := range []string{"lab/01-ipoe-punt", "lab/02-recovery", "lab/22-dpdk-vdev", "lab/ratchet", "nic-x520/22-dpdk-vdev",
		"nic-x520/23-hw-x520", "nic-cx5/44-hw-mlx5", "acceptance/60-acceptance", "load/67-load-steady", "load/55-scale-mlx5", "load/66-load-mlx5"} {
		if base[name] == "" {
			t.Errorf("no unit %s in %v", name, base)
		}
	}
	if _, ok := base["lab/23-hw-x520"]; ok {
		t.Error("the lab leg has a suite its list skips")
	}
	if len(base) != 11 {
		t.Errorf("%d units, want 11: %v", len(base), base)
	}
	moved := func(path string) map[string]bool {
		r := release()
		r[path] = "changed"
		out := map[string]bool{}
		for name, d := range digests(t, r, "full") {
			if d != base[name] {
				out[name] = true
			}
		}
		return out
	}
	same := func(got map[string]bool, want ...string) bool {
		if len(got) != len(want) {
			return false
		}
		for _, w := range want {
			if !got[w] {
				return false
			}
		}
		return true
	}
	// A suite's own file is its own, and the ratchet's when the
	// suite is the lab's.
	if got := moved("tests/22-dpdk-vdev/22.robot"); !same(got, "lab/22-dpdk-vdev", "nic-x520/22-dpdk-vdev", "lab/ratchet") {
		t.Errorf("a change to suite 22 moved %v", got)
	}
	if got := moved("tests/44-hw-mlx5/44.robot"); !same(got, "nic-cx5/44-hw-mlx5") {
		t.Errorf("a change to suite 44 moved %v", got)
	}
	// What a suite borrows is its own too.
	if got := moved("tests/01-ipoe-punt/01.robot"); !same(got, "lab/01-ipoe-punt", "lab/02-recovery", "lab/ratchet") {
		t.Errorf("a change to suite 01 moved %v", got)
	}
	// A leg's workflow is every unit's of the leg.
	if got := moved(".github/workflows/lab.yml"); !same(got, "lab/01-ipoe-punt", "lab/02-recovery", "lab/22-dpdk-vdev", "lab/ratchet") {
		t.Errorf("a change to lab.yml moved %v", got)
	}
	// The script that runs the lab's suites is no unit's. Its list is
	// kept here and a line added after it.
	r := release()
	r["scripts/lab-all.sh"] += "# changed\n"
	for name, d := range digests(t, r, "full") {
		if d != base[name] {
			t.Errorf("a change to lab-all.sh moved %s", name)
		}
	}
	// A suite added to its list is a unit fewer, and the ratchet's
	// over the suites that are left; the others are as they were.
	r = release()
	r["scripts/lab-all.sh"] = strings.Replace(r["scripts/lab-all.sh"], " 23-hw-x520 ", " 22-dpdk-vdev 23-hw-x520 ", 1)
	fewer := digests(t, r, "full")
	if _, ok := fewer["lab/22-dpdk-vdev"]; ok || len(fewer) != len(base)-1 {
		t.Errorf("with suite 22 in the list: %v", fewer)
	}
	for name, d := range fewer {
		if d != base[name] && name != "lab/ratchet" {
			t.Errorf("a suite added to the list moved %s", name)
		}
	}
	// A unit test is the ratchet's and no suite's.
	if got := moved("internal/cp/replica/followers_test.go"); !same(got, "lab/ratchet") {
		t.Errorf("a unit test moved %v", got)
	}
	// The baseline is the ratchet's alone.
	if got := moved("coverage-baseline.txt"); !same(got, "lab/ratchet") {
		t.Errorf("a change to the baseline moved %v", got)
	}
	// A shared file is every unit's.
	for _, p := range []string{"tests/common.robot", "tests/lib/peer.sh"} {
		if got := moved(p); len(got) != len(base) {
			t.Errorf("a change to %s moved %d of %d units", p, len(got), len(base))
		}
	}
	// The product is no unit's.
	if got := moved("cmd/osvbng-cp/main.go"); len(got) != 0 {
		t.Errorf("a change to the product moved %v", got)
	}
}

func TestAPatchReleasesLoadLegIsTheSteadySuite(t *testing.T) {
	got := digests(t, release(), "steady")
	if _, ok := got["load/67-load-steady"]; !ok || len(got) != 9 {
		t.Errorf("units of a patch release: %v", got)
	}
}

func TestUnitsRefusesATreeItCannotRead(t *testing.T) {
	for name, edit := range map[string]func(tree){
		"no hw.yml":              func(r tree) { delete(r, ".github/workflows/hw.yml") },
		"hw.yml names no list":   func(r tree) { r[".github/workflows/hw.yml"] = "env:\n  HW_SUITES_X520: 23-hw-x520\n" },
		"no lab-all.sh":          func(r tree) { delete(r, "scripts/lab-all.sh") },
		"lab-all.sh has no list": func(r tree) { r["scripts/lab-all.sh"] = "for dir in tests/*; do :; done\n" },
		"a list names no suite":  func(r tree) { r[".github/workflows/hw.yml"] += "  HW_SUITES_CX5: 45-nowhere\n" },
		"the x520 list is not one": func(r tree) {
			r[".github/workflows/hw.yml"] = "  HW_SUITES_X520: 24-nowhere\n  HW_SUITES_CX5: 44-hw-mlx5\n"
		},
		"no acceptance suite": func(r tree) { delete(r, "tests/60-acceptance/60.robot") },
		"no load suite":       func(r tree) { delete(r, "tests/66-load-mlx5/66.robot") },
	} {
		r := release()
		edit(r)
		if _, err := Units(r, "full"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A file of a suite that cannot be read.
	if _, err := Units(unreadable{release(), "tests/02-recovery/02.robot"}, "full"); err == nil {
		t.Error("an unreadable case: no error")
	}
	if _, err := Units(noTree{}, "full"); err == nil {
		t.Error("no tree: no error")
	}
}

type unreadable struct {
	tree
	path string
}

func (u unreadable) Read(p string) ([]byte, error) {
	if p == u.path {
		return nil, errors.New("unreadable")
	}
	return u.tree.Read(p)
}

type noTree struct{ tree }

func (noTree) Tree() ([]Entry, error) { return nil, errors.New("no tree") }

func TestParseTree(t *testing.T) {
	got, err := ParseTree(strings.NewReader("100644 blob aaa\tcmd/a b.go\n160000 commit bbb\tvpp\n"))
	if err != nil || len(got) != 2 || got[0] != (Entry{"100644", "blob", "aaa", "cmd/a b.go"}) || got[1].Type != "commit" {
		t.Errorf("ParseTree: %v, %v", got, err)
	}
	for _, bad := range []string{"100644 blob aaa cmd/a.go\n", "100644 blob\tcmd/a.go\n"} {
		if _, err := ParseTree(strings.NewReader(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestARecordStandsWhileBothDigestsAreTheUnits(t *testing.T) {
	dir := t.TempDir()
	u := Unit{Leg: Lab, Suite: "59-ipoe-bfd", Digest: "d1"}
	if s, _, err := Read(dir, "p1", u); err != nil || s != NotRun {
		t.Fatalf("before any record: %v, %v", s, err)
	}
	if err := Write(dir, Record{Unit: u, Product: "p1", Pass: true, Run: "7"}); err != nil {
		t.Fatal(err)
	}
	if s, r, err := Read(dir, "p1", u); err != nil || s != Passed || r.Run != "7" {
		t.Errorf("the record written: %v, %+v, %v", s, r, err)
	}
	// The product changed: nothing stands (point 4).
	if s, _, _ := Read(dir, "p2", u); s != NotRun {
		t.Errorf("for another product: %v", s)
	}
	// The suite's files changed: its record does not stand (point 3).
	if s, _, _ := Read(dir, "p1", Unit{Leg: Lab, Suite: "59-ipoe-bfd", Digest: "d2"}); s != NotRun {
		t.Errorf("for other files: %v", s)
	}
	// A later failure replaces the pass.
	if err := Write(dir, Record{Unit: u, Product: "p1", Pass: false}); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := Read(dir, "p1", u); s != Failed {
		t.Errorf("after a failure: %v", s)
	}
	// A record that is not one, and a directory where one should be.
	if err := os.WriteFile(file(dir, "p1", u.Name()), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(dir, "p1", u); err == nil {
		t.Error("a broken record read")
	}
	if _, err := Stand(dir, "p1", []Unit{u}); err == nil {
		t.Error("Stand read a broken record")
	}
	other := Unit{Leg: Lab, Suite: "12-routing", Digest: "d"}
	if err := os.MkdirAll(file(dir, "p1", other.Name()), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(dir, "p1", other); err == nil {
		t.Error("a directory read as a record")
	}
	// A records directory that cannot be made.
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(blocked, Record{Unit: u, Product: "p1"}); err == nil {
		t.Error("a record written under a file")
	}
}

func TestTheGateReadsTheRecords(t *testing.T) {
	a, b, c := Unit{Leg: Lab, Suite: "a"}, Unit{Leg: Lab, Suite: "b"}, Unit{Leg: Load, Suite: "c"}
	for _, tc := range []struct {
		stand          []Standing
		leg            string
		state, summary string
	}{
		{[]Standing{{a, Passed}, {b, Passed}, {c, Passed}}, "", "success", "lab 2 of 2; load 1 of 1"},
		{[]Standing{{a, Passed}, {b, NotRun}, {c, Passed}}, "", "pending", "lab 1 of 2; load 1 of 1"},
		{[]Standing{{a, NotRun}, {b, Failed}, {c, NotRun}}, "", "failure", "lab 0 of 2, 1 failed; load 0 of 1"},
		{[]Standing{{a, Failed}, {b, NotRun}, {c, Passed}}, "", "failure", "lab 0 of 2, 1 failed; load 1 of 1"},
		{[]Standing{{a, Failed}, {b, NotRun}, {c, Passed}}, Load, "success", "load 1 of 1"},
		{[]Standing{{a, Passed}}, Load, "pending", "no unit"},
	} {
		state, summary := Gate(tc.stand, tc.leg)
		if state != tc.state || summary != tc.summary {
			t.Errorf("Gate(%v, %q) = %q, %q; want %q, %q", tc.stand, tc.leg, state, summary, tc.state, tc.summary)
		}
	}
}

// commit makes a git repository of a tree and returns its directory.
func commit(t *testing.T, r tree) string {
	t.Helper()
	dir := t.TempDir()
	for p, body := range r {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.net", "commit", "-q", "-m", "a release"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func TestTheCommand(t *testing.T) {
	now = func() time.Time { return time.Date(2026, 12, 28, 7, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = time.Now })
	dir := commit(t, release())
	records := t.TempDir()
	run := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(args, &out, &errs)
		return code, out.String(), errs.String()
	}
	code, product, _ := run("product", "-C", dir)
	if code != 0 || len(strings.TrimSpace(product)) != 16 {
		t.Fatalf("product: %d, %q", code, product)
	}
	code, units, _ := run("units", "-C", dir)
	if code != 0 || strings.Count(units, "\n") != 11 || !strings.Contains(units, "lab/ratchet ") {
		t.Fatalf("units: %d, %q", code, units)
	}
	code, missing, _ := run("missing", "-C", dir, "-records", records)
	if code != 0 || strings.Count(missing, "\n") != 11 {
		t.Fatalf("missing with no record: %d, %q", code, missing)
	}
	if code, out, _ := run("gate", "-C", dir, "-records", records); code != 1 || !strings.HasPrefix(out, "pending\t") {
		t.Errorf("gate with no record: %d, %q", code, out)
	}
	for _, line := range strings.Fields(missing) {
		verdict := "pass"
		if line == "lab/02-recovery" {
			verdict = "fail"
		}
		if code, out, errs := run("record", "-C", dir, "-records", records, "-unit", line, "-verdict", verdict, "-run", "42"); code != 0 ||
			!strings.Contains(out, line+" "+verdict+" for product "+strings.TrimSpace(product)) {
			t.Fatalf("record %s: %d, %q, %q", line, code, out, errs)
		}
	}
	if code, out, _ := run("missing", "-C", dir, "-records", records); code != 0 || out != "lab/02-recovery\n" {
		t.Errorf("missing after one failure: %d, %q", code, out)
	}
	if code, out, _ := run("gate", "-C", dir, "-records", records); code != 1 || !strings.HasPrefix(out, "failure\tlab 3 of 4, 1 failed") {
		t.Errorf("gate after one failure: %d, %q", code, out)
	}
	if code, out, _ := run("gate", "-C", dir, "-records", records, "-leg", "load"); code != 0 || out != "success\tload 3 of 3\n" {
		t.Errorf("the load leg's gate: %d, %q", code, out)
	}
	if code, _, _ := run("record", "-C", dir, "-records", records, "-unit", "lab/02-recovery", "-verdict", "pass"); code != 0 {
		t.Fatal("the rerun was not recorded")
	}
	if code, out, _ := run("gate", "-C", dir, "-records", records); code != 0 || !strings.HasPrefix(out, "success\t") {
		t.Errorf("gate with every record: %d, %q", code, out)
	}
	body, err := os.ReadFile(file(records, strings.TrimSpace(product), "lab/02-recovery"))
	if err != nil || !strings.Contains(string(body), `"at": "2026-12-28T07:00:00Z"`) || !strings.Contains(string(body), `"commit": "`) {
		t.Errorf("the record: %s, %v", body, err)
	}

	// What the command refuses.
	broken := filepath.Join(records, strings.TrimSpace(product), "lab__01-ipoe-punt.json")
	if err := os.WriteFile(broken, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bare := release()
	delete(bare, ".github/workflows/hw.yml")
	for name, args := range map[string][]string{
		"no command":         {},
		"an unknown flag":    {"units", "-nothing"},
		"an unknown ref":     {"product", "-C", dir, "-ref", "nowhere"},
		"a tree with no hw":  {"units", "-C", commit(t, bare)},
		"no records":         {"missing", "-C", dir},
		"a broken record":    {"gate", "-C", dir, "-records", records},
		"a verdict of maybe": {"record", "-C", dir, "-records", records, "-unit", "lab/02-recovery", "-verdict", "maybe"},
		"no such unit":       {"record", "-C", dir, "-records", records, "-unit", "lab/99-nothing", "-verdict", "pass"},
		"records in a file":  {"record", "-C", dir, "-records", blocked, "-unit", "lab/02-recovery", "-verdict", "pass"},
		"an unknown command": {"forget", "-C", dir, "-records", records},
	} {
		if code, _, errs := run(args...); code != 2 || errs == "" {
			t.Errorf("%s: exit %d, %q", name, code, errs)
		}
	}
}
