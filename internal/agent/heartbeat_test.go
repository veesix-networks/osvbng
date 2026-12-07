// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// stuckDataplane holds every apply until release closes: a dataplane
// call or a synced mirror write that takes seconds on a loaded disk.
type stuckDataplane struct {
	*Mock
	release chan struct{}
}

func (d *stuckDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	<-d.release
	return d.Mock.ApplyEntity(typeName, id, e)
}

func heartbeats(st *scriptedStream) []uint64 {
	var out []uint64
	for _, m := range st.sentCopy() {
		if hb := m.GetHeartbeat(); hb != nil {
			out = append(out, hb.GetSequence())
		}
	}
	return out
}

// ADR 0010 and the ADR 0046 amendment: the UP heartbeats at the
// interval the Welcome names, numbered, beside the loop that applies
// the CP's batches, so an apply stuck for many intervals (tests/14 saw
// 5 s) never silences it; the heartbeat ends with the association.
func TestHeartbeatRunsBesideAStuckApply(t *testing.T) {
	dp := &stuckDataplane{Mock: NewMock(), release: make(chan struct{})}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 4)}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1, HeartbeatIntervalMs: 5}}}
	st.msgs <- applyMsg(1, []*upv1.Entity{{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}})
	waitFor(t, "heartbeats while the apply is stuck", func() bool { return len(heartbeats(st)) >= 5 })
	if a.AppliedGeneration() != 0 {
		t.Fatal("the apply was not stuck")
	}
	for i, seq := range heartbeats(st) {
		if seq != uint64(i+1) {
			t.Fatalf("sequence %v", heartbeats(st))
		}
	}
	close(dp.release)
	waitFor(t, "applied", func() bool { return a.AppliedGeneration() == 1 })
	cancel()
	<-done
	n := len(heartbeats(st))
	time.Sleep(30 * time.Millisecond)
	if len(heartbeats(st)) != n {
		t.Fatal("heartbeats went on after the association ended")
	}
}

// A heartbeat that finds the stream gone stops; the loop learns of the
// end from its own Recv.
func TestHeartbeatStopsOnAFailedSend(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 2),
		failWhen: func(_, m *upv1.UpMessage) bool { return m.GetHeartbeat() != nil }}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1, HeartbeatIntervalMs: 5}}}
	waitFor(t, "first heartbeat", func() bool { return len(heartbeats(st)) == 1 })
	time.Sleep(30 * time.Millisecond)
	if n := len(heartbeats(st)); n != 1 {
		t.Fatalf("%d heartbeats after a failed send", n)
	}
	cancel()
	<-done
}
