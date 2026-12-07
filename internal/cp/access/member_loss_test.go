// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"log/slog"
	"strings"
	"testing"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func lostEvent(up string, reason eventsv1.UpLost_Reason) bus.Event {
	return bus.Event{Topic: bus.TopicUpLost, Key: up, Msg: &eventsv1.UpLost{LogicalUp: up, Reason: reason}}
}

func lastMessage(ds *config.Datastore) string {
	gens := ds.History()
	return gens[len(gens)-1].Principal + " " + gens[len(gens)-1].Message
}

// RSV-6 (TR-459 4.4.5 trigger 2, ADR 0046 point 2): the active member's
// association declared down promotes an associated member with its
// ports up under promote-on-member-loss, as a generation of its own
// that the switchover runs from, never reverted. Nothing for a backup
// member, a member not associated (after a CP start nobody is), a
// member whose ports are not known up, the leaf cleared, or tracking.
func TestPromoteOnMemberLoss(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	statuses := fakeStatuses{}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)
	gens := len(ds.History())

	// A backup member lost: up1 stays active.
	prom.OnUpLost(lostEvent("up2", eventsv1.UpLost_REASON_ASSOCIATION))
	// The active lost while up2 is not associated, then associated with
	// its port not reported: nobody is promoted on a guess.
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	statuses["up2"] = report(nil, nil)
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	statuses["up2"] = report(nil, map[string]bool{"access0": false})
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
		t.Fatalf("promoted without an eligible member: %s", am)
	}

	statuses["up2"] = portUp()
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("not promoted: active-member %s", am)
	}
	if msg := lastMessage(ds); !strings.HasPrefix(msg, "cp:access promote-on-member-loss") || !strings.Contains(msg, "4.4.5 trigger 2") {
		t.Fatalf("promotion generation %q", msg)
	}
	waitFor(t, "up2 requested active", func() bool {
		return p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "up1 requested backup", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
	// up1 coming back and lost again changes nothing: it is not active.
	statuses["up1"] = portUp()
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("reverted: %s", am)
	}

	// The leaf cleared: losing the active's association moves nothing.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "promote-on-member-loss": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	prom.OnUpLost(lostEvent("up2", eventsv1.UpLost_REASON_ASSOCIATION))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("promoted with the leaf cleared: %s", am)
	}
	// Under tracking the members decide, whatever the reason.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "promote-on-member-loss": true, "track-logical-port": true}}]}}}`); err != nil {
		t.Fatal(err)
	}
	for _, r := range []eventsv1.UpLost_Reason{eventsv1.UpLost_REASON_ASSOCIATION, eventsv1.UpLost_REASON_STATE, eventsv1.UpLost_REASON_FAULT} {
		prom.OnUpLost(lostEvent("up2", r))
	}
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("promoted under tracking: %s", am)
	}
	// A reason this code does not know, and a message that is not an
	// UpLost, are ignored.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "track-logical-port": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	prom.OnUpLost(lostEvent("up2", eventsv1.UpLost_REASON_UNSPECIFIED))
	prom.OnUpLost(bus.Event{Topic: bus.TopicUpLost, Key: "up2", Msg: &upv1.SrgStatus{}})
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("promoted on an unknown reason: %s", am)
	}
}

// RSV-5 and SRG-18 (TR-459 R-174, 4.4.5 trigger 9): a new state epoch
// or the fault window of the active member switches its groups over
// whatever promote-on-member-loss says; the lost member itself, though
// associated again after a new state epoch, is never the target.
func TestPromoteOnStateLossRegardlessOfLeaf(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, twoUPs); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "promote-on-member-loss": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	statuses := fakeStatuses{
		"up1": portUp(),
		"up2": portUp(),
	}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)

	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("leaf cleared yet promoted on association loss: %s", am)
	}
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_STATE))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("not switched over on a new state epoch: %s", am)
	}
	if msg := lastMessage(ds); !strings.Contains(msg, "promote-on-member-loss") || !strings.Contains(msg, "R-174") {
		t.Fatalf("state loss generation %q", msg)
	}
	prom.OnUpLost(lostEvent("up2", eventsv1.UpLost_REASON_FAULT))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("not switched over at the fault window: %s", am)
	}
	if msg := lastMessage(ds); !strings.Contains(msg, "4.4.5 trigger 9") {
		t.Fatalf("fault generation %q", msg)
	}
}

// RFC 6241 7.5 and ADR 0061 point 3 against TR-459 4.4.5 trigger 2
// (Brandon, 2026-11-27): while another session holds the lock on
// running the promotion on a member loss is refused, as every commit
// but the holder's is, and it is owed, not forgotten: a member loss is
// reported once, and the promotion is made by the unlock with no
// further event. An owed promotion whose member came back under the
// lock is dropped, the group staying where it is.
func TestAPromotionRefusedUnderTheRunningLockIsMadeAtTheUnlock(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	statuses := fakeStatuses{"up2": portUp()}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)

	if err := ds.Lock("netconf:7"); err != nil {
		t.Fatal(err)
	}
	gens := len(ds.History())
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	// A report of the other member retries and is refused again.
	prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up2", Msg: portUp()})
	if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
		t.Fatalf("written under another session's lock: active-member %s, %d generations", am, len(ds.History())-gens)
	}
	if err := ds.Unlock("netconf:7"); err != nil {
		t.Fatal(err)
	}
	if am := activeMember(t, ds); am != "up2" || len(ds.History()) != gens+1 {
		t.Fatalf("after the unlock: active-member %s, %d generations", am, len(ds.History())-gens)
	}
	if msg := lastMessage(ds); !strings.HasPrefix(msg, "cp:access promote-on-member-loss") || !strings.Contains(msg, "4.4.5 trigger 2") {
		t.Fatalf("promotion generation %q", msg)
	}

	// The same with the lost member back before the unlock: its cause
	// is gone and nothing is promoted.
	statuses["up1"] = portUp()
	if err := ds.Lock("netconf:8"); err != nil {
		t.Fatal(err)
	}
	delete(statuses, "up2")
	prom.OnUpLost(lostEvent("up2", eventsv1.UpLost_REASON_ASSOCIATION))
	statuses["up2"] = portUp()
	prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up2", Msg: portUp()})
	if err := ds.Unlock("netconf:8"); err != nil {
		t.Fatal(err)
	}
	if am := activeMember(t, ds); am != "up2" || len(ds.History()) != gens+1 {
		t.Fatalf("promoted for a member that came back: active-member %s, %d generations", am, len(ds.History())-gens)
	}
}
