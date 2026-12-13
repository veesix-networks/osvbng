// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

func circuitOn(id, port string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: id, Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{Parent: &upv1.Handover_Port{Port: port}}},
	}}}
}

func srgOn(id string, ports ...string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: id, LogicalPorts: ports}}}
}

func sessionOn(id, ac string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: ac}}}
}

// tunnelGroupOn is a tunnel group's circuit: the l2tp transport, no
// parent, so no Srg lists it and a session on it is in the group it
// names (ADR 0073 point 2).
func tunnelGroupOn(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: id, Transport: &upv1.AttachmentCircuit_L2Tp{L2Tp: &upv1.L2TpTransport{LocalAddress: "192.0.2.1"}},
	}}}
}

// lnsSessionOn is an L2tpSession on its tunnel group's circuit, in the
// group it names.
func lnsSessionOn(id, ac, group string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: id, AcId: ac, SrgId: group}}}
}

// memberLossServer places, on up-1: ac-g in the group g that up-2 also
// holds (resilient), ac-solo in the group solo nobody else holds (one
// member), ac-bare in no group; on up-2: ac-g and ac-other in no group.
// The shared sessions sit on each, and up-1 has a placed session on
// ac-g and one on ac-bare. The legacy VLAN form names its parent too.
// Two tunnel groups' circuits are placed as the access component places
// them, on every member of their group: ac-lns on both members of g,
// ac-lns-solo on up-1, the one member of solo. Each has an LNS session
// in its group, and ac-lns one that names no group.
func memberLossServer(t *testing.T) (*Server, events) {
	t.Helper()
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	legacy := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
		Id: "ac-solo", Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access1", OuterVlan: 7}},
	}}}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{circuitOn("ac-g", "access0"), legacy, circuitOn("ac-bare", "access2"),
		srgOn("g", "access0"), srgOn("solo", "access1"), sessionOn("p-g", "ac-g"), sessionOn("p-bare", "ac-bare"),
		tunnelGroupOn("ac-lns"), tunnelGroupOn("ac-lns-solo")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-2", []*upv1.Entity{circuitOn("ac-g", "access0"), circuitOn("ac-other", "access3"),
		srgOn("g", "access0"), tunnelGroupOn("ac-lns")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply([]*upv1.Entity{sessionOn("s-g", "ac-g"), sessionOn("s-solo", "ac-solo"),
		sessionOn("s-bare", "ac-bare"), sessionOn("s-other", "ac-other"), sessionOn("s-unknown", "ac-nowhere"),
		lnsSessionOn("l2tp-g", "ac-lns", "g"), lnsSessionOn("l2tp-solo", "ac-lns-solo", "solo"), lnsSessionOn("l2tp-nogroup", "ac-lns", ""),
		// Names no circuit and no group: goes with any UP's loss, as
		// before groups.
		{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "tun-bare"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 16)
	t.Cleanup(b.Close)
	// One channel per topic: the local bus orders a topic, not topics.
	got := events{}
	for _, topic := range []string{bus.TopicSessionsDropped, bus.TopicUpLost} {
		ch := make(chan bus.Event, 16)
		got[topic] = ch
		b.Subscribe(topic, func(ev bus.Event) { ch <- ev })
	}
	s.Bus = b
	return s, got
}

type events map[string]chan bus.Event

func sessionIDs(es []*upv1.Entity) []string {
	var out []string
	for _, e := range es {
		if e.GetIpoeSession() != nil {
			out = append(out, e.GetIpoeSession().GetId())
		}
	}
	slices.Sort(out)
	return out
}

// next returns the next event of the topic.
func next(t *testing.T, got events, topic string) bus.Event {
	t.Helper()
	select {
	case ev := <-got[topic]:
		return ev
	// The wait only bounds a missing event. A drop is a journaled write
	// behind WatchFaults' one-second tick, and on a box at load 28 on
	// 24 cores it came after 5 s.
	case <-time.After(30 * time.Second):
		t.Fatalf("no %s event", topic)
	}
	return bus.Event{}
}

func contextWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func quiet(t *testing.T, got events, d time.Duration) {
	t.Helper()
	select {
	case ev := <-got[bus.TopicSessionsDropped]:
		t.Fatalf("unexpected %s %v", ev.Topic, ev.Msg)
	case ev := <-got[bus.TopicUpLost]:
		t.Fatalf("unexpected %s %v", ev.Topic, ev.Msg)
	case <-time.After(d):
	}
}

// checkSplit is the R-174 outcome for up-1 (RSV-3, RSV-4): its
// sessions in no group or a group of one go, through SessionsDropped
// so the pipeline's routine sends the Stop; the group of two keeps
// its sessions on both members; another UP's circuit and a circuit
// placed nowhere are untouched. An LNS session follows the same rule
// by the group it names (ADR 0046 point 1): the one in the group of
// two stays, the one in the group of one goes, and one on the tunnel
// group's circuit that names no group is in none and goes.
func checkSplit(t *testing.T, s *Server, got events, reason string, lost eventsv1.UpLost_Reason) {
	t.Helper()
	// The event follows the journaled deletion.
	dropped := next(t, got, bus.TopicSessionsDropped).Msg.(*eventsv1.SessionsDropped)
	if ids := sessionIDs(s.PlacedEntities("")); !slices.Equal(ids, []string{"s-g", "s-other", "s-unknown"}) {
		t.Fatalf("shared sessions left %v", ids)
	}
	if ids := sessionIDs(s.PlacedEntities("up-1")); !slices.Equal(ids, []string{"p-g"}) {
		t.Fatalf("placed sessions left %v", ids)
	}
	ids := dropped.GetEntityIds()
	slices.Sort(ids)
	if dropped.GetLogicalUp() != "up-1" || dropped.GetReason() != reason || !slices.Equal(ids, []string{"l2tp-nogroup", "l2tp-solo", "p-bare", "s-bare", "s-solo", "tun-bare"}) {
		t.Fatalf("dropped %+v", dropped)
	}
	// The pipeline's restore reads the shared state the same way.
	if !s.HasEntity("ipoe_session", "s-g") || s.HasEntity("ipoe_session", "s-solo") ||
		!s.HasEntity("l2tp_session", "l2tp-g") || s.HasEntity("l2tp_session", "l2tp-solo") || s.HasEntity("l2tp_session", "l2tp-nogroup") {
		t.Fatal("HasEntity after the split")
	}
	// RSV-5: the access component moves the groups up-1 was active for.
	ev := next(t, got, bus.TopicUpLost)
	if ul := ev.Msg.(*eventsv1.UpLost); ev.Key != "up-1" || ul.GetLogicalUp() != "up-1" || ul.GetReason() != lost {
		t.Fatalf("up lost %+v", ul)
	}
}

func TestUpStateLossDropsOnlyNonResilientSessions(t *testing.T) {
	s, got := memberLossServer(t)
	if s.noteUpStateEpoch("up-1", 1) {
		t.Fatal("first epoch dropped sessions")
	}
	if s.noteUpStateEpoch("up-1", 1) {
		t.Fatal("the same epoch dropped sessions")
	}
	quiet(t, got, 50*time.Millisecond)
	if !s.noteUpStateEpoch("up-1", 2) {
		t.Fatal("a new epoch dropped nothing")
	}
	checkSplit(t, s, got, "up state lost", eventsv1.UpLost_REASON_STATE)
}

func TestFaultWindowDropsOnlyNonResilientSessions(t *testing.T) {
	s, got := memberLossServer(t)
	s.UpFaultWindow = time.Minute
	s.mu.Lock()
	s.lastSeen["up-1"] = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	ctx, cancel := contextWithCancel()
	defer cancel()
	go s.WatchFaults(ctx)
	checkSplit(t, s, got, "up connectivity fault", eventsv1.UpLost_REASON_FAULT)
}

// TestUpLostOnStateLossAndFault: both R-174 events say UpLost even
// when there is nothing to drop, since the switchover is owed anyway
// (RSV-5, SRG-18).
func TestUpLostOnStateLossAndFault(t *testing.T) {
	s, got := memberLossServer(t)
	s.noteUpStateEpoch("up-2", 1)
	if !s.noteUpStateEpoch("up-2", 2) {
		t.Fatal("new epoch not reported")
	}
	// On up-2 the shared session on ac-other is in no group, so it goes
	// with the tunnel that names neither a circuit nor a group and the
	// LNS session that names no group; the group's sessions stay, the
	// LNS one among them, and so does the LNS session of the tunnel
	// group up-2 is no member of, whose circuit it does not hold.
	d := next(t, got, bus.TopicSessionsDropped).Msg.(*eventsv1.SessionsDropped)
	ids := d.GetEntityIds()
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"l2tp-nogroup", "s-other", "tun-bare"}) {
		t.Fatalf("dropped %v", ids)
	}
	if !s.HasEntity("l2tp_session", "l2tp-g") || !s.HasEntity("l2tp_session", "l2tp-solo") {
		t.Fatal("an lns session of a group with another member, or of another up's tunnel group, was dropped")
	}
	if ul := next(t, got, bus.TopicUpLost).Msg.(*eventsv1.UpLost); ul.GetReason() != eventsv1.UpLost_REASON_STATE {
		t.Fatalf("reason %v", ul.GetReason())
	}
	s.UpFaultWindow = time.Minute
	s.mu.Lock()
	s.lastSeen["up-2"] = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	ctx, cancel := contextWithCancel()
	defer cancel()
	go s.WatchFaults(ctx)
	if ul := next(t, got, bus.TopicUpLost).Msg.(*eventsv1.UpLost); ul.GetLogicalUp() != "up-2" || ul.GetReason() != eventsv1.UpLost_REASON_FAULT {
		t.Fatalf("fault %+v", ul)
	}
}

