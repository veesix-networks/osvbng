// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// RT-10, SRG-19 at the CP (TR-459 4.5.47.3 steps 1 and 5): under
// track-logical-port every member is requested TRACK_LOGICAL_PORT at
// once, whatever active-member says, and nothing waits; turning it off
// returns the group to the CP-managed states.
func TestTrackingRequestsEveryMember(t *testing.T) {
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "track-logical-port": true}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both tracking", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT &&
			p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT
	})
	waitFor(t, "converged", comp.Converged)
	// Back to CP-managed: up1 is the configured active member.
	if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "track-logical-port": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cp-managed again", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE &&
			p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
}

// RT-19 (TR-459 6.7.6: one logical port per member under Track
// Logical Port; R-140 keeps several for the CP-driven switchover).
func TestTrackingRefusesSeveralPortsPerMember(t *testing.T) {
	comp, _ := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	// Two ports on up1 are fine while the CP drives the switchover.
	two := `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"},
	  "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0", "core0"]}}]}}]}}}`
	if err := commit(t, comp.Datastore(), two); err != nil {
		t.Fatal(err)
	}
	err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "track-logical-port": true}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), "one logical port per member") || !strings.Contains(err.Error(), "6.7.6") {
		t.Fatalf("tracking with two ports on a member: %v", err)
	}
}

// fakeStatuses is the server's last report per UP as the Promoter
// reads it.
type fakeStatuses map[string]*upv1.StatusReport

func (f fakeStatuses) UpStatus(up string) *upv1.StatusReport { return f[up] }

// No orders: the member that serves a group is its configured active
// member, as it is on a CP that has placed nothing yet (Serving).
func (fakeStatuses) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }

func (fakeStatuses) PlacedUPs() []string { return nil }

func report(srgs map[string]upv1.SrgStatus_OperationalState, ports map[string]bool) *upv1.StatusReport {
	r := &upv1.StatusReport{}
	for id, st := range srgs {
		r.Srgs = append(r.Srgs, &upv1.SrgStatus{SrgId: id, OperationalState: st, Condition: upv1.SrgStatus_CONDITION_UP})
	}
	for p, up := range ports {
		r.Ports = append(r.Ports, &upv1.PortStatus{Port: p, LinkUp: up})
	}
	return r
}

func activeMember(t *testing.T, ds *config.Datastore) string {
	t.Helper()
	tree, _ := ds.Running()
	cfg, err := decode(tree)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.ResilienceGroups.ResilienceGroup[0].Config.ActiveMember
}

// RT-7 at the CP, ADR 0038 point 9: the active member reporting a
// logical port of the group down makes the CP commit active-member to
// a member whose ports are reported up, under promote-on-port-down
// alone, as a generation of its own that the switchover procedure then
// runs; the port coming back does not revert it. Nothing happens on a
// backup member's port, a report without ports, a group that tracks,
// the leaf cleared, or no member with its ports known up.
func TestPromoteOnPortDown(t *testing.T) {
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
	deliver := func(up string, r *upv1.StatusReport) {
		statuses[up] = r
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
	}
	down := map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}

	// A backup member's port down: no decision to take.
	deliver("up2", report(nil, map[string]bool{"access0": false}))
	// The active member down with the backup's port unknown: nobody is
	// promoted on a guess.
	deliver("up1", report(down, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted to a member whose port is unknown: %s", am)
	}
	// A report without ports says nothing about the link.
	deliver("up2", report(nil, nil))
	deliver("up1", report(down, nil))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted on a report without ports: %s", am)
	}

	// The backup's port is up: the active's port down promotes it.
	deliver("up2", portUp())
	deliver("up1", report(down, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("not promoted: active-member %s", am)
	}
	gens := ds.History()
	last := gens[len(gens)-1]
	if last.Principal != "cp:access" || !strings.Contains(last.Message, "promote-on-port-down") || !strings.Contains(last.Message, "access0") {
		t.Fatalf("promotion generation %+v", last)
	}
	// The reconciler runs the switchover from it; up2 reports active and
	// up1 is demoted.
	waitFor(t, "up2 requested active", func() bool {
		return p.srg("up2", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	p.report("up2", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "up1 requested backup", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
	// The same report again, and the port returning: nothing reverts.
	deliver("up1", report(down, map[string]bool{"access0": false}))
	deliver("up1", portUp())
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("reverted: active-member %s", am)
	}

	// Now up2 is active and its port fails while up1's is up: promoted
	// back, by the same rule.
	deliver("up2", report(down, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("not promoted back: active-member %s", am)
	}
	waitFor(t, "up1 requested active again", func() bool {
		return p.srg("up1", "srg-1").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	p.report("up1", "srg-1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "converged", comp.Converged)

	// The leaf cleared: the report is noted and nothing is committed.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "promote-on-port-down": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	deliver("up2", portUp())
	deliver("up1", report(down, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted with the leaf cleared: %s", am)
	}
	// Under tracking the members decide.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "promote-on-port-down": true, "track-logical-port": true}}]}}}`); err != nil {
		t.Fatal(err)
	}
	deliver("up1", report(down, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted under tracking: %s", am)
	}
	// A message that is not a report is ignored.
	prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up1", Msg: &upv1.SrgStatus{}})
}
