// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func routingInstance(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_RoutingInstance{RoutingInstance: &upv1.RoutingInstance{
		Id: id, Bgp: &upv1.Bgp{Asn: 65000}}}}
}

func groupEntity(id string, prefixes ...string) *upv1.Entity {
	s := &upv1.Srg{Id: id, VirtualMac: "02:00:5e:00:01:01", LogicalPorts: []string{"access0"},
		RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE}
	for _, p := range prefixes {
		s.Prefixes = append(s.Prefixes, &upv1.SrgPrefix{Prefix: p, ActivePolicy: "pref-high"})
	}
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: s}}
}

func applyMsg(g uint64, upserts []*upv1.Entity, dels ...*upv1.Deletion) *upv1.CpMessage {
	return &upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(g), Upserts: upserts, Deletions: dels}}}
}

func welcome() *upv1.CpMessage {
	return &upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{AssociationEpoch: 1}}}
}

func statuses(st *scriptedStream) map[string]*upv1.EntityStatus {
	out := map[string]*upv1.EntityStatus{}
	for _, m := range st.sent {
		if s := m.GetEntityStatus(); s != nil {
			out[s.GetEntityId()] = s
		}
	}
	return out
}

func routedAgent(t *testing.T) (*Agent, *Mock, *MockRouting) {
	t.Helper()
	dp := NewMock()
	r := NewMockRouting()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.SetRouting(r)
	a.RetryInterval = time.Hour
	return a, dp, r
}

// ADR 0038 points 3 and 6: routing entities reach the stack, the group's
// prefixes follow the Srg the dataplane took, the state the dataplane
// holds the group in reaches the stack, and the batch is one commit.
// Nothing is committed before the first dataplane epoch (point 10: an
// agent restart leaves FRR untouched until the groups are known).
func TestRoutingEntitiesCommitOncePerBatch(t *testing.T) {
	a, dp, r := routedAgent(t)
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	st, _ := runScript(t, a, 0, []*upv1.CpMessage{welcome(),
		applyMsg(1, []*upv1.Entity{routingInstance("default"), groupEntity("srg-1", "10.1.1.0/24")})})
	if r.Commits() != 0 {
		t.Fatal("committed before the first dataplane epoch")
	}
	if s := statuses(st)["default"]; s.GetResult() != upv1.ApplyResult_APPLY_RESULT_OK {
		t.Fatalf("routing entity status %v", s)
	}
	a.OnDataplaneEpoch("dp-1")
	if r.Commits() != 1 || !r.Has("routing_instance", "default") {
		t.Fatalf("the epoch restore: commits=%d", r.Commits())
	}
	prefixes, active, known := r.Group("srg-1")
	if !known || !active || len(prefixes) != 1 || prefixes[0].GetPrefix() != "10.1.1.0/24" {
		t.Fatalf("group %v %v %v", prefixes, active, known)
	}

	// After the epoch, a batch is committed with its status held for it.
	st, _ = runScript(t, a, 0, []*upv1.CpMessage{welcome(), applyMsg(2, []*upv1.Entity{routingInstance("internet")})})
	if r.Commits() != 2 || statuses(st)["internet"].GetResult() != upv1.ApplyResult_APPLY_RESULT_OK {
		t.Fatalf("commits=%d status=%v", r.Commits(), statuses(st)["internet"])
	}
	if !strings.Contains(a.digestTypes(), "routing_instance") {
		t.Fatal("the routing entity is not mirrored")
	}

	// The group goes backup in the dataplane: the stack hears it and
	// commits; the group is deleted: the stack drops it.
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}})
	a.GroupsChanged()
	if _, active, _ := r.Group("srg-1"); active || r.Commits() != 3 {
		t.Fatal("the flip did not reach the stack")
	}
	runScript(t, a, 0, []*upv1.CpMessage{welcome(), applyMsg(3, nil,
		&upv1.Deletion{EntityType: "srg", EntityId: "srg-1"},
		&upv1.Deletion{EntityType: "routing_instance", EntityId: "internet"})})
	if _, _, known := r.Group("srg-1"); known || r.Has("routing_instance", "internet") {
		t.Fatal("deletions did not reach the stack")
	}
}

