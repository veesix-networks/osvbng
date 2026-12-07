// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package settings

import (
	"strings"
	"testing"
	"time"
)

func TestParseAcceptsPairsAndEmpty(t *testing.T) {
	kv, err := Parse(" demo-punt=10s , workers=2,empty= ")
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 3 || kv["demo-punt"] != "10s" || kv["workers"] != "2" || kv["empty"] != "" {
		t.Fatalf("parsed %v", kv)
	}
	kv, err = Parse("   ")
	if err != nil || len(kv) != 0 {
		t.Fatalf("empty config: %v %v", kv, err)
	}
	for _, bad := range []string{"novalue", "=v", "a=1,b"} {
		if _, err := Parse(bad); err == nil || !strings.Contains(err.Error(), "is not key=value") {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
}

func TestCheckNamesTheUnknownKeyAndTheKnownOnes(t *testing.T) {
	kv := Set{"demo-punt": "1s", "typo": "x"}
	err := kv.Check("demo-punt", "launch")
	if err == nil || !strings.Contains(err.Error(), `"typo"`) || !strings.Contains(err.Error(), "demo-punt, launch") {
		t.Fatalf("err = %v", err)
	}
	if err := (Set{"launch": "true"}).Check("demo-punt", "launch"); err != nil {
		t.Fatal(err)
	}
}

func TestTypedAccessorsFallBackAndRefuseGarbage(t *testing.T) {
	kv := Set{"heap": "512M", "every": "250ms", "workers": "4", "bad": "x"}
	if kv.String("heap", "1G") != "512M" || kv.String("absent", "1G") != "1G" {
		t.Fatal("String")
	}
	if d, err := kv.Duration("every", time.Second); err != nil || d != 250*time.Millisecond {
		t.Fatalf("Duration %v %v", d, err)
	}
	if d, err := kv.Duration("absent", time.Second); err != nil || d != time.Second {
		t.Fatalf("Duration fallback %v %v", d, err)
	}
	if _, err := kv.Duration("bad", 0); err == nil || !strings.Contains(err.Error(), `setting "bad"`) {
		t.Fatalf("Duration garbage: %v", err)
	}
	if n, err := kv.Int("workers", 1); err != nil || n != 4 {
		t.Fatalf("Int %d %v", n, err)
	}
	if n, err := kv.Int("absent", 1); err != nil || n != 1 {
		t.Fatalf("Int fallback %d %v", n, err)
	}
	if _, err := kv.Int("bad", 0); err == nil || !strings.Contains(err.Error(), `setting "bad"`) {
		t.Fatalf("Int garbage: %v", err)
	}
}
