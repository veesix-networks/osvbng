// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package coverage is the ADR 0027 ratchet: per-package statement
// coverage measured from Go coverage profiles, compared against the
// committed baseline, which only moves up.
//
// Two columns are tracked per package. Unit is what the unit suite
// alone covers and is gated in hosted CI. Full merges the lab
// profiles (binaries built with -cover, run under GOCOVERDIR, see
// context/design/testing-strategy.md) and can only be gated where the
// labs run. Generated packages are excluded by path; a block is
// excluded only by a covskip marker that carries a reason.
package coverage

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// excluded lists the generated packages, relative to the module path.
// They are not authored here, so the ratchet never asks for them.
var excluded = []string{"gen/", "internal/dataplane/vpp/binapi/"}

// skipMarker on the first line of a block removes that block from the
// denominator. It must carry a reason; the reviewer reads it.
const skipMarker = "// covskip:"

// Count is one package's statements and how many were covered.
// Missing names the blocks no profile covered, as file:start,end
// spans sorted by position: a failure that only says 95.83 sends the
// reader back to a run they cannot see (hosted CI), one that names
// the blocks is actionable from the log.
type Count struct {
	Stmts   int
	Covered int
	Missing []string
}

// Percent rounds to two decimals, the precision the baseline records.
func (c Count) Percent() float64 {
	return math.Round(10000*float64(c.Covered)/float64(c.Stmts)) / 100
}

type blockKey struct {
	file                string
	startLine, startCol int
	endLine, endCol     int
}

// Measure merges the profiles (text format, any covermode) by block, a
// block counting as covered when any profile covered it, and returns
// statement coverage per package relative to the module at root.
func Measure(root string, profiles ...string) (map[string]Count, error) {
	module, err := modulePath(root)
	if err != nil {
		return nil, err
	}
	stmts := map[blockKey]int{}
	covered := map[blockKey]bool{}
	for _, p := range profiles {
		if err := readProfile(p, stmts, covered); err != nil {
			return nil, err
		}
	}
	skips := map[string]map[int]bool{}
	out := map[string]Count{}
	for k, n := range stmts {
		rel := strings.TrimPrefix(k.file, module+"/")
		if isExcluded(rel) {
			continue
		}
		if _, ok := skips[rel]; !ok {
			lines, err := skipLines(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				return nil, err
			}
			skips[rel] = lines
		}
		if skips[rel][k.startLine] {
			continue
		}
		pkg := rel[:strings.LastIndex(rel, "/")]
		c := out[pkg]
		c.Stmts += n
		if covered[k] {
			c.Covered += n
		} else {
			c.Missing = append(c.Missing, fmt.Sprintf("%s:%d.%d,%d.%d", rel, k.startLine, k.startCol, k.endLine, k.endCol))
		}
		out[pkg] = c
	}
	for pkg, c := range out {
		slices.SortFunc(c.Missing, compareSpans)
		out[pkg] = c
	}
	return out, nil
}

// CheckFresh refuses a lab profile whose blocks do not match the unit
// profiles' for a file both cover: the lab binary was built from other
// source, and merging it would count blocks that no longer exist as
// uncovered (the full column fell below the unit column once that
// way). The remedy is a rerun of the suite on the current build.
func CheckFresh(units, labs []string) error {
	known := map[string]map[string]bool{}
	for _, p := range units {
		stmts := map[blockKey]int{}
		if err := readProfile(p, stmts, map[blockKey]bool{}); err != nil {
			return err
		}
		for k := range stmts {
			if known[k.file] == nil {
				known[k.file] = map[string]bool{}
			}
			known[k.file][fmt.Sprintf("%d.%d,%d.%d", k.startLine, k.startCol, k.endLine, k.endCol)] = true
		}
	}
	for _, p := range labs {
		stmts := map[blockKey]int{}
		if err := readProfile(p, stmts, map[blockKey]bool{}); err != nil {
			return err
		}
		for k := range stmts {
			spans := known[k.file]
			if spans == nil {
				continue
			}
			span := fmt.Sprintf("%d.%d,%d.%d", k.startLine, k.startCol, k.endLine, k.endCol)
			if !spans[span] {
				return fmt.Errorf("lab profile %s is from another build (%s:%s is not a block of the current source); rerun the suite", p, k.file, span)
			}
		}
	}
	return nil
}

// compareSpans orders file:line.col,line.col spans by file, then by
// starting position numerically, so the missing list reads like the
// source does.
func compareSpans(a, b string) int {
	fa, sa, _ := strings.Cut(a, ":")
	fb, sb, _ := strings.Cut(b, ":")
	if fa != fb {
		return strings.Compare(fa, fb)
	}
	var la, ca, lb, cb int
	fmt.Sscanf(sa, "%d.%d", &la, &ca)
	fmt.Sscanf(sb, "%d.%d", &lb, &cb)
	if la != lb {
		return la - lb
	}
	return ca - cb
}

