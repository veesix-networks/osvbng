// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"net"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Two policers and a profile naming both, committed over the rig's
// document; the subscriber profile "homes" keeps "basic" (unpoliced),
// so a policed session is one whose Accept names "policed".
const qosDocument = `{
  "qos": {"policers": {"policer": [
    {"config": {"name": "gold", "cir": 8000000, "pir": 12000000, "bc": 16000, "be": 32000}},
    {"config": {"name": "bronze", "type": "ONE_RATE_TWO_COLOR", "cir": 4000000, "bc": 16000, "violate-action": "MARK_DSCP", "violate-dscp": 14}}]}},
  "subscriber-management": {"service-profiles": {"service-profile": [
    {"config": {"name": "policed"}, "qos": {"config": {"upstream-policer": "bronze", "downstream-policer": "gold"}}},
    {"config": {"name": "halfpoliced"}, "qos": {"config": {"downstream-policer": "gold"}}}]}}
}`

func gold() *upv1.Policer {
	return &upv1.Policer{Type: upv1.Policer_TYPE_TWO_RATE_THREE_COLOR, CirBps: 8000000, PirBps: 12000000, BcBytes: 16000, BeBytes: 32000,
		Conform: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_TRANSMIT}, Exceed: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_TRANSMIT}, Violate: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_DROP}}
}

func bronze() *upv1.Policer {
	return &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 4000000, BcBytes: 16000,
		Conform: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_TRANSMIT}, Exceed: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_TRANSMIT}, Violate: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_MARK_DSCP, Dscp: 14}}
}

// QOS-1, QOS-2, QOS-19 (ADR 0060 points 6 to 8): the services stage
// carries the profile's policers inline, the AAA layer's rate over the
// named policer's cir and pir together (a one-rate policer's cir
// alone), the profile's type, bursts and actions kept, and a direction
// the profile leaves unpoliced stays unpoliced whatever the layer says.
func TestServicesPolicers(t *testing.T) {
	sp := serviceProfile{statsInterval: 60, upstream: bronze(), downstream: gold()}
	got := services(&journalv1.SessionContext{}, sp, 1500)
	if !proto.Equal(got.GetUpstreamPolicer(), bronze()) || !proto.Equal(got.GetDownstreamPolicer(), gold()) {
		t.Fatalf("the profile's policers: %v %v", got.GetUpstreamPolicer(), got.GetDownstreamPolicer())
	}
	sc := &journalv1.SessionContext{AaaRates: &journalv1.AaaRates{UpstreamBps: 2000000, DownstreamBps: 50000000}}
	got = services(sc, sp, 1500)
	wantUp, wantDown := bronze(), gold()
	wantUp.CirBps = 2000000
	wantDown.CirBps, wantDown.PirBps = 50000000, 50000000
	if !proto.Equal(got.GetUpstreamPolicer(), wantUp) || !proto.Equal(got.GetDownstreamPolicer(), wantDown) {
		t.Fatalf("the aaa rates over the profile: %v %v", got.GetUpstreamPolicer(), got.GetDownstreamPolicer())
	}
	// The view's policer is never written by the override.
	if sp.downstream.GetCirBps() != 8000000 {
		t.Fatal("the profile's policer was changed in place")
	}
	// Unpoliced stays unpoliced; one direction alone rides alone.
	got = services(sc, serviceProfile{statsInterval: 60, downstream: gold()}, 1500)
	if got.GetUpstreamPolicer() != nil || got.GetDownstreamPolicer().GetCirBps() != 50000000 {
		t.Fatalf("half policed: %v", got)
	}
	// The Accept's rates as the layer: zero is none.
	if aaaRates(AuthResult{}) != nil || !proto.Equal(aaaRates(AuthResult{UpstreamRateBps: 1000}), &journalv1.AaaRates{UpstreamBps: 1000}) {
		t.Fatal("aaaRates")
	}
}

