// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// debugLog is a logger and what it wrote, at every level.
func debugLog() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// deafToResync is a dataplane too old to know the request to read the
// kernel's routes again.
type deafToResync struct{ *Mock }

func (deafToResync) ResyncKernelRoutes(context.Context) error {
	return errors.New("unknown message")
}

// A dataplane that refuses to read the kernel's routes again after a
// restart forwards as it did before the request existed: the refusal
// is said and nothing is retried.
func TestAKernelRouteResyncTheDataplaneRefusesIsSaid(t *testing.T) {
	log, buf := debugLog()
	a := New(log, "node-1", "up-lab-1", deafToResync{NewMock()}, testMirror(t))
	a.resyncKernelRoutes()
	if got := buf.String(); !strings.Contains(got, "kernel routes not read again after the dataplane restart") ||
		!strings.Contains(got, "unknown message") || strings.Contains(got, "kernel routes read again") {
		t.Fatalf("said:\n%s", got)
	}
}

// ADR 0118: a group whose subscriber routes go to the routing stack
// is refused on a user plane that has none, before the dataplane is
// asked.
func TestAGroupWithSubscriberRoutesNeedsARoutingStack(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	srg := &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", SubscriberRoutes: true}}}
	if err := a.applyEntity("srg", "srg-1", srg); !errors.Is(err, ErrNoRoutingStack) {
		t.Fatalf("err %v", err)
	}
	if dp.Count() != 0 {
		t.Fatalf("the dataplane was given %d entities", dp.Count())
	}
	srg.GetSrg().SubscriberRoutes = false
	if err := a.applyEntity("srg", "srg-1", srg); err != nil {
		t.Fatal(err)
	}
}

// The ports' devices are read from the mirror for the next launch. A
// mirror that cannot be read is said, and the ports held pending are
// still named.
func TestThePortsDevicesWithAMirrorThatCannotBeRead(t *testing.T) {
	log, buf := debugLog()
	m := testMirror(t)
	a := New(log, "node-1", "up-lab-1", NewMock(), m)
	m.Close()
	if got := a.mirroredPortDevices(); len(got) != 0 {
		t.Fatalf("devices %v from a closed mirror", got)
	}
	if !strings.Contains(buf.String(), "mirror records for the ports' devices") {
		t.Fatalf("said:\n%s", buf.String())
	}
}

// A group's state is told before the flush. On a stream that is
// ending the send fails, which the receive loop learns for itself:
// the batch is applied all the same.
func TestAGroupsStateOnAStreamThatIsEnding(t *testing.T) {
	log, buf := debugLog()
	dp := NewMock()
	a := New(log, "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background(), failAt: 1}
	srg := &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE}}}
	a.applyLive(st, []*upv1.Apply{{Generation: gen(2), Upserts: []*upv1.Entity{srg}}})
	if !strings.Contains(buf.String(), "group state not sent") {
		t.Fatalf("said:\n%s", buf.String())
	}
	if dp.Count() != 1 {
		t.Fatalf("the dataplane holds %d entities", dp.Count())
	}
}

// The mock's load is what a test set, and a dataplane with no workers
// when it set none.
func TestTheMocksLoad(t *testing.T) {
	m := NewMock()
	if l, err := m.Load(context.Background()); err != nil || l == nil || len(l.GetWorkers()) != 0 {
		t.Fatalf("no load set: %v, %v", l, err)
	}
	m.Loaded = &upv1.DataplaneLoad{Workers: []*upv1.WorkerLoad{{}}}
	if l, _ := m.Load(context.Background()); len(l.GetWorkers()) != 1 {
		t.Fatalf("the load set: %v", l)
	}
}
