// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// vanishingStream is an association whose UP goes away right after
// the full sync: every send after SyncEnd fails, Recv blocks for the
// life of the test. The bufconn suites in internal/agent reach this
// only when a test's apply races the UP's disconnect, which is a
// select between two ready channels and so a coin flip.
type vanishingStream struct {
	grpc.ServerStream
	ctx    context.Context
	hello  chan *upv1.UpMessage
	synced chan struct{}
	gone   bool
}

var errUpGone = errors.New("up gone")

func (v *vanishingStream) Context() context.Context { return v.ctx }

func (v *vanishingStream) Recv() (*upv1.UpMessage, error) {
	select {
	case m := <-v.hello:
		return m, nil
	case <-v.ctx.Done():
		return nil, v.ctx.Err()
	}
}

func (v *vanishingStream) Send(m *upv1.CpMessage) error {
	if v.gone {
		return errUpGone
	}
	if m.GetSyncEnd() != nil {
		v.gone = true
		close(v.synced)
	}
	return nil
}

func TestAssociationEndsWithTheSendErrorWhenTheUpVanishes(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &vanishingStream{ctx: ctx, hello: make(chan *upv1.UpMessage, 1), synced: make(chan struct{})}
	st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{
		NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 7, Capabilities: advertising(),
	}}}
	done := make(chan error, 1)
	go func() { done <- s.Associate(st) }()
	select {
	case <-st.synced:
	case <-time.After(5 * time.Second):
		t.Fatal("full sync never finished")
	}
	if _, err := s.Apply([]*upv1.Entity{{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errUpGone) {
			t.Fatalf("association ended with %v, want the send error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("association did not end on the failed apply")
	}
	if _, mismatched := s.LastAudit("up-1"); mismatched != nil {
		t.Fatalf("audit state for a UP that never audited: %v", mismatched)
	}
}

// failingStream is an association whose sends fail once fail says so;
// Recv yields the Hello and then blocks for the life of the test.
type failingStream struct {
	grpc.ServerStream
	ctx   context.Context
	hello chan *upv1.UpMessage
	fail  func(*upv1.CpMessage) bool
}

func (f *failingStream) Context() context.Context { return f.ctx }

func (f *failingStream) Recv() (*upv1.UpMessage, error) {
	select {
	case m := <-f.hello:
		return m, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func (f *failingStream) Send(m *upv1.CpMessage) error {
	if f.fail(m) {
		return errUpGone
	}
	return nil
}

// The association ends with the send's error wherever the UP goes:
// mid full sync (a batch of the desired state), at the audit tick and
// at an audit someone asked for (their request), with nothing left
// associated.
func TestAssociationEndsOnASendFailureInTheSyncOrTheAudit(t *testing.T) {
	for _, c := range []struct {
		name      string
		interval  time.Duration
		requested bool
		fail      func(*upv1.CpMessage) bool
	}{
		{"sync batch", time.Minute, false, func(m *upv1.CpMessage) bool { return m.GetApply() != nil }},
		{"audit tick", 10 * time.Millisecond, false, func(m *upv1.CpMessage) bool { return m.GetAuditRequest() != nil }},
		{"requested audit", time.Minute, true, func(m *upv1.CpMessage) bool { return m.GetAuditRequest() != nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			j, err := journal.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			s, err := NewServer(slog.Default(), "shard-test", j)
			if err != nil {
				t.Fatal(err)
			}
			s.AuditInterval = c.interval
			if _, err := s.Apply([]*upv1.Entity{{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}}, nil); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			st := &failingStream{ctx: ctx, hello: make(chan *upv1.UpMessage, 1), fail: c.fail}
			st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 7, Capabilities: advertising()}}}
			done := make(chan error, 1)
			go func() { done <- s.Associate(st) }()
			deadline := time.After(30 * time.Second) // the epoch's fsync first, on a loaded disk
			for ended := false; !ended; {
				if c.requested {
					s.RequestAudit("up-1")
				}
				select {
				case err := <-done:
					if !errors.Is(err, errUpGone) {
						t.Fatalf("association ended with %v", err)
					}
					ended = true
				case <-time.After(10 * time.Millisecond):
				case <-deadline:
					t.Fatal("the association outlived the failed send")
				}
			}
			if s.Associated("up-1") {
				t.Fatal("still associated")
			}
		})
	}
}
