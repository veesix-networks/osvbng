// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// refusingDP refuses one VRF for the reason a test gives, none taking it.
type refusingDP struct {
	*Mock
	mu     sync.Mutex
	reason string
}

func (d *refusingDP) because(reason string) {
	d.mu.Lock()
	d.reason = reason
	d.mu.Unlock()
}

func (d *refusingDP) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	d.mu.Lock()
	reason := d.reason
	d.mu.Unlock()
	if typeName == "vrf" && id == "vrf-refused" && reason != "" {
		return errors.New(reason)
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

// osvbng #857: what a UP refuses is on the CP with its latest reason while
// the refusal stands, and gone once the UP takes the entity or the CP
// drops it.
func TestARefusalStandsWithItsLatestReason(t *testing.T) {
	h := newHarness(t)
	dp := &refusingDP{Mock: NewMock(), reason: "no room"}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.RetryInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a.Run(ctx, h.dial(t))
		}
	}()
	defer func() { cancel(); <-done }()

	refused := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-refused", Name: "x"}}}
	taken := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-taken", Name: "y"}}}
	place := func() {
		t.Helper()
		if _, err := h.server.Apply([]*upv1.Entity{refused, taken}, nil); err != nil {
			t.Fatal(err)
		}
	}
	stands := func(reason string) contract.Refusal {
		t.Helper()
		var got contract.Refusal
		waitFor(t, "refused: "+reason, func() bool {
			all := h.server.Refusals("up-lab-1")
			if len(all) != 1 || all[0].Type != "vrf" || all[0].ID != "vrf-refused" || all[0].Reason != reason {
				return false
			}
			got = all[0]
			return true
		})
		return got
	}
	none := func(why string) {
		t.Helper()
		waitFor(t, why, func() bool { return len(h.server.Refusals("up-lab-1")) == 0 })
	}

	place()
	first := stands("no room")
	dp.because("no such table")
	if again := stands("no such table"); !again.Since.Equal(first.Since) {
		t.Fatalf("the refusal began again: %v, was %v", again.Since, first.Since)
	}
	dp.because("")
	none("taken by a retry")

	if _, err := h.server.Apply(nil, []*upv1.Deletion{{EntityType: "vrf", EntityId: "vrf-refused"}}); err != nil {
		t.Fatal(err)
	}
	dp.because("no room")
	place()
	stands("no room")
	if _, err := h.server.Apply(nil, []*upv1.Deletion{{EntityType: "vrf", EntityId: "vrf-refused"}}); err != nil {
		t.Fatal(err)
	}
	none("dropped by the CP")
	if h.server.Refusals("up-nowhere") != nil {
		t.Fatal("a UP that is not associated refuses nothing")
	}
}

// ADR 0147 (#1023) between an agent and the CP: a session the user
// plane rejects reaches the CP's bus as the status it was, keyed by
// this UP, for the pipeline to end, and is listed under the UP's
// refusals like any other. A session that only waits reaches the
// refusals and not the bus.
func TestASessionTheUserPlaneRejectsReachesTheCpsBus(t *testing.T) {
	h := newHarness(t)
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	events := make(chan bus.Event, 8)
	b.Subscribe(bus.TopicSessionRejected, func(ev bus.Event) { events <- ev })
	h.server.Bus = b

	a := New(slog.Default(), "node-1", "up-lab-1", verdictDataplane{NewMock()}, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "association", func() bool { _, ok := h.server.Capabilities("up-lab-1"); return ok })

	var sessions []*upv1.Entity
	for _, id := range []string{"s-rejected", "s-waits"} {
		sessions = append(sessions, &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id}}})
	}
	if _, err := h.server.Apply(sessions, nil); err != nil {
		t.Fatal(err)
	}
	ev := <-events
	st, ok := ev.Msg.(*upv1.EntityStatus)
	if !ok || ev.Key != "up-lab-1" || st.GetEntityType() != "ipoe_session" || st.GetEntityId() != "s-rejected" || st.GetResult() != upv1.ApplyResult_APPLY_RESULT_REJECTED {
		t.Fatalf("event %+v", ev)
	}
	waitFor(t, "both refusals listed", func() bool { return len(h.server.Refusals("up-lab-1")) == 2 })
	for len(events) > 0 {
		if st := (<-events).Msg.(*upv1.EntityStatus); st.GetEntityId() != "s-rejected" {
			t.Fatalf("a session that waits was published as rejected: %+v", st)
		}
	}
}
