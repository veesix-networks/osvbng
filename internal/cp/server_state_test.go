// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// ADR 0044 point 3: the server answers the association epoch, keeps
// the UP's last report (its dataplane epoch and pending restart, ADR
// 0048 point 7), and publishes state.changed for the UP when the
// association begins and ends and when a report arrives.
func TestUpReportKeptAndPublished(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 16)
	defer b.Close()
	s.Bus = b
	events := make(chan string, 16)
	b.Subscribe(bus.TopicStateChanged, func(ev bus.Event) { events <- ev.Key + " " + ev.Msg.(*eventsv1.StateChanged).GetPath() })
	expect := func(what string) {
		t.Helper()
		select {
		case got := <-events:
			if got != "user-planes /user-planes/user-plane[name=up-1]" {
				t.Fatalf("%s: event %q", what, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: no state.changed", what)
		}
	}
	if _, ok := s.AssociationEpoch("up-1"); ok {
		t.Fatal("an epoch before the association")
	}
	if s.UpStatus("up-1") != nil {
		t.Fatal("a report before the first report")
	}

	ctx, cancel := context.WithCancel(context.Background())
	st := &vanishingStream{ctx: ctx, hello: make(chan *upv1.UpMessage, 4), synced: make(chan struct{})}
	st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 7, Capabilities: advertising()}}}
	done := make(chan error, 1)
	go func() { done <- s.Associate(st) }()
	<-st.synced
	expect("association began")
	if epoch, ok := s.AssociationEpoch("up-1"); !ok || epoch != 1 {
		t.Fatalf("association epoch %d %v", epoch, ok)
	}
	st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_StatusReport{StatusReport: &upv1.StatusReport{DataplaneEpoch: 5, DataplaneRestartPending: true}}}
	expect("first report")
	if r := s.UpStatus("up-1"); r.GetDataplaneEpoch() != 5 || !r.GetDataplaneRestartPending() {
		t.Fatalf("report %v", r)
	}
	st.hello <- &upv1.UpMessage{Kind: &upv1.UpMessage_StatusReport{StatusReport: &upv1.StatusReport{DataplaneEpoch: 6}}}
	expect("second report")
	if r := s.UpStatus("up-1"); r.GetDataplaneEpoch() != 6 || r.GetDataplaneRestartPending() {
		t.Fatalf("report after the restart %v", r)
	}
	cancel()
	<-done
	expect("association ended")
}
