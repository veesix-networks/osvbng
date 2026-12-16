// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// bfdFrontend is the rig's IPoE frontend with a BFD session: it puts
// the core's resolved timers on the entity under a fixed identity and
// refuses one for a session without an IPv4 address or with a member
// that does not advertise ipoe_bfd, which is the shape of the real
// frontend's rule without the ipoe package (it imports this one).
type bfdFrontend struct {
	*captureFrontend
}

func (b *bfdFrontend) BfdRefusal(sc *journalv1.SessionContext, members []*upv1.Capabilities) string {
	if sc.GetIpv4Address() == "" {
		return "NO_IPV4_ADDRESS"
	}
	for _, caps := range members {
		if !caps.GetIpoeBfd() {
			return "MEMBER_WITHOUT_CAPABILITY"
		}
	}
	return ""
}

func (b *bfdFrontend) Entity(sc *journalv1.SessionContext, common EntityCommon) *upv1.Entity {
	e := b.captureFrontend.Entity(sc, common)
	if common.Bfd != nil && b.BfdRefusal(sc, common.MemberCapabilities) == "" {
		e.GetIpoeSession().Bfd = &upv1.SubscriberBfd{LocalDiscriminator: 7, LocalAddress: "10.1.1.1",
			DesiredMinTxMs: common.Bfd.DesiredMinTxMs, RequiredMinRxMs: common.Bfd.RequiredMinRxMs, DetectMultiplier: common.Bfd.DetectMultiplier}
	}
	return e
}

// withBfd registers the BFD frontend over the rig's own and has every
// user plane of the rig advertise the capability.
func (r *rig) withBfd() {
	r.p.Register(&bfdFrontend{r.fe})
	r.store.caps = map[string]*upv1.Capabilities{"up1": {IpoeBfd: true}, "up2": {IpoeBfd: true}}
}

// The service profile basic with BFD enabled, as a commit.
func bfdProfileJSON(config string) string {
	return `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}, "bfd": {"config": ` + config + `}}]}}}`
}

// lastBfd is the BFD member of the session entity applied last.
func (r *rig) lastBfd(t *testing.T) *upv1.SubscriberBfd {
	t.Helper()
	if len(r.store.entities) == 0 {
		t.Fatal("no entity applied")
	}
	return r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetBfd()
}

func flag(b bool) *bool { return &b }

// BFD-68 (ADR 0109 point 5; rfc7950 7.6.1): the three values a profile
// without a bfd container runs with, when RADIUS turns BFD on for one
// of its sessions, are the module's defaults and nothing else: the
// same a profile that only sets enabled is given by the datastore.
func TestBfdProfileDefaultsAreTheSchemas(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, bfdProfileJSON(`{"enabled": true}`))
	v := r.p.view()
	set, absent := v.services["basic"].bfd, v.services["limited"].bfd
	if !set.enabled || set.clearBinding || set.params != (Bfd{DesiredMinTxMs: 1000, RequiredMinRxMs: 1000, DetectMultiplier: 3}) {
		t.Fatalf("a profile that sets enabled alone: %+v", set)
	}
	if absent.enabled || absent.clearBinding || absent.params != set.params {
		t.Fatalf("a profile without the container: %+v, want the schema's defaults %+v", absent, set.params)
	}
}