// The commit gate opens after the restore, not before: a commit asked
// for while the restore runs (a full sync arriving then) is held, and
// the restore's own commit renders with every group in place.
func TestRoutingGateOpensAfterTheRestore(t *testing.T) {
	a, dp, r := routedAgent(t)
	if err := a.mirror.Put("srg", "srg-1", groupEntity("srg-1", "10.1.1.0/24"), 1, 1); err != nil {
		t.Fatal(err)
	}
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	gate := &gatedDataplane{Mock: dp, during: func() {
		if err := a.commitRouting(); err != nil {
			t.Error(err)
		}
	}}
	a.dp = gate
	a.OnDataplaneEpoch("dp-1")
	if r.Commits() != 1 || !gate.ran {
		t.Fatalf("commits=%d", r.Commits())
	}
	if prefixes, active, known := r.Group("srg-1"); !known || !active || len(prefixes) != 1 {
		t.Fatal("the restore's commit did not have the group")
	}
}

// gatedDataplane runs a hook inside the restore's first apply.
type gatedDataplane struct {
	*Mock
	during func()
	ran    bool
}

func (g *gatedDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if !g.ran {
		g.ran = true
		g.during()
	}
	return g.Mock.ApplyEntity(typeName, id, e)
}

// digestTypes lists the mirrored types, for the test above.
func (a *Agent) digestTypes() string {
	recs, _, _ := a.mirror.List()
	var types []string
	for _, r := range recs {
		types = append(types, r.Type)
	}
	return strings.Join(types, ",")
}

// A commit FRR refuses leaves the batch's routing entities in error and
// pending, never acknowledged; the retry tick commits again and
// acknowledges them once the stack takes it.
func TestRoutingCommitFailureIsRetried(t *testing.T) {
	a, _, r := routedAgent(t)
	a.OnDataplaneEpoch("dp-1")
	r.FailCommits(errors.New("frr-reload refused"))
	st, _ := runScript(t, a, 0, []*upv1.CpMessage{welcome(), applyMsg(1, []*upv1.Entity{routingInstance("default")})})
	if s := statuses(st)["default"]; s.GetResult() != upv1.ApplyResult_APPLY_RESULT_ERROR || !strings.Contains(s.GetDetail(), "refused") {
		t.Fatalf("status %v", s)
	}
	retry := &scriptedStream{ctx: context.Background()}
	a.retryPending(retry)
	if len(statuses(retry)) != 0 {
		t.Fatal("a still-failing commit acknowledged")
	}
	r.FailCommits(nil)
	a.retryPending(retry)
	if statuses(retry)["default"].GetResult() != upv1.ApplyResult_APPLY_RESULT_OK {
		t.Fatalf("retry %v", statuses(retry))
	}
	// Nothing pending and nothing dirty: the tick costs nothing.
	n := r.Commits()
	a.retryPending(retry)
	if r.Commits() != n {
		t.Fatal("an idle tick committed")
	}
}

// A UP without a routing stack refuses routing entities by name (the CP
// placed what the Hello did not advertise) and answers a show with the
// same reason.
func TestNoRoutingStack(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	a.OnDataplaneEpoch("dp-1")
	st, _ := runScript(t, a, 0, []*upv1.CpMessage{welcome(),
		applyMsg(1, []*upv1.Entity{routingInstance("default"), groupEntity("srg-1")}),
		applyMsg(2, nil, &upv1.Deletion{EntityType: "routing_instance", EntityId: "default"}),
	})
	if s := statuses(st)["default"]; !strings.Contains(s.GetDetail(), ErrNoRoutingStack.Error()) {
		t.Fatalf("status %v", s)
	}
	if statuses(st)["srg-1"].GetResult() != upv1.ApplyResult_APPLY_RESULT_OK {
		t.Fatal("a group without a stack was refused")
	}
	if a.capabilities().GetRoutingProtocols() != nil || a.instanceStatuses() != nil {
		t.Fatal("a UP without a stack advertised routing")
	}
	// Asked off the stream so the reply waits in the queue for the test.
	a.answerShow(&upv1.RoutingShowQuery{Id: "q1", Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY})
	waitFor(t, "the show reply", func() bool { return len(a.shows) == 1 })
	if reply := <-a.shows; reply.GetId() != "q1" || reply.GetError() != ErrNoRoutingStack.Error() {
		t.Fatalf("reply %v", reply)
	}
}

