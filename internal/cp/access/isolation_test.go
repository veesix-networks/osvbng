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

const (
	lostCore   = "the default network instance lost its connectivity: bgp has no neighbor Established"
	notYetCore = "the default network instance is not connected: ospf has no neighbor in Full"
)

// memberReport is one member's report for srg-1 with access0 up.
func memberReport(state upv1.SrgStatus_OperationalState, cond upv1.SrgStatus_Condition, detail string) *upv1.StatusReport {
	return withCondition(report(map[string]upv1.SrgStatus_OperationalState{"srg-1": state}, map[string]bool{"access0": true}), "srg-1", cond, detail)
}

func groupLeaf(name, value string) string {
	return `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "` + name + `": ` + value + `}}]}}}`
}

// requested is the state the CP has placed for a member of srg-1.
func requested(p *fakePlacer, up string) upv1.Srg_RequestedState {
	return p.srg(up, "srg-1").GetRequestedState()
}

// isolationRig is twoUPs converged with up1 serving srg-1 (requested
// ACTIVE, reporting ACTIVE and UP) and up2 a ready backup, and a
// Promoter that reads the same placed state and reports.
func isolationRig(t *testing.T) (*config.Component, *fakePlacer, *Promoter, func(string, *upv1.StatusReport)) {
	t.Helper()
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the group placed on both members", func() bool {
		return requested(p, "up1") == upv1.Srg_REQUESTED_STATE_ACTIVE && requested(p, "up2") == upv1.Srg_REQUESTED_STATE_BACKUP
	})
	prom := NewPromoter(slog.Default(), comp.Datastore(), p, nil)
	prom.SetReconcile(comp.Reconcile)
	deliver := func(up string, r *upv1.StatusReport) {
		p.reportStatus(up, r)
		for _, s := range r.GetSrgs() {
			p.report(up, s.GetSrgId(), s.GetOperationalState())
		}
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
	}
	deliver("up1", memberReport(upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_UP, ""))
	deliver("up2", memberReport(upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, upv1.SrgStatus_CONDITION_UP, ""))
	return comp, p, prom, deliver
}

// ADR 0067 point 2 (SWR-12, SWR-15; TR-459 4.4.5 trigger 7, 6.7.6
// Table 49): the member that serves a group reporting it DOWN with its
// ports up, its core lost, makes the CP commit active-member to a
// ready member under promote-on-isolation, as a generation of its own,
// once. A member that reports NOT_READY is starting and is never moved
// away from (6.9.18: the CP waits); neither is a backup member that
// lost its core, nor anything with the leaf cleared.
func TestPromoteOnIsolation(t *testing.T) {
	active, backup := upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	comp, _, _, deliver := isolationRig(t)
	ds := comp.Datastore()
	gens := len(ds.History())

	// An agent respawned under the active group: NOT_READY, no move.
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_NOT_READY, notYetCore))
	// The backup member's core lost: nothing to move.
	deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_DOWN, lostCore))
	if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
		t.Fatalf("moved with nothing to act on: active-member %s", am)
	}
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_UP, ""))
	deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_UP, ""))

	// A port that failed and came back: the member held the group
	// backup by itself and says DOWN for it, and the port's return is
	// reported before the group follows. DOWN with every port up and
	// the group not ACTIVE is the port's trigger ending, not a lost
	// core.
	deliver("up1", memberReport(backup, upv1.SrgStatus_CONDITION_DOWN, "logical port access0 link down, held backup until it returns (TR-459 4.4.7)"))
	if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
		t.Fatalf("a returning port was taken for a lost core: active-member %s", am)
	}
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_UP, ""))

	// The leaf cleared: the operator switches by hand.
	if err := commit(t, ds, groupLeaf("promote-on-isolation", "false")); err != nil {
		t.Fatal(err)
	}
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_DOWN, lostCore))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted with the leaf cleared: %s", am)
	}
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_UP, ""))
	if err := commit(t, ds, groupLeaf("promote-on-isolation", "true")); err != nil {
		t.Fatal(err)
	}
	gens = len(ds.History())

	// The serving member's core lost, the other member ready.
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_DOWN, lostCore))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("active-member %s after the serving member's core was lost", am)
	}
	if msg := lastMessage(ds); !strings.HasPrefix(msg, "cp:access promote-on-isolation: srg-1 active on up2") ||
		!strings.Contains(msg, lostCore) || !strings.Contains(msg, "4.4.5 trigger 7") {
		t.Fatalf("promotion generation %q", msg)
	}
	// The same report again, while the switchover runs: once.
	deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_DOWN, lostCore))
	if len(ds.History()) != gens+1 {
		t.Fatalf("%d generations for one isolation", len(ds.History())-gens)
	}
}