func lostOnly(t *testing.T, s *Server) chan *eventsv1.UpLost {
	t.Helper()
	b := bus.NewLocal(slog.Default(), 16)
	t.Cleanup(b.Close)
	got := make(chan *eventsv1.UpLost, 16)
	b.Subscribe(bus.TopicUpLost, func(ev bus.Event) { got <- ev.Msg.(*eventsv1.UpLost) })
	s.Bus = b
	return got
}

// RSV-6, ADR 0010: a UP that goes silent after its sync is declared
// down after the misses and is a lost member at once; a UP still in
// its sync is not held to the heartbeat.
func TestMissedHeartbeatsEndTheAssociation(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	s.HeartbeatInterval = 10 * time.Millisecond
	s.HeartbeatMisses = 3
	got := lostOnly(t, s)

	syncing, cancelSyncing := script(t, 0, nil, hello("up-1", 1))
	done := make(chan error, 1)
	go func() { done <- s.Associate(syncing) }()
	time.Sleep(150 * time.Millisecond)
	if !s.Associated("up-1") {
		t.Fatal("a UP in its sync was declared down")
	}
	cancelSyncing()
	<-done
	// The cancelled stream is a stream end, lost after the hold.
	if ul := <-got; ul.GetReason() != eventsv1.UpLost_REASON_ASSOCIATION {
		t.Fatalf("reason %v", ul.GetReason())
	}

	// A heartbeat that finds the agent gone ends the association
	// (Welcome, SyncBegin and SyncEnd are the first three sends).
	failing, cancelFailing := script(t, 4, nil, hello("up-1", 1))
	if err := s.Associate(failing); !errors.Is(err, errAgentGone) {
		t.Fatalf("heartbeat send failing: %v", err)
	}
	cancelFailing()
	<-got

	s.HeartbeatMisses = 30 // the hold is long; only the heartbeat's own loss is quick
	silent, cancelSilent := script(t, 0, nil, hello("up-1", 1), &upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{}})
	defer cancelSilent()
	start := time.Now()
	err = s.Associate(silent)
	if err == nil || !strings.Contains(err.Error(), "declared down") {
		t.Fatalf("silent UP: %v", err)
	}
	select {
	case ul := <-got:
		if ul.GetLogicalUp() != "up-1" || ul.GetReason() != eventsv1.UpLost_REASON_ASSOCIATION {
			t.Fatalf("lost %+v", ul)
		}
		// The wait is wall clock from before the Welcome and the sync,
		// a 300 ms declaration on an idle box and 2 to 5 s on a starved
		// runner (the gate of vbng #624). What the bound catches is a
		// UP never declared down, which no fair scheduler takes 10 s
		// to show.
		if waited := time.Since(start); waited > 10*time.Second {
			t.Fatalf("declared after %s", waited)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no up lost at the declaration")
	}
}