// ADR 0060 point 8 (ADR 0032 point 5's pattern; rule 10): an admission
// under a profile that names a policer is refused, counted and logged
// when a member of the circuit's placement does not advertise
// qos_policer; a member that is not associated is skipped; a profile
// without policers is admitted on any member. The Accept's own profile
// decides, ahead of the subscriber profile's.
func TestPolicedProfileIsGatedOnEveryMembersBit(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {}}
	r.auth.res = AuthResult{ServiceProfile: "policed"}
	f := r.frame("ac-1")
	if _, err := f.Admit("ac-1/02:00:00:00:00:31", "02:00:00:00:00:31", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "does not advertise qos_policer") {
		t.Fatalf("admitted on a member without the bit: %v", err)
	}
	if n := r.p.counted()["qos-policer-refused"]; n != 1 {
		t.Fatalf("counted %d", n)
	}
	r.auth.res = AuthResult{ServiceProfile: "halfpoliced"}
	if _, err := f.Admit("ac-1/02:00:00:00:00:32", "02:00:00:00:00:32", Evidence{}, Credentials{}); err == nil {
		t.Fatal("a downstream policer alone admitted without the bit")
	}
	// Unpoliced: admitted whatever the member says.
	r.auth.res = AuthResult{}
	if _, err := f.Admit("ac-1/02:00:00:00:00:33", "02:00:00:00:00:33", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	// With the bit: admitted, and the entity carries the policers.
	r.store.caps["up1"] = &upv1.Capabilities{QosPolicer: true}
	r.auth.res = AuthResult{ServiceProfile: "policed", DownstreamRateBps: 20000000}
	adm, err := f.Admit("ac-1/02:00:00:00:00:34", "02:00:00:00:00:34", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	bind := Binding{Address: net.IPv4(10, 1, 1, 34), Bound: true}
	r.alloc.bound["ac-1/02:00:00:00:00:34"] = bind
	if err := f.Commit(adm, bind, noFill); err != nil {
		t.Fatal(err)
	}
	e := r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetServices()
	wantDown := gold()
	wantDown.CirBps, wantDown.PirBps = 20000000, 20000000
	if !proto.Equal(e.GetUpstreamPolicer(), bronze()) || !proto.Equal(e.GetDownstreamPolicer(), wantDown) {
		t.Fatalf("entity policers %v %v", e.GetUpstreamPolicer(), e.GetDownstreamPolicer())
	}
	sc, _ := f.Context("ac-1/02:00:00:00:00:34")
	if sc.GetAaaRates().GetDownstreamBps() != 20000000 || sc.GetAaaRates().GetUpstreamBps() != 0 {
		t.Fatalf("the layer on the context: %v", sc.GetAaaRates())
	}
	// A member absent is skipped (its full sync brings the session).
	r.store.caps["up1"] = &upv1.Capabilities{}
	r.store.away = "up1"
	r.auth.res = AuthResult{ServiceProfile: "policed"}
	if _, err := f.Admit("ac-1/02:00:00:00:00:35", "02:00:00:00:00:35", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
}

// QOS-9, QOS-14, QOS-38 (ADR 0060 point 7; ADR 0045 points 8 and 9):
// a CoA's rate replaces the layer's for that direction and the entity
// follows through install as one upsert; an omitted direction stays;
// 0 lifts the override so the profile's rate applies again; a rate
// for an unpoliced direction is kept on the layer, applied to nothing
// and counted; a profile change re-resolves the rates over the new
// profile's policers.
func TestChangeRates(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {QosPolicer: true}}
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "policed", UpstreamRateBps: 1000000})
	last := func() *upv1.ServiceBundle {
		return r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetServices()
	}
	if last().GetUpstreamPolicer().GetCirBps() != 1000000 || last().GetDownstreamPolicer().GetCirBps() != 8000000 {
		t.Fatalf("at commit: %v", last())
	}
	applies := r.store.applies
	got, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{DownstreamBps: u64p(30000000)})
	if err != nil || got.Changed != 1 || r.store.applies != applies+1 {
		t.Fatalf("change: %+v %v applies %d", got, err, r.store.applies-applies)
	}
	if b := last(); b.GetUpstreamPolicer().GetCirBps() != 1000000 || b.GetDownstreamPolicer().GetCirBps() != 30000000 || b.GetDownstreamPolicer().GetPirBps() != 30000000 ||
		b.GetDownstreamPolicer().GetBeBytes() != 32000 {
		t.Fatalf("after the downstream change: %v", b)
	}
	now := r.context(sc)
	if now.GetAaaRates().GetUpstreamBps() != 1000000 || now.GetAaaRates().GetDownstreamBps() != 30000000 {
		t.Fatalf("the layer: %v", now.GetAaaRates())
	}
	// 0 lifts: the profile's rate again.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{UpstreamBps: u64p(0)}); err != nil {
		t.Fatal(err)
	}
	if b := last(); b.GetUpstreamPolicer().GetCirBps() != 4000000 || b.GetDownstreamPolicer().GetCirBps() != 30000000 {
		t.Fatalf("after the lift: %v", b)
	}
	// Both lifted is no layer.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{DownstreamBps: u64p(0)}); err != nil {
		t.Fatal(err)
	}
	if now = r.context(sc); now.GetAaaRates() != nil {
		t.Fatalf("the layer after both lifted: %v", now.GetAaaRates())
	}
	// A profile change moves the rates onto the new profile's
	// policers; a rate for a direction the new profile leaves
	// unpoliced is counted.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{ServiceProfile: "halfpoliced", UpstreamBps: u64p(5000000), DownstreamBps: u64p(6000000)}); err != nil {
		t.Fatal(err)
	}
	if b := last(); b.GetUpstreamPolicer() != nil || b.GetDownstreamPolicer().GetCirBps() != 6000000 {
		t.Fatalf("after the profile change: %v", b)
	}
	if n := r.p.counted()["aaa upstream rate without a policer in the profile"]; n != 1 {
		t.Fatalf("the unpoliced rate counted %d", n)
	}
	// The same change again is unchanged: no apply (DA-33).
	applies = r.store.applies
	got, _ = r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{DownstreamBps: u64p(6000000)})
	if got.Unchanged != 1 || r.store.applies != applies {
		t.Fatalf("an equal change applied: %+v", got)
	}
	// The downstream direction counts the same way.
	r.p.discardUnpolicedRates(&journalv1.SessionContext{AaaRates: &journalv1.AaaRates{DownstreamBps: 1}}, serviceProfile{})
	if n := r.p.counted()["aaa downstream rate without a policer or scheduler in the profile"]; n != 1 {
		t.Fatalf("the unpoliced downstream rate counted %d", n)
	}
	// A scheduler takes the downstream rate as a policer does: nothing
	// counted.
	r.p.discardUnpolicedRates(&journalv1.SessionContext{AaaRates: &journalv1.AaaRates{DownstreamBps: 1}}, serviceProfile{scheduler: "shaped"})
	if n := r.p.counted()["aaa downstream rate without a policer or scheduler in the profile"]; n != 1 {
		t.Fatalf("a shaped profile's rate counted: %d", n)
	}
}

