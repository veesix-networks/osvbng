// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// fakeMembers is the association server as the rule reads it: a member
// with a report is associated, and advertises max-sessions when it has
// an entry in max.
type fakeMembers struct {
	fakeStatuses
	max map[string]uint64
}

func (f fakeMembers) Capabilities(up string) (*upv1.Capabilities, bool) {
	if f.fakeStatuses[up] == nil {
		return nil, false
	}
	return &upv1.Capabilities{MaxSessions: f.max[up]}, true
}

type fakeLoad map[string]uint64

func (f fakeLoad) GroupSessions() map[string]uint64 { return f }

// portUp is the report of a member that is ready for every group these
// tests configure: access0 up and each group held UP (ADR 0066 point
// 3). withCondition changes what it says of one group.
func portUp() *upv1.StatusReport {
	backup := upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	return report(map[string]upv1.SrgStatus_OperationalState{
		"a": backup, "b": backup, "c": backup, "p": backup, "q": backup,
		"srg-1": backup, "srg-a": backup, "srg-b": backup, "srg-p": backup,
	}, map[string]bool{"access0": true})
}

func withCondition(r *upv1.StatusReport, group string, c upv1.SrgStatus_Condition, detail string) *upv1.StatusReport {
	for _, s := range r.GetSrgs() {
		if s.GetSrgId() == group {
			s.Condition, s.Detail = c, detail
		}
	}
	return r
}

// group is one group of the rule's input: its members hold access0.
func group(name, placement, active string, members ...string) groupConfig {
	var g groupConfig
	g.Config.Name, g.Config.Placement, g.Config.ActiveMember = name, placement, active
	for _, up := range members {
		m := g.Members.Member[:0:0]
		m = append(m, struct {
			Config struct {
				UserPlane   string   `json:"user-plane"`
				LogicalPort []string `json:"logical-port"`
			} `json:"config"`
		}{})
		m[0].Config.UserPlane, m[0].Config.LogicalPort = up, []string{"access0"}
		g.Members.Member = append(g.Members.Member, m[0])
	}
	return g
}