// RT-14 and RT-13 reach the CP on the StatusReport: a group with a
// prefix the stack could not place is CONDITION_ERROR with the 6.9.22
// reason, the instance connectivity rides beside it, and the Hello
// lists the stack's protocols.
func TestStatusCarriesRoutingConditions(t *testing.T) {
	a, dp, r := routedAgent(t)
	dp.SetSrgStatuses([]*upv1.SrgStatus{
		{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, Condition: upv1.SrgStatus_CONDITION_UP},
		{SrgId: "srg-2", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_ERROR, Detail: "vmac"},
		{SrgId: "srg-3", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_UP},
	})
	r.SetGroupError("srg-1", "prefix 10.1.1.0/24: no bgp process (TR-459 6.9.22 0x9)")
	r.SetGroupError("srg-2", "prefix x (TR-459 6.9.22 0x8)")
	r.SetGroupError("srg-x", "cleared")
	r.SetGroupError("srg-x", "")
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "", Healthy: true}})
	r.SetProtocols([]upv1.RoutingProtocol{upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP})
	st, _ := runScript(t, a, 0, []*upv1.CpMessage{welcome()})
	var report *upv1.StatusReport
	for _, m := range st.sent {
		if s := m.GetStatusReport(); s != nil {
			report = s
		}
	}
	srgs := report.GetSrgs()
	if srgs[0].GetCondition() != upv1.SrgStatus_CONDITION_ERROR || !strings.Contains(srgs[0].GetDetail(), "0x9") {
		t.Fatalf("srg-1 %v", srgs[0])
	}
	if srgs[1].GetDetail() != "vmac; prefix x (TR-459 6.9.22 0x8)" || srgs[2].GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("srgs %v", srgs)
	}
	if len(report.GetNetworkInstances()) != 1 || !report.GetNetworkInstances()[0].GetHealthy() {
		t.Fatalf("instances %v", report.GetNetworkInstances())
	}
	if p := st.sent[0].GetHello().GetCapabilities().GetRoutingProtocols(); len(p) != 1 {
		t.Fatalf("hello protocols %v", p)
	}
	// A routing callback with the Hello still true asks for a report
	// and no re-association.
	if a.RoutingChanged() {
		t.Fatal("an unchanged stack asked for a re-association")
	}
	if len(a.statusReq) != 1 {
		t.Fatal("the stack's change did not ask for a report")
	}
	// A protocol lost since the Hello is no reason (watchfrr restarts
	// it; re-associating mid-restart broke graceful restart, tests/12);
	// one the Hello left out is (a Hello sent while its daemon
	// restarted).
	r.SetProtocols(nil)
	if a.RoutingChanged() {
		t.Fatal("a lost protocol asked for a re-association")
	}
	r.SetProtocols([]upv1.RoutingProtocol{upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF})
	if !a.RoutingChanged() {
		t.Fatal("a protocol the hello left out did not ask for a re-association")
	}
	// The dataplane's callback re-associates on any difference.
	r.SetProtocols(nil)
	if !a.OnDataplaneEpoch("dp-1") {
		t.Fatal("a changed protocol list did not ask for a re-association")
	}
}

// ADR 0038 point 8: the CP's show is answered by the stack off the
// stream loop and sent back with the query's id.
func TestRoutingShowAnswered(t *testing.T) {
	a, _, r := routedAgent(t)
	q := &upv1.RoutingShowQuery{Id: "q1", Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY}
	bad := &upv1.RoutingShowQuery{Id: "q2"}
	st := &scriptedStream{ctx: context.Background(), msgs: make(chan *upv1.CpMessage, 3)}
	st.msgs <- welcome()
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_RoutingShow{RoutingShow: q}}
	st.msgs <- &upv1.CpMessage{Kind: &upv1.CpMessage_RoutingShow{RoutingShow: bad}}
	ctx, cancel := context.WithCancel(context.Background())
	st.ctx = ctx
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	replies := map[string]*upv1.RoutingShowReply{}
	waitFor(t, "both replies", func() bool {
		replies = map[string]*upv1.RoutingShowReply{}
		for _, m := range st.sentCopy() {
			if r := m.GetRoutingShow(); r != nil {
				replies[r.GetId()] = r
			}
		}
		return len(replies) == 2
	})
	cancel()
	<-done
	if replies["q1"].GetJson() != "{}" || replies["q2"].GetError() == "" || len(r.Shown()) != 2 {
		t.Fatalf("replies %v", replies)
	}
	// A full queue drops the reply rather than block the stack's call.
	for i := 0; i < cap(a.shows); i++ {
		a.shows <- &upv1.RoutingShowReply{}
	}
	a.answerShow(q)
	time.Sleep(50 * time.Millisecond)
	if len(a.shows) != cap(a.shows) {
		t.Fatal("the queue grew")
	}
}