// ADR 0109 point 5 (BFD-66, BFD-68): the services stage resolves a
// session's BFD from the AAA layer's enable over the profile's, the
// timers and the multiplier always the profile's; off is no BFD at
// all, and a profile the view does not know has no timers to give.
func TestBfdResolvesTheAaaLayerOverTheProfile(t *testing.T) {
	on := bfdConfig{Enabled: true, DesiredMinTx: 2000, RequiredMinRx: 3000, DetectMultiplier: 5}.profile()
	off := bfdConfig{DesiredMinTx: 2000, RequiredMinRx: 3000, DetectMultiplier: 5}.profile()
	params := &Bfd{DesiredMinTxMs: 2000, RequiredMinRxMs: 3000, DetectMultiplier: 5}
	for name, c := range map[string]struct {
		profile bfdProfile
		aaa     journalv1.AaaBfd
		want    *Bfd
	}{
		"profile on, provider silent":   {on, journalv1.AaaBfd_AAA_BFD_UNSPECIFIED, params},
		"profile on, provider off":      {on, journalv1.AaaBfd_AAA_BFD_OFF, nil},
		"profile on, provider on":       {on, journalv1.AaaBfd_AAA_BFD_ON, params},
		"profile off, provider silent":  {off, journalv1.AaaBfd_AAA_BFD_UNSPECIFIED, nil},
		"profile off, provider on":      {off, journalv1.AaaBfd_AAA_BFD_ON, params},
		"profile off, provider off":     {off, journalv1.AaaBfd_AAA_BFD_OFF, nil},
		"no container, provider on":     {bfdConfig{}.profile(), journalv1.AaaBfd_AAA_BFD_ON, &Bfd{DesiredMinTxMs: 1000, RequiredMinRxMs: 1000, DetectMultiplier: 3}},
		"no container, provider silent": {bfdConfig{}.profile(), journalv1.AaaBfd_AAA_BFD_UNSPECIFIED, nil},
		"unknown profile, provider on":  {bfdProfile{}, journalv1.AaaBfd_AAA_BFD_ON, nil},
	} {
		got := resolveBfd(&journalv1.SessionContext{AaaBfd: c.aaa}, serviceProfile{bfd: c.profile})
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	if aaaBfd(nil) != journalv1.AaaBfd_AAA_BFD_UNSPECIFIED || aaaBfd(flag(false)) != journalv1.AaaBfd_AAA_BFD_OFF || aaaBfd(flag(true)) != journalv1.AaaBfd_AAA_BFD_ON {
		t.Fatal("the tri-state does not map onto the AAA layer")
	}
}

// ADR 0109 points 5 and 8 (BFD-66, BFD-76; rule 12): an Accept's
// Veesix-BFD is on the session context's AAA layer, the entity carries
// a BFD session only for a session BFD resolves enabled for and whose
// members all advertise the capability, a session whose member does
// not is admitted exactly as before, a frontend that knows no BFD is
// handed the resolution and installs none, and a re-assert of an
// unchanged session is the same entity.
func TestBfdRidesTheEntityOnlyWhereResolvedAndAdvertised(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, bfdProfileJSON(`{"enabled": true, "desired-min-tx": 2000, "detect-multiplier": 4}`))
	// The rig's plain frontend reads no BFD: admitted, none installed.
	sc := r.bound(t, 1, "alice", AuthResult{})
	if r.lastBfd(t) != nil || sc.GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_UNSPECIFIED {
		t.Fatalf("a frontend without BFD installed one: %v", r.lastBfd(t))
	}
	r.withBfd()
	sc = r.bound(t, 2, "bob", AuthResult{})
	want := &upv1.SubscriberBfd{LocalDiscriminator: 7, LocalAddress: "10.1.1.1", DesiredMinTxMs: 2000, RequiredMinRxMs: 1000, DetectMultiplier: 4}
	if got := r.lastBfd(t); !proto.Equal(got, want) {
		t.Fatalf("bfd %v, want %v", got, want)
	}
	// A re-assert (a renewal's Commit) of the unchanged session.
	first := r.store.entities[len(r.store.entities)-1]
	if err := r.p.install(r.p.sessions[SessionID(sc.GetSubscriberKey())], r.alloc.bound[sc.GetSubscriberKey()]); err != nil {
		t.Fatal(err)
	}
	if again := r.store.entities[len(r.store.entities)-1]; !proto.Equal(first, again) {
		t.Fatalf("the re-assert differs:\n%v\n%v", first, again)
	}
	// The provider's off over the profile's on, and its word on the
	// record.
	sc = r.bound(t, 3, "carol", AuthResult{Bfd: flag(false)})
	if r.lastBfd(t) != nil || sc.GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_OFF {
		t.Fatalf("provider off: bfd %v layer %v", r.lastBfd(t), sc.GetAaaBfd())
	}
	// A member that does not advertise: admitted, no BFD, nothing
	// refused.
	r.store.caps["up1"] = &upv1.Capabilities{}
	sc = r.bound(t, 4, "dave", AuthResult{Bfd: flag(true)})
	if r.lastBfd(t) != nil || sc.GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_ON || !r.connected(SessionID(sc.GetSubscriberKey())) {
		t.Fatalf("member without the capability: bfd %v", r.lastBfd(t))
	}
	// A member that is not associated is not held against the others.
	r.store.caps["up1"] = &upv1.Capabilities{IpoeBfd: true}
	r.store.away = "up1"
	r.bound(t, 5, "erin", AuthResult{})
	if r.lastBfd(t) == nil {
		t.Fatal("an absent member took BFD from the session")
	}
}

