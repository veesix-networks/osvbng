// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package arch holds architecture rules that are checked mechanically
// rather than remembered. A rule that lives only in prose is followed
// when someone is paying attention; a rule with a test behind it cannot
// merge broken. Everything here exists because the rule it enforces was
// broken once, or nearly was.
package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// rule says: only packages matching one of `allowed` may import
// anything matching one of `forbidden`.
type rule struct {
	name      string
	why       string
	forbidden []string
	allowed   []string
}

const module = "github.com/veesix-networks/osvbng/"

var rules = []rule{
	{
		name: "dataplane drivers stay behind the selector",
		why: "The agent, the CP and the binary must not know which dataplane " +
			"they are running. v0's control logic consumed VPP's own formats, " +
			"so every layer knew VPP and none of it could have run on anything " +
			"else. Add a dataplane by adding a case in internal/dataplane, " +
			"never a flag or a type in the caller.",
		forbidden: []string{
			module + "internal/dataplane/vpp",
			module + "internal/dataplane/mock",
		},
		allowed: []string{
			module + "internal/dataplane",
			module + "internal/dataplane/vpp",
			module + "internal/dataplane/mock",
		},
	},
	{
		name: "routing drivers stay behind the selector",
		why: "The agent drives a routing stack it cannot name (ADR 0038 point " +
			"3): a non-FRR UP swaps the driver, not the agent. Add a stack by " +
			"adding a case in internal/routing.",
		forbidden: []string{
			module + "internal/routing/frr",
		},
		allowed: []string{
			module + "internal/routing",
		},
	},
	{
		name: "VPP binapi is one driver's private vocabulary",
		why: "Generated VPP bindings and the govpp client belong to the VPP " +
			"driver alone (ADR 0013). Anything else importing them is a " +
			"dataplane leaking upward, whatever it looks like at the call site.",
		forbidden: []string{
			module + "internal/dataplane/vpp/binapi",
			"go.fd.io/govpp",
		},
		allowed: []string{
			module + "internal/dataplane/vpp",
		},
	},
	{
		name: "the contract does not depend on any dataplane",
		why: "gen/ and the packages that speak the SCi and CPRi describe what " +
			"the CP and UP agree on. A dependency from there into a driver " +
			"would let a dataplane's shape reach the wire, which modeling " +
			"rule 2 exists to prevent.",
		forbidden: []string{
			module + "internal/dataplane",
		},
		allowed: []string{
			module + "cmd/osvbng-up",
			module + "internal/dataplane",
		},
	},
	{
		name: "the NETCONF frontend imports nothing from the gNMI frontend",
		why: "Two frontends over one datastore share the seam the datastore, " +
			"the state assembly, the actions and the users store offer, and " +
			"nothing else (ADR 0061 point 1). A netconf import of gnmi would " +
			"make the second frontend a client of the first; what both need " +
			"moves down into config or users instead.",
		forbidden: []string{
			module + "internal/cp/gnmi",
		},
		allowed: []string{
			module + "cmd",
			module + "internal/cp/gnmi",
		},
	},
	{
		name: "the RADIUS codec is one provider's private vocabulary",
		why: "layeh.com/radius encodes and parses packets for the aaa " +
			"component's RADIUS provider and nothing else (ADR 0033 point 1). " +
			"The pipeline core, the journal and the frontends see named " +
			"outcomes on the AuthResult and the session context, never an " +
			"attribute; an import anywhere else is RADIUS vocabulary leaking " +
			"into a protocol-generic layer.",
		forbidden: []string{
			"layeh.com/radius",
		},
		allowed: []string{
			module + "internal/cp/aaa/radius",
		},
	},
}

func TestArchitecturalBoundaries(t *testing.T) {
	for _, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			for pkg, imports := range packageImports(t) {
				if matchesAny(pkg, r.allowed) {
					continue
				}
				for _, imp := range imports {
					if matchesAny(imp, r.forbidden) {
						t.Errorf("%s imports %s\n\nRule: %s\n%s",
							pkg, imp, r.name, r.why)
					}
				}
			}
		})
	}
}

// packageImports returns direct imports per package. Direct, not
// transitive: wiring a driver into the selector is the point, so the
// question is who names a dataplane, not who ends up linked to one.
func packageImports(t *testing.T) map[string][]string {
	t.Helper()

	out, err := exec.Command("go", "list",
		"-f", `{{.ImportPath}} {{join .Imports " "}}`, "../../...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}

	result := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		result[fields[0]] = fields[1:]
	}
	if len(result) == 0 {
		t.Fatal("go list returned no packages")
	}
	return result
}

