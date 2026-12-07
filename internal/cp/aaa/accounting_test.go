// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"reflect"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// fakeSender records what reached it; it accounts the policies in its
// set and lists its groups.
type fakeSender struct {
	name     string
	policies map[string]bool
	groups   []string
	calls    []string
}

func (f *fakeSender) Plan(sc *journalv1.SessionContext, iv uint32) pipeline.AccountingPlan {
	f.calls = append(f.calls, "plan")
	if !f.policies[sc.GetAaaPolicy()] {
		return pipeline.AccountingPlan{}
	}
	return pipeline.AccountingPlan{Enabled: true, Interval: iv, NasPortID: f.name}
}
func (f *fakeSender) Start(*journalv1.SessionContext) { f.calls = append(f.calls, "start") }
func (f *fakeSender) Interim(*journalv1.SessionContext, *upv1.SessionCounters) {
	f.calls = append(f.calls, "interim")
}
func (f *fakeSender) Stop(*journalv1.SessionContext, *upv1.SessionCounters) {
	f.calls = append(f.calls, "stop")
}
func (f *fakeSender) On(group string)             { f.calls = append(f.calls, "on "+group) }
func (f *fakeSender) Groups() []string            { return f.groups }
func (f *fakeSender) Drop(id string)              { f.calls = append(f.calls, "drop "+id) }
func (f *fakeSender) Accounts(policy string) bool { return f.policies[policy] }

// ADR 0054 point 4: the Service is the pipeline's one Accounting
// provider and routes by the policy's selection: Plan takes the first
// enabled plan, the per-session calls go to the sender that accounts
// the record's policy and nowhere when none does, On goes to the
// sender that lists the group, Groups is the sorted union, Drop
// reaches every sender.
func TestTheServiceDispatchesAccountingByPolicy(t *testing.T) {
	s, _ := service(t)
	rad := &fakeSender{name: "g2", policies: map[string]bool{"r": true}, groups: []string{"g2", "g1"}}
	web := &fakeSender{name: "e1", policies: map[string]bool{"h": true}, groups: nil}
	s.RegisterAccounting(rad)
	s.RegisterAccounting(web)
	var acct pipeline.Accounting = s
	radius := &journalv1.SessionContext{AaaPolicy: "r"}
	http := &journalv1.SessionContext{AaaPolicy: "h"}
	none := &journalv1.SessionContext{AaaPolicy: "n"}
	if plan := acct.Plan(radius, 60); !plan.Enabled || plan.NasPortID != "g2" {
		t.Fatalf("radius plan %+v", plan)
	}
	if plan := acct.Plan(http, 60); !plan.Enabled || plan.NasPortID != "e1" {
		t.Fatalf("http plan %+v", plan)
	}
	web.groups = []string{"e1"}
	if plan := acct.Plan(none, 60); plan.Enabled {
		t.Fatalf("plan for a policy nobody accounts %+v", plan)
	}
	acct.Start(radius)
	acct.Interim(http, nil)
	acct.Stop(none, nil)
	acct.Stop(radius, nil)
	acct.On("g1")
	acct.On("e1")
	acct.On("nope")
	acct.Drop("sess-1")
	if got := acct.Groups(); !reflect.DeepEqual(got, []string{"e1", "g1", "g2"}) {
		t.Fatalf("groups %v", got)
	}
	if !reflect.DeepEqual(rad.calls, []string{"plan", "plan", "plan", "start", "stop", "on g1", "drop sess-1"}) {
		t.Fatalf("radius calls %v", rad.calls)
	}
	if !reflect.DeepEqual(web.calls, []string{"plan", "plan", "interim", "on e1", "drop sess-1"}) {
		t.Fatalf("http calls %v", web.calls)
	}
}
