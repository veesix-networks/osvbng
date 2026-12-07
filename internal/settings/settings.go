// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package settings parses the opaque driver configuration string the
// agent passes through without reading. It lives below the drivers so
// both they and the selector can use it without an import cycle.
package settings

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Set map[string]string

// Parse splits "k=v,k=v". Empty is a valid, empty configuration.
func Parse(s string) (Set, error) {
	kv := Set{}
	if strings.TrimSpace(s) == "" {
		return kv, nil
	}
	for _, pair := range strings.Split(s, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("dataplane setting %q is not key=value", pair)
		}
		kv[key] = value
	}
	return kv, nil
}

// Check rejects settings the driver does not know. A typo is otherwise
// silent, which in a lab reads as "the feature does not work".
func (s Set) Check(known ...string) error {
	for key := range s {
		if !contains(known, key) {
			return fmt.Errorf("unknown dataplane setting %q (known: %s)",
				key, strings.Join(known, ", "))
		}
	}
	return nil
}

func (s Set) String(key, fallback string) string {
	if v, ok := s[key]; ok {
		return v
	}
	return fallback
}

func (s Set) Duration(key string, fallback time.Duration) (time.Duration, error) {
	v, ok := s[key]
	if !ok {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("setting %q: %w", key, err)
	}
	return d, nil
}

func (s Set) Int(key string, fallback int) (int, error) {
	v, ok := s[key]
	if !ok {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("setting %q: %w", key, err)
	}
	return n, nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