// The CP stalling on its own lock while a UP's message waits to be
// handled (a disk stall under s.mu, tests/14 on a loaded box) is not
// the UP's silence: the association survives a stall many times the
// declaration time.
func TestCpStallIsNotUpSilence(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	s.HeartbeatInterval = 10 * time.Millisecond
	s.HeartbeatMisses = 10
	got := lostOnly(t, s)
	st, cancel := script(t, 0, nil, hello("up-1", 1), &upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{}})
	done := make(chan error, 1)
	go func() { done <- s.Associate(st) }()
	deadline := time.Now().Add(5 * time.Second)
	for !s.Associated("up-1") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // the SyncAck is read
	s.mu.Lock()
	st.msgs <- &upv1.UpMessage{Kind: &upv1.UpMessage_StatusReport{StatusReport: &upv1.StatusReport{}}}
	time.Sleep(300 * time.Millisecond)
	s.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	if !s.Associated("up-1") {
		t.Fatal("a CP-side stall declared the UP down")
	}
	cancel()
	<-done
	<-got // the cancelled stream is a loss after the hold, as any end
}

// RSV-6 and the ADR 0046 amendment: a stream that ends without missed
// heartbeats (an agent restart, the audit resync) is a lost member
// only when the UP is not back within the declaration time; a
// superseded stream is no loss at all.
func TestStreamEndIsLossOnlyWhenNotBack(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	s.HeartbeatInterval = 50 * time.Millisecond
	s.HeartbeatMisses = 4
	got := lostOnly(t, s)

	ended, cancelEnded := script(t, 0, errAgentGone, hello("up-1", 1))
	if err := s.Associate(ended); !errors.Is(err, errAgentGone) {
		t.Fatalf("ended: %v", err)
	}
	cancelEnded()
	back, cancelBack := script(t, 0, nil, hello("up-1", 1))
	done := make(chan error, 1)
	go func() { done <- s.Associate(back) }()
	select {
	case ul := <-got:
		t.Fatalf("a UP back within the hold was lost: %+v", ul)
	case <-time.After(400 * time.Millisecond):
	}
	// A takeover by a newer stream ends the old one: not a loss.
	newer, cancelNewer := script(t, 0, nil, hello("up-1", 1))
	doneNewer := make(chan error, 1)
	go func() { doneNewer <- s.Associate(newer) }()
	<-done
	cancelBack()
	select {
	case ul := <-got:
		t.Fatalf("a superseded stream was lost: %+v", ul)
	case <-time.After(400 * time.Millisecond):
	}
	cancelNewer()
	<-doneNewer
	select {
	case ul := <-got:
		if ul.GetLogicalUp() != "up-1" || ul.GetReason() != eventsv1.UpLost_REASON_ASSOCIATION {
			t.Fatalf("lost %+v", ul)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a UP gone past the hold was not lost")
	}

	// No heartbeat configured: every stream end is a loss at once.
	s.HeartbeatInterval = 0
	gone, cancelGone := script(t, 0, errAgentGone, hello("up-1", 1))
	defer cancelGone()
	_ = s.Associate(gone)
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("no loss without a heartbeat")
	}
}