func modulePath(root string) (string, error) {
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("%s: no module line", f.Name())
}

func isExcluded(rel string) bool {
	for _, e := range excluded {
		if strings.HasPrefix(rel, e) {
			return true
		}
	}
	return false
}

// readProfile parses the text format `go test -coverprofile` and
// `go tool covdata textfmt` write: a mode line, then one line per
// block as file:start.col,end.col statements count.
func readProfile(path string, stmts map[blockKey]int, covered map[blockKey]bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	line := 0
	for sc.Scan() {
		line++
		text := sc.Text()
		if line == 1 && strings.HasPrefix(text, "mode:") {
			continue
		}
		k, n, count, err := parseBlock(text)
		if err != nil {
			return fmt.Errorf("%s:%d: %v", path, line, err)
		}
		stmts[k] = n
		if count > 0 {
			covered[k] = true
		}
	}
	return nil
}

func parseBlock(text string) (blockKey, int, int, error) {
	fields := strings.Fields(text)
	if len(fields) != 3 {
		return blockKey{}, 0, 0, errors.New("malformed block line")
	}
	file, span, ok := strings.Cut(fields[0], ":")
	if !ok {
		return blockKey{}, 0, 0, errors.New("malformed block position")
	}
	var k blockKey
	k.file = file
	if _, err := fmt.Sscanf(span, "%d.%d,%d.%d", &k.startLine, &k.startCol, &k.endLine, &k.endCol); err != nil {
		return blockKey{}, 0, 0, errors.New("malformed block span")
	}
	n, err := strconv.Atoi(fields[1])
	if err != nil {
		return blockKey{}, 0, 0, errors.New("malformed statement count")
	}
	count, err := strconv.Atoi(fields[2])
	if err != nil {
		return blockKey{}, 0, 0, errors.New("malformed hit count")
	}
	return k, n, count, nil
}

// skipLines returns the lines of the source file that carry a covskip
// marker. A marker without a reason is an error, not a skip.
func skipLines(path string) (map[int]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	lines := map[int]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	n := 0
	for sc.Scan() {
		n++
		_, after, ok := strings.Cut(sc.Text(), skipMarker)
		if !ok {
			continue
		}
		if strings.TrimSpace(after) == "" {
			return nil, fmt.Errorf("%s:%d: covskip marker without a reason", path, n)
		}
		lines[n] = true
	}
	return lines, nil
}

// Row is one baseline line: the two recorded percentages.
type Row struct {
	Unit float64
	Full float64
}

// Baseline is the committed per-package floor, keyed by package path
// relative to the module.
type Baseline map[string]Row

const baselineHeader = `# Coverage baseline (ADR 0027): percent of statements covered per
# package, unit suite alone and unit plus lab profiles. Never lowered;
# make cover-update rewrites it from the last measurement.
# package unit full
`