// A scheduler profile, a shaped service profile naming it at a rate,
// and a profile that names both a downstream policer and a scheduler,
// which the verifier refuses.
const schedulerDocument = `{
  "qos": {"scheduler-profiles": {"scheduler-profile": [
    {"config": {"name": "shaped", "burst": 16000, "queue-limit": 64000}}]}},
  "subscriber-management": {"service-profiles": {"service-profile": [
    {"config": {"name": "home"}, "qos": {"config": {"upstream-policer": "bronze", "downstream-scheduler": "shaped", "downstream-rate": 6000000}}}]}}
}`

// QOS-1, QOS-2, QOS-19 (ADR 0060 points 4, 7 and 8): the services
// stage carries the profile's scheduler by name with its rate, the AAA
// layer's downstream rate over the rate alone (the shape is the
// profile's), and a profile naming none carries none.
func TestServicesScheduler(t *testing.T) {
	sp := serviceProfile{statsInterval: 60, upstream: bronze(), scheduler: "shaped", downstreamRate: 6000000}
	got := services(&journalv1.SessionContext{}, sp, 1500)
	if !proto.Equal(got.GetDownstreamScheduler(), &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000000}) || got.GetDownstreamPolicer() != nil {
		t.Fatalf("the profile's scheduler: %v", got)
	}
	sc := &journalv1.SessionContext{AaaRates: &journalv1.AaaRates{DownstreamBps: 3000000}}
	if got = services(sc, sp, 1500); got.GetDownstreamScheduler().GetRateBps() != 3000000 || got.GetDownstreamScheduler().GetProfileId() != "shaped" {
		t.Fatalf("the aaa rate over the scheduler: %v", got.GetDownstreamScheduler())
	}
	if got = services(sc, serviceProfile{statsInterval: 60, downstream: gold()}, 1500); got.GetDownstreamScheduler() != nil {
		t.Fatalf("a policed profile grew a scheduler: %v", got)
	}
}

