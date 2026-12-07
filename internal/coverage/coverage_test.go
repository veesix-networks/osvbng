// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package coverage

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const module = "example.com/mod"

// tree writes a fake module: go.mod plus the named files, and returns
// its root. Files are keyed by path relative to the module.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module " + module + "\n\ngo 1.25\n"
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func profile(t *testing.T, root, name, body string) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.WriteFile(p, []byte("mode: set\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Three-line source so block start lines 1 to 3 exist for the marker
// scan; the profile decides what the blocks mean.
const src = "package p\n\nfunc f() {}\n"

func TestMeasureMergesByBlockAndExcludesGenerated(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/a/a.go":                        src,
		"internal/b/b.go":                        src,
		"gen/x/x.go":                             src,
		"internal/dataplane/vpp/binapi/ip/ip.go": src,
	})
	// Two unit test binaries each report every block; a block covered
	// by either counts once. The second profile covers b's block that
	// the first missed.
	p1 := profile(t, root, "p1.out",
		module+"/internal/a/a.go:1.1,1.10 2 1\n"+
			module+"/internal/a/a.go:2.1,2.10 2 0\n"+
			module+"/internal/b/b.go:1.1,1.10 4 0\n"+
			module+"/gen/x/x.go:1.1,1.10 9 0\n"+
			module+"/internal/dataplane/vpp/binapi/ip/ip.go:1.1,1.10 9 0\n")
	p2 := profile(t, root, "p2.out",
		module+"/internal/a/a.go:1.1,1.10 2 0\n"+
			module+"/internal/a/a.go:2.1,2.10 2 0\n"+
			module+"/internal/b/b.go:1.1,1.10 4 3\n")
	got, err := Measure(root, p1, p2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("packages %v, want a and b only", got)
	}
	if a := got["internal/a"]; a.Stmts != 4 || a.Covered != 2 || a.Percent() != 50 {
		t.Fatalf("a = %+v", a)
	}
	// The uncovered block is named by its span, relative to the module.
	if a := got["internal/a"]; strings.Join(a.Missing, " ") != "internal/a/a.go:2.1,2.10" {
		t.Fatalf("a missing = %v", a.Missing)
	}
	if b := got["internal/b"]; b.Stmts != 4 || b.Covered != 4 || b.Percent() != 100 || len(b.Missing) != 0 {
		t.Fatalf("b = %+v", b)
	}
}

func TestMeasureMissingInSourceOrder(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/a/a.go": "package p\n",
		"internal/a/b.go": "package p\n",
	})
	// Line 10 sorts after line 9 numerically, not lexically; columns
	// break the tie on one line; files sort by name.
	p := profile(t, root, "p.out",
		module+"/internal/a/b.go:1.1,1.10 1 0\n"+
			module+"/internal/a/a.go:10.1,10.10 1 0\n"+
			module+"/internal/a/a.go:9.12,9.20 1 0\n"+
			module+"/internal/a/a.go:9.1,9.10 1 0\n")
	got, err := Measure(root, p)
	if err != nil {
		t.Fatal(err)
	}
	want := "internal/a/a.go:9.1,9.10 internal/a/a.go:9.12,9.20 internal/a/a.go:10.1,10.10 internal/a/b.go:1.1,1.10"
	if s := strings.Join(got["internal/a"].Missing, " "); s != want {
		t.Fatalf("missing = %s", s)
	}
}

func TestMeasureSkipMarker(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/a/a.go": "package p\n\nfunc f() { // covskip: mock cannot fail here\n}\n",
	})
	p := profile(t, root, "p.out",
		module+"/internal/a/a.go:1.1,1.10 1 1\n"+
			module+"/internal/a/a.go:3.1,3.10 3 0\n")
	got, err := Measure(root, p)
	if err != nil {
		t.Fatal(err)
	}
	if a := got["internal/a"]; a.Stmts != 1 || a.Covered != 1 || len(a.Missing) != 0 {
		t.Fatalf("marked block still counted: %+v", a)
	}
}

func TestMeasureSkipMarkerNeedsReason(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/a/a.go": "package p\n\nfunc f() { // covskip:\n}\n",
	})
	p := profile(t, root, "p.out", module+"/internal/a/a.go:3.1,3.10 3 0\n")
	_, err := Measure(root, p)
	if err == nil || !strings.Contains(err.Error(), "a.go:3: covskip marker without a reason") {
		t.Fatalf("err = %v", err)
	}
}