// ReadBaseline parses the file; a missing file is an empty baseline.
func ReadBaseline(path string) (Baseline, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Baseline{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := Baseline{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 3 {
			return nil, fmt.Errorf("%s:%d: want package, unit, full", path, n)
		}
		unit, err1 := strconv.ParseFloat(fields[1], 64)
		full, err2 := strconv.ParseFloat(fields[2], 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("%s:%d: malformed percentage", path, n)
		}
		b[fields[0]] = Row{Unit: unit, Full: full}
	}
	return b, nil
}

// WriteBaseline writes rows sorted by package, with the header.
func WriteBaseline(path string, b Baseline) error {
	var sb strings.Builder
	sb.WriteString(baselineHeader)
	for _, pkg := range sortedKeys(b) {
		fmt.Fprintf(&sb, "%s %.2f %.2f\n", pkg, b[pkg].Unit, b[pkg].Full)
	}
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

// Column selects which baseline number a check compares.
type Column int

const (
	Unit Column = iota
	Full
)

func (c Column) String() string {
	if c == Full {
		return "full"
	}
	return "unit"
}

func (r Row) get(c Column) float64 {
	if c == Full {
		return r.Full
	}
	return r.Unit
}

// Check compares one column of measured coverage against the baseline.
// Failures are what blocks a merge: a package below its floor, a
// package the baseline does not know, a baseline row for a package
// that no longer exists. Raises are packages measured above the floor,
// which the PR records with make cover-update.
func Check(measured map[string]Count, b Baseline, col Column) (failures, raises []string) {
	for _, pkg := range sortedKeys(measured) {
		got := measured[pkg].Percent()
		row, ok := b[pkg]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: not in the baseline (%.2f measured); run make cover-update", pkg, got))
			continue
		}
		want := row.get(col)
		switch {
		case got < want:
			failures = append(failures, fmt.Sprintf("%s: %s coverage %.2f is below the baseline %.2f; uncovered: %s",
				pkg, col, got, want, strings.Join(measured[pkg].Missing, " ")))
		case got > want:
			raises = append(raises, fmt.Sprintf("%s: %s coverage %.2f, baseline %.2f can be raised", pkg, col, got, want))
		}
	}
	for _, pkg := range sortedKeys(b) {
		if _, ok := measured[pkg]; !ok {
			failures = append(failures, fmt.Sprintf("%s: in the baseline but no longer measured; run make cover-update", pkg))
		}
	}
	return failures, raises
}

// Raise returns the baseline rewritten from a measurement. The unit
// column is always measured; full is nil when no lab profile was
// present, in which case the full column is kept and only lifted to
// the unit value where unit overtook it, since full merges unit and
// can never be lower. Any package that would go down is an error:
// the baseline is a ratchet, the PR adds the test instead.
func Raise(b Baseline, unit, full map[string]Count) (Baseline, error) {
	out := Baseline{}
	var lower []string
	for _, pkg := range sortedKeys(unit) {
		row := b[pkg]
		got := unit[pkg].Percent()
		if got < row.Unit {
			lower = append(lower, fmt.Sprintf("%s unit %.2f < %.2f", pkg, got, row.Unit))
		}
		row.Unit = got
		if full != nil {
			f := full[pkg].Percent()
			if f < row.Full {
				lower = append(lower, fmt.Sprintf("%s full %.2f < %.2f", pkg, f, row.Full))
			}
			row.Full = f
		}
		row.Full = math.Max(row.Full, row.Unit)
		out[pkg] = row
	}
	if lower != nil {
		return nil, fmt.Errorf("refusing to lower the baseline: %s", strings.Join(lower, ", "))
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, ",") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

// Main is the covercheck command: measure, then check or update the
// baseline. It returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("covercheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "module root")
	var units, labs repeated
	fs.Var(&units, "unit", "unit-suite profile, repeatable (at least one)")
	fs.Var(&labs, "lab", "lab profile, repeatable; enables the full column")
	baselinePath := fs.String("baseline", "coverage-baseline.txt", "baseline file, relative to root")
	update := fs.Bool("update", false, "rewrite the baseline from this measurement")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(units) == 0 {
		fmt.Fprintln(stderr, "covercheck: -unit is required")
		return 2
	}
	unit, err := Measure(*root, units...)
	if err != nil {
		fmt.Fprintln(stderr, "covercheck:", err)
		return 2
	}
	var full map[string]Count
	if len(labs) > 0 {
		if err := CheckFresh(units, labs); err != nil {
			fmt.Fprintln(stderr, "covercheck:", err)
			return 2
		}
		full, err = Measure(*root, append(append([]string{}, units...), labs...)...)
		if err != nil { // covskip: CheckFresh read every lab profile and the unit Measure walked every source file, so nothing is left to fail here
			fmt.Fprintln(stderr, "covercheck:", err)
			return 2
		}
	}
	path := filepath.Join(*root, *baselinePath)
	baseline, err := ReadBaseline(path)
	if err != nil {
		fmt.Fprintln(stderr, "covercheck:", err)
		return 2
	}
	if *update {
		raised, err := Raise(baseline, unit, full)
		if err != nil {
			fmt.Fprintln(stderr, "covercheck:", err)
			return 1
		}
		if err := WriteBaseline(path, raised); err != nil {
			fmt.Fprintln(stderr, "covercheck:", err)
			return 2
		}
		printTable(stdout, unit, full, raised)
		fmt.Fprintf(stdout, "baseline written: %s\n", path)
		return 0
	}
	printTable(stdout, unit, full, baseline)
	failures, raises := Check(unit, baseline, Unit)
	if full != nil {
		f, r := Check(full, baseline, Full)
		failures = append(failures, f...)
		raises = append(raises, r...)
	}
	for _, r := range raises {
		fmt.Fprintln(stdout, "raise:", r)
	}
	for _, f := range failures {
		fmt.Fprintln(stdout, "FAIL:", f)
	}
	if len(failures) > 0 {
		return 1
	}
	return 0
}

func printTable(w io.Writer, unit, full map[string]Count, b Baseline) {
	fmt.Fprintf(w, "%-44s %7s %7s %7s %7s\n", "package", "unit", "base", "full", "base")
	for _, pkg := range sortedKeys(unit) {
		fullCell := "-"
		if full != nil {
			fullCell = fmt.Sprintf("%.2f", full[pkg].Percent())
		}
		fmt.Fprintf(w, "%-44s %7.2f %7.2f %7s %7.2f\n", pkg, unit[pkg].Percent(), b[pkg].Unit, fullCell, b[pkg].Full)
	}
}