// ADR 0060 point 8 (ADR 0032 point 5's pattern; rule 10): an admission
// under a profile that names a scheduler is refused, counted and
// logged when a member of the circuit's placement does not advertise
// qos_scheduler, even one that advertises qos_policer; with the bit
// the entity carries the scheduler at the profile's rate, and a CoA's
// rate moves it in place (QOS-9, QOS-14) with 0 lifting it.
func TestShapedProfileIsGatedOnEveryMembersBit(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	commit(t, r.ds, schedulerDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {QosPolicer: true}}
	r.auth.res = AuthResult{ServiceProfile: "home"}
	f := r.frame("ac-1")
	if _, err := f.Admit("ac-1/02:00:00:00:00:41", "02:00:00:00:00:41", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "does not advertise qos_scheduler") {
		t.Fatalf("admitted on a member without the bit: %v", err)
	}
	if n := r.p.counted()["qos-scheduler-refused"]; n != 1 {
		t.Fatalf("counted %d", n)
	}
	r.store.caps["up1"] = &upv1.Capabilities{QosPolicer: true, QosScheduler: true}
	sc := r.bound(t, 0x42, "shaped-alice", AuthResult{ServiceProfile: "home"})
	last := func() *upv1.ServiceBundle {
		return r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetServices()
	}
	if !proto.Equal(last().GetDownstreamScheduler(), &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000000}) || !proto.Equal(last().GetUpstreamPolicer(), bronze()) {
		t.Fatalf("at commit: %v", last())
	}
	applies := r.store.applies
	got, err := r.p.Change(Match{UserName: "shaped-alice", Policies: scope(sc)}, Change{DownstreamBps: u64p(3000000)})
	if err != nil || got.Changed != 1 || r.store.applies != applies+1 || last().GetDownstreamScheduler().GetRateBps() != 3000000 {
		t.Fatalf("change: %+v %v %v", got, err, last())
	}
	if n := r.p.counted()["aaa downstream rate without a policer or scheduler in the profile"]; n != 0 {
		t.Fatalf("a shaped session's rate counted as unapplied: %d", n)
	}
	if _, err := r.p.Change(Match{UserName: "shaped-alice", Policies: scope(sc)}, Change{DownstreamBps: u64p(0)}); err != nil || last().GetDownstreamScheduler().GetRateBps() != 6000000 {
		t.Fatalf("after the lift: %v %v", err, last())
	}
}

func u64p(n uint64) *uint64 { return &n }

