// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cycle

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// git reads a commit of the checkout in dir.
type git struct {
	dir, ref string
}

func (g git) run(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = g.dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (g git) Tree() ([]Entry, error) {
	out, err := g.run("ls-tree", "-r", g.ref)
	if err != nil {
		return nil, err
	}
	return ParseTree(bytes.NewReader(out))
}

func (g git) Read(path string) ([]byte, error) {
	return g.run("show", g.ref+":"+path)
}

// now is the clock a record is stamped with.
var now = time.Now

// Main is the cycle command (ADR 0141), the workflows' and the release
// scripts' one reader of the digests and the records:
//
//	cycle product                    the product digest of the commit
//	cycle units                      every unit of a release, with its digest
//	cycle missing -records DIR       the units with no passing record
//	cycle gate -records DIR [-leg L] the gate's state and its summary
//	cycle record -records DIR -unit LEG/SUITE -verdict pass|fail -run ID
//
// Each reads the commit -ref names in the checkout -C names. It
// returns the process exit code: 2 for a command it could not carry
// out, and for gate 1 while the state is not success.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "cycle: want product, units, missing, gate or record")
		return 2
	}
	fs := flag.NewFlagSet("cycle "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "the checkout")
	ref := fs.String("ref", "HEAD", "the commit to be released")
	load := fs.String("load", "full", "the load leg: full, or steady for a patch release")
	records := fs.String("records", "", "the records' directory")
	leg := fs.String("leg", "", "gate: one leg alone")
	unit := fs.String("unit", "", "record: the unit, LEG/SUITE")
	verdict := fs.String("verdict", "", "record: pass or fail")
	run := fs.String("run", "", "record: the run that gave the verdict")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "cycle:", err)
		return 2
	}
	repo := git{dir: *dir, ref: *ref}
	tree, err := repo.Tree()
	if err != nil {
		return fail(err)
	}
	product := Product(tree)
	if args[0] == "product" {
		fmt.Fprintln(stdout, product)
		return 0
	}
	units, err := Units(repo, *load)
	if err != nil {
		return fail(err)
	}
	if args[0] == "units" {
		for _, u := range units {
			fmt.Fprintln(stdout, u.Name(), u.Digest)
		}
		return 0
	}
	if *records == "" {
		return fail(fmt.Errorf("%s wants -records", args[0]))
	}
	switch args[0] {
	case "missing", "gate":
		stand, err := Stand(*records, product, units)
		if err != nil {
			return fail(err)
		}
		if args[0] == "missing" {
			for _, s := range stand {
				if s.State != Passed {
					fmt.Fprintln(stdout, s.Unit.Name())
				}
			}
			return 0
		}
		state, summary := Gate(stand, *leg)
		fmt.Fprintf(stdout, "%s\t%s\n", state, summary)
		if state != "success" {
			return 1
		}
		return 0
	case "record":
		if *verdict != "pass" && *verdict != "fail" {
			return fail(fmt.Errorf("-verdict is pass or fail, not %q", *verdict))
		}
		for _, u := range units {
			if u.Name() != *unit {
				continue
			}
			commit, err := repo.run("rev-parse", *ref)
			if err != nil { // covskip: the tree of this ref was read above
				return fail(err)
			}
			r := Record{Unit: u, Product: product, Pass: *verdict == "pass", Run: *run,
				Commit: strings.TrimSpace(string(commit)), At: now().UTC().Format(time.RFC3339)}
			if err := Write(*records, r); err != nil {
				return fail(err)
			}
			fmt.Fprintf(stdout, "%s %s for product %s, its files %s\n", u.Name(), *verdict, product, u.Digest)
			return 0
		}
		return fail(fmt.Errorf("%q is no unit of this release", *unit))
	}
	return fail(fmt.Errorf("%q is no command", args[0]))
}
