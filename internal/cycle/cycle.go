// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cycle is the release cycle's bookkeeping (ADR 0141): a
// suite's or a leg's result is a record of what it ran, the product's
// tree and the suite's own files, and stands until one of them
// changes. The package names both with a digest, says which units a
// release is made of, which of them have no passing record, and what
// the gate reads from the records. It runs nothing and writes one
// file a record; the workflows keep the records on a branch.
package cycle

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Entry is one blob or submodule of a tree, as `git ls-tree -r` has
// it: the object is the content's name, so two trees agree on a path
// exactly when its entry is the same.
type Entry struct {
	Mode, Type, Object, Path string
}

// Repo is what the package reads of a commit: its tree and a file's
// content. The command reads git; the tests hand it a tree.
type Repo interface {
	Tree() ([]Entry, error)
	Read(path string) ([]byte, error)
}

// ParseTree reads `git ls-tree -r <ref>`: "<mode> <type> <object>\t<path>".
func ParseTree(r io.Reader) ([]Entry, error) {
	var out []Entry
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		meta, p, ok := strings.Cut(sc.Text(), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("ls-tree line %q: want mode, type, object and a path", sc.Text())
		}
		out = append(out, Entry{Mode: f[0], Type: f[1], Object: f[2], Path: p})
	}
	return out, sc.Err()
}

// digest names a set of entries: order does not matter, a path and
// its object do.
func digest(entries []Entry) string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, e.Mode+" "+e.Object+" "+e.Path)
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

// labAll runs the lab leg's suites and holds the list of those it
// leaves to the hardware legs: how the lab's units run, so theirs and
// not the product's.
const labAll = "scripts/lab-all.sh"

// tooling is the cycle's own bookkeeping. A change to it changes how a
// result is kept, not what was tested, so it is in no digest: the
// change that introduced the records would otherwise have voided every
// record it was written to keep.
var tooling = map[string]bool{
	"scripts/release-cycle.sh":      true,
	"scripts/release-gate.sh":       true,
	"scripts/cycle-records.sh":      true,
	labAll:                          true,
	"coverage-baseline.txt":         true,
	".release-please-manifest.json": true,
}

// isProduct says whether a path is what the images, the packages and
// the binaries are built from (ADR 0141 point 1). The tests, the
// documentation and the design memory are not; the workflows are how
// a leg runs and belong to the units they run (shared). Everything
// else is, the build's scripts and the submodule pins of vpp and frr
// included: a path nobody thought of is the product's.
func isProduct(p string) bool {
	switch {
	case tooling[p],
		strings.HasPrefix(p, "tests/"),
		strings.HasPrefix(p, "docs/"),
		strings.HasPrefix(p, "release-notes/"),
		strings.HasPrefix(p, ".github/"),
		strings.HasPrefix(p, ".claude/"),
		strings.HasPrefix(p, "cmd/cycle/"),
		strings.HasPrefix(p, "internal/cycle/"),
		p == "context", p == "mkdocs.yml",
		strings.HasSuffix(p, ".md"):
		return false
	}
	return true
}

// Product is the product digest of a tree.
func Product(tree []Entry) string {
	var in []Entry
	for _, e := range tree {
		if isProduct(e.Path) {
			in = append(in, e)
		}
	}
	return digest(in)
}

// Legs of a release cycle, and the workflow each runs in.
const (
	Lab        = "lab"
	NicX520    = "nic-x520"
	NicCX5     = "nic-cx5"
	Acceptance = "acceptance"
	Load       = "load"
)

// Ratchet is the lab leg's last unit: the coverage ratchet over the
// profiles of every lab suite.
const Ratchet = "ratchet"

var workflow = map[string]string{
	Lab:        ".github/workflows/lab.yml",
	NicX520:    ".github/workflows/hw.yml",
	NicCX5:     ".github/workflows/hw.yml",
	Acceptance: ".github/workflows/hw.yml",
	Load:       ".github/workflows/hw.yml",
}

// Unit is one thing a release needs a passing result of: a suite in a
// leg, or the ratchet. Digest names the files it ran from.
type Unit struct {
	Leg    string `json:"leg"`
	Suite  string `json:"suite"`
	Digest string `json:"digest"`
}

// Name is the unit's key: "lab/59-ipoe-bfd".
func (u Unit) Name() string { return u.Leg + "/" + u.Suite }

var (
	suiteDir = regexp.MustCompile(`^tests/([0-9]{2}-[a-z0-9-]+)/`)
	// A suite that runs on another's topology or configuration names
	// it from its own directory: ${CURDIR}/../01-ipoe-punt/...
	borrowed = regexp.MustCompile(`\.\./([0-9]{2}-[a-z0-9-]+)/`)
	hwList   = regexp.MustCompile(`(?m)^\s*(HW_SUITES_X520|HW_SUITES_CX5):\s*(.+?)\s*$`)
	skipList = regexp.MustCompile(`(?m)^skip=" ([^$"]*)\$\* "`)
)