// ADR 0109 point 5 (ADR 0045 points 8 and 9): Veesix-BFD is in the
// CoA-mutable set. A CoA naming it re-runs the services stage and
// re-asserts the entity, turning the session's BFD on or off mid
// session with the profile's timers; the record holds the provider's
// word; a CoA that says what the record says is acknowledged with no
// write and no Apply.
func TestChangeTurnsBfdOnAndOff(t *testing.T) {
	r := newRig(t)
	r.withBfd()
	commit(t, r.ds, bfdProfileJSON(`{"required-min-rx": 5000}`))
	sc := r.bound(t, 1, "alice", AuthResult{})
	if r.lastBfd(t) != nil {
		t.Fatalf("bfd on a profile that leaves it off: %v", r.lastBfd(t))
	}
	m := Match{UserName: "alice", Policies: scope(sc)}
	out, err := r.p.Change(m, Change{Bfd: flag(true)})
	if err != nil || out.Changed != 1 {
		t.Fatalf("on: %+v %v", out, err)
	}
	want := &upv1.SubscriberBfd{LocalDiscriminator: 7, LocalAddress: "10.1.1.1", DesiredMinTxMs: 1000, RequiredMinRxMs: 5000, DetectMultiplier: 3}
	if got := r.lastBfd(t); !proto.Equal(got, want) || r.context(sc).GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_ON {
		t.Fatalf("on: bfd %v layer %v", got, r.context(sc).GetAaaBfd())
	}
	rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(sc.GetSubscriberKey())].GetSessionContext()
	if rec.GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_ON {
		t.Fatalf("the journal's record: %v", rec.GetAaaBfd())
	}
	applies := r.store.applies
	if out, err := r.p.Change(m, Change{Bfd: flag(true)}); err != nil || out.Unchanged != 1 || r.store.applies != applies {
		t.Fatalf("the same answer again: %+v %v applies %d", out, err, r.store.applies-applies)
	}
	if out, err := r.p.Change(m, Change{Bfd: flag(false)}); err != nil || out.Changed != 1 {
		t.Fatalf("off: %+v %v", out, err)
	}
	if r.lastBfd(t) != nil || r.context(sc).GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_OFF {
		t.Fatalf("off: bfd %v layer %v", r.lastBfd(t), r.context(sc).GetAaaBfd())
	}
	// A change of something else leaves the provider's word as it was.
	if _, err := r.p.Change(m, Change{IdleTimeout: u32(900)}); err != nil || r.context(sc).GetAaaBfd() != journalv1.AaaBfd_AAA_BFD_OFF {
		t.Fatalf("an unrelated change moved the layer: %v %v", err, r.context(sc).GetAaaBfd())
	}
}

