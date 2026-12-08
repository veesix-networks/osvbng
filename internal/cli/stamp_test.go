// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// A timestamp leaf prints as UTC whichever JSON form the uint64 came
// in; a value that does not parse is left as it is.
func TestStampText(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{
		{"1794139200000000000", "2026-11-08T12:00:00Z"},
		{json.Number("1794139200000000001"), "2026-11-08T12:00:00.000000001Z"},
		{"soon", "soon"},
		{nil, "-"},
	} {
		if got := stampText(c.in); got != c.want {
			t.Errorf("stampText(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A table column derived from a timestamp leaf is printed the same way.
func TestStampColumn(t *testing.T) {
	s := builtinSchema(t)
	plan, ok, err := planList(s, mustPath(t, "/system/components/component"))
	if err != nil || !ok {
		t.Fatalf("plan %v %v", ok, err)
	}
	cols, err := selectColumns(s, plan.lists, []string{"name", "last-run-at"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rs := []row{{entry: map[string]any{"name": "aaa", "state": map[string]any{"name": "aaa", "last-run-at": "1794139200000000000"}}}}
	if err := writeTable(&out, cols, rs); err != nil {
		t.Fatal(err)
	}
	if want := "name  last-run-at\naaa   2026-11-08T12:00:00Z\n"; out.String() != want {
		t.Errorf("table %q, want %q", out.String(), want)
	}
}

func mustPath(t *testing.T, s string) config.Path {
	t.Helper()
	p, err := config.ParsePath(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
