// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

func sessionCount(dp *Mock) int {
	n := 0
	if dp.Has("ipoe_session", "sess-1") {
		n++
	}
	return n
}

// UPS-2 (TR-459 R-173, ADR 0026): a CP that lost its state comes back
// with a new state epoch; the UP deletes its session-class entities
// and keeps its configuration. A CP restart with its journal intact
// keeps the epoch and deletes nothing.
func TestCpStateLossDeletesSessionsKeepsConfig(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	dp := NewMock()
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- a.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first sync", func() bool { return dp.Count() == 3 })
	if m.CpStateEpoch() != h.server.StateEpoch() {
		t.Fatalf("cp state epoch not recorded: %d vs %d", m.CpStateEpoch(), h.server.StateEpoch())
	}
	cancel1()
	<-done1

	// A new harness is a CP with a new journal: a new state epoch and
	// no sessions. Its sync carries only what it holds (nothing), so
	// the sweep alone would also empty the UP; the epoch check is what
	// makes the deletion happen before the sync and be logged as R-173.
	h2 := newHarness(t)
	if h2.server.StateEpoch() == h.server.StateEpoch() {
		t.Fatal("two journals share a state epoch")
	}
	// vrf and circuit only, in two applies so the second CP's
	// generation differs from the first's: the wait below must not be
	// satisfied by the generation the agent still holds from life 1.
	if _, err := h2.server.Apply(testEntities()[:1], nil); err != nil {
		t.Fatal(err)
	}
	gen2, err := h2.server.Apply(testEntities()[1:2], nil)
	if err != nil {
		t.Fatal(err)
	}
	if gen2 == a.AppliedGeneration() {
		t.Fatalf("test needs a new generation, both CPs are at %d", gen2)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- a.Run(ctx2, h2.dial(t)) }()
	waitFor(t, "sessions deleted, config kept", func() bool {
		return sessionCount(dp) == 0 && dp.Has("vrf", "vrf-1") && dp.Has("attachment_circuit", "ac-1")
	})
	waitFor(t, "mirror follows", func() bool {
		recs, _, _ := m.List()
		return len(recs) == 2 && m.CpStateEpoch() == h2.server.StateEpoch()
	})
	// Both conditions above hold while the Welcome is still being
	// handled; cancelling there would make the status send after it
	// fail by timing. Wait for the sync to finish first.
	waitFor(t, "second sync applied", func() bool { return a.AppliedGeneration() == gen2 })
	cancel2()
	<-done2
}