// ADR 0109 point 7 (BFD-57, BFD-58, BFD-70; rfc5882 3.2, 3.3;
// research/ipoe-subscriber-bfd.md options 7): the CLEAR_BINDING
// decision over every case. A session is ended only when it left Up
// for Down by its own detection time or by the gateway saying Down.
func TestBfdClearBindingDecision(t *testing.T) {
	const (
		adminDown = upv1.BfdStatus_STATE_ADMIN_DOWN
		down      = upv1.BfdStatus_STATE_DOWN
		init      = upv1.BfdStatus_STATE_INIT
		up        = upv1.BfdStatus_STATE_UP
		none      = upv1.BfdStatus_STATE_UNSPECIFIED
	)
	for name, c := range map[string]struct {
		previous, state, remote upv1.BfdStatus_State
		diag                    uint32
		want                    bool
	}{
		"detection time expired while up":               {up, down, up, 1, true},
		"detection time expired, the gateway's unknown": {up, down, none, 1, true},
		"the gateway signalled down":                    {up, down, down, 3, true},
		"the gateway's own admin down":                  {up, down, adminDown, 3, false},
		"neighbor signalled, the gateway still up":      {up, down, up, 3, false},
		"neighbor signalled, the gateway in init":       {up, down, init, 3, false},
		"never was up: down to down":                    {down, down, down, 1, false},
		"never was up: init to down":                    {init, down, down, 3, false},
		"never was up: nothing before":                  {none, down, none, 1, false},
		"coming up: down to init":                       {down, init, down, 0, false},
		"coming up: init to up":                         {init, up, up, 0, false},
		"coming up: down to up":                         {down, up, up, 0, false},
		"up and still up":                               {up, up, up, 0, false},
		"a forwarding plane reset":                      {up, down, up, 4, false},
		"left up with no diagnostic":                    {up, down, down, 0, false},
		"administratively down here":                    {up, adminDown, up, 7, false},
		"echo function failed":                          {up, down, up, 2, false},
		"path down":                                     {up, down, down, 5, false},
	} {
		st := &upv1.BfdStatus{PreviousState: c.previous, State: c.state, RemoteState: c.remote, LocalDiagnostic: c.diag}
		if got := bfdClears(st); got != c.want {
			t.Errorf("%s: clears %v, want %v", name, got, c.want)
		}
	}
	if bfdClears(nil) {
		t.Error("no status clears")
	}
}

func bfdEvent(id string, st *upv1.BfdStatus) *upv1.SessionEvent {
	return &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_BFD_STATE, Bfd: st, Detail: "bfd"}
}

var bfdDownByDetection = &upv1.BfdStatus{PreviousState: upv1.BfdStatus_STATE_UP, State: upv1.BfdStatus_STATE_DOWN, RemoteState: upv1.BfdStatus_STATE_UP, LocalDiagnostic: 1, LocalDiscriminator: 7}

// ADR 0109 point 7 (BFD-70, BFD-73; rule 10): a BFD_STATE event from
// the session's forwarding member replaces the session's status; one
// from a backup member, for a session not on record or without a
// status is dropped and counted and changes nothing; under REPORT a
// Down ends nothing.
func TestBfdStateEventsCountOnlyFromTheForwardingMember(t *testing.T) {
	r := newRig(t)
	r.withBfd()
	commit(t, r.ds, groupDocument)
	commit(t, r.ds, bfdProfileJSON(`{"enabled": true}`))
	sc := r.online(t, "ac-g", "ac-g/02:00:00:00:00:01", AuthResult{})
	id := SessionID(sc.GetSubscriberKey())
	held := func() bfdSeen {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return r.p.sessions[id].bfd
	}
	up := &upv1.BfdStatus{PreviousState: upv1.BfdStatus_STATE_INIT, State: upv1.BfdStatus_STATE_UP, RemoteState: upv1.BfdStatus_STATE_UP, LocalDiscriminator: 7, RemoteDiscriminator: 99}
	r.p.OnSessionEvent(bus.Event{Key: "up2", Msg: bfdEvent(id, up)})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent("sess-unknown", up)})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, nil)})
	if got := held(); got.status != nil || got.from != "" {
		t.Fatalf("a dropped event was kept: %+v", got)
	}
	n := r.p.counted()
	if n["bfd state from a non-active member"] != 1 || n["bfd state for a session not on record"] != 1 || n["bfd state without a status"] != 1 {
		t.Fatalf("drops %v", n)
	}
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, up)})
	if got := held(); got.status != up || got.from != "up1" {
		t.Fatalf("the forwarding member's event: %+v", got)
	}
	// REPORT, the default: the state changes and nothing else does.
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, bfdDownByDetection)})
	if got := held(); got.status != bfdDownByDetection || !r.connected(id) || len(r.fe.endings) != 0 || r.p.counted()["bfd-clear-bindings"] != 0 {
		t.Fatalf("report ended the session or lost the status: %+v endings %+v", got, r.fe.endings)
	}
}

