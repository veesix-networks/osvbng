// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"strings"
	"testing"

	"go.fd.io/govpp/api"
)

// The cgnat unary calls return nothing on a reply VPP accepted, and the
// one refusal with a meaning of its own, a max_sessions below what a
// worker holds (TABLE_TOO_BIG), is named for the entity status.
func TestGovppClientCgnatUnaryCalls(t *testing.T) {
	ctx := context.Background()
	c := newGovppClient(&fakeConn{})
	pool := natPoolArgs{PoolID: 7, OutsideTable: 3, InsideTables: []uint32{1}, OutsidePrefixes: []string{"203.0.113.0/24"},
		PortRangeStart: 1024, PortRangeEnd: 65535, BlockSize: 512, MaxSessions: 100000}
	mapping := natMappingArgs{PoolID: 7, Table: 1, InsideIP: "100.64.0.10", Blocks: []natBlock{{"203.0.113.5", 1024, 1535}}}
	for name, call := range map[string]func() error{
		"pool upsert":    func() error { return c.NatPoolUpsert(ctx, pool) },
		"pool del":       func() error { return c.NatPoolDel(ctx, 7) },
		"mapping upsert": func() error { return c.NatMappingUpsert(ctx, mapping) },
		"mapping del":    func() error { return c.NatMappingDel(ctx, natKey{1, "100.64.0.10"}) },
		"interface":      func() error { return c.NatInterfaceEnableDisable(ctx, 5, true, true) },
		"reassembly":     func() error { return c.IP4ShallowReassemblySet(ctx, 1024, 100) },
		"destinations": func() error {
			return c.NatDestinationsSet(ctx, 7, []natDestination{{"198.51.100.0/24", 80, 443}, {"203.0.113.9/32", 0, 0}})
		},
		"destinations cleared": func() error { return c.NatDestinationsSet(ctx, 7, nil) },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	c = newGovppClient(&fakeConn{invokeErr: api.INVALID_MEMORY_SIZE})
	if err := c.NatPoolUpsert(ctx, pool); err == nil || !strings.Contains(err.Error(), "not the memory for 100000 sessions, about 41 MB") {
		t.Fatalf("a pool with no memory for it: %v", err)
	}
	c = newGovppClient(&fakeConn{invokeErr: api.TABLE_TOO_BIG})
	if err := c.NatPoolUpsert(ctx, pool); err == nil || !strings.Contains(err.Error(), "max_sessions 100000 is below the sessions a worker holds") {
		t.Fatalf("resize refusal: %v", err)
	}
	// The destination set: more entries than the message holds, a
	// prefix that is not one, and VPP's own refusal, each named.
	if err := c.NatDestinationsSet(ctx, 7, make([]natDestination, 33)); err == nil || !strings.Contains(err.Error(), "33 destinations, the message holds 32") {
		t.Fatalf("33 destinations: %v", err)
	}
	if err := c.NatDestinationsSet(ctx, 7, []natDestination{{"nope", 0, 0}}); err == nil || !strings.Contains(err.Error(), `destination "nope"`) {
		t.Fatalf("bad destination: %v", err)
	}
	if err := c.NatDestinationsSet(ctx, 7, []natDestination{{"198.51.100.0/24", 0, 0}}); err == nil || !strings.Contains(err.Error(), "cgnat_destinations_set") {
		t.Fatalf("refused set: %v", err)
	}
}
