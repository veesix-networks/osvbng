// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// ADR 0066 point 3 (SWR-3, SWR-10): a member is ready for a group when
// it is associated, every logical port it holds for the group is
// reported up and its condition for the group is UP; the reason names
// what is missing, the member's own detail included. A UP that never
// says NOT_READY is ready whenever it reports the group UP.
func TestMemberIsReadyWhenAssociatedPortsUpAndConditionUp(t *testing.T) {
	ports := []string{"access0"}
	isolated := "the default network instance is not connected: bgp has no neighbor Established"
	for name, tc := range map[string]struct {
		st   *upv1.StatusReport
		want string
	}{
		"ready":                     {portUp(), ""},
		"not associated":            {nil, "not associated"},
		"a port down":               {report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}, map[string]bool{"access0": false}), "logical port access0 not reported up"},
		"a port not reported":       {report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}, nil), "logical port access0 not reported up"},
		"the group not held":        {report(nil, map[string]bool{"access0": true}), "the group is not in its report"},
		"not ready":                 {withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, isolated), "NOT_READY (" + isolated + ")"},
		"down":                      {withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_DOWN, ""), "DOWN"},
		"error":                     {withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_ERROR, "prefix x"), "ERROR (prefix x)"},
		"another group's condition": {withCondition(portUp(), "srg-a", upv1.SrgStatus_CONDITION_NOT_READY, isolated), ""},
	} {
		if got := notReady(tc.st, ports, "srg-1"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// SWR-3, SWR-6, SWR-8 (ADR 0066 points 3 and 6; TR-459 4.4.5 trigger
// 2): a promotion passes over a member that is not ready, the group
// staying where it is, and is made when that member reports ready
// while the lost member has still not reported. Nothing is written
// meanwhile, on any report.
func TestPromotionWaitsForAReadyMember(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	statuses := fakeStatuses{}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)
	deliver := func(up string, r *upv1.StatusReport) {
		statuses[up] = r
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
	}
	gens := len(ds.History())

	// up2 booted seconds ago: associated, its port up, its routing not
	// converged. up1, the active member, is declared lost.
	deliver("up2", withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, "the default network instance is not connected: ospf has no neighbor in Full"))
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
	deliver("up2", withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, "the default network instance is not connected: bgp has no neighbor Established"))
	if am := activeMember(t, ds); am != "up1" || len(ds.History()) != gens {
		t.Fatalf("promoted onto a member that is not ready: %s", am)
	}
	// up2 converges: the owed promotion is made, once.
	deliver("up2", portUp())
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("the owed promotion was not made: active-member %s", am)
	}
	if msg := lastMessage(ds); !strings.Contains(msg, "promote-on-member-loss") || !strings.Contains(msg, "4.4.5 trigger 2") {
		t.Fatalf("promotion generation %q", msg)
	}
	deliver("up2", portUp())
	if len(ds.History()) != gens+1 {
		t.Fatalf("%d generations for one promotion", len(ds.History())-gens)
	}
}

