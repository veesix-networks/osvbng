// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// OS-30 (rfc8987 4.4 O-2; ADR 0044 point 8): the circuit's clear
// releases the relay's transaction records of that circuit in both
// families, each with its key index, and leaves another circuit's;
// a Redis that is away is an error with what was released before it.
func TestIpoeClearCircuitEndsTheTransactions(t *testing.T) {
	srv := miniredis.RunT(t)
	f := New(slog.Default(), nil, srv.Addr(), "shard-test")
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	now := time.Now()
	for _, tx := range []*transaction{
		{Key: "ac-1/aa", AC: "ac-1", Gateway: "10.1.1.1", MAC: "02:00:00:00:00:aa", Xid: 1, Started: now},
		{Key: "ac-1/bb", AC: "ac-1", Gateway: "10.1.1.1", MAC: "02:00:00:00:00:bb", Xid: 2, Started: now},
		{Key: "ac-2/cc", AC: "ac-2", Gateway: "10.1.1.1", MAC: "02:00:00:00:00:cc", Xid: 3, Started: now},
	} {
		if _, err := f.tx.begin(ctx, tx, time.Minute, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	tx6 := &transaction{Key: "ac-1/aa", AC: "ac-1", Gateway: "2001:db8:1::1", Peer: "fe80::1", Xid: 9, Started: now}
	if _, err := f.tx6.begin(ctx, tx6, time.Minute, time.Minute); err != nil {
		t.Fatal(err)
	}
	n, err := f.ClearCircuit(ctx, "ac-1")
	if err != nil || n != 3 {
		t.Fatalf("released %d: %v", n, err)
	}
	for _, key := range []string{"ac-1/aa", "ac-1/bb"} {
		if _, err := f.tx.byKey(ctx, key); err != errNoTransaction {
			t.Fatalf("%s survived: %v", key, err)
		}
	}
	if _, err := f.tx6.byKey(ctx, "ac-1/aa"); err != errNoTransaction {
		t.Fatalf("the DHCPv6 record survived: %v", err)
	}
	if _, err := f.tx.byKey(ctx, "ac-2/cc"); err != nil {
		t.Fatalf("another circuit's record went: %v", err)
	}
	if n, err := f.ClearCircuit(ctx, "ac-1"); err != nil || n != 0 {
		t.Fatalf("second clear: %d %v", n, err)
	}
	srv.Close()
	if _, err := f.ClearCircuit(ctx, "ac-2"); err == nil {
		t.Fatal("a Redis that is away answered")
	}
}