// QOS-43 (ADR 0060; the subscribers tree): the counters block carries
// a qos block with each policed direction's policer name and six
// counters from the contributor's last report, absent for an unpoliced
// direction, a report without them, or no report.
func TestQosBlockFollowsTheLastReport(t *testing.T) {
	sp := serviceProfile{upstream: bronze(), downstream: gold(), upstreamName: "bronze", downstreamName: "gold"}
	c := &acctClocks{last: map[string]*upv1.SessionCounters{}}
	obj := map[string]any{}
	qosBlock(obj, sp, 0, c, "up1")
	if _, ok := obj["counters"]; ok {
		t.Fatal("a block with no report")
	}
	obj["counters"] = map[string]any{"in-octets": uint64(1)}
	c.last["up1"] = &upv1.SessionCounters{Ipv4RxBytes: 1}
	qosBlock(obj, sp, 0, c, "up1")
	if _, ok := obj["counters"].(map[string]any)["qos"]; ok {
		t.Fatal("a qos block from a report without policer counters")
	}
	c.last["up1"] = &upv1.SessionCounters{Ipv4RxBytes: 1, UpstreamPolicer: &upv1.PolicerCounters{ConformPackets: 10, ConformBytes: 1000, ExceedPackets: 2, ExceedBytes: 200, ViolatePackets: 1, ViolateBytes: 100}}
	qosBlock(obj, sp, 0, c, "up1")
	qos := obj["counters"].(map[string]any)["qos"].(map[string]any)
	up := qos["upstream"].(map[string]any)
	if up["policer"] != "bronze" || up["conform-packets"] != uint64(10) || up["conform-octets"] != uint64(1000) || up["exceed-packets"] != uint64(2) || up["violate-octets"] != uint64(100) {
		t.Fatalf("upstream %v", up)
	}
	if _, ok := qos["downstream"]; ok {
		t.Fatal("a downstream block without counters in the report")
	}
	c.last["up1"].DownstreamPolicer = &upv1.PolicerCounters{ConformPackets: 3, ViolatePackets: 4, ViolateBytes: 400}
	qosBlock(obj, sp, 0, c, "up1")
	down := obj["counters"].(map[string]any)["qos"].(map[string]any)["downstream"].(map[string]any)
	if down["policer"] != "gold" || down["conform-packets"] != uint64(3) || down["violate-packets"] != uint64(4) || down["violate-octets"] != uint64(400) || down["exceed-octets"] != uint64(0) {
		t.Fatalf("downstream %v", down)
	}
	// A profile without a policer in that direction shows none even
	// when the report carries counters (a stale report after a change).
	obj = map[string]any{"counters": map[string]any{}}
	qosBlock(obj, serviceProfile{}, 0, c, "up1")
	if _, ok := obj["counters"].(map[string]any)["qos"]; ok {
		t.Fatal("a qos block for an unpoliced profile")
	}
}