// ADR 0109 point 7 (BFD-57, BFD-58, BFD-70): under CLEAR_BINDING a
// session that leaves Up by its detection time is ended through the
// one routine with Lost Carrier, counted; a session that never was Up
// and one whose gateway sent AdminDown stay; a backup's Down ends
// nothing; a refused ending is counted and left to the next report.
func TestBfdClearBindingEndsTheSessionWithLostCarrier(t *testing.T) {
	r := newRig(t)
	r.withBfd()
	commit(t, r.ds, groupDocument)
	commit(t, r.ds, bfdProfileJSON(`{"enabled": true, "down-action": "CLEAR_BINDING"}`))
	sc := r.online(t, "ac-g", "ac-g/02:00:00:00:00:01", AuthResult{})
	id, key := SessionID(sc.GetSubscriberKey()), sc.GetSubscriberKey()
	neverUp := &upv1.BfdStatus{PreviousState: upv1.BfdStatus_STATE_INIT, State: upv1.BfdStatus_STATE_DOWN, RemoteState: upv1.BfdStatus_STATE_DOWN, LocalDiagnostic: 3}
	adminDown := &upv1.BfdStatus{PreviousState: upv1.BfdStatus_STATE_UP, State: upv1.BfdStatus_STATE_DOWN, RemoteState: upv1.BfdStatus_STATE_ADMIN_DOWN, LocalDiagnostic: 3}
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, neverUp)})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, adminDown)})
	r.p.OnSessionEvent(bus.Event{Key: "up2", Msg: bfdEvent(id, bfdDownByDetection)})
	if !r.connected(id) || len(r.fe.endings) != 0 {
		t.Fatalf("ended by an event that clears nothing: %+v", r.fe.endings)
	}
	r.redisAway()
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, bfdDownByDetection)})
	if !r.connected(id) || r.p.counted()["bfd clear-binding refused"] != 1 {
		t.Fatalf("a refused ending: %v", r.p.counted())
	}
	r.redisBack()
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, bfdDownByDetection)})
	if r.connected(id) || !reflect.DeepEqual(r.fe.endings, []ending{{key, lostCarrier}}) || r.p.counted()["bfd-clear-bindings"] != 1 {
		t.Fatalf("clear-binding: endings %+v counters %v", r.fe.endings, r.p.counted())
	}
	if len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatal("the session's record outlived the clear")
	}
}

// ADR 0109 point 9 (BFD-73, BFD-75; rule 10): the forwarding member's
// statistics report carries the session's BFD status and replaces what
// the core holds, so a control plane that missed the events reads the
// state at the next report; a backup's report is not the session's
// status; a switchover leaves the session not reported until the new
// forwarding member says, whether or not the old one reports again,
// and a switch back does not bring the old status with it; a report
// without a status clears it; nothing of a status is journaled by a
// fold.
func TestBfdStatusFollowsTheForwardingMembersReports(t *testing.T) {
	r := newRig(t)
	r.withBfd()
	commit(t, r.ds, groupDocument)
	commit(t, r.ds, bfdProfileJSON(`{"enabled": true}`))
	sc := r.online(t, "ac-g", "ac-g/02:00:00:00:00:01", AuthResult{})
	id := SessionID(sc.GetSubscriberKey())
	shown := func() *upv1.BfdStatus {
		v := r.p.view()
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		s := r.p.sessions[id]
		return s.bfd.reported(v.placementFor(s.sc).forwarding())
	}
	with := func(rx uint64, st *upv1.BfdStatus) *upv1.SessionCounters {
		c := counters(rx)
		c.Bfd = st
		return c
	}
	up1 := &upv1.BfdStatus{State: upv1.BfdStatus_STATE_UP, RemoteState: upv1.BfdStatus_STATE_UP, RxPackets: 10}
	up2 := &upv1.BfdStatus{State: upv1.BfdStatus_STATE_UP, RemoteState: upv1.BfdStatus_STATE_UP, RxPackets: 3}
	idle := &upv1.BfdStatus{State: upv1.BfdStatus_STATE_DOWN}
	// A backup's report says nothing of the session.
	r.report("up2", id, with(5, idle), false)
	if shown() != nil {
		t.Fatalf("a backup's status shown: %v", shown())
	}
	// The resync: no event was seen, the report alone gives the state.
	r.report("up1", id, with(100, up1), false)
	if shown() != up1 {
		t.Fatalf("the forwarding member's report: %v", shown())
	}
	// The switchover: not reported at once, before any report.
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	if shown() != nil {
		t.Fatalf("the old member's status after the switchover: %v", shown())
	}
	// The old member, a backup now, reports: still nothing, and what it
	// said before is gone for good.
	r.report("up1", id, with(120, idle), false)
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up1"}}]}}}`)
	if shown() != nil {
		t.Fatalf("the status from before the switchover came back with the member: %v", shown())
	}
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	// The new forwarding member reports, in the middle of the fold.
	r.report("up2", id, with(8, up2), false)
	if shown() != up2 {
		t.Fatalf("the new forwarding member's report: %v", shown())
	}
	// The fold journaled the members' marks without their BFD status.
	r.report("up1", id, with(150, idle), false)
	rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	if rec.GetAccountingMember() != "up2" || rec.GetAccountingPreviousMark() == nil || rec.GetAccountingPreviousMark().GetBfd() != nil || rec.GetAccountingMemberBase().GetBfd() != nil {
		t.Fatalf("the fold's record: member %q mark %v base %v", rec.GetAccountingMember(), rec.GetAccountingPreviousMark(), rec.GetAccountingMemberBase())
	}
	// A report without a status: BFD was turned off for the session.
	r.report("up2", id, counters(20), false)
	if shown() != nil {
		t.Fatalf("a status the member no longer reports: %v", shown())
	}
}