// matchesAny reports whether path is one of the prefixes or lives under
// one of them.
func matchesAny(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// TestPipelineCoreNamesNoProtocol enforces the leakage test of
// cp-admission-pipeline.md and rule 6 mechanically (DH4-61, ADR 0039
// point 4): the pipeline core is subscriber-generic. It imports no
// protocol package (the frontends and the DHCPv4 codec), and no
// identifier in its code names a protocol or a relay mode; the
// protocol-neutral seams a feature adds (a routed inject, a granted
// address) must read as such. Comments may cite anything.
func TestPipelineCoreNamesNoProtocol(t *testing.T) {
	core := module + "internal/cp/pipeline"
	for pkg, imports := range packageImports(t) {
		if pkg != core {
			continue
		}
		for _, imp := range imports {
			if matchesAny(imp, []string{module + "internal/cp/dhcpv4", module + "internal/cp/dhcpv6", module + "internal/cp/ipoe", module + "internal/cp/pppoe", module + "internal/cp/l2tp"}) {
				t.Errorf("the pipeline core imports %s", imp)
			}
		}
	}
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, "../cp/pipeline", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				name := strings.ToLower(id.Name)
				for _, word := range []string{"dhcp", "pppoe", "relay", "proxy", "l2tp"} {
					if strings.Contains(name, word) {
						t.Errorf("%s: identifier %q names a protocol in the pipeline core", fset.Position(id.Pos()), id.Name)
					}
				}
				return true
			})
		}
	}
}

// TestPppoeAndL2tpNeverImportEachOther enforces ADR 0071's consequence
// mechanically (context/design/l2tp.md, "internal/cp/l2tp"): a PPPoE
// session reaches a tunnel through the pipeline's handoff and the
// journal's evidence, and the l2tp component reaches a session's link
// through the PPP engine's record, so neither package names the other.
// An import either way would be one access protocol's code in
// another's (rule 9). The l2tp component holds the rule from its
// first file; a tree without it has only the pppoe half to check.
func TestPppoeAndL2tpNeverImportEachOther(t *testing.T) {
	pppoe, l2tp := module+"internal/cp/pppoe", module+"internal/cp/l2tp"
	imports := packageImports(t)
	if _, ok := imports[pppoe]; !ok {
		t.Fatalf("%s is not in the tree", pppoe)
	}
	for _, pair := range [][2]string{{pppoe, l2tp}, {l2tp, pppoe}} {
		for _, imp := range imports[pair[0]] {
			if matchesAny(imp, []string{pair[1]}) {
				t.Errorf("%s imports %s", pair[0], imp)
			}
		}
	}
}

// TestPPPEngineImportsNoFrontend enforces ADR 0072 mechanically: the
// PPP engine knows no transport. A frontend uses it (pppoe today, the
// l2tp component next); it imports none of them, so what differs per
// transport can only arrive as the inputs a frontend gives a link.
func TestPPPEngineImportsNoFrontend(t *testing.T) {
	engine := module + "internal/cp/ppp"
	imports, ok := packageImports(t)[engine]
	if !ok {
		t.Fatalf("%s is not in the tree", engine)
	}
	for _, imp := range imports {
		if matchesAny(imp, []string{module + "internal/cp/pppoe", module + "internal/cp/ipoe", module + "internal/cp/l2tp"}) {
			t.Errorf("the ppp engine imports %s", imp)
		}
	}
}

// TestCmdPackagesAreWiringOnly enforces CLAUDE.md rule 6 mechanically:
// a main package holds flags, construction and glue. Any non-main
// function of substance in cmd/ is domain logic that belongs in the
// package owning the concept, where it has tests (the rule exists
// because parseDhcpPool landed in cmd/osvbng-cp/main.go and was caught
// in review, not by a machine).
func TestCmdPackagesAreWiringOnly(t *testing.T) {
	const maxWiringLines = 15

	fset := token.NewFileSet()
	matches, err := filepath.Glob("../../cmd/*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatal("no cmd sources found")
	}
	for _, path := range matches {
		// A test of a main package (cmd/osvbng-cp runs main in process
		// against a fake API) is the proof of its wiring, not wiring;
		// its helpers are the test's own.
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name == "main" || fn.Body == nil {
				continue
			}
			lines := fset.Position(fn.Body.Rbrace).Line -
				fset.Position(fn.Body.Lbrace).Line
			if lines > maxWiringLines {
				t.Errorf("%s: func %s is %d lines\n\nRule: cmd/ is wiring only "+
					"(CLAUDE.md rule 6). Parsing, validation and decisions move "+
					"to the owning package, with tests.",
					path, fn.Name.Name, lines)
			}
		}
	}
}

// TestOnlyHostprepNamesAKernelIsolationParameter enforces ADR 0113
// point 1 (HOST-14): what a host is booted with for a user plane and
// what a running kernel is checked for are one list, in
// internal/hostprep. A string literal that names one of the
// parameters anywhere else is a second copy of the list, which is how
// the installer wrote isolcpus alone while the measurements asked for
// more.
func TestOnlyHostprepNamesAKernelIsolationParameter(t *testing.T) {
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
				strings.Contains(filepath.ToSlash(path), "internal/hostprep/") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				for _, param := range []string{"isolcpus", "nohz_full", "rcu_nocbs"} {
					if strings.Contains(lit.Value, param) {
						t.Errorf("%s: %s names %s outside internal/hostprep", fset.Position(lit.Pos()), lit.Value, param)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
