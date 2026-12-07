// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package users is the phase 1 credentials file the CP's frontends
// authenticate against (research/gnmi-listener.md GL-4; ADR 0061
// point 9): one entry per line, "user:password" for a password user
// or "token:<value>:<principal>" for a bearer token, blank lines and
// # comments ignored. The gNMI listener reads passwords and tokens
// from it; the NETCONF listener reads the passwords (SSH has no
// bearer credential) and adds OpenSSH authorized keys of its own. It
// lives apart from both so neither frontend imports the other. The
// file is never logged and never lives in this tree (secrets stay out
// of logs and source); a
// directory-backed store comes with the aaa component.
package users

import (
	"bufio"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Store is the parsed file.
type Store struct {
	Passwords map[string]string
	Tokens    map[string]string
}

// Load reads the file; a line in neither form, or a file with no
// entry, is refused.
func Load(path string) (*Store, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := &Store{Passwords: map[string]string{}, Tokens: map[string]string{}}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		switch {
		case parts[0] == "token" && len(parts) == 3 && parts[1] != "" && parts[2] != "":
			s.Tokens[parts[1]] = parts[2]
		case parts[0] != "token" && len(parts) == 2 && parts[0] != "" && parts[1] != "":
			s.Passwords[parts[0]] = parts[1]
		default:
			return nil, fmt.Errorf("%s:%d: expected user:password or token:value:principal", path, n)
		}
	}
	if err := sc.Err(); err != nil { // covskip: a file that opened reads to its end; a read error needs a failing device
		return nil, err
	}
	if len(s.Passwords)+len(s.Tokens) == 0 {
		return nil, errors.New("credentials file has no entries")
	}
	return s, nil
}

// CheckPassword reports whether user is a password user with this
// password, compared in constant time.
func (s *Store) CheckPassword(user, password string) bool {
	want, ok := s.Passwords[user]
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(password), []byte(want)) == 1
}

// Principal is the principal a bearer token names, compared in
// constant time against every token so a miss costs the same as a hit.
func (s *Store) Principal(token string) (string, bool) {
	for known, principal := range s.Tokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(known)) == 1 {
			return principal, true
		}
	}
	return "", false
}