// ADR 0067 point 3 (SWR-17; ADR 0066 point 6): with the serving member
// isolated and no other member ready nothing moves, which is both
// members isolated; the promotion is owed and made when the other
// member becomes ready while the serving one is still DOWN, and
// dropped when the serving one recovers first.
func TestIsolationWithNobodyReadyMovesNothingUntilSomebodyIs(t *testing.T) {
	active, backup := upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	for name, tc := range map[string]struct {
		recoverFirst string
		want         string
	}{
		"the other member becomes ready":    {"up2", "up2"},
		"the serving member recovers first": {"up1", "up1"},
	} {
		t.Run(name, func(t *testing.T) {
			comp, _, _, deliver := isolationRig(t)
			ds := comp.Datastore()
			gens := len(ds.History())
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_DOWN, lostCore))
			deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_DOWN, lostCore))
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_DOWN, lostCore))
			if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
				t.Fatalf("moved with both members isolated: active-member %s", am)
			}
			if tc.recoverFirst == "up1" {
				deliver("up1", memberReport(active, upv1.SrgStatus_CONDITION_UP, ""))
			}
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_UP, ""))
			if am := activeMember(t, ds); am != tc.want {
				t.Fatalf("active-member %s, want %s", am, tc.want)
			}
		})
	}
}

// ADR 0067 point 8 (SWR-5; restoring ADR 0066 point 4; TR-459 6.9.18,
// 4.5.47.2): an operator's switchover onto a member that is not ready
// requests nothing while the member that serves the group reports it
// ACTIVE and UP. The waiting list names the group, the member and its
// reason; the order runs by itself on the report that shows the member
// ready, through the usual wait for its ACTIVE report; and
// overlap-switchover does not skip the hold.
func TestSwitchoverOntoAMemberThatIsNotReadyIsHeld(t *testing.T) {
	active, backup := upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	for name, overlap := range map[string]bool{"make before break": false, "overlap-switchover": true} {
		t.Run(name, func(t *testing.T) {
			comp, p, _, deliver := isolationRig(t)
			ds := comp.Datastore()
			if overlap {
				if err := commit(t, ds, groupLeaf("overlap-switchover", "true")); err != nil {
					t.Fatal(err)
				}
			}
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_NOT_READY, notYetCore))
			if err := commit(t, ds, groupLeaf("active-member", `"up2"`)); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the wait named", func() bool {
				return strings.Contains(comp.Statuses()["access"].LastError, "srg-1 on up2, held while it is not ready: NOT_READY ("+notYetCore+")")
			})
			if requested(p, "up1") != upv1.Srg_REQUESTED_STATE_ACTIVE || requested(p, "up2") != upv1.Srg_REQUESTED_STATE_BACKUP {
				t.Fatalf("roles moved during the hold: up1 %v up2 %v", requested(p, "up1"), requested(p, "up2"))
			}
			// The member that serves is still the one that holds the
			// role, which is what the pipeline answers through.
			tree, _ := ds.Running()
			cfg, err := decode(tree)
			if err != nil {
				t.Fatal(err)
			}
			if got := serving(p, cfg.ResilienceGroups.ResilienceGroup[0]); got != "up1" {
				t.Fatalf("serving member %s during the hold", got)
			}

			// up2 reports ready: the report itself releases the order.
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_UP, ""))
			waitFor(t, "the new member requested active", func() bool { return requested(p, "up2") == upv1.Srg_REQUESTED_STATE_ACTIVE })
			if got := serving(p, cfg.ResilienceGroups.ResilienceGroup[0]); got != "up2" {
				t.Fatalf("serving member %s once the order ran", got)
			}
			if !overlap && requested(p, "up1") != upv1.Srg_REQUESTED_STATE_ACTIVE {
				t.Fatal("the old member demoted before the new one reported active (4.5.47.2)")
			}
			deliver("up2", memberReport(active, upv1.SrgStatus_CONDITION_UP, ""))
			waitFor(t, "the old member demoted", func() bool { return requested(p, "up1") == upv1.Srg_REQUESTED_STATE_BACKUP })
			waitFor(t, "converged", func() bool { return comp.Statuses()["access"].LastError == "" })
		})
	}
}

