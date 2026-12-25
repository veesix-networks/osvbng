// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// No read holds a worker (CLAUDE.md rule 16). VPP holds every worker at its
// barrier while it answers a message that is not marked thread safe, so
// every read this driver makes is in testdata/reads.txt, and tests/01-ipoe-
// punt asks the running VPP whether each is marked. A read that is not in
// the file fails here: mark it in osvbng-vpp (its plugin, or patch 0027 for
// one of VPP's own), then add it.
func TestEveryReadIsOneThatHoldsNoWorker(t *testing.T) {
	names := map[string]string{} // Go type to message
	files, _ := filepath.Glob("binapi/*/*.ba.go")
	named := regexp.MustCompile(`func \(\*(\w+)\) GetMessageName\(\) string\s*\{\s*return "(\w+)"`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range named.FindAllStringSubmatch(string(raw), -1) {
			names[m[1]] = m[2]
		}
	}
	if len(names) < 100 {
		t.Fatalf("%d messages in the bindings", len(names))
	}
	read := regexp.MustCompile(`^show_|_(dump|get|counters|stats|get_table|details_get)(_v\d+)?$`)
	made := regexp.MustCompile(`&\w+\.(\w+)\{`)
	used := map[string]bool{}
	files, _ = filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range made.FindAllStringSubmatch(string(raw), -1) {
			if msg := names[m[1]]; read.MatchString(msg) {
				used[msg] = true
			}
			if names[m[1]] == "cli_inband" {
				t.Errorf("%s runs VPP's command line, whose commands hold the workers", f)
			}
		}
	}
	raw, err := os.ReadFile("testdata/reads.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Fields(string(raw))
	if got := slices.Sorted(maps.Keys(used)); !slices.Equal(got, want) {
		t.Fatalf("the reads made:\n%s\n\nand testdata/reads.txt:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
