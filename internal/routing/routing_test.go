// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package routing

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// The selector: none is no stack, mock advertises every protocol for
// the compose rig, frr takes its paths from the settings, and anything
// else is refused by name.
func TestOpen(t *testing.T) {
	log := slog.Default()
	if d, err := Open(log, "none", "", nil); d != nil || err != nil {
		t.Fatalf("none: %v %v", d, err)
	}
	if _, err := Open(log, "none", "x=1", nil); err == nil {
		t.Fatal("none took a setting")
	}
	reported := 0
	m, err := Open(log, "mock", "", func() { reported++ })
	if err != nil || len(m.Protocols()) != 6 {
		t.Fatalf("mock: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := m.Run(ctx); err == nil || reported != 1 {
		t.Fatalf("mock run: %v, reported %d", err, reported)
	}
	// demo-daemons: BGP starts down, returns and drops, a report each
	// time.
	var mu sync.Mutex
	var seen []int
	d, err := Open(log, "mock", "demo-daemons=5ms", nil)
	if err != nil {
		t.Fatal(err)
	}
	d.(*mock).onChange = func() {
		mu.Lock()
		seen = append(seen, len(d.Protocols()))
		mu.Unlock()
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel2()
	_ = d.Run(ctx2)
	mu.Lock()
	if len(seen) < 3 || seen[0] != 5 || seen[1] != 6 || seen[2] != 5 {
		t.Fatalf("demo daemons reported %v", seen)
	}
	mu.Unlock()
	if _, err := Open(log, "mock", "demo-daemons=soon", nil); err == nil {
		t.Fatal("a malformed demo-daemons was accepted")
	}
	if _, err := Open(log, "mock", "bogus=1", nil); err == nil {
		t.Fatal("mock took an unknown setting")
	}
	if _, err := Open(log, "frr", "conf=/tmp/x.conf,vtysh=/v,reload=/r,netns=dp", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(log, "frr", "bogus=1", nil); err == nil {
		t.Fatal("frr took an unknown setting")
	}
	if _, err := Open(log, "bird", "", nil); err == nil {
		t.Fatal("an unknown stack was accepted")
	}
	if _, err := Open(log, "frr", "novalue", nil); err == nil {
		t.Fatal("a malformed setting was accepted")
	}
}