// ADR 0066 point 6: an owed promotion is forgotten when its cause no
// longer holds. The lost member reporting again keeps its group; so
// does one whose group the operator moved, whose leaf was cleared, or
// that came under tracking, and a port that came back.
func TestOwedPromotionIsDroppedWhenItsCauseIsGone(t *testing.T) {
	notReadyYet := func() *upv1.StatusReport {
		return withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, "the dataplane's restore from the mirror is not finished")
	}
	down := func() *upv1.StatusReport {
		return report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}, map[string]bool{"access0": false})
	}
	leaf := func(name string, v bool) string {
		val := "false"
		if v {
			val = "true"
		}
		return `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "` + name + `": ` + val + `}}]}}}`
	}
	for name, tc := range map[string]struct {
		// lose makes the promotion owed; undo removes its cause.
		lose func(t *testing.T, prom *Promoter, deliver func(string, *upv1.StatusReport))
		undo func(t *testing.T, deliver func(string, *upv1.StatusReport), commitJSON func(string))
	}{
		"the lost member reports again": {
			lose: func(_ *testing.T, prom *Promoter, _ func(string, *upv1.StatusReport)) {
				prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
			},
			undo: func(_ *testing.T, deliver func(string, *upv1.StatusReport), _ func(string)) { deliver("up1", portUp()) },
		},
		"the leaf cleared for an association loss": {
			lose: func(_ *testing.T, prom *Promoter, _ func(string, *upv1.StatusReport)) {
				prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_ASSOCIATION))
			},
			undo: func(_ *testing.T, _ func(string, *upv1.StatusReport), commitJSON func(string)) {
				commitJSON(leaf("promote-on-member-loss", false))
			},
		},
		"the group came under tracking": {
			lose: func(_ *testing.T, prom *Promoter, _ func(string, *upv1.StatusReport)) {
				prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_FAULT))
			},
			undo: func(_ *testing.T, _ func(string, *upv1.StatusReport), commitJSON func(string)) {
				commitJSON(leaf("track-logical-port", true))
			},
		},
		"the port came back": {
			lose: func(_ *testing.T, _ *Promoter, deliver func(string, *upv1.StatusReport)) { deliver("up1", down()) },
			undo: func(_ *testing.T, deliver func(string, *upv1.StatusReport), _ func(string)) { deliver("up1", portUp()) },
		},
		"the port-down leaf cleared": {
			lose: func(_ *testing.T, _ *Promoter, deliver func(string, *upv1.StatusReport)) { deliver("up1", down()) },
			undo: func(_ *testing.T, _ func(string, *upv1.StatusReport), commitJSON func(string)) {
				commitJSON(leaf("promote-on-port-down", false))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			comp, p := start(t)
			ds := comp.Datastore()
			if err := commit(t, ds, twoUPs); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
			statuses := fakeStatuses{}
			prom := NewPromoter(slog.Default(), ds, statuses, nil)
			deliver := func(up string, r *upv1.StatusReport) {
				statuses[up] = r
				prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
			}
			deliver("up2", notReadyYet())
			tc.lose(t, prom, deliver)
			if am := activeMember(t, ds); am != "up1" {
				t.Fatalf("promoted onto a member that is not ready: %s", am)
			}
			tc.undo(t, deliver, func(js string) {
				if err := commit(t, ds, js); err != nil {
					t.Fatal(err)
				}
			})
			deliver("up2", portUp())
			if am := activeMember(t, ds); am != "up1" {
				t.Fatalf("promoted after the cause was gone: %s", am)
			}
			prom.mu.Lock()
			owed := len(prom.owed)
			prom.mu.Unlock()
			if owed != 0 {
				t.Fatalf("%d promotions still owed", owed)
			}
		})
	}
}

// SWR-6 on the port trigger: the active member's port stays down and
// the other member becomes ready on its own report, which is the one
// that makes the promotion (before ADR 0066 only the active member's
// report was looked at). R-174's switchover, owed, does not need the
// member-loss leaf.
func TestOwedPromotionIsMadeOnAnotherMembersReport(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial", func() bool { return p.srg("up2", "srg-1") != nil })
	statuses := fakeStatuses{}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)
	deliver := func(up string, r *upv1.StatusReport) {
		statuses[up] = r
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
	}
	deliver("up2", withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, "restoring"))
	deliver("up1", report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}, map[string]bool{"access0": false}))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted onto a member that is not ready: %s", am)
	}
	deliver("up2", portUp())
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("not promoted on the other member's report: %s", am)
	}
	if msg := lastMessage(ds); !strings.Contains(msg, "promote-on-port-down") {
		t.Fatalf("promotion generation %q", msg)
	}

	// Back on up1 by the operator; up1 passes its fault window with the
	// member-loss leaf cleared and up2 not ready, then up2 is.
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1", "promote-on-member-loss": false}}]}}}`); err != nil {
		t.Fatal(err)
	}
	delete(statuses, "up1")
	deliver("up2", withCondition(portUp(), "srg-1", upv1.SrgStatus_CONDITION_NOT_READY, "restoring"))
	prom.OnUpLost(lostEvent("up1", eventsv1.UpLost_REASON_FAULT))
	if am := activeMember(t, ds); am != "up1" {
		t.Fatalf("promoted onto a member that is not ready: %s", am)
	}
	deliver("up2", portUp())
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("R-174's switchover was not made when a member became ready: %s", am)
	}
}