func TestMeasureErrors(t *testing.T) {
	root := tree(t, map[string]string{"internal/a/a.go": src})
	cases := map[string]string{
		"malformed block line":      "junk\n",
		"malformed block position":  "nocolon 1 1\n",
		"malformed block span":      module + "/internal/a/a.go:x 1 1\n",
		"malformed statement count": module + "/internal/a/a.go:1.1,1.2 x 1\n",
		"malformed hit count":       module + "/internal/a/a.go:1.1,1.2 1 x\n",
	}
	for want, body := range cases {
		p := profile(t, root, "p.out", body)
		if _, err := Measure(root, p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", body, err)
		}
	}
	if _, err := Measure(root, filepath.Join(root, "missing.out")); err == nil {
		t.Error("missing profile accepted")
	}
	// A profile naming a file that is not in the tree cannot be
	// scanned for markers.
	p := profile(t, root, "p.out", module+"/internal/a/gone.go:1.1,1.2 1 1\n")
	if _, err := Measure(root, p); err == nil {
		t.Error("missing source accepted")
	}
	if _, err := Measure(t.TempDir(), p); err == nil {
		t.Error("root without go.mod accepted")
	}
	bad := tree(t, map[string]string{})
	if err := os.WriteFile(filepath.Join(bad, "go.mod"), []byte("go 1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Measure(bad, p); err == nil || !strings.Contains(err.Error(), "no module line") {
		t.Errorf("go.mod without module line: %v", err)
	}
}

func TestBaselineRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coverage-baseline.txt")
	empty, err := ReadBaseline(path)
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing file: %v %v", empty, err)
	}
	want := Baseline{"internal/b": {Unit: 50, Full: 75.5}, "internal/a": {Unit: 100, Full: 100}}
	if err := WriteBaseline(path, want); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(raw), "# Coverage baseline") || !strings.HasSuffix(string(raw), "internal/a 100.00 100.00\ninternal/b 50.00 75.50\n") {
		t.Fatalf("file:\n%s", raw)
	}
	got, err := ReadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["internal/a"] != want["internal/a"] || got["internal/b"] != want["internal/b"] {
		t.Fatalf("got %v", got)
	}
	for _, body := range []string{"internal/a 1\n", "internal/a x 1\n"} {
		os.WriteFile(path, []byte(body), 0o644)
		if _, err := ReadBaseline(path); err == nil {
			t.Errorf("%q accepted", body)
		}
	}
	os.Chmod(path, 0)
	if _, err := ReadBaseline(path); err == nil && os.Getuid() != 0 {
		t.Error("unreadable baseline accepted")
	}
	if err := WriteBaseline(filepath.Join(t.TempDir(), "no", "dir", "b.txt"), want); err == nil {
		t.Error("write into a missing directory succeeded")
	}
}

func TestCheck(t *testing.T) {
	measured := map[string]Count{
		"internal/below":   {Stmts: 10, Covered: 5, Missing: []string{"internal/below/b.go:3.1,4.2", "internal/below/b.go:7.1,7.9"}},
		"internal/above":   {Stmts: 10, Covered: 10},
		"internal/same":    {Stmts: 10, Covered: 9},
		"internal/unknown": {Stmts: 10, Covered: 1},
	}
	b := Baseline{
		"internal/below": {Unit: 60, Full: 60},
		"internal/above": {Unit: 90, Full: 100},
		"internal/same":  {Unit: 90, Full: 90},
		"internal/stale": {Unit: 1, Full: 1},
	}
	failures, raises := Check(measured, b, Unit)
	want := []string{
		"internal/below: unit coverage 50.00 is below the baseline 60.00; uncovered: internal/below/b.go:3.1,4.2 internal/below/b.go:7.1,7.9",
		"internal/unknown: not in the baseline (10.00 measured); run make cover-update",
		"internal/stale: in the baseline but no longer measured; run make cover-update",
	}
	if strings.Join(failures, "\n") != strings.Join(want, "\n") {
		t.Fatalf("failures:\n%s", strings.Join(failures, "\n"))
	}
	if len(raises) != 1 || raises[0] != "internal/above: unit coverage 100.00, baseline 90.00 can be raised" {
		t.Fatalf("raises: %v", raises)
	}
	// The full column reads the other number: above is at its floor.
	_, raises = Check(map[string]Count{"internal/above": {Stmts: 1, Covered: 1}}, b, Full)
	if len(raises) != 0 {
		t.Fatalf("full raises: %v", raises)
	}
	if Unit.String() != "unit" || Full.String() != "full" {
		t.Fatal("column names")
	}
}

