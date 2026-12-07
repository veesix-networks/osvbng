// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// PP-82, PP-84 at the agent (ADR 0032 point 5): the Hello's
// lcp_echo_offload bit is the dataplane's report, never the agent's
// assumption. A dataplane without the plugin advertises nothing; when
// an attach reports the plugin, the epoch callback notices the changed
// capabilities and the next Hello carries the bit.
func TestLcpEchoOffloadBitFollowsTheDriver(t *testing.T) {
	h := newHarness(t)
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	run := func() (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx, h.dial(t)) }()
		return cancel, done
	}
	cancel, done := run()
	waitFor(t, "the first hello", func() bool { _, ok := h.server.Capabilities("up-lab-1"); return ok })
	caps, _ := h.server.Capabilities("up-lab-1")
	if caps.GetLcpEchoOffload() || caps.GetDataplane() != "mock" || caps.GetContractVersion() != "v0.1" {
		t.Fatalf("hello without the plugin advertised %v", caps)
	}

	// The same dataplane life attaches again with nothing new: adopted,
	// no re-association.
	if a.OnDataplaneEpoch("dp-1") != true {
		t.Fatal("first epoch is new")
	}
	if a.OnDataplaneEpoch("dp-1") {
		t.Fatal("unchanged dataplane re-associated")
	}
	// The attach found bng_pppoe: the Hello is stale.
	dp.SetCapabilities(&upv1.Capabilities{Dataplane: "vpp", LcpEchoOffload: true,
		AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE}})
	if !a.OnDataplaneEpoch("dp-1") {
		t.Fatal("changed capabilities did not ask for a re-association")
	}
	cancel()
	<-done
	cancel, done = run()
	defer func() { cancel(); <-done }()
	waitFor(t, "the hello with the bit", func() bool {
		c, ok := h.server.Capabilities("up-lab-1")
		return ok && c.GetLcpEchoOffload() && c.GetDataplane() == "vpp"
	})
}

// ADR 0032 point 4 at the agent: a session event the driver reports is
// sent on the SCi as it came and reaches the CP's bus keyed by this
// UP; a flood beyond the queue drops with a log line rather than
// blocking the driver (the plugin repeats a timeout per interval).
func TestKeepaliveEventsReachTheCp(t *testing.T) {
	h := newHarness(t)
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	events := make(chan bus.Event, 1)
	b.Subscribe(bus.TopicSessionEvents, func(ev bus.Event) { events <- ev })
	h.server.Bus = b

	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "association", func() bool { _, ok := h.server.Capabilities("up-lab-1"); return ok })

	a.ReportSessionEvent(&upv1.SessionEvent{SessionId: "sess-1", Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT, Detail: "3 echo intervals missed"})
	ev := <-events
	e, _ := ev.Msg.(*upv1.SessionEvent)
	if ev.Key != "up-lab-1" || e.GetSessionId() != "sess-1" || e.GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
		t.Fatalf("event %+v", ev)
	}

	idle := New(slog.Default(), "node-2", "up-lab-2", NewMock(), testMirror(t))
	for i := 0; i <= eventQueue; i++ {
		idle.ReportSessionEvent(&upv1.SessionEvent{SessionId: "s"})
	}
	if len(idle.events) != eventQueue {
		t.Fatalf("queue holds %d, want %d with the overflow dropped", len(idle.events), eventQueue)
	}

	// A stream that breaks under the event's send ends the association
	// like any other send; the Hello is the first send, the event the
	// second.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	st := &scriptedStream{ctx: ctx2, msgs: make(chan *upv1.CpMessage), failAt: 2}
	broken := New(slog.Default(), "node-3", "up-lab-3", NewMock(), testMirror(t))
	broken.ReportSessionEvent(&upv1.SessionEvent{SessionId: "s"})
	if err := broken.serve(st); err != errStreamGone || st.sent[1].GetSessionEvent() == nil {
		t.Fatalf("serve = %v, sent %v", err, st.sent)
	}
}