// SWR-7, SWR-8 (ADR 0066 points 3 and 5; TR-459 R-74): the balanced
// rule's candidates are the ready members, so a rebalance leaves a
// group where it is rather than move it onto a member that is not
// ready; a group with no usable active member, which has nobody to
// stay with, is given to a member associated with its ports up when
// none is ready.
func TestBalancedRulePassesOverAMemberThatIsNotReady(t *testing.T) {
	booting := func() *upv1.StatusReport {
		r := portUp()
		for _, s := range r.GetSrgs() {
			s.Condition, s.Detail = upv1.SrgStatus_CONDITION_NOT_READY, "the default network instance is not connected: bgp has no neighbor Established"
		}
		return r
	}
	for name, tc := range map[string]struct {
		members fakeStatuses
		groups  []groupConfig
		want    string
	}{
		"a rebalance does not move a group onto the member that just booted": {
			fakeStatuses{"up1": booting(), "up2": portUp()},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2"), group("b", "BALANCED", "up2", "up1", "up2")}, ""},
		"and moves it once the member is ready": {
			fakeStatuses{"up1": portUp(), "up2": portUp()},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2"), group("b", "BALANCED", "up2", "up1", "up2")}, "b active on up1 (was up2)"},
		"a group whose only other member is not ready stays where it is": {
			fakeStatuses{"up1": booting(), "up2": booting()},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2")}, ""},
		"a group with no active member goes to the ready member": {
			fakeStatuses{"up1": booting(), "up2": portUp()},
			[]groupConfig{group("a", "BALANCED", "", "up1", "up2")}, "a active on up2"},
		"a group with no active member and nobody ready is activated all the same": {
			fakeStatuses{"up1": booting(), "up2": booting()},
			[]groupConfig{group("a", "BALANCED", "", "up1", "up2")}, "a active on up1"},
		"but never on a member whose port is down": {
			fakeStatuses{"up1": report(nil, map[string]bool{"access0": false}), "up2": booting()},
			[]groupConfig{group("a", "BALANCED", "", "up1", "up2")}, "a active on up2"},
	} {
		t.Run(name, func(t *testing.T) {
			b := &Balancer{log: slog.Default(), members: fakeMembers{fakeStatuses: tc.members}, load: fakeLoad{"a": 3, "b": 3}}
			which := map[string]bool{}
			for _, g := range tc.groups {
				which[g.Config.Name] = true
			}
			if got := describe(b.assign(tc.groups, which)); got != tc.want {
				t.Fatalf("moves %q, want %q", got, tc.want)
			}
		})
	}
}

// ADR 0066 point 4 as amended (vbng #501 holds the move): an
// operator's switchover onto a member that is not ready is run as
// committed, and the CP says so once, when the member reports the
// group ACTIVE with NOT_READY; a backup member's NOT_READY, the
// repeat of the report and a ready member's activation say nothing.
func TestAMemberActiveWhileNotReadyIsLoggedOnce(t *testing.T) {
	comp, _ := start(t)
	var buf bytes.Buffer
	prom := NewPromoter(slog.New(slog.NewTextHandler(&buf, nil)), comp.Datastore(), fakeStatuses{}, nil)
	deliver := func(up string, state upv1.SrgStatus_OperationalState, c upv1.SrgStatus_Condition) {
		r := report(map[string]upv1.SrgStatus_OperationalState{"srg-1": state}, nil)
		r.Srgs[0].Condition, r.Srgs[0].Detail = c, "the default network instance is not connected"
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, Msg: r})
	}
	const line = "member active for a group it reports not ready for"
	deliver("up2", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, upv1.SrgStatus_CONDITION_NOT_READY)
	deliver("up1", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_UP)
	// A member's first report of an association with the group active
	// and its restore still running is no move.
	deliver("up3", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_NOT_READY)
	if strings.Contains(buf.String(), line) {
		t.Fatalf("logged for a backup, a ready member or a first report:\n%s", buf.String())
	}
	deliver("up2", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_NOT_READY)
	deliver("up2", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, upv1.SrgStatus_CONDITION_NOT_READY)
	if n := strings.Count(buf.String(), line); n != 1 || !strings.Contains(buf.String(), "logical_up=up2") {
		t.Fatalf("logged %d times:\n%s", n, buf.String())
	}
}