// rig names the scripts that set a card up for a suite on the node
// that carries it (tests/lib).
var rig = regexp.MustCompile(`lib/hw-(x520|mlx5)\.sh`)

// nicBound is whether a suite's own cases drive a card's rig.
func nicBound(repo Repo, files []Entry) (bool, error) {
	for _, e := range files {
		if path.Ext(e.Path) != ".robot" {
			continue
		}
		body, err := repo.Read(e.Path)
		if err != nil {
			return false, err
		}
		if rig.Match(body) {
			return true, nil
		}
	}
	return false, nil
}

// reads is whether a file of a suite's directory can name another
// suite's: its cases, its topologies and its scripts, not its data.
func reads(p string) bool {
	switch path.Ext(p) {
	case ".robot", ".yml", ".yaml", ".sh", ".py", ".resource":
		return true
	}
	return false
}

// Units lists what a release cycle of the tree is made of, each with
// its digest (ADR 0141 point 1): every suite directory the lab leg
// does not skip (scripts/lab-all.sh), each NIC's own list (hw.yml),
// the acceptance suite, the load leg's suites (the steady one for a
// patch release, all three otherwise) and the ratchet.
func Units(repo Repo, load string) ([]Unit, error) {
	tree, err := repo.Tree()
	if err != nil {
		return nil, err
	}
	dirs := map[string][]Entry{}
	var shared []Entry
	byPath := map[string]Entry{}
	for _, e := range tree {
		byPath[e.Path] = e
		if m := suiteDir.FindStringSubmatch(e.Path); m != nil {
			dirs[m[1]] = append(dirs[m[1]], e)
			continue
		}
		// What every suite loads: the files directly under tests/
		// and its library.
		if strings.HasPrefix(e.Path, "tests/lib/") || (strings.HasPrefix(e.Path, "tests/") && !strings.Contains(strings.TrimPrefix(e.Path, "tests/"), "/")) {
			shared = append(shared, e)
		}
	}
	hw, err := repo.Read(workflow[NicX520])
	if err != nil {
		return nil, err
	}
	lists := map[string][]string{}
	for _, m := range hwList.FindAllStringSubmatch(string(hw), -1) {
		lists[m[1]] = strings.Fields(m[2])
	}
	if len(lists["HW_SUITES_X520"]) == 0 || len(lists["HW_SUITES_CX5"]) == 0 {
		return nil, errors.New("hw.yml names no HW_SUITES_X520 or HW_SUITES_CX5")
	}
	all, err := repo.Read(labAll)
	if err != nil {
		return nil, err
	}
	m := skipList.FindSubmatch(all)
	if m == nil {
		return nil, errors.New("scripts/lab-all.sh has no skip list")
	}
	skipped := map[string]bool{}
	for _, s := range strings.Fields(string(m[1])) {
		skipped[s] = true
	}

	// A suite's files: its directory and every directory it borrows
	// from, however far that goes.
	files := func(suite string) ([]Entry, error) {
		if _, ok := dirs[suite]; !ok {
			return nil, fmt.Errorf("no suite directory tests/%s", suite)
		}
		seen := map[string]bool{}
		var out []Entry
		queue := []string{suite}
		for len(queue) > 0 {
			s := queue[0]
			queue = queue[1:]
			if seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, dirs[s]...)
			for _, e := range dirs[s] {
				if !reads(e.Path) {
					continue
				}
				body, err := repo.Read(e.Path)
				if err != nil {
					return nil, err
				}
				for _, b := range borrowed.FindAllSubmatch(body, -1) {
					if _, ok := dirs[string(b[1])]; ok {
						queue = append(queue, string(b[1]))
					}
				}
			}
		}
		return out, nil
	}
	unit := func(leg, suite string) (Unit, error) {
		own, err := files(suite)
		if err != nil {
			return Unit{}, err
		}
		in := append(append([]Entry{}, own...), shared...)
		if w, ok := byPath[workflow[leg]]; ok {
			in = append(in, w)
		}
		if leg == Lab {
			in = append(in, byPath[labAll])
		}
		return Unit{Leg: leg, Suite: suite, Digest: digest(in)}, nil
	}

	var units []Unit
	add := func(leg string, suites ...string) error {
		for _, s := range suites {
			u, err := unit(leg, s)
			if err != nil {
				return err
			}
			units = append(units, u)
		}
		return nil
	}
	var names []string
	for s := range dirs {
		if skipped[s] {
			continue
		}
		// A suite that drives a card's rig is that card's leg's and
		// no unit of the lab's, whatever the lab's script still runs:
		// tests/80-host-kvm was in a NIC's list and missing from the
		// script's, passed in the lab leg only while the lab's node
		// was the one with the X520, and failed on the other when the
		// leg was shared out (osvbng #1007).
		bound, err := nicBound(repo, dirs[s])
		if err != nil {
			return nil, err
		}
		if !bound {
			names = append(names, s)
		}
	}
	sort.Strings(names)
	if err := add(Lab, names...); err != nil {
		return nil, err
	}
	// The ratchet judges the profiles of every lab suite against the
	// baseline: its files are theirs and the baseline's.
	var lab []Entry
	for _, u := range units {
		lab = append(lab, Entry{Object: u.Digest, Path: u.Name()})
	}
	if b, ok := byPath["coverage-baseline.txt"]; ok {
		lab = append(lab, b)
	}
	units = append(units, Unit{Leg: Lab, Suite: Ratchet, Digest: digest(lab)})
	if err := add(NicX520, lists["HW_SUITES_X520"]...); err != nil {
		return nil, err
	}
	if err := add(NicCX5, lists["HW_SUITES_CX5"]...); err != nil {
		return nil, err
	}
	if err := add(Acceptance, "60-acceptance"); err != nil {
		return nil, err
	}
	loads := []string{"67-load-steady"}
	if load != "steady" {
		loads = append(loads, "55-scale-mlx5", "66-load-mlx5")
	}
	if err := add(Load, loads...); err != nil {
		return nil, err
	}
	return units, nil
}

