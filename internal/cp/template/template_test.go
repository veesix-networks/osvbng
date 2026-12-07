// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package template

import (
	"strings"
	"testing"
)

// The separator rule (#295): text between two variables is written
// only between two rendered values, so an empty tag never leaves a
// dangling separator; text before the first variable and after the
// last is always kept.
func TestExpandDropsTheSeparatorNextToAnEmptyVariable(t *testing.T) {
	vars := func(m map[string]string) func(string) string {
		return func(n string) string { return m[n] }
	}
	cases := []struct {
		format string
		vals   map[string]string
		want   string
	}{
		{"$circuit$:$svlan$.$cvlan$", map[string]string{"circuit": "ac-x"}, "ac-x"},
		{"$circuit$:$svlan$.$cvlan$", map[string]string{"circuit": "ac-solo", "svlan": "300"}, "ac-solo:300"},
		{"$circuit$:$svlan$.$cvlan$", map[string]string{"circuit": "ac-1", "svlan": "100", "cvlan": "7"}, "ac-1:100.7"},
		{"$a$-$b$_$c$", map[string]string{"a": "a", "c": "c"}, "a_c"},
		{"$a$-$b$", map[string]string{"b": "b"}, "b"},
		{"pre/$a$:$b$/post", map[string]string{}, "pre//post"},
		{"pre/$a$:$b$/post", map[string]string{"a": "a", "b": "b"}, "pre/a:b/post"},
		{"literal", nil, "literal"},
		{"", nil, ""},
	}
	for _, c := range cases {
		if got := Expand(c.format, vars(c.vals)); got != c.want {
			t.Errorf("%q over %v: %q, want %q", c.format, c.vals, got, c.want)
		}
	}
}

// Check admits only what the owner's known set names, and a lone $ is
// an unterminated variable, never a literal.
func TestCheckRefusesUnknownAndUnterminatedVariables(t *testing.T) {
	known := func(n string) bool { return n == "a" || n == "b" }
	cases := []struct{ format, want string }{
		{"", ""},
		{"literal", ""},
		{"$a$:$b$", ""},
		{"$c$", "names unknown variable $c$"},
		{"$a", "has an unterminated variable"},
		{"a$b$c$", "has an unterminated variable"},
	}
	for _, c := range cases {
		err := Check(c.format, known)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%q: refused: %v", c.format, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%q: want %q, got %v", c.format, c.want, err)
		}
	}
}