// A shard-wide session reaches the UPs that hold its circuit, in the
// full sync and the audit's desired state alike, and a new one is sent
// to those UPs only: up-1 never holds ac-other, so a session on it
// would wait on up-1's retry forever and fail every audit there (found
// by the ungrouped subscriber of tests/20). A session on a circuit
// nobody holds reaches no UP; its deletion still reaches every UP.
func TestASessionReachesOnlyTheUPsHoldingItsCircuit(t *testing.T) {
	s, _ := memberLossServer(t)
	s.mu.Lock()
	// A UP that is not associated advertised nothing and is handed no
	// shard-wide session (SGA-6); what was placed on it stays its own.
	if ids := sessionIDs(s.entitiesForLocked("up-1")); !slices.Equal(ids, []string{"p-bare", "p-g"}) {
		t.Fatalf("sessions desired on a UP that is not associated: %v", ids)
	}
	q1, q2 := newApplyQueue(), newApplyQueue()
	s.assoc["up-1"] = &association{q: q1, audits: make(chan struct{}, 1), capabilities: advertising()}
	s.assoc["up-2"] = &association{q: q2, audits: make(chan struct{}, 1), capabilities: advertising()}
	up1 := sessionIDs(s.entitiesForLocked("up-1"))
	up2 := sessionIDs(s.entitiesForLocked("up-2"))
	s.mu.Unlock()
	if !slices.Equal(up1, []string{"p-bare", "p-g", "s-bare", "s-g", "s-solo"}) {
		t.Fatalf("up-1 desired sessions %v", up1)
	}
	if !slices.Equal(up2, []string{"s-g", "s-other"}) {
		t.Fatalf("up-2 desired sessions %v", up2)
	}
	if _, err := s.Apply([]*upv1.Entity{sessionOn("s-other-2", "ac-other")}, nil); err != nil {
		t.Fatal(err)
	}
	if len(q1.pending) != 0 || len(q2.pending) != 1 {
		t.Fatalf("a session on up-2's circuit queued %d on up-1, %d on up-2", len(q1.pending), len(q2.pending))
	}
	if _, err := s.Apply(nil, []*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "s-other-2"}}); err != nil {
		t.Fatal(err)
	}
	if len(q1.pending) != 1 || len(q2.pending) != 2 {
		t.Fatalf("the deletion queued %d on up-1, %d on up-2", len(q1.pending), len(q2.pending))
	}
}