// UPS-2, RSV-1, RSV-2 (R-173 long connectivity fault, ADR 0046 point
// 3): with no CP for the fault window the UP deletes its session-class
// entities and its groups once and keeps its configuration; the
// mirror agrees, and the stack commits without the group, which
// withdraws its prefixes. A commit the stack refuses is retried while
// the CP is still away.
func TestFaultWindowTearsDownSessionsAndGroups(t *testing.T) {
	m := testMirror(t)
	for _, e := range append(testEntities(), groupEntity("srg-1", "10.1.1.0/24")) {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 3, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := NewMock()
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	r := NewMockRouting()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.SetRouting(r)
	a.FaultWindow = 50 * time.Millisecond
	a.OnDataplaneEpoch("shm:1:1") // restore from the mirror, no CP
	if dp.Count() != 4 {
		t.Fatalf("restore programmed %d", dp.Count())
	}
	if _, active, known := r.Group("srg-1"); !known || !active {
		t.Fatal("the restore did not advertise the group")
	}
	restored := r.Commits()
	r.FailCommits(errors.New("frr-reload refused"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.WatchFaults(ctx)
	waitFor(t, "fault window teardown", func() bool {
		return sessionCount(dp) == 0 && !dp.Has("srg", "srg-1") && dp.Count() == 2
	})
	if _, _, known := r.Group("srg-1"); known {
		t.Fatal("the group's prefixes are still in the stack")
	}
	recs, _, _ := m.List()
	if len(recs) != 2 {
		t.Fatalf("mirror records after teardown: %d", len(recs))
	}
	for _, rec := range recs {
		if contract.IsSessionClass(rec.Type) || rec.Type == "srg" {
			t.Fatalf("record survived the teardown: %s/%s", rec.Type, rec.ID)
		}
	}
	// One commit is the teardown's, refused; the next is the retry.
	waitFor(t, "the refused commit retried without a CP", func() bool { return r.Commits() >= restored+2 })
	r.FailCommits(nil)
}

// RSV-2 (R-173 on a CP restart with state lost, ADR 0046 point 3):
// the new state epoch deletes the group with the sessions before the
// sync is processed, and the sync re-creates the group the CP still
// places here, its prefixes back in the stack.
func TestCpStateLossDeletesGroupsAndTheSyncRecreatesThem(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.ApplyTo("up-lab-1", []*upv1.Entity{groupEntity("srg-1", "10.1.1.0/24")}, nil); err != nil {
		t.Fatal(err)
	}
	dp := NewMock()
	r := NewMockRouting()
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.SetRouting(r)
	a.OnDataplaneEpoch("shm:1:1")
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- a.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first sync", func() bool { return dp.Count() == 4 })
	cancel1()
	<-done1

	// The epoch check alone, as the Welcome runs it: the group goes
	// with the sessions and the stack drops its prefixes.
	a.onCpStateEpoch(m.CpStateEpoch() + 1)
	if dp.Has("srg", "srg-1") || sessionCount(dp) != 0 || !dp.Has("vrf", "vrf-1") {
		t.Fatal("state loss did not delete the group with the sessions")
	}
	if _, _, known := r.Group("srg-1"); known {
		t.Fatal("the group's prefixes are still in the stack")
	}

	// The new CP still places the group (configuration); its sync puts
	// it back. Three applies, so its generation is not the one the
	// agent holds from the first CP's two.
	h2 := newHarness(t)
	for _, e := range testEntities()[:2] {
		if _, err := h2.server.Apply([]*upv1.Entity{e}, nil); err != nil {
			t.Fatal(err)
		}
	}
	gen2, err := h2.server.ApplyTo("up-lab-1", []*upv1.Entity{groupEntity("srg-1", "10.1.1.0/24")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- a.Run(ctx2, h2.dial(t)) }()
	waitFor(t, "second sync applied", func() bool { return a.AppliedGeneration() == gen2 })
	if !dp.Has("srg", "srg-1") {
		t.Fatal("the sync did not re-create the group")
	}
	if prefixes, _, known := r.Group("srg-1"); !known || len(prefixes) != 1 {
		t.Fatal("the group's prefixes did not return to the stack")
	}
	cancel2()
	<-done2
}

// UPS-3 (TR-459 R-174, ADR 0026): a UP that comes back with a new
// state epoch has lost its sessions; the CP drops them from its
// journal before the sync and keeps configuration. A UP with the same
// epoch (agent restart with the mirror intact) keeps everything.
func TestUpStateLossDropsSessionsOnCp(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	dp1 := NewMock()
	m1 := testMirror(t)
	a1 := New(slog.Default(), "node-1", "up-lab-1", dp1, m1)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- a1.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first sync", func() bool { return dp1.Count() == 3 })
	cancel1()
	<-done1

	// Same mirror, new agent life: same state epoch, nothing dropped.
	dp2 := NewMock()
	a2 := New(slog.Default(), "node-1", "up-lab-1", dp2, m1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- a2.Run(ctx2, h.dial(t)) }()
	waitFor(t, "second sync", func() bool { return dp2.Count() == 3 })
	cancel2()
	<-done2
	if len(h.server.PlacedEntities("")) != 3 {
		t.Fatalf("CP dropped entities on a UP restart with its mirror intact: %d left", len(h.server.PlacedEntities("")))
	}

	// Fresh mirror: a UP that lost its state.
	dp3 := NewMock()
	m3 := testMirror(t)
	if m3.StateEpoch() == m1.StateEpoch() {
		t.Fatal("two mirrors share a state epoch")
	}
	a3 := New(slog.Default(), "node-1", "up-lab-1", dp3, m3)
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	done3 := make(chan error, 1)
	go func() { done3 <- a3.Run(ctx3, h.dial(t)) }()
	waitFor(t, "CP dropped the sessions", func() bool {
		return len(h.server.PlacedEntities("")) == 2 && dp3.Count() == 2 && sessionCount(dp3) == 0
	})
	cancel3()
	<-done3
}

// R-174 long fault on the CP side: a UP silent for the window has its
// sessions dropped, counted from when it was last heard from.
func TestUpFaultWindowDropsSessionsOnCp(t *testing.T) {
	h := newHarness(t)
	h.server.UpFaultWindow = 50 * time.Millisecond
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(context.Background())
	defer wcancel()
	go h.server.WatchFaults(wctx)

	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	waitFor(t, "sync", func() bool { return dp.Count() == 3 })
	time.Sleep(150 * time.Millisecond) // associated: the window must not fire
	if len(h.server.PlacedEntities("")) != 3 {
		t.Fatal("sessions dropped while the UP was associated")
	}
	cancel()
	<-done
	waitFor(t, "sessions dropped after the window", func() bool {
		return len(h.server.PlacedEntities("")) == 2
	})
}

// A new dataplane life is said to the routing stack, an adoption is
// not: what the stack read of its neighbors before a new life proves
// nothing of the path (tests/03, a group moved onto a member whose BGP
// session the core had already let expire).
func TestANewDataplaneLifeIsToldToTheRoutingStack(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	r := NewMockRouting()
	a.SetRouting(r)
	a.OnDataplaneEpoch("shm:1:1")
	if n := r.DataplaneBacks(); n != 1 {
		t.Fatalf("the stack was told of %d lives, want 1", n)
	}
	a.OnDataplaneEpoch("shm:1:1")
	if n := r.DataplaneBacks(); n != 1 {
		t.Fatalf("an adoption was told as a new life: %d", n)
	}
	a.OnDataplaneEpoch("shm:2:1")
	if n := r.DataplaneBacks(); n != 2 {
		t.Fatalf("the stack was told of %d lives, want 2", n)
	}
}

// refusingSession is a dataplane that will not take one session.
type refusingSession struct {
	*Mock
	id string
}

func (r refusingSession) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if id == r.id {
		return errors.New("the new dataplane life does not take " + id)
	}
	return r.Mock.ApplyEntity(typeName, id, e)
}

// ADR 0120 point 6: a new dataplane life leaves the sessions' routes
// with the routing stack, each handed over again as its session is
// restored; the session the new life could not take loses its own
// (ADR 0118 point 6: a route is advertised only for a session that
// forwards).
func TestANewDataplaneLifeKeepsTheRoutesOfTheSessionsItRestored(t *testing.T) {
	m := testMirror(t)
	session := func(id, addr string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: id, AcId: "ac-1", ClientMac: "aa:bb:cc:dd:ee:01",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: addr},
		}}}
	}
	for id, addr := range map[string]string{"sess-kept": "100.64.0.10", "sess-lost": "100.64.0.11"} {
		if err := m.Put("ipoe_session", id, session(id, addr), 3, 1); err != nil {
			t.Fatal(err)
		}
	}
	a := New(slog.Default(), "node-1", "up-lab-1", refusingSession{NewMock(), "sess-lost"}, m)
	r := NewMockRouting()
	a.SetRouting(r)
	// Both as the life before left them with the stack.
	had := []contract.SubscriberRoute{{Prefix: netip.MustParsePrefix("100.64.0.11/32")}}
	r.SetSessionRoutes("sess-lost", "", had)
	a.OnDataplaneEpoch("shm:2:1")
	if got := r.SessionRoutes("sess-kept"); len(got) != 1 || got[0].Prefix.String() != "100.64.0.10/32" {
		t.Fatalf("the restored session's routes: %v", got)
	}
	if got := r.SessionRoutes("sess-lost"); len(got) != 0 {
		t.Fatalf("a session the new life refused kept its routes: %v", got)
	}
}

