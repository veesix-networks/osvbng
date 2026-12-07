// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// OS-27 (ADR 0044 point 6): every member's requested-state is what the
// server placed for it, its operational-state, condition and detail
// the member's last report, beside the re-exported member settings;
// a member that has not reported has the requested state alone, one
// whose report carries no detail none.
func TestMembersStateFromTheReports(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool { return p.srg("up1", "srg-1") != nil && p.srg("up2", "srg-1") != nil })
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	waitFor(t, "converged", comp.Converged)
	p.reportStatus("up1", &upv1.StatusReport{Srgs: []*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, Condition: upv1.SrgStatus_CONDITION_UP}}})
	read := func() func(p string) string {
		tree, err := comp.State(context.Background(), nil, []config.Path{accessRoot})
		if err != nil {
			t.Fatal(err)
		}
		return func(p string) string {
			n, err := tree.Get(config.MustParsePath(p))
			if err != nil {
				return "<absent>"
			}
			if vals := n.Values(); len(vals) > 0 {
				return vals[0]
			}
			return n.Lexical()
		}
	}
	up1 := "/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up1]/state/"
	up2 := "/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up2]/state/"
	leaf := read()
	for p, want := range map[string]string{
		up1 + "requested-state": "ACTIVE", up1 + "operational-state": "ACTIVE", up1 + "condition": "UP", up1 + "detail": "<absent>",
		up1 + "user-plane": "up1", up1 + "logical-port": "access0",
		up2 + "requested-state": "BACKUP", up2 + "operational-state": "<absent>", up2 + "condition": "<absent>",
		"/access/resilience-groups/resilience-group[name=srg-1]/state/active-member": "up1",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// The backup member reports its port down: condition and detail
	// as the member said them (TR-459 4.4.7).
	p.reportStatus("up2", &upv1.StatusReport{Srgs: []*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP,
		Condition: upv1.SrgStatus_CONDITION_DOWN, Detail: "logical port access0 link down, held backup until it returns (TR-459 4.4.7)"}}})
	leaf = read()
	if leaf(up2+"operational-state") != "BACKUP" || leaf(up2+"condition") != "DOWN" || leaf(up2+"detail") == "<absent>" {
		t.Fatalf("up2 after its report: %q %q %q", leaf(up2+"operational-state"), leaf(up2+"condition"), leaf(up2+"detail"))
	}
	// A member with nothing placed and no report (its association
	// ended, its placement withdrawn) has the re-exported settings
	// alone: nothing is in use.
	p.reportStatus("up2", nil)
	p.mu.Lock()
	delete(p.placed["up2"], "srg/srg-1")
	p.mu.Unlock()
	leaf = read()
	if leaf(up2+"requested-state") != "<absent>" || leaf(up2+"operational-state") != "<absent>" || leaf(up2+"logical-port") != "access0" {
		t.Fatalf("up2 with nothing: %q %q %q", leaf(up2+"requested-state"), leaf(up2+"operational-state"), leaf(up2+"logical-port"))
	}
}

// ADR 0044 point 3 (OS-27): the access component publishes one
// state.changed per group when a member's report moved one of the
// three leaves, nothing for a repeated report, and once per group the
// UP held state for when its association ends (a nil report).
func TestGroupStateChangedPerReport(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 64)
	t.Cleanup(b.Close)
	var mu sync.Mutex
	var seen []string
	b.Subscribe(bus.TopicStateChanged, func(ev bus.Event) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, ev.Msg.(*eventsv1.StateChanged).GetPath())
	})
	prom := NewPromoter(slog.Default(), comp.Datastore(), fakeStatuses{}, b)
	deliver := func(up string, r *upv1.StatusReport) {
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, Msg: r})
	}
	events := func(n int) []string {
		deadline := time.Now().Add(2 * time.Second)
		for {
			mu.Lock()
			got := append([]string(nil), seen...)
			mu.Unlock()
			if len(got) >= n || time.Now().After(deadline) {
				return got
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	active := report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}, nil)
	deliver("up1", active)
	deliver("up1", active)
	if got := events(1); len(got) != 1 || got[0] != GroupEntry("srg-1").String() {
		t.Fatalf("after the first report and its repeat: %v", got)
	}
	down := report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}, nil)
	down.Srgs[0].Condition = upv1.SrgStatus_CONDITION_DOWN
	deliver("up1", down)
	if got := events(2); len(got) != 2 {
		t.Fatalf("after the state moved: %v", got)
	}
	deliver("up1", (*upv1.StatusReport)(nil))
	deliver("up1", (*upv1.StatusReport)(nil))
	if got := events(3); len(got) != 3 || got[2] != GroupEntry("srg-1").String() {
		t.Fatalf("after the association ended: %v", got)
	}
	// A report naming no group from a UP that held none says nothing.
	deliver("up2", report(nil, nil))
	time.Sleep(20 * time.Millisecond)
	if got := events(4); len(got) != 3 {
		t.Fatalf("an empty report published: %v", got)
	}
}