func TestRaise(t *testing.T) {
	b := Baseline{
		"internal/a":    {Unit: 50, Full: 70},
		"internal/gone": {Unit: 1, Full: 1},
	}
	unit := map[string]Count{
		"internal/a":   {Stmts: 10, Covered: 8},
		"internal/new": {Stmts: 10, Covered: 3},
	}
	// Unit only: full is kept, lifted where unit overtook it, and a
	// new package starts with full equal to unit.
	got, err := Raise(b, unit, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["internal/a"] != (Row{Unit: 80, Full: 80}) || got["internal/new"] != (Row{Unit: 30, Full: 30}) || len(got) != 2 {
		t.Fatalf("unit-only raise: %v", got)
	}
	full := map[string]Count{
		"internal/a":   {Stmts: 10, Covered: 9},
		"internal/new": {Stmts: 10, Covered: 10},
	}
	got, err = Raise(b, unit, full)
	if err != nil {
		t.Fatal(err)
	}
	if got["internal/a"] != (Row{Unit: 80, Full: 90}) || got["internal/new"] != (Row{Unit: 30, Full: 100}) {
		t.Fatalf("full raise: %v", got)
	}
	// Going down is refused in either column.
	_, err = Raise(b, map[string]Count{"internal/a": {Stmts: 10, Covered: 4}}, nil)
	if err == nil || !strings.Contains(err.Error(), "internal/a unit 40.00 < 50.00") {
		t.Fatalf("lower unit: %v", err)
	}
	_, err = Raise(b, unit, map[string]Count{"internal/a": {Stmts: 10, Covered: 6}, "internal/new": {Stmts: 1, Covered: 1}})
	if err == nil || !strings.Contains(err.Error(), "internal/a full 60.00 < 70.00") {
		t.Fatalf("lower full: %v", err)
	}
}

// run invokes Main the way scripts/cover.sh does and returns the exit
// code with the combined output.
func run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := Main(args, &out, &out)
	return code, out.String()
}

func TestMainCheckAndUpdate(t *testing.T) {
	root := tree(t, map[string]string{"internal/a/a.go": src, "internal/b/b.go": src})
	unit := profile(t, root, "unit.out",
		module+"/internal/a/a.go:1.1,1.10 2 1\n"+
			module+"/internal/a/a.go:2.1,2.10 2 0\n"+
			module+"/internal/b/b.go:1.1,1.10 4 0\n")
	lab := profile(t, root, "lab.out",
		module+"/internal/b/b.go:1.1,1.10 4 1\n")

	// No baseline yet: every package is a failure until recorded.
	code, out := run(t, "-root", root, "-unit", unit)
	if code != 1 || !strings.Contains(out, "FAIL: internal/a: not in the baseline") {
		t.Fatalf("code %d\n%s", code, out)
	}
	code, out = run(t, "-root", root, "-unit", unit, "-lab", lab, "-update")
	if code != 0 || !strings.Contains(out, "baseline written") {
		t.Fatalf("update: code %d\n%s", code, out)
	}
	b, _ := ReadBaseline(filepath.Join(root, "coverage-baseline.txt"))
	if b["internal/a"] != (Row{Unit: 50, Full: 50}) || b["internal/b"] != (Row{Unit: 0, Full: 100}) {
		t.Fatalf("baseline %v", b)
	}

	// Unit-only check passes against the unit column and shows the
	// full column as unmeasured.
	code, out = run(t, "-root", root, "-unit", unit)
	if code != 0 || !strings.Contains(out, "internal/b") || !strings.Contains(out, "   0.00    0.00       -  100.00") {
		t.Fatalf("unit check: code %d\n%s", code, out)
	}
	// A second unit profile (covercheck measuring itself) merges into
	// the unit column, so it is a raise there, not a lab result.
	code, out = run(t, "-root", root, "-unit", unit, "-unit", lab)
	if code != 0 || !strings.Contains(out, "raise: internal/b: unit coverage 100.00, baseline 0.00 can be raised") {
		t.Fatalf("two unit profiles: code %d\n%s", code, out)
	}
	// With the lab profile both columns are checked and pass.
	code, out = run(t, "-root", root, "-unit", unit, "-lab", lab)
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("full check: code %d\n%s", code, out)
	}
	// A regression in the lab-covered code fails the full column only
	// when the lab profile is present.
	empty := profile(t, root, "empty.out", module+"/internal/b/b.go:1.1,1.10 4 0\n")
	code, out = run(t, "-root", root, "-unit", unit, "-lab", empty)
	if code != 1 || !strings.Contains(out, "FAIL: internal/b: full coverage 0.00 is below the baseline 100.00") {
		t.Fatalf("full regression: code %d\n%s", code, out)
	}
	// An improvement is reported as a raise, never a failure.
	better := profile(t, root, "better.out",
		module+"/internal/a/a.go:1.1,1.10 2 1\n"+
			module+"/internal/a/a.go:2.1,2.10 2 1\n"+
			module+"/internal/b/b.go:1.1,1.10 4 0\n")
	code, out = run(t, "-root", root, "-unit", better)
	if code != 0 || !strings.Contains(out, "raise: internal/a: unit coverage 100.00, baseline 50.00 can be raised") {
		t.Fatalf("raise: code %d\n%s", code, out)
	}
	// Updating from a worse measurement is refused.
	worse := profile(t, root, "worse.out",
		module+"/internal/a/a.go:1.1,1.10 2 0\n"+
			module+"/internal/a/a.go:2.1,2.10 2 0\n"+
			module+"/internal/b/b.go:1.1,1.10 4 0\n")
	code, out = run(t, "-root", root, "-unit", worse, "-update")
	if code != 1 || !strings.Contains(out, "refusing to lower the baseline") {
		t.Fatalf("lower: code %d\n%s", code, out)
	}
}

