// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package template is the $variable$ template rule every operator
// format in the CP shares: the aaa username-format, the RADIUS password
// and NAS-Port-Id templates, the IPoE option-82 and DHCPv6 relay option
// formats. It owns the mechanics only, the parse, the refusal of a lone
// $ and the separator rule; which variables a template may name and
// what they render is the owning module's (rule 6), so a protocol
// frontend never sees the aaa variable set and aaa never sees option
// 82's (#316).
package template

import (
	"fmt"
	"strings"
)

// Check refuses a format that names a variable known does not accept,
// or that has an unterminated variable: a lone $ is never a literal, so
// a typo cannot reach the wire as text. The empty format is valid. The
// error names the offending piece; the caller prefixes the leaf.
func Check(format string, known func(name string) bool) error {
	parts := strings.Split(format, "$")
	if len(parts)%2 == 0 {
		return fmt.Errorf("%q has an unterminated variable", format)
	}
	for i := 1; i < len(parts); i += 2 {
		if !known(parts[i]) {
			return fmt.Errorf("names unknown variable $%s$", parts[i])
		}
	}
	return nil
}

// Expand fills a checked format's variables from lookup; an absent
// value expands to nothing.
//
// The separator rule (#295, research/radius.md "Template separators",
// Decision 9): literal text between two variables is a separator,
// written only when a variable before it already rendered a value and
// the variable after it renders one too. Text before the first variable
// and after the last is always written. So $circuit$:$svlan$.$cvlan$
// renders "ac-x" untagged, "ac-x:300" single-tagged and "ac-x:300.7"
// double-tagged, never "ac-x:300." or "ac-x:.", and a template
// collapses around an empty middle variable with the separator that
// follows it ($a$-$b$_$c$ with $b$ empty renders "a_c"). No template
// can say "only when tagged", so the rule lives here, once.
func Expand(format string, lookup func(name string) string) string {
	parts := strings.Split(format, "$")
	last := len(parts) - 1
	var b strings.Builder
	b.WriteString(parts[0])
	rendered := false
	for i := 1; i < last; i += 2 {
		v := lookup(parts[i])
		if v != "" {
			if rendered && i > 1 {
				b.WriteString(parts[i-1])
			}
			b.WriteString(v)
			rendered = true
		}
	}
	if last > 0 {
		b.WriteString(parts[last])
	}
	return b.String()
}