// LB-8, LB-24 (ADR 0065 point 6 as amended; TR-459 R-74): the member
// that can serve and is active for the fewest sessions, by the
// fraction of max-sessions when every such member advertises one; a
// tie to the current active member, then the fewest groups, then the
// first name; a member not associated or with a port not reported up
// is passed over, and a group nobody can serve keeps what it has.
func TestBalancedRuleWeightsAndTies(t *testing.T) {
	all := fakeStatuses{"up1": portUp(), "up2": portUp(), "up3": portUp()}
	cases := []struct {
		name     string
		members  fakeMembers
		sessions fakeLoad
		groups   []groupConfig
		which    []string
		want     string
	}{
		{"the first name on an empty box", fakeMembers{fakeStatuses: all}, fakeLoad{},
			[]groupConfig{group("a", "BALANCED", "", "up2", "up1")}, []string{"a"}, "a active on up1"},
		{"two empty groups go to opposite members, by the groups each holds", fakeMembers{fakeStatuses: all}, fakeLoad{},
			[]groupConfig{group("b", "BALANCED", "", "up1", "up2"), group("a", "BALANCED", "", "up1", "up2")}, []string{"a", "b"},
			"a active on up1, b active on up2"},
		{"the fewest sessions, a pinned group's counted on its member", fakeMembers{fakeStatuses: all}, fakeLoad{"p": 5},
			[]groupConfig{group("p", "PINNED", "up1", "up1", "up2"), group("a", "BALANCED", "", "up1", "up2")}, []string{"a"},
			"a active on up2"},
		{"the counts updated as it assigns", fakeMembers{fakeStatuses: all}, fakeLoad{"a": 10, "b": 10, "c": 1},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2"), group("b", "BALANCED", "up2", "up1", "up2"), group("c", "BALANCED", "up2", "up1", "up2")},
			[]string{"a", "b", "c"}, "b active on up1 (was up2)"},
		{"a tie stays with the current active member", fakeMembers{fakeStatuses: all}, fakeLoad{"a": 3, "b": 3},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2"), group("b", "BALANCED", "up1", "up1", "up2")}, []string{"a", "b"}, ""},
		{"a third member of two groups already spread takes nothing", fakeMembers{fakeStatuses: all}, fakeLoad{"a": 3, "b": 3},
			[]groupConfig{group("a", "BALANCED", "up1", "up1", "up2", "up3"), group("b", "BALANCED", "up2", "up1", "up2", "up3")}, []string{"a", "b"}, ""},
		{"a third member takes a group from the member that holds two", fakeMembers{fakeStatuses: fakeStatuses{"up2": portUp(), "up3": portUp()}}, fakeLoad{"a": 3, "b": 3},
			[]groupConfig{group("a", "BALANCED", "up2", "up1", "up2", "up3"), group("b", "BALANCED", "up2", "up1", "up2", "up3")}, []string{"a", "b"},
			"b active on up3 (was up2)"},
		{"by the fraction of max-sessions when every member advertises one",
			fakeMembers{fakeStatuses: all, max: map[string]uint64{"up1": 100, "up2": 1000}}, fakeLoad{"p": 10, "q": 50},
			[]groupConfig{group("p", "PINNED", "up1", "up1", "up2"), group("q", "PINNED", "up2", "up1", "up2"), group("a", "BALANCED", "", "up1", "up2")},
			[]string{"a"}, "a active on up2"},
		{"by the plain count when one member advertises none",
			fakeMembers{fakeStatuses: all, max: map[string]uint64{"up2": 1000}}, fakeLoad{"p": 10, "q": 50},
			[]groupConfig{group("p", "PINNED", "up1", "up1", "up2"), group("q", "PINNED", "up2", "up1", "up2"), group("a", "BALANCED", "", "up1", "up2")},
			[]string{"a"}, "a active on up1"},
		{"a member not associated is passed over", fakeMembers{fakeStatuses: fakeStatuses{"up2": portUp()}}, fakeLoad{},
			[]groupConfig{group("a", "BALANCED", "", "up1", "up2")}, []string{"a"}, "a active on up2"},
		{"a member whose port is down, or not reported, is passed over",
			fakeMembers{fakeStatuses: fakeStatuses{"up1": report(nil, map[string]bool{"access0": false}), "up2": report(nil, nil), "up3": portUp()}}, fakeLoad{},
			[]groupConfig{group("a", "BALANCED", "", "up1", "up2", "up3")}, []string{"a"}, "a active on up3"},
		{"a group nobody can serve keeps its member, and its sessions stay counted there",
			fakeMembers{fakeStatuses: fakeStatuses{"up2": portUp(), "up3": portUp()}}, fakeLoad{"a": 9, "b": 1},
			[]groupConfig{group("a", "BALANCED", "up1", "up1"), group("b", "BALANCED", "up1", "up1", "up2", "up3")}, []string{"a", "b"},
			"b active on up2 (was up1)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The literal: the rule needs no datastore, and the
			// constructor registers with one.
			b := &Balancer{log: slog.Default(), members: tc.members, load: tc.sessions}
			which := map[string]bool{}
			for _, g := range tc.which {
				which[g] = true
			}
			if got := describe(b.assign(tc.groups, which)); got != tc.want {
				t.Fatalf("moves %q, want %q", got, tc.want)
			}
		})
	}
}

