// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// CPT-5 (ADR 0055 point 5): the Welcome's association epoch exceeds
// the Hello's whatever this CP's journal holds, so a UP that last
// accepted a higher epoch from a leader whose metadata never shipped
// still takes the new leader's stream; a Hello below the journal's
// count changes nothing, and the floor persists for the next life.
func TestWelcomeEpochExceedsTheHellos(t *testing.T) {
	j := newJournal(t)
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	associate := func(up string, helloEpoch uint64) uint64 {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := &vanishingStream{ctx: ctx, hello: make(chan *upv1.UpMessage, 1), synced: make(chan struct{})}
		st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{
			NodeId: "node-" + up, LogicalUpId: up, StateEpoch: 7, AssociationEpoch: helloEpoch, Capabilities: advertising()}}}
		done := make(chan error, 1)
		go func() { done <- s.Associate(st) }()
		select {
		case <-st.synced:
		case <-time.After(30 * time.Second): // the epoch's fsync first, on a loaded disk
			t.Fatal("full sync never finished")
		}
		epoch, ok := s.AssociationEpoch(up)
		if !ok {
			t.Fatal("no association")
		}
		cancel()
		<-done
		return epoch
	}
	if got := associate("up-1", 0); got != 1 {
		t.Fatalf("first association epoch %d", got)
	}
	// The UP held 40 from a leader this journal never heard of.
	if got := associate("up-1", 40); got != 41 {
		t.Fatalf("epoch after a hello at 40: %d", got)
	}
	// Another UP's hello below the count: the count goes on.
	if got := associate("up-2", 3); got != 42 {
		t.Fatalf("epoch after a hello at 3: %d", got)
	}
	// The floor was persisted before the Welcome: the next life
	// continues above it.
	s2, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	s = s2
	if got := associate("up-1", 0); got != 43 {
		t.Fatalf("epoch after a restart: %d", got)
	}
}
