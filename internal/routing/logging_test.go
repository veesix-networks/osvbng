// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package routing

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The wrapper logs the dataplane's "apply" and "delete" shape for the
// routing class and delegates everything (the compose rig reads the
// BGP neighbor's line from it).
func TestLoggedTracesAndDelegates(t *testing.T) {
	inner, err := Open(slog.Default(), "mock", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	d := Logged(slog.New(slog.NewTextHandler(&buf, nil)), inner)
	e := &upv1.Entity{Kind: &upv1.Entity_BgpNeighbor{BgpNeighbor: &upv1.BgpNeighbor{Id: "n-1"}}}
	if err := d.ApplyEntity("bgp_neighbor", "n-1", e); err != nil || !inner.(*mock).Has("bgp_neighbor", "n-1") {
		t.Fatalf("apply not delegated: %v", err)
	}
	if err := d.DeleteEntity("bgp_neighbor", "n-1"); err != nil || inner.(*mock).Has("bgp_neighbor", "n-1") {
		t.Fatalf("delete not delegated: %v", err)
	}
	if len(d.Protocols()) != 6 {
		t.Fatal("promoted methods")
	}
	for _, line := range []string{`msg=apply type=bgp_neighbor id=n-1`, `msg=delete type=bgp_neighbor id=n-1`} {
		if !strings.Contains(buf.String(), line) {
			t.Fatalf("no %q in\n%s", line, buf.String())
		}
	}
}