// OS-39 (ADR 0044 point 5): the srg, pppoe-sessions, pppoe-groups
// and errors kinds are the dataplane's, answered through the driver
// whether or not a routing stack is present and never handed to the
// stack; a driver's refusal is the reply's error.
func TestDataplaneShows(t *testing.T) {
	kinds := []upv1.RoutingShowQuery_Kind{upv1.RoutingShowQuery_KIND_SRG, upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS,
		upv1.RoutingShowQuery_KIND_PPPOE_GROUPS, upv1.RoutingShowQuery_KIND_ERRORS, upv1.RoutingShowQuery_KIND_PUNT}
	for _, k := range kinds {
		if !DataplaneShow(k) {
			t.Fatalf("%s is the dataplane's", k)
		}
	}
	for _, k := range []upv1.RoutingShowQuery_Kind{upv1.RoutingShowQuery_KIND_BGP_SUMMARY, upv1.RoutingShowQuery_KIND_UNSPECIFIED} {
		if DataplaneShow(k) {
			t.Fatalf("%s is not the dataplane's", k)
		}
	}
	// No stack: the dataplane kinds answer, a routing kind is refused.
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	for i, k := range kinds {
		a.answerShow(&upv1.RoutingShowQuery{Id: fmt.Sprint("q", i), Kind: k})
	}
	a.answerShow(&upv1.RoutingShowQuery{Id: "bgp", Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY})
	waitFor(t, "the replies", func() bool { return len(a.shows) == len(kinds)+1 })
	got := map[string]*upv1.RoutingShowReply{}
	for range len(kinds) + 1 {
		r := <-a.shows
		got[r.GetId()] = r
	}
	for i, k := range kinds {
		if r := got[fmt.Sprint("q", i)]; r.GetError() != "" || r.GetJson() != `{"mock": "`+k.String()+`"}` {
			t.Fatalf("%s: %v", k, r)
		}
	}
	if got["bgp"].GetError() != ErrNoRoutingStack.Error() {
		t.Fatalf("bgp: %v", got["bgp"])
	}
	if _, err := NewMock().Show(context.Background(), upv1.RoutingShowQuery_KIND_UNSPECIFIED); err == nil {
		t.Fatal("the mock answered an unspecified kind")
	}
	// With a stack the dataplane kinds still bypass it, and the
	// driver's refusal rides as the error.
	a, _, r := routedAgent(t)
	a.answerShow(&upv1.RoutingShowQuery{Id: "srg", Kind: upv1.RoutingShowQuery_KIND_SRG})
	a.answerShow(&upv1.RoutingShowQuery{Id: "none"})
	waitFor(t, "the replies", func() bool { return len(a.shows) == 2 })
	got = map[string]*upv1.RoutingShowReply{}
	for range 2 {
		rep := <-a.shows
		got[rep.GetId()] = rep
	}
	if got["srg"].GetJson() != `{"mock": "KIND_SRG"}` || got["none"].GetError() == "" {
		t.Fatalf("replies %v", got)
	}
	for _, q := range r.Shown() {
		if DataplaneShow(q.GetKind()) {
			t.Fatalf("the stack was asked %s", q.GetKind())
		}
	}
}

// The full-sync sweep deletes a routing entity the CP no longer
// asserts, through the stack.
func TestSweepRemovesRoutingEntities(t *testing.T) {
	a, _, r := routedAgent(t)
	a.OnDataplaneEpoch("dp-1")
	runScript(t, a, 0, []*upv1.CpMessage{welcome(), applyMsg(1, []*upv1.Entity{routingInstance("default")})})
	runScript(t, a, 0, []*upv1.CpMessage{welcome(),
		{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{Generation: gen(2)}}},
		{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{Generation: gen(2)}}}})
	if r.Has("routing_instance", "default") {
		t.Fatal("the sweep left the routing entity")
	}

	// Re-asserted inside the sync window, it survives the sweep.
	runScript(t, a, 0, []*upv1.CpMessage{welcome(),
		{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{Generation: gen(3)}}},
		applyMsg(3, []*upv1.Entity{routingInstance("default")}),
		{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{Generation: gen(3)}}}})
	if !r.Has("routing_instance", "default") {
		t.Fatal("a routing entity asserted in the sync was swept")
	}
}