// QOS-42, QOS-43 (ADR 0060 point 4; the subscribers tree): a shaped
// session's qos block carries the scheduler with the profile the
// service profile names, the rate the session is shaped to (the AAA
// layer's over the profile's) and the four classes by name in priority
// order from the contributor's last report; absent for an unshaped
// profile or a report without the block; a class the report does not
// name is left out.
func TestQosBlockCarriesTheScheduler(t *testing.T) {
	sp := serviceProfile{scheduler: "shaped", downstreamRate: 6000000}
	c := &acctClocks{last: map[string]*upv1.SessionCounters{"up1": {Ipv4TxBytes: 1}}}
	obj := map[string]any{"counters": map[string]any{}}
	qosBlock(obj, sp, 0, c, "up1")
	if _, ok := obj["counters"].(map[string]any)["qos"]; ok {
		t.Fatal("a qos block from a report without the scheduler")
	}
	c.last["up1"].DownstreamScheduler = &upv1.SchedulerCounters{Classes: []*upv1.ClassCounters{
		{Class: upv1.ClassCounters_CLASS_VOICE, EnqueuedPackets: 5, EnqueuedBytes: 500, DequeuedPackets: 5, DequeuedBytes: 500},
		{Class: upv1.ClassCounters_CLASS_BEST_EFFORT, EnqueuedPackets: 100, DequeuedPackets: 60, OverflowPackets: 30, OverflowBytes: 30000, CodelPackets: 10, CodelBytes: 10000},
		{Class: upv1.ClassCounters_CLASS_UNSPECIFIED, EnqueuedPackets: 1},
	}}
	qosBlock(obj, sp, 0, c, "up1")
	sched := obj["counters"].(map[string]any)["qos"].(map[string]any)["scheduler"].(map[string]any)
	if sched["profile"] != "shaped" || sched["rate"] != uint64(6000000) {
		t.Fatalf("scheduler %v", sched)
	}
	classes := sched["classes"].(map[string]any)["class"].([]any)
	if len(classes) != 2 {
		t.Fatalf("classes %v", classes)
	}
	voice, be := classes[0].(map[string]any), classes[1].(map[string]any)
	vs, bs := voice["state"].(map[string]any), be["state"].(map[string]any)
	if voice["name"] != "VOICE" || vs["name"] != "VOICE" || vs["dequeued-octets"] != uint64(500) || vs["overflow-packets"] != uint64(0) {
		t.Fatalf("voice %v", voice)
	}
	if be["name"] != "BEST_EFFORT" || bs["overflow-octets"] != uint64(30000) || bs["codel-packets"] != uint64(10) || bs["dequeued-packets"] != uint64(60) {
		t.Fatalf("best effort %v", be)
	}
	// The AAA layer's rate is the one the session is shaped to.
	qosBlock(obj, sp, 3000000, c, "up1")
	if rate := obj["counters"].(map[string]any)["qos"].(map[string]any)["scheduler"].(map[string]any)["rate"]; rate != uint64(3000000) {
		t.Fatalf("rate under the layer %v", rate)
	}
	// An unshaped profile shows none even when the report carries the
	// block (a stale report after a profile change).
	obj = map[string]any{"counters": map[string]any{}}
	qosBlock(obj, serviceProfile{}, 0, c, "up1")
	if _, ok := obj["counters"].(map[string]any)["qos"]; ok {
		t.Fatal("a qos block for an unshaped profile")
	}
}

// ADR 0060 point 5 (the hierarchy gate): a shaped session whose
// circuit's port carries a tree on a member is refused when that
// member lacks qos_hierarchy, counted; a shaped session on a port
// without a tree needs no hierarchy; with the bit the session is
// admitted under the tree.
func TestShapedSessionUnderATreeIsGatedOnTheHierarchyBit(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	commit(t, r.ds, schedulerDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {QosPolicer: true, QosScheduler: true}}
	r.auth.res = AuthResult{ServiceProfile: "home"}
	r.bound(t, 0x42, "shaped-alice", AuthResult{ServiceProfile: "home"})
	commit(t, r.ds, `{"user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"},
	  "qos": {"config": {"rate": 8000000, "burst": 16000}, "svlan-groups": {"svlan-group": [{"config": {"name": "olt", "svids": ["100"], "rate": 6000000, "burst": 16000}}]}}}]}}]}}`)
	f := r.frame("ac-1")
	if _, err := f.Admit("ac-1/02:00:00:00:00:43", "02:00:00:00:00:43", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "port access0 carries a tree and user plane up1 does not advertise qos_hierarchy") {
		t.Fatalf("admitted under a tree on a member without the bit: %v", err)
	}
	if n := r.p.counted()["qos-hierarchy-refused"]; n != 1 {
		t.Fatalf("counted %d", n)
	}
	r.store.caps["up1"] = &upv1.Capabilities{QosPolicer: true, QosScheduler: true, QosHierarchy: true}
	r.bound(t, 0x44, "shaped-bob", AuthResult{ServiceProfile: "home"})
}