// threeUPs is two balanced groups without an active member on one
// port of up1 and up2, a pinned group beside them, and a third
// user-plane that is a member of nothing yet.
const threeUPs = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up3"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "access": {"resilience-groups": {"resilience-group": [
    {"config": {"name": "srg-a", "virtual-mac": "02:00:5e:00:01:0a", "placement": "BALANCED"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
    {"config": {"name": "srg-b", "virtual-mac": "02:00:5e:00:01:0b", "placement": "BALANCED"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
    {"config": {"name": "srg-p", "virtual-mac": "02:00:5e:00:01:0c", "active-member": "up1"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}}}`

func activeOf(t *testing.T, ds *config.Datastore, name string) string {
	t.Helper()
	tree, _ := ds.Running()
	cfg, err := decode(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		if g.Config.Name == name {
			return g.Config.ActiveMember
		}
	}
	t.Fatalf("no group %s", name)
	return ""
}

// edit commits one change of the running tree as the operator.
func edit(t *testing.T, ds *config.Datastore, fn func(*config.Tree) error) {
	t.Helper()
	if _, err := ds.Transaction(config.CommitRequest{Principal: "op", Frontend: "test"}, fn); err != nil {
		t.Fatal(err)
	}
}

func memberPath(group, up string) config.Path {
	return config.MustParsePath(fmt.Sprintf("/access/resilience-groups/resilience-group[name=%s]/members/member[user-plane=%s]", group, up))
}

func activePath(group string) config.Path {
	return config.MustParsePath(fmt.Sprintf("/access/resilience-groups/resilience-group[name=%s]/config/active-member", group))
}

func join(t *testing.T, ds *config.Datastore, up string, groups ...string) {
	t.Helper()
	edit(t, ds, func(tree *config.Tree) error {
		for _, g := range groups {
			v, err := config.DecodeJSON([]byte(fmt.Sprintf(`{"config": {"user-plane": %q, "logical-port": ["access0"]}}`, up)))
			if err != nil {
				return err
			}
			if err := tree.MergeJSON(memberPath(g, up), v, false); err != nil {
				return err
			}
		}
		return nil
	})
}

// LB-24 (ADR 0065 point 6 as amended on 2026-11-26): the triggers. A
// balanced group without an active member gets one as soon as a member
// can serve, both groups in one generation of cp:access and on
// opposite members, which the reconciler requests; from then on
// nothing writes at steady state: not a report, not a commit, not a
// member joining, not the operator's own active-member, which stands.
// The active member taken out of the group is replaced at that commit.
// A pinned group is never written.
func TestBalancedWriterActsOnlyOnAGroupWithoutAnActiveMember(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, threeUPs); err != nil {
		t.Fatal(err)
	}
	members := fakeMembers{fakeStatuses: fakeStatuses{}}
	b := NewBalancer(slog.Default(), ds, members, fakeLoad{})
	status := func(up string, r *upv1.StatusReport) {
		members.fakeStatuses[up] = r
		b.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, Msg: r})
	}
	generations := func() int { return len(ds.History()) }

	// Nobody is associated: nobody is made active on a guess.
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	status("up1", report(nil, nil))
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "" || bb != "" {
		t.Fatalf("written with no member able to serve: %q %q", a, bb)
	}
	waitFor(t, "every member backup meanwhile", func() bool {
		return p.srg("up1", "srg-a").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP &&
			p.srg("up2", "srg-a").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})

	// Both can serve: one generation, the groups on opposite members.
	// With no session anywhere the groups each member holds decide:
	// up1 holds the pinned group, so srg-a goes to up2 and srg-b, with
	// one group on each by then, to the first name.
	members.fakeStatuses["up2"] = portUp()
	before := generations()
	status("up1", portUp())
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "up2" || bb != "up1" {
		t.Fatalf("actives %q %q, want up2 up1", a, bb)
	}
	if generations() != before+1 {
		t.Fatalf("%d generations for one decision", generations()-before)
	}
	if msg := lastMessage(ds); !strings.HasPrefix(msg, "cp:access balanced: srg-a active on up2, srg-b active on up1") || !strings.Contains(msg, "ADR 0065 point 6") {
		t.Fatalf("generation %q", msg)
	}
	waitFor(t, "the reconciler requests them", func() bool {
		return p.srg("up2", "srg-a").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE &&
			p.srg("up1", "srg-b").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})

	// Steady state: a report, the end of an association, a commit and a
	// member joining write nothing.
	before = generations()
	status("up2", portUp())
	status("up1", nil)
	status("up1", portUp())
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	status("up3", portUp())
	join(t, ds, "up3", "srg-a", "srg-b")
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "up2" || bb != "up1" || generations() != before+1 {
		t.Fatalf("a join moved a group: %q %q, %d generations", a, bb, generations()-before)
	}

	// The operator's own write is the directed switchover and stands.
	edit(t, ds, func(tree *config.Tree) error { return tree.SetLexical(activePath("srg-b"), "up2") })
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	if got := activeOf(t, ds, "srg-b"); got != "up2" || !strings.HasPrefix(lastMessage(ds), "op ") {
		t.Fatalf("the operator's active member was overwritten: %q by %q", got, lastMessage(ds))
	}

	// The active member leaves the group: the group has none, and is
	// given the member active for the fewest groups (up1 holds the
	// pinned group, up3 none).
	edit(t, ds, func(tree *config.Tree) error { return tree.Delete(memberPath("srg-b", "up2")) })
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	if got := activeOf(t, ds, "srg-b"); got != "up3" {
		t.Fatalf("srg-b after its active member left: %q", got)
	}
	if got := activeOf(t, ds, "srg-p"); got != "up1" {
		t.Fatalf("the pinned group was written: %q", got)
	}
}

// LB-9, LB-19, LB-20 (ADR 0065 point 7; TR-459 4.4.5 trigger 1,
// R-72): the rebalance recomputes the balanced groups in name order
// and commits what changed as one generation of cp:access naming each
// group moved, which the reconciler runs as the 4.5.47.2 switchover; a
// member that returned takes its share there and not before; with
// nothing to gain nothing is written; a pinned group stays.
func TestRebalanceMovesTheBalancedGroupsInOneGeneration(t *testing.T) {
	comp, p := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, threeUPs); err != nil {
		t.Fatal(err)
	}
	// A fault left every group on up2 (the Promoter's write, made here
	// by hand); up1 is back and is a backup.
	edit(t, ds, func(tree *config.Tree) error {
		for _, g := range []string{"srg-a", "srg-b", "srg-p"} {
			if err := tree.SetLexical(activePath(g), "up2"); err != nil {
				return err
			}
		}
		return nil
	})
	waitFor(t, "placed", func() bool { return p.srg("up2", "srg-b").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE })
	p.report("up2", "srg-b", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	members := fakeMembers{fakeStatuses: fakeStatuses{"up1": portUp(), "up2": portUp()}}
	b := NewBalancer(slog.Default(), ds, members, fakeLoad{"srg-a": 4, "srg-b": 4, "srg-p": 1})
	h := b.RebalanceAction()
	if h.Action().String() != "/access/resilience-groups/rebalance" {
		t.Fatalf("path %s", h.Action())
	}
	call := config.ActionCall{Path: h.Action(), Principal: "admin", Input: map[string]any{"message": "up1 is back"}}

	before := len(ds.History())
	out, err := h.Invoke(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	// srg-a: up1 carries nothing, up2 the pinned group's one. srg-b:
	// up1 carries srg-a's four, up2 one.
	if a, bb, pp := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"), activeOf(t, ds, "srg-p"); a != "up1" || bb != "up2" || pp != "up2" {
		t.Fatalf("actives %q %q %q", a, bb, pp)
	}
	gens := ds.History()
	if len(gens) != before+1 {
		t.Fatalf("%d generations", len(gens)-before)
	}
	if moved := out["moved"].([]string); len(moved) != 1 || moved[0] != "srg-a" || out["generation"] != gens[len(gens)-1].Number {
		t.Fatalf("output %v", out)
	}
	if msg := lastMessage(ds); msg != "cp:access rebalance: srg-a active on up1 (was up2) (placement balanced, ADR 0065 point 7); up1 is back" {
		t.Fatalf("generation %q", msg)
	}
	// The switchover order (4.5.47.2): up1 is requested active, up2
	// stays active until up1 reports it.
	waitFor(t, "up1 requested active", func() bool {
		return p.srg("up1", "srg-a").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	p.report("up1", "srg-a", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "up2 requested backup", func() bool {
		return p.srg("up2", "srg-a").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})

	// Again: nothing to gain, no generation, an empty list.
	out, err = h.Invoke(context.Background(), config.ActionCall{Path: h.Action()})
	if err != nil || len(out["moved"].([]string)) != 0 || len(ds.History()) != before+1 {
		t.Fatalf("second rebalance: %v %v", out, err)
	}
	if _, ok := out["generation"]; ok {
		t.Fatalf("a generation named with nothing moved: %v", out)
	}
}

// ADR 0065 points 6 and 7, ADR 0044 point 8 (RFC 6241 7.5, the running
// lock): the Balancer writes as an operator would, so a commit the
// datastore refuses is not forced. Under another session's lock the
// fill writes nothing and the next event writes it once the lock is
// gone; the rebalance action is refused as Aborted, naming the
// datastore's reason, with no generation and no group moved.
func TestBalancedWriteRefusedByTheDatastoreMovesNothing(t *testing.T) {
	comp, _ := start(t)
	ds := comp.Datastore()
	if err := commit(t, ds, threeUPs); err != nil {
		t.Fatal(err)
	}
	members := fakeMembers{fakeStatuses: fakeStatuses{"up1": portUp(), "up2": portUp()}}
	b := NewBalancer(slog.Default(), ds, members, fakeLoad{})
	if err := ds.Lock("netconf:7"); err != nil {
		t.Fatal(err)
	}
	before := len(ds.History())

	// The fill: both groups could be given a member, the commit is
	// refused, nothing is written.
	b.OnCommitted(bus.Event{Topic: bus.TopicConfigCommitted})
	b.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up1", Msg: portUp()})
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "" || bb != "" || len(ds.History()) != before {
		t.Fatalf("written under another session's lock: %q %q, %d generations", a, bb, len(ds.History())-before)
	}

	// The rebalance: refused to its caller, nothing moved.
	h := b.RebalanceAction()
	out, err := h.Invoke(context.Background(), config.ActionCall{Path: h.Action(), Principal: "admin"})
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "rebalance: running is locked by netconf:7") || out != nil {
		t.Fatalf("rebalance under the lock: %v %v", out, err)
	}
	if moved, gen, err := b.Rebalance("admin", ""); err == nil || moved != nil || gen != 0 {
		t.Fatalf("Rebalance under the lock: %v %d %v", moved, gen, err)
	}
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "" || bb != "" || len(ds.History()) != before {
		t.Fatalf("moved under another session's lock: %q %q, %d generations", a, bb, len(ds.History())-before)
	}

	// The lock released: the unlock itself fills both groups in one
	// generation, with no report or commit to wait for.
	if err := ds.Unlock("netconf:7"); err != nil {
		t.Fatal(err)
	}
	if a, bb := activeOf(t, ds, "srg-a"), activeOf(t, ds, "srg-b"); a != "up2" || bb != "up1" || len(ds.History()) != before+1 {
		t.Fatalf("after the lock: %q %q, %d generations", a, bb, len(ds.History())-before)
	}
}

// ADR 0065 point 6 as amended: active-member is required of a pinned
// group and not of a balanced one; balanced with track-logical-port is
// refused, since the members decide there.
func TestPlacementVerifier(t *testing.T) {
	comp, _ := start(t)
	group := func(config string) string {
		return `{` + oneUP + `, "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "g", "virtual-mac": "02:00:5e:00:00:01"` + config +
			`}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}}}`
	}
	for _, tc := range []struct{ name, js, want string }{
		{"pinned without an active member", group(``), "active-member is required while placement is pinned"},
		{"balanced and tracking", group(`, "placement": "BALANCED", "track-logical-port": true`), "not allowed with track-logical-port"},
		{"an unknown policy", group(`, "placement": "weighted"`), "placement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := commit(t, comp.Datastore(), tc.js); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	if err := commit(t, comp.Datastore(), group(`, "placement": "BALANCED"`)); err != nil {
		t.Fatalf("a balanced group without an active member: %v", err)
	}
}