// A show reply that finds the stream gone ends the association like
// every other send.
func TestRoutingShowReplySendFails(t *testing.T) {
	a, _, _ := routedAgent(t)
	a.shows <- &upv1.RoutingShowReply{Id: "q"}
	// Hello is send 1; the queued reply is send 2.
	if err := runOpen(t, a, 2); !errors.Is(err, errStreamGone) {
		t.Fatalf("serve ended with %v", err)
	}
}

// ADR 0066 point 1 (SWR-1, SWR-9, SWR-10, SWR-11; TR-459 6.9.18 value
// 2): a group the dataplane holds UP is reported NOT_READY with the
// reason while this member could not serve it if made active, in the
// order ERROR, DOWN, NOT_READY, UP. The causes are an instance of one
// of the group's prefixes not connected, the dataplane life's restore
// still running and the group's own entity pending; an instance the
// stack does not report holds nothing back.
func TestGroupIsNotReadyUntilItsInstancesConnectAndTheRestoreIsDone(t *testing.T) {
	a, dp, r := routedAgent(t)
	srg := func(id string, vrfs ...string) *upv1.Entity {
		s := &upv1.Srg{Id: id}
		for i, v := range vrfs {
			s.Prefixes = append(s.Prefixes, &upv1.SrgPrefix{Prefix: fmt.Sprintf("10.%d.0.0/16", i), VrfId: v})
		}
		return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: s}}
	}
	for id, e := range map[string]*upv1.Entity{
		"srg-1": srg("srg-1", "", "internet", "internet"),
		"srg-2": srg("srg-2", "statics"),
		"srg-3": srg("srg-3", "internet"),
	} {
		if err := a.applyEntity("srg", id, e); err != nil {
			t.Fatal(err)
		}
	}
	up := upv1.SrgStatus_CONDITION_UP
	dp.SetSrgStatuses([]*upv1.SrgStatus{
		{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: up},
		{SrgId: "srg-2", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: up},
		{SrgId: "srg-3", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_DOWN, Detail: "access0 link down"},
	})
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{
		{VrfId: "", Healthy: true},
		{VrfId: "internet", Healthy: false, Detail: "bgp has no neighbor Established"},
	})
	byID := func() map[string]*upv1.SrgStatus {
		out := map[string]*upv1.SrgStatus{}
		for _, s := range a.srgStatuses() {
			out[s.GetSrgId()] = s
		}
		return out
	}

	st := byID()
	if s := st["srg-1"]; s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY ||
		s.GetDetail() != "network instance internet is not connected: bgp has no neighbor Established" {
		t.Fatalf("srg-1 %v", s)
	}
	// SWR-10: the statics instance is not one the stack reports.
	if s := st["srg-2"]; s.GetCondition() != up || s.GetDetail() != "" {
		t.Fatalf("srg-2 %v", s)
	}
	// DOWN outranks NOT_READY and keeps its own reason.
	if s := st["srg-3"]; s.GetCondition() != upv1.SrgStatus_CONDITION_DOWN || s.GetDetail() != "access0 link down" {
		t.Fatalf("srg-3 %v", s)
	}
	// ERROR outranks both.
	r.SetGroupError("srg-1", "prefix x (TR-459 6.9.22 0x8)")
	if s := byID()["srg-1"]; s.GetCondition() != upv1.SrgStatus_CONDITION_ERROR {
		t.Fatalf("srg-1 with a prefix error %v", s)
	}
	r.SetGroupError("srg-1", "")

	// The instance connects: the group is UP again, from the
	// dataplane's own record, which the fold never rewrote.
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "", Healthy: true}, {VrfId: "internet", Healthy: true}})
	if s := byID()["srg-1"]; s.GetCondition() != up || s.GetDetail() != "" {
		t.Fatalf("srg-1 connected %v", s)
	}
	// ADR 0067 point 1 (SWR-14; TR-459 6.7.6 Table 49): an instance
	// that was connected in this dataplane life and is not any more is
	// a failure of the core, DOWN, with the default instance's name in
	// the reason; srg-3's instance is the same one and its port's DOWN
	// keeps its own reason.
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "", Healthy: false, Detail: "ospf has no neighbor in Full"}, {VrfId: "internet", Healthy: true}})
	if s := byID()["srg-1"]; s.GetCondition() != upv1.SrgStatus_CONDITION_DOWN ||
		s.GetDetail() != "the default network instance lost its connectivity: ospf has no neighbor in Full" {
		t.Fatalf("srg-1 with its default instance lost %v", s)
	}
	// A new dataplane life forgets what was connected: the member is
	// starting again, and the CP is told to wait, not that it failed.
	a.OnDataplaneEpoch("dp-2")
	if s := byID()["srg-1"]; s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY ||
		s.GetDetail() != "the default network instance is not connected: ospf has no neighbor in Full" {
		t.Fatalf("srg-1 after a new dataplane life %v", s)
	}
	// So does the instance's routing leaving the configuration: once
	// its last protocol is deleted the stack reports it no more, and
	// the same instance configured again has never connected. It is
	// forgotten at the deletion, with no report in between.
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "", Healthy: true}, {VrfId: "internet", Healthy: true}})
	if s := byID()["srg-1"]; s.GetCondition() != up {
		t.Fatalf("srg-1 connected again %v", s)
	}
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "internet", Healthy: true}})
	if err := a.deleteEntity("routing_instance", "default"); err != nil {
		t.Fatal(err)
	}
	r.SetInstanceStatuses([]*upv1.NetworkInstanceStatus{{VrfId: "", Healthy: false, Detail: "bgp has no neighbor Established"}, {VrfId: "internet", Healthy: true}})
	if s := byID()["srg-1"]; s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY ||
		s.GetDetail() != "the default network instance is not connected: bgp has no neighbor Established" {
		t.Fatalf("srg-1 with its default instance's routing configured again %v", s)
	}
	r.SetInstanceStatuses(nil)

	// The group's own entity pending.
	a.mu.Lock()
	a.pending[[2]string{"srg", "srg-2"}] = &pendingEntity{entity: srg("srg-2")}
	a.mu.Unlock()
	st = byID()
	if s := st["srg-2"]; s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY || !strings.Contains(s.GetDetail(), "not applied yet") {
		t.Fatalf("srg-2 pending %v", s)
	}
	if st["srg-1"].GetCondition() != up {
		t.Fatalf("another group's pending entity held srg-1: %v", st["srg-1"])
	}

	// A deleted group's instances are forgotten.
	if err := a.deleteEntity("srg", "srg-1"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	_, kept := a.groupVrfs["srg-1"]
	a.mu.Unlock()
	if kept {
		t.Fatal("a deleted group's instances kept")
	}
}

