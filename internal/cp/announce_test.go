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

// ADR 0044 point 8 at the server: the operator's announce reaches the
// member's stream as the SrgAnnounce Action for the group with every
// gateway (addresses empty); a UP that is not associated, or whose
// action channel is full, is an error; a send that fails ends the
// association like any other.
func TestAnnounceReachesTheMembersStream(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Announce("up-1", "srg-1"); err == nil {
		t.Fatal("announce to a UP that is not associated")
	}
	st := associate(t, s, "up-1")
	if err := s.Announce("up-1", "srg-1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case m := <-st.out:
			if act := m.GetAction(); act != nil {
				ann := act.GetSrgAnnounce()
				if ann.GetSrgId() != "srg-1" || len(ann.GetAddresses()) != 0 || act.GetId() == "" {
					t.Fatalf("action %+v", act)
				}
				got = true
			}
		case <-deadline:
			t.Fatal("announce not sent")
		}
	}
	// Nothing reads the stream: the loop blocks on the full output and
	// the action channel fills behind it, so the next is refused.
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	refused := false
	for i := 0; i < cap(st.out)+cap(a.actions)+8 && !refused; i++ {
		refused = s.Announce("up-1", "srg-1") != nil
	}
	if !refused {
		t.Fatal("a full action channel accepted")
	}
	// Drained so the loop's blocked send returns and the stop ends it.
	go func() {
		for range st.out {
		}
	}()
	st.stop()

	ctx, cancel := context.WithCancel(context.Background())
	st2 := &recordingStream{ctx: ctx, cancel: cancel, done: make(chan struct{}), failAction: true,
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256)}
	st2.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-2", LogicalUpId: "up-2", StateEpoch: 1, Capabilities: advertising()}}}
	go func() { s.Associate(st2); close(st2.done) }()
	for synced := false; !synced; {
		select {
		case m := <-st2.out:
			synced = m.GetSyncEnd() != nil
		// A bound on failure only: the epoch's fsync comes before the
		// Welcome, and a disk under a nightly has held one for 10 s.
		case <-time.After(30 * time.Second):
			t.Fatal("full sync never finished")
		}
	}
	if err := s.Announce("up-2", "srg-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st2.done:
	// A bound on failure only, as above: at load 28 on 24 cores the
	// association took longer than 5 s to end.
	case <-time.After(30 * time.Second):
		t.Fatal("a failed action send kept the association")
	}
	cancel()
}

// ADR 0049 point 4 at the server: the operator's restart reaches the
// UP's stream as the DataplaneRestart Action; a UP that is not
// associated, or whose action channel is full, is an error.
func TestDataplaneRestartReachesTheUPsStream(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RestartDataplane("up-1"); err == nil {
		t.Fatal("restart sent to a UP that is not associated")
	}
	st := associate(t, s, "up-1")
	if err := s.RestartDataplane("up-1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case m := <-st.out:
			if act := m.GetAction(); act != nil {
				if act.GetDataplaneRestart() == nil || act.GetId() == "" {
					t.Fatalf("action %+v", act)
				}
				got = true
			}
		case <-deadline:
			t.Fatal("restart not sent")
		}
	}
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	refused := false
	for i := 0; i < cap(st.out)+cap(a.actions)+8 && !refused; i++ {
		refused = s.RestartDataplane("up-1") != nil
	}
	if !refused {
		t.Fatal("a full action channel accepted")
	}
	go func() {
		for range st.out {
		}
	}()
	st.stop()
}
