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

// expectSync reads one full sync and returns the session ids it
// carried, skipping heartbeats and anything before its SyncBegin.
func (r *recordingStream) expectSync(t *testing.T) []string {
	t.Helper()
	var ids []string
	begun := false
	deadline := time.After(30 * time.Second)
	for {
		select {
		case m := <-r.out:
			switch {
			case m.GetSyncBegin() != nil:
				begun = true
			case begun && m.GetApply() != nil:
				ids = append(ids, sessionIDs(m.GetApply().GetUpserts())...)
			case begun && m.GetSyncEnd() != nil:
				return ids
			}
		case <-deadline:
			t.Fatal("no full sync")
		}
	}
}

// The resync of a UP behind its queue's bound, or of one whose audit
// disagreed, goes on the association's own stream (applyq.go): the UP
// stays associated throughout, so its punts are never refused for
// want of an association, and the sync carries the server's state at
// the time it is sent. Ending the association for it lost releases in
// tests/55-scale-mlx5's 100,000-subscriber wave.
func TestResyncStaysOnTheStream(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{session("s1")}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	st := &recordingStream{ctx: ctx, cancel: cancel, done: make(chan struct{}), in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 64)}
	st.in <- hello("up-1", 1)
	done := make(chan error, 1)
	go func() { defer close(st.done); done <- s.Associate(st) }()
	defer st.stop()
	if got := st.expectSync(t); len(got) != 1 {
		t.Fatalf("first sync %v", got)
	}
	ack := &upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{SyncAck: &upv1.SyncAck{}}}
	st.in <- ack

	// Over the bound: the next Apply owes the resync instead of
	// queueing, and the window is empty, so it goes at once with s2.
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	a.q.mu.Lock()
	a.q.queued = applyQueueMax
	a.q.mu.Unlock()
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{session("s2")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := st.expectSync(t); len(got) != 2 {
		t.Fatalf("resync after the bound %v", got)
	}
	if !s.Associated("up-1") {
		t.Fatal("the resync ended the association")
	}
	st.in <- ack
	deadline := time.Now().Add(30 * time.Second)
	for !a.q.idle() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !a.q.idle() {
		t.Fatal("the resync's SyncAck did not release its place in the window")
	}

	// An audit that disagrees (the UP reports nothing) resyncs the same
	// way.
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_AuditReport{AuditReport: &upv1.AuditReport{}}}
	if got := st.expectSync(t); len(got) != 2 {
		t.Fatalf("resync after the audit %v", got)
	}
	if !s.Associated("up-1") {
		t.Fatal("the audit's resync ended the association")
	}
	select {
	case err := <-done:
		t.Fatalf("association ended: %v", err)
	default:
	}
}

// A resync whose send finds the UP gone ends the association with the
// send's error, as every other send of the stream does.
func TestAResyncThatCannotBeSentEndsTheAssociation(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{session("s1")}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	begins := 0
	st := &failingStream{ctx: ctx, hello: make(chan *upv1.UpMessage, 1), fail: func(m *upv1.CpMessage) bool {
		if m.GetSyncBegin() != nil {
			begins++
		}
		return begins > 1
	}}
	st.hello <- hello("up-1", 1)
	done := make(chan error, 1)
	go func() { done <- s.Associate(st) }()
	deadline := time.Now().Add(30 * time.Second)
	for !s.Associated("up-1") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	a.q.owe()
	select {
	case err := <-done:
		if !errors.Is(err, errUpGone) {
			t.Fatalf("association ended with %v, want the send error", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the association outlived a resync it could not send")
	}
}