// ADR 0109 point 9 (BFD-71): the subscriber's bfd container on the
// state tree. Absent for a session BFD is off for and for a frontend
// that has none; the reason alone when BFD is enabled and none is
// installed; present and empty until the forwarding member reports;
// then every leaf of the status, a zero remote discriminator and a
// reserved diagnostic absent; the reflected probes beside the
// counters; and the sessions counted by state.
func TestSubscribersBfdState(t *testing.T) {
	sr := newStateRig(t)
	sr.withBfd()
	if err := sr.comp.AddProviders(sr.p.StatisticsProvider()); err != nil {
		t.Fatal(err)
	}
	// A session on the grouped circuit with BFD from the provider, one
	// on the ungrouped circuit without, a PPPoE one with the provider's
	// on that its frontend cannot use.
	sc := sr.online(t, "ac-g", "ac-g/02:00:00:00:00:01", AuthResult{Bfd: flag(true)})
	id := SessionID(sc.GetSubscriberKey())
	plain := SessionID(sr.online(t, "ac-1", key1, AuthResult{}).GetSubscriberKey())
	sr.auth.res = AuthResult{Bfd: flag(true)}
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	keyP := "ac-g/02:00:00:00:00:09"
	admP, err := sr.fe.fctx.Admit(keyP, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := sr.fe.fctx.Commit(admP, Binding{Address: []byte{10, 1, 1, 9}, Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	entry := func(id string) string { return "/subscriber-management/subscribers/subscriber[id=" + id + "]/state/" }
	bfd := entry(id) + "bfd/"
	count := func(leaf func(string) string, state string) string {
		return leaf("/subscriber-management/statistics/bfd-sessions/bfd-session-count[bfd-state=" + state + "]/state/count")
	}
	leaf := sr.read(t, "/subscriber-management")
	if leaf(bfd+"state") != "<absent>" || leaf(bfd+"not-installed-reason") != "<absent>" || leaf(bfd+"rx-packets") != "<absent>" {
		t.Fatalf("before any report: state %s reason %s", leaf(bfd+"state"), leaf(bfd+"not-installed-reason"))
	}
	for _, other := range []string{plain, SessionID(keyP)} {
		if leaf(entry(other)+"status") != "ESTABLISHED" || leaf(entry(other)+"bfd/state") != "<absent>" || leaf(entry(other)+"bfd/not-installed-reason") != "<absent>" {
			t.Fatalf("a session without BFD shows some: %s", other)
		}
	}
	if count(leaf, "NOT_REPORTED") != "1" || count(leaf, "UP") != "<absent>" || count(leaf, "NOT_INSTALLED") != "<absent>" {
		t.Fatalf("counts before any report: not reported %s", count(leaf, "NOT_REPORTED"))
	}
	st := &upv1.BfdStatus{
		State: upv1.BfdStatus_STATE_UP, PreviousState: upv1.BfdStatus_STATE_INIT, RemoteState: upv1.BfdStatus_STATE_UP,
		LocalDiagnostic: 1, RemoteDiagnostic: 7, LocalDiscriminator: 3000000007, RemoteDiscriminator: 42,
		TransmitIntervalUs: 1000000, DetectionTimeUs: 3000000, DetectMultiplier: 3, RemoteDetectMultiplier: 5,
		LastChangeNs: 1797000000000000000, RxPackets: 120, TxPackets: 118, RxDropped: 2, DownCount: 1,
	}
	sr.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, st)})
	c := counters(100)
	c.ProbeReflectedPackets = 17
	sr.reportAt("up1", id, c, 1000, false)
	// The report carried no status: the event's is gone with it, which
	// is the resync's rule, so the event is sent again after it.
	sr.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, st)})
	leaf = sr.read(t, "/subscriber-management")
	for name, want := range map[string]string{
		"state": "UP", "remote-state": "UP", "local-diagnostic": "CONTROL_DETECTION_TIME_EXPIRED", "remote-diagnostic": "ADMINISTRATIVELY_DOWN",
		"local-discriminator": "3000000007", "remote-discriminator": "42", "transmit-interval": "1000000", "detection-time": "3000000",
		"detect-multiplier": "3", "remote-detect-multiplier": "5", "last-change": "1797000000000000000",
		"rx-packets": "120", "tx-packets": "118", "rx-dropped": "2", "down-count": "1", "not-installed-reason": "<absent>",
	} {
		if got := leaf(bfd + name); got != want {
			t.Errorf("bfd/%s = %q, want %q", name, got, want)
		}
	}
	if got := leaf(entry(id) + "counters/probe-reflected-packets"); got != "17" {
		t.Errorf("probe-reflected-packets = %q", got)
	}
	if count(leaf, "UP") != "1" || count(leaf, "NOT_REPORTED") != "<absent>" {
		t.Fatalf("counts after the report: up %s", count(leaf, "UP"))
	}
	// A session not yet heard: no remote discriminator, no remote
	// multiplier, no change; a diagnostic rfc5880 reserves has no name.
	sr.p.OnSessionEvent(bus.Event{Key: "up1", Msg: bfdEvent(id, &upv1.BfdStatus{State: upv1.BfdStatus_STATE_DOWN, LocalDiagnostic: 9, LocalDiscriminator: 7, DetectMultiplier: 3})})
	leaf = sr.read(t, "/subscriber-management")
	if leaf(bfd+"state") != "DOWN" || leaf(bfd+"remote-state") != "<absent>" || leaf(bfd+"remote-discriminator") != "<absent>" || leaf(bfd+"remote-detect-multiplier") != "<absent>" ||
		leaf(bfd+"last-change") != "<absent>" || leaf(bfd+"local-diagnostic") != "<absent>" || leaf(bfd+"remote-diagnostic") != "NONE" || count(leaf, "DOWN") != "1" {
		t.Fatalf("a quiet session: state %s remote %s diag %s", leaf(bfd+"state"), leaf(bfd+"remote-discriminator"), leaf(bfd+"local-diagnostic"))
	}
	// The switchover: the block stays and its leaves go until the new
	// forwarding member reports.
	commit(t, sr.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	leaf = sr.read(t, "/subscriber-management")
	if leaf(entry(id)+"forwarding-member") != "up2" || leaf(bfd+"state") != "<absent>" || count(leaf, "NOT_REPORTED") != "1" || count(leaf, "DOWN") != "<absent>" {
		t.Fatalf("after the switchover: state %s", leaf(bfd+"state"))
	}
	// A member without the capability: the reason, and nothing else.
	sr.store.caps["up2"] = &upv1.Capabilities{}
	leaf = sr.read(t, "/subscriber-management")
	if leaf(bfd+"not-installed-reason") != "MEMBER_WITHOUT_CAPABILITY" || leaf(bfd+"state") != "<absent>" || count(leaf, "NOT_INSTALLED") != "1" || count(leaf, "NOT_REPORTED") != "<absent>" {
		t.Fatalf("not installed: reason %s", leaf(bfd+"not-installed-reason"))
	}
	if v := sr.read(t, "/subscriber-management/drops"); count(v, "NOT_INSTALLED") != "<absent>" {
		t.Fatal("a read of the drops rendered the bfd counts")
	}
}