func TestMainUsageAndIOErrors(t *testing.T) {
	root := tree(t, map[string]string{"internal/a/a.go": src})
	unit := profile(t, root, "unit.out", module+"/internal/a/a.go:1.1,1.10 2 1\n")
	if code, _ := run(t, "-bogus"); code != 2 {
		t.Error("bad flag accepted")
	}
	if code, out := run(t, "-root", root); code != 2 || !strings.Contains(out, "-unit is required") {
		t.Errorf("missing -unit: %d %s", code, out)
	}
	if code, _ := run(t, "-root", root, "-unit", filepath.Join(root, "missing.out")); code != 2 {
		t.Error("missing unit profile accepted")
	}
	if code, _ := run(t, "-root", root, "-unit", unit, "-lab", filepath.Join(root, "missing.out")); code != 2 {
		t.Error("missing lab profile accepted")
	}
	os.WriteFile(filepath.Join(root, "coverage-baseline.txt"), []byte("bad row\n"), 0o644)
	if code, _ := run(t, "-root", root, "-unit", unit); code != 2 {
		t.Error("malformed baseline accepted")
	}
	os.Remove(filepath.Join(root, "coverage-baseline.txt"))
	if code, _ := run(t, "-root", root, "-unit", unit, "-baseline", "no/such/dir/b.txt", "-update"); code != 2 {
		t.Error("unwritable baseline path accepted")
	}
}

// A lab profile built from other source carries blocks the unit
// profile does not know for the same file; merging it would inflate
// the denominator, so the check refuses it and names the block.
func TestMainRefusesStaleLabProfile(t *testing.T) {
	root := tree(t, map[string]string{"internal/a/a.go": src})
	unit := profile(t, root, "unit.out", module+"/internal/a/a.go:1.1,1.10 2 1\n")
	stale := profile(t, root, "stale.out", module+"/internal/a/a.go:1.1,1.12 2 1\n")
	fresh := profile(t, root, "fresh.out", module+"/internal/a/a.go:1.1,1.10 2 1\n"+module+"/internal/z/z.go:1.1,1.10 2 1\n")
	code, out := run(t, "-root", root, "-unit", unit, "-lab", stale)
	if code != 2 || !strings.Contains(out, "from another build") || !strings.Contains(out, "1.1,1.12") {
		t.Fatalf("stale lab profile: code %d\n%s", code, out)
	}
	// A file the unit suite never instrumented is not evidence of
	// staleness; the lab binary may simply cover more.
	if err := CheckFresh([]string{unit}, []string{fresh}); err != nil {
		t.Fatalf("fresh profile refused: %v", err)
	}
	if err := CheckFresh([]string{unit}, []string{filepath.Join(root, "missing.out")}); err == nil {
		t.Fatal("unreadable lab profile accepted")
	}
	if err := CheckFresh([]string{filepath.Join(root, "missing.out")}, []string{fresh}); err == nil {
		t.Fatal("unreadable unit profile accepted")
	}
}