// ADR 0067 point 8: the hold protects a member that is serving. A move
// off a member that is itself DOWN onto one that is not ready is run
// as committed, and so is a move when nobody reports the group ACTIVE
// (ADR 0066 point 5).
func TestSwitchoverIsNotHeldWhenTheServingMemberIsNotUp(t *testing.T) {
	active, backup := upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	for name, up1 := range map[string]*upv1.StatusReport{
		"the serving member lost its core": memberReport(active, upv1.SrgStatus_CONDITION_DOWN, lostCore),
		"nobody reports the group active":  memberReport(backup, upv1.SrgStatus_CONDITION_UP, ""),
	} {
		t.Run(name, func(t *testing.T) {
			comp, p, _, deliver := isolationRig(t)
			deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_NOT_READY, notYetCore))
			deliver("up1", up1)
			if err := commit(t, comp.Datastore(), groupLeaf("active-member", `"up2"`)); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the configured member requested active", func() bool { return requested(p, "up2") == upv1.Srg_REQUESTED_STATE_ACTIVE })
		})
	}
}

// ADR 0067 point 7: the Promoter's triggers follow the member that
// serves. During a hold the faults of the member that still holds the
// role are the ones that count, and a member the group is already
// moving away from, onto a ready member, triggers nothing more.
func TestTriggersFollowTheServingMember(t *testing.T) {
	backup := upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	comp, p, prom, deliver := isolationRig(t)
	ds := comp.Datastore()
	group := func() groupConfig {
		tree, _ := ds.Running()
		cfg, err := decode(tree)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.ResilienceGroups.ResilienceGroup[0]
	}
	if !prom.triggers(group(), "up1") || prom.triggers(group(), "up2") {
		t.Fatal("the configured and serving member is the one whose faults count")
	}
	// A held switchover onto up2: up1 still serves and still counts.
	deliver("up2", memberReport(backup, upv1.SrgStatus_CONDITION_NOT_READY, notYetCore))
	if err := commit(t, ds, groupLeaf("active-member", `"up2"`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "held", func() bool { return strings.Contains(comp.Statuses()["access"].LastError, "held") })
	if !prom.triggers(group(), "up1") || prom.triggers(group(), "up2") {
		t.Fatal("during a hold the member that holds the role is the one whose faults count")
	}
	// up2 turns ready and the order starts: up1 is on its way out.
	p.reportStatus("up2", memberReport(backup, upv1.SrgStatus_CONDITION_UP, ""))
	if prom.triggers(group(), "up1") {
		t.Fatal("a member the group is moving away from, onto a ready member, still triggers")
	}
}

// ADR 0067 point 7: the triggers follow the member that serves, which
// is the CP's own order and not the leaf. A group whose configured
// active member is not among its members (a balanced group whose
// active member was taken out, before the Balancer's fill) is not on
// its way to anybody: the faults of the member still requested ACTIVE
// count, and those of a member that serves nothing do not.
func TestTriggersCountForTheServingMemberOfAGroupWhoseActiveMemberLeft(t *testing.T) {
	p := newFakePlacer()
	order := func(up string, st upv1.Srg_RequestedState) {
		t.Helper()
		if _, err := p.ApplyTo(up, []*upv1.Entity{{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", RequestedState: st}}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	order("up1", upv1.Srg_REQUESTED_STATE_ACTIVE)
	order("up2", upv1.Srg_REQUESTED_STATE_BACKUP)
	// The literal, not NewPromoter: the rule read here needs no
	// datastore, and the constructor registers with one.
	prom := &Promoter{log: slog.Default(), status: p}
	g := group("srg-1", "BALANCED", "up3", "up1", "up2")
	if got := serving(p, g); got != "up1" {
		t.Fatalf("serving member %s", got)
	}
	if !prom.triggers(g, "up1") {
		t.Fatal("the member that serves a group with no usable active member does not trigger")
	}
	if prom.triggers(g, "up2") || prom.triggers(g, "up3") {
		t.Fatal("a member that does not serve the group triggers")
	}
}

// ADR 0067 point 2 (SWR-12, SWR-15; TR-459 4.4.5 trigger 7): the
// condition is read, never the detail's text. A serving member that
// reports the group DOWN with its ports up and gives no detail is
// promoted away from all the same, and the generation says that no
// reason was given.
func TestIsolationWithoutADetailIsPromotedAndSaysSo(t *testing.T) {
	comp, _, _, deliver := isolationRig(t)
	ds := comp.Datastore()
	gens := len(ds.History())
	deliver("up1", memberReport(upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_DOWN, ""))
	if am := activeMember(t, ds); am != "up2" || len(ds.History()) != gens+1 {
		t.Fatalf("active-member %s, %d generations", am, len(ds.History())-gens)
	}
	if msg := lastMessage(ds); !strings.HasPrefix(msg, "cp:access promote-on-isolation: srg-1 active on up2") ||
		!strings.Contains(msg, "up1 reported the group down with its ports up: no reason given (TR-459 4.4.5 trigger 7)") {
		t.Fatalf("promotion generation %q", msg)
	}
}