// SWR-11: every group is NOT_READY while a dataplane life's restore
// runs, and the report that says it is over is asked for when it ends.
func TestGroupIsNotReadyWhileTheRestoreRuns(t *testing.T) {
	a, dp, _ := routedAgent(t)
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_UP}})
	a.mu.Lock()
	a.restoring = true
	a.mu.Unlock()
	if s := a.srgStatuses()[0]; s.GetCondition() != upv1.SrgStatus_CONDITION_NOT_READY || !strings.Contains(s.GetDetail(), "restore from the mirror is not finished") {
		t.Fatalf("during the restore: %v", s)
	}
	select {
	case <-a.statusReq:
	default:
	}
	a.OnDataplaneEpoch("dp-1")
	if s := a.srgStatuses()[0]; s.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("after the restore: %v", s)
	}
	select {
	case <-a.statusReq:
	default:
		t.Fatal("no report asked for at the restore's end")
	}
}

// SWR-10: a UP with no routing stack never reports NOT_READY for an
// instance; its groups are UP as the dataplane holds them.
func TestGroupWithoutARoutingStackIsNeverHeldByAnInstance(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	e := &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", Prefixes: []*upv1.SrgPrefix{{Prefix: "10.0.0.0/16"}}}}}
	if err := a.applyEntity("srg", "srg-1", e); err != nil {
		t.Fatal(err)
	}
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, Condition: upv1.SrgStatus_CONDITION_UP}})
	if s := a.srgStatuses()[0]; s.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		t.Fatalf("%v", s)
	}
}
