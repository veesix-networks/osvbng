// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package users

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndCheck(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "users")
	if err := os.WriteFile(good, []byte("# operators\nalice:s3cret\n\ntoken:abc123:controller\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(good)
	if err != nil {
		t.Fatal(err)
	}
	if s.Passwords["alice"] != "s3cret" || s.Tokens["abc123"] != "controller" {
		t.Fatalf("parsed %+v", s)
	}
	if !s.CheckPassword("alice", "s3cret") || s.CheckPassword("alice", "wrong") || s.CheckPassword("bob", "s3cret") {
		t.Fatal("password check")
	}
	if p, ok := s.Principal("abc123"); !ok || p != "controller" {
		t.Fatalf("token principal %q %v", p, ok)
	}
	if _, ok := s.Principal("nope"); ok {
		t.Fatal("unknown token accepted")
	}
	for _, bad := range []string{"alice\n", "alice:\n", "token:x\n", "token::p\n", "# only comments\n"} {
		p := filepath.Join(dir, "bad")
		os.WriteFile(p, []byte(bad), 0o600) //nolint:errcheck // the test's own file
		if _, err := Load(p); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := Load(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}
