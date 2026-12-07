// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"errors"
	"fmt"
)

// ClearCircuit implements pipeline.CircuitClearer (ADR 0044 point 8;
// rfc8987 4.4 O-2, "all bindings on a port"): the relay's in-flight
// transaction records of the circuit, DHCPv4 and DHCPv6, are the
// bindings the frontend holds with no session (an OFFER or Advertise
// outstanding, a renewal forwarded and unanswered), and they go. The
// offer an attempt reserved went with its admission through the
// routine before this is called; a lease is the session and is never
// cleared apart from it (ADR 0044 point 8). The stores hold no index
// by circuit, so the shard's records are scanned: an operator action,
// rare, over records that live for one transaction timeout.
func (f *Frontend) ClearCircuit(ctx context.Context, acID string) (int, error) {
	released := 0
	var errs []error
	for _, store := range []*txStore{f.tx, f.tx6} {
		n, err := store.endCircuit(ctx, acID)
		released += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	f.log.Info("relay bindings released", "circuit", acID, "released", released)
	return released, errors.Join(errs...)
}

// endCircuit deletes every transaction record whose AC is the circuit,
// with its key index, and reports how many.
func (s *txStore) endCircuit(ctx context.Context, acID string) (int, error) {
	released := 0
	it := s.c.Scan(ctx, 0, s.prefix+"*", 256).Iterator()
	for it.Next(ctx) {
		tx, err := s.load(ctx, it.Val())
		if err != nil || tx.AC != acID {
			// A key index (a string, not a record), a record that
			// expired between the scan and the read, another circuit's.
			continue
		}
		s.end(ctx, tx)
		released++
	}
	if err := it.Err(); err != nil {
		return released, fmt.Errorf("transaction scan: %w", err)
	}
	return released, nil
}