// Record is one result (ADR 0141 point 2): the unit, both digests of
// what it ran, the verdict and the run that gave it.
type Record struct {
	Unit
	Product string `json:"product"`
	Pass    bool   `json:"pass"`
	Run     string `json:"run"`
	Commit  string `json:"commit"`
	At      string `json:"at"`
}

// file is where a unit's record of a product lives under the records'
// directory. One file a unit: a later result replaces an earlier one.
func file(dir, product, unit string) string {
	return filepath.Join(dir, product, strings.ReplaceAll(unit, "/", "__")+".json")
}

// Write keeps a record.
func Write(dir string, r Record) error {
	p := file(dir, r.Product, r.Name())
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(r, "", "  ")
	if err != nil { // covskip: a Record is strings and a bool
		return err
	}
	return os.WriteFile(p, append(body, '\n'), 0o644)
}

// State is what the records say of one unit for a product.
type State int

const (
	// NotRun: no record of this unit with these digests.
	NotRun State = iota
	Failed
	Passed
)

// Read says where a unit stands for a product: a record counts only
// when both of its digests are the unit's now (ADR 0141 points 3, 4).
func Read(dir, product string, u Unit) (State, Record, error) {
	body, err := os.ReadFile(file(dir, product, u.Name()))
	if errors.Is(err, fs.ErrNotExist) {
		return NotRun, Record{}, nil
	}
	if err != nil {
		return NotRun, Record{}, err
	}
	var r Record
	if err := json.Unmarshal(body, &r); err != nil {
		return NotRun, Record{}, fmt.Errorf("%s: %w", file(dir, product, u.Name()), err)
	}
	if r.Product != product || r.Digest != u.Digest {
		return NotRun, r, nil
	}
	if r.Pass {
		return Passed, r, nil
	}
	return Failed, r, nil
}

// Standing is every unit with its state.
type Standing struct {
	Unit  Unit
	State State
}

// Stand reads every unit's state for the product.
func Stand(dir, product string, units []Unit) ([]Standing, error) {
	out := make([]Standing, 0, len(units))
	for _, u := range units {
		s, _, err := Read(dir, product, u)
		if err != nil {
			return nil, err
		}
		out = append(out, Standing{Unit: u, State: s})
	}
	return out, nil
}

// Gate is the release gate's reading of a leg, or of the whole cycle
// with leg empty (ADR 0141 point 6): success when every unit passed,
// failure when one failed, pending while one has not run. The summary
// counts each leg.
func Gate(stand []Standing, leg string) (state, summary string) {
	state = "success"
	type count struct{ passed, failed, total int }
	counts := map[string]*count{}
	var order []string
	for _, s := range stand {
		if leg != "" && s.Unit.Leg != leg {
			continue
		}
		c := counts[s.Unit.Leg]
		if c == nil {
			c = &count{}
			counts[s.Unit.Leg] = c
			order = append(order, s.Unit.Leg)
		}
		c.total++
		switch s.State {
		case Passed:
			c.passed++
		case Failed:
			c.failed++
			state = "failure"
		default:
			if state == "success" {
				state = "pending"
			}
		}
	}
	if len(order) == 0 {
		return "pending", "no unit"
	}
	parts := make([]string, 0, len(order))
	for _, l := range order {
		c := counts[l]
		part := fmt.Sprintf("%s %d of %d", l, c.passed, c.total)
		if c.failed > 0 {
			part += fmt.Sprintf(", %d failed", c.failed)
		}
		parts = append(parts, part)
	}
	return state, strings.Join(parts, "; ")
}