// R-174 at the association (ADR 0026): a UP that returns after a
// silence longer than the fault window, before the watcher's tick
// could judge it, has its sessions dropped before its full sync, which
// then carries none of them; a UP back within its window keeps every
// session and is judged by nobody (tests/02 "CP Fault Window", flaky
// on the tick alone once the agent's dial waited for the connection).
func TestASilentUpIsJudgedAtItsAssociation(t *testing.T) {
	s, got := memberLossServer(t)
	s.UpFaultWindow = time.Minute
	s.mu.Lock()
	s.lastSeen["up-1"] = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	_, synced := associateWith(t, s, "up-1", advertising())
	checkSplit(t, s, got, "up connectivity fault", eventsv1.UpLost_REASON_FAULT)
	// What up-1's sync carries is what is placed on its circuits.
	if ids := sessionIDs(synced); !slices.Equal(ids, []string{"p-g", "s-g"}) {
		t.Fatalf("the full sync carried %v", ids)
	}
	s.mu.Lock()
	_, silent := s.lastSeen["up-1"]
	s.mu.Unlock()
	if silent {
		t.Fatal("the judged UP is still counted as silent")
	}

	within, got := memberLossServer(t)
	within.UpFaultWindow = time.Hour
	within.mu.Lock()
	within.lastSeen["up-1"] = time.Now().Add(-time.Minute)
	within.mu.Unlock()
	_, synced = associateWith(t, within, "up-1", advertising())
	quiet(t, got, 100*time.Millisecond)
	if ids := sessionIDs(synced); !slices.Equal(ids, []string{"p-bare", "p-g", "s-bare", "s-g", "s-solo"}) {
		t.Fatalf("the full sync within the window carried %v", ids)
	}
}

// ADR 0046 amendment of 2026-12-13: a CP that starts on a journal (a
// restart, or the takeover of a shipped one) declares for itself the
// loss of a UP the journal last saw that does not associate within
// the start hold, since an association it never held never ends
// (tests/60-acceptance ACC-11: the active member died with the box of
// the CP that led). A UP back within the hold is not lost, and a CP
// with no UP in its journal declares nothing.
func TestUpAbsentAfterAStartIsLost(t *testing.T) {
	j := newJournal(t)
	first, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	for _, up := range []string{"up-1", "up-2"} {
		ended, cancel := script(t, 0, errAgentGone, hello(up, 1))
		if err := first.Associate(ended); !errors.Is(err, errAgentGone) {
			t.Fatalf("%s: %v", up, err)
		}
		cancel()
	}

	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	s.StartReconnect = 100 * time.Millisecond
	s.HeartbeatInterval = 50 * time.Millisecond
	s.HeartbeatMisses = 2
	got := lostOnly(t, s)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go s.WatchFaults(ctx)
	back, cancelBack := script(t, 0, nil, hello("up-2", 1))
	defer cancelBack()
	go s.Associate(back)
	select {
	case ul := <-got:
		if ul.GetLogicalUp() != "up-1" || ul.GetReason() != eventsv1.UpLost_REASON_ASSOCIATION {
			t.Fatalf("lost %+v", ul)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a UP that never associated after the start was not lost")
	}
	select {
	case ul := <-got:
		t.Fatalf("a second loss: %+v", ul)
	case <-time.After(400 * time.Millisecond):
	}

	fresh, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	fresh.StartReconnect, fresh.HeartbeatInterval = time.Millisecond, time.Millisecond
	none := lostOnly(t, fresh)
	go fresh.WatchFaults(ctx)
	select {
	case ul := <-none:
		t.Fatalf("a CP with no UP in its journal lost %+v", ul)
	case <-time.After(200 * time.Millisecond):
	}
}