// RSV-14 (ADR 0037): a new dataplane life announces every group it
// brought back active once the restore has put the sessions back; a
// backup group announces nothing, and an adoption (the same life) does
// not announce at all, the access network never having lost the MAC.
func TestDataplaneRestartAnnouncesActiveGroups(t *testing.T) {
	m := testMirror(t)
	for _, e := range append(testEntities(), groupEntity("srg-1", "10.1.1.0/24")) {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 3, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := NewMock()
	dp.SetSrgStatuses([]*upv1.SrgStatus{
		{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE},
		{SrgId: "srg-2", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP},
		{SrgId: "srg-3", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE},
	})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.OnDataplaneEpoch("shm:1:1")
	if got := dp.Announced(); len(got) != 2 || got[0] != "srg-1" || got[1] != "srg-3" {
		t.Fatalf("announced %v after a new dataplane life", got)
	}
	// A new life has the kernel's routes read again, once, after the
	// restore (osvbng #585's report: the VPN labels the kernel kept).
	if n := dp.KernelResyncs(); n != 1 {
		t.Fatalf("%d kernel resyncs after a new dataplane life, want 1", n)
	}
	// And, every entity being back, the kernel devices nothing was
	// restored over are swept (ADR 0120 point 11); an adoption below
	// sweeps nothing.
	if n := dp.MirrorSweeps(); n != 1 {
		t.Fatalf("%d sweeps of the kernel's devices after a new dataplane life, want 1", n)
	}
	a.OnDataplaneEpoch("shm:1:1")
	if got := dp.Announced(); len(got) != 2 {
		t.Fatalf("an adoption announced: %v", got)
	}
	if n := dp.KernelResyncs(); n != 1 {
		t.Fatalf("an adoption asked for the kernel's routes again: %d", n)
	}
	// The next life announces again.
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	a.OnDataplaneEpoch("shm:2:1")
	if got := dp.Announced(); len(got) != 3 || got[2] != "srg-1" {
		t.Fatalf("announced %v after the second life", got)
	}
}

// refusingAnnouncer holds its groups and refuses to announce them, as
// a driver does for a group with no session to announce for.
type refusingAnnouncer struct{ *Mock }

func (refusingAnnouncer) AnnounceSrg(context.Context, string) error {
	return errors.New("srg srg-1: no session to announce for")
}

// RSV-14's refusal: a group the dataplane cannot announce is logged and
// the restore carries on; nothing is retried or failed for it.
func TestARefusedRestoreAnnounceIsNotAFailure(t *testing.T) {
	dp := refusingAnnouncer{NewMock()}
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	log, buf := captured()
	a := New(log, "node-1", "up-lab-1", dp, testMirror(t))
	if !a.OnDataplaneEpoch("shm:1:1") {
		t.Fatal("a new dataplane life did not ask for a resync")
	}
	if !strings.Contains(buf.String(), "srg not announced after the dataplane restart") {
		t.Fatalf("the refusal was not logged:\n%s", buf.String())
	}
}

// bootingDataplane is a member's dataplane while it boots: away until
// up is set, refusing every apply and delete as a driver does before
// its VPP is attached, then reporting each group in the state it was
// last given.
type bootingDataplane struct {
	*Mock
	up     bool
	groups map[string]upv1.SrgStatus_OperationalState
}

func (d *bootingDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if !d.up {
		return errors.New("vpp driver: not connected to the vpp api")
	}
	if typeName == "srg" {
		d.groups[id] = upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
		if e.GetSrg().GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE {
			d.groups[id] = upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE
		}
		var sts []*upv1.SrgStatus
		for g, st := range d.groups {
			sts = append(sts, &upv1.SrgStatus{SrgId: g, OperationalState: st})
		}
		d.SetSrgStatuses(sts)
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *bootingDataplane) DeleteEntity(typeName, id string) error {
	if !d.up {
		return errors.New("vpp driver: not connected to the vpp api")
	}
	return d.Mock.DeleteEntity(typeName, id)
}

// RSV-26 (vbng #495): a member that died active for two groups boots
// with both ACTIVE in its mirror. The CP's sync reaches its agent
// before its dataplane is up: one group is now backup here (promoted
// away meanwhile) and the other is no longer placed here, and neither
// the upsert nor the sweep's deletion can be programmed. The restore
// that follows takes the CP's word, not the mirror's: the first group
// comes back backup, the second does not come back, and nothing is
// announced. The next sync, with the dataplane there, brings the
// mirror to the same state.
func TestRestoreAfterASyncTakesTheGroupStateFromTheSync(t *testing.T) {
	gone := &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
		Id: "srg-gone", VirtualMac: "02:00:5e:00:01:02", LogicalPorts: []string{"access0"},
		RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE,
	}}}
	m := testMirror(t)
	for _, e := range []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE), gone} {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 3, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := &bootingDataplane{Mock: NewMock(), groups: map[string]upv1.SrgStatus_OperationalState{}}
	log, buf := captured()
	a := New(log, "node-1", "up-lab-1", dp, m)
	sync := func(g uint64) []*upv1.CpMessage {
		return []*upv1.CpMessage{
			welcome(),
			{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{Generation: gen(g)}}},
			applyMsg(g, []*upv1.Entity{srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)}),
			{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{Generation: gen(g)}}},
		}
	}
	if _, err := runScript(t, a, 0, sync(4)); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	if recs, _, _ := m.List(); len(recs) != 2 {
		t.Fatalf("the sync the dataplane refused moved the mirror: %d records", len(recs))
	}

	dp.up = true
	a.OnDataplaneEpoch("shm:1:1")
	if got := dp.Entity("srg", "srg-1").GetSrg().GetRequestedState(); got != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatalf("the group promoted away was restored %v", got)
	}
	if dp.Has("srg", "srg-gone") {
		t.Fatal("the group the sync swept was restored")
	}
	if got := dp.Announced(); len(got) != 0 {
		t.Fatalf("announced %v for a member returning as backup", got)
	}
	if strings.Contains(buf.String(), "srg announced after the dataplane restart") {
		t.Fatalf("the announce was logged:\n%s", buf.String())
	}

	if _, err := runScript(t, a, 0, sync(5)); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	recs, _, _ := m.List()
	if len(recs) != 1 || recs[0].ID != "srg-1" || recs[0].Entity.GetSrg().GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatalf("mirror after the sync with the dataplane up: %v", recs)
	}
	a.mu.Lock()
	left, swept := len(a.pending), len(a.unwanted)
	a.mu.Unlock()
	if left != 0 || swept != 0 {
		t.Fatalf("%d pending and %d unwanted after the sync converged", left, swept)
	}
}

// RSV-14 beside RSV-26: a group whose pending entity is the mirror's
// own record (a restore the dataplane refused, the CP never heard
// from) is restored from it and announced, and is pending no longer.
func TestRestoreOfItsOwnRefusedRecordIsNotOwedToTheCp(t *testing.T) {
	m := testMirror(t)
	if err := m.Put("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE), 3, 1); err != nil {
		t.Fatal(err)
	}
	dp := &bootingDataplane{Mock: NewMock(), groups: map[string]upv1.SrgStatus_OperationalState{}}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.OnDataplaneEpoch("shm:1:1") // refused: the record goes to pending
	dp.up = true
	a.OnDataplaneEpoch("shm:2:1")
	if got := dp.Announced(); len(got) != 1 || got[0] != "srg-1" {
		t.Fatalf("announced %v with the CP never heard from", got)
	}
	a.mu.Lock()
	left := len(a.pending)
	a.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d pending after the restore took its own record", left)
	}
}
