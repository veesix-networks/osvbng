// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// secondGroup puts access2 in a second group whose active member is
// up2, so ac-g (seam_test.go groupDocument) has two candidates: srg-1
// active on up1 and srg-2 active on up2, the two-UPs-one-handoff shape
// of ADR 0065.
const secondGroup = `{"access": {"resilience-groups": {"resilience-group": [
  {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]}}}`

// twoGroupRig is the group rig with ac-g in srg-1 and srg-2 and a
// recording injector.
func twoGroupRig(t *testing.T) (*rig, *pppoeFrontend, *recordingInjector) {
	t.Helper()
	r, fe := pppoeRig(t)
	commit(t, r.ds, secondGroup)
	inj := &recordingInjector{}
	r.p.injector = inj
	return r, fe, inj
}

// punt hands the core one PPPoE discovery frame of ac-g from a UP and
// returns the frame context the frontend was given.
func (r *rig) punt(fe *pppoeFrontend, up string) *FrameContext {
	r.p.HandlePunt(up, pppoePunt("ac-g"))
	return fe.fctx
}

// placed places a key of ac-g as a broadcast would arrive: the copy
// the UP given punted first, then the other member's when the first
// was dropped as not its group's active. It returns the frame that was
// placed.
func (r *rig) placed(t *testing.T, fe *pppoeFrontend, up, key, carried string) *FrameContext {
	t.Helper()
	f := r.punt(fe, up)
	err := f.Place(key, carried)
	if errors.Is(err, ErrNotGroupsActive) {
		other := "up1"
		if up == "up1" {
			other = "up2"
		}
		f = r.punt(fe, other)
		err = f.Place(key, carried)
	}
	if err != nil {
		t.Fatalf("%s: place: %v", key, err)
	}
	return f
}

// establish places, admits and commits one session of ac-g, the copy
// of the UP given arriving first, and returns its group.
func (r *rig) establish(t *testing.T, fe *pppoeFrontend, up, key string) string {
	t.Helper()
	f := r.placed(t, fe, up, key, "")
	adm, err := f.Admit(key, key[len(key)-17:], Evidence{}, Credentials{})
	if err != nil {
		t.Fatalf("%s: admit: %v", key, err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill); err != nil {
		t.Fatalf("%s: commit: %v", key, err)
	}
	return f.Group()
}

// LB-7, LB-8 (TR-459 R-71, R-74; ADR 0065 point 3): with no record a
// session goes to the candidate group whose active member is active
// for the fewest sessions, ties to the first group name; the session
// context and the entity carry the group (LB-2, LB-23; 4.4.3).
func TestPlaceChoosesTheGroupWhoseActiveHasTheFewestSessions(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	want := []string{"srg-1", "srg-2", "srg-1", "srg-2"}
	for i, w := range want {
		key := "ac-g/02:00:00:00:00:0" + string(rune('1'+i))
		if got := r.establish(t, fe, "up1", key); got != w {
			t.Fatalf("session %d placed in %q, want %q", i, got, w)
		}
		sc := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key)].GetSessionContext()
		if sc.GetResilienceGroup() != w {
			t.Fatalf("session %d: the record's group %q, want %q", i, sc.GetResilienceGroup(), w)
		}
		if e := r.store.entities[len(r.store.entities)-1].GetPppoeSession(); e.GetId() != SessionID(key) {
			t.Fatalf("session %d: last entity %v", i, e)
		}
	}
	// The count list keys by the session's group and its forwarding
	// member: two sessions each.
	counts := r.p.sessionCounts()
	if counts[sessionCount{"ESTABLISHED", "PPPOE", "srg-1", "up1"}] != 2 || counts[sessionCount{"ESTABLISHED", "PPPOE", "srg-2", "up2"}] != 2 {
		t.Fatalf("counts %v", counts)
	}
	// The same by group alone, what the balanced rule weighs a group
	// by (ADR 0065 point 6; access.Load).
	if by := r.p.GroupSessions(); len(by) != 2 || by["srg-1"] != 2 || by["srg-2"] != 2 {
		t.Fatalf("sessions by group %v", by)
	}
	// A session ending frees its share: srg-2's active is the lighter
	// one and takes the next.
	if err := r.p.Terminate("ac-g/02:00:00:00:00:02", lostCarrier); err != nil {
		t.Fatal(err)
	}
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:09"); got != "srg-2" {
		t.Fatalf("after an ending placed in %q, want srg-2", got)
	}
}

// LB-8: the weight is the active member's max-sessions when the active
// of every candidate advertises one, and the plain count otherwise.
func TestPlaceWeighsByMaxSessionsWhenEveryActiveAdvertisesIt(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	// One session each, then up2 three times the size of up1: 1/100 is
	// more than 1/300, so srg-2 where the plain count would tie to
	// srg-1.
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:01")
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:02")
	r.store.caps = map[string]*upv1.Capabilities{"up1": {MaxSessions: 100}, "up2": {MaxSessions: 300}}
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:03"); got != "srg-2" {
		t.Fatalf("weighted: placed in %q, want srg-2", got)
	}
	// up1 1/100, up2 2/300: srg-2 still.
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:04"); got != "srg-2" {
		t.Fatalf("weighted: placed in %q, want srg-2", got)
	}
	// One active stops advertising it: the plain count, 1 against 3.
	r.store.caps = map[string]*upv1.Capabilities{"up1": {}, "up2": {MaxSessions: 300}}
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:05"); got != "srg-1" {
		t.Fatalf("unweighted: placed in %q, want srg-1", got)
	}
}

// LB-8 (R-74: the UPs that are unavailable): a candidate whose active
// member is not associated, or reports a logical port of the group
// down, is passed over; with none left the admission is refused by
// name and counted.
func TestPlacePassesOverAGroupWhoseActiveCannotServe(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	// srg-1's active reports its port down: srg-2 takes every session.
	r.store.status = map[string]*upv1.StatusReport{"up1": {Ports: []*upv1.PortStatus{{Port: "access2", LinkUp: false}}}}
	for _, key := range []string{"ac-g/02:00:00:00:00:01", "ac-g/02:00:00:00:00:02"} {
		if got := r.establish(t, fe, "up2", key); got != "srg-2" {
			t.Fatalf("port down: placed in %q, want srg-2", got)
		}
	}
	// A report that carries another port says nothing of this one.
	r.store.status = map[string]*upv1.StatusReport{"up1": {Ports: []*upv1.PortStatus{{Port: "access0", LinkUp: false}, {Port: "access2", LinkUp: true}}}}
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:03"); got != "srg-1" {
		t.Fatalf("port up again: placed in %q, want srg-1", got)
	}
	// srg-2's active is not associated: srg-1 only. The frame comes
	// from up1, the one member that can punt.
	r.store.status = nil
	r.store.away = "up2"
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:04"); got != "srg-1" {
		t.Fatalf("active away: placed in %q, want srg-1", got)
	}
	// Neither can serve: refused by name, counted, no record.
	r.store.status = map[string]*upv1.StatusReport{"up1": {Ports: []*upv1.PortStatus{{Port: "access2", LinkUp: false}}}}
	f := r.punt(fe, "up1")
	err := f.Place("ac-g/02:00:00:00:00:05", "")
	if err == nil || !strings.Contains(err.Error(), "circuit ac-g has no resilience group that can serve") || !strings.Contains(err.Error(), "srg-1") || !strings.Contains(err.Error(), "srg-2") {
		t.Fatalf("none can serve: %v", err)
	}
	if _, err := f.Admit("ac-g/02:00:00:00:00:05", "02:00:00:00:00:05", Evidence{}, Credentials{}); err == nil {
		t.Fatal("an unplaced frame was admitted")
	}
	if n := r.p.counted()["place-refused"]; n != 2 {
		t.Fatalf("place-refused %d, want 2", n)
	}
	if _, live := r.live(t, journalv1.Kind_KIND_ADMISSION)["ac-g/02:00:00:00:00:05"]; live {
		t.Fatal("the refused attempt is on record")
	}
}

// LB-18, LB-25 (TR-459 4.5.47.1; ADR 0065 point 3): the reply to a
// subscriber leaves from its group's active member and names the
// group; the copy of a frame another member punted is dropped and
// counted, never answered, a first frame's included, whose placement
// is pending from the first copy to arrive so the active member's copy
// lands in the same group whatever the load has become in between.
func TestTheReplyLeavesFromTheGroupsActiveAndTheOtherPuntIsDropped(t *testing.T) {
	r, fe, inj := twoGroupRig(t)
	key := "ac-g/02:00:00:00:00:01"
	// The copy up2 punted arrives first: the rule says srg-1, whose
	// active is up1, so this copy is the other member's.
	f := r.punt(fe, "up2")
	if err := f.Place(key, ""); !errors.Is(err, ErrNotGroupsActive) {
		t.Fatalf("the first frame's copy from the other member: %v", err)
	}
	if n := r.p.counted()["punts-dropped-not-the-groups-active"]; n != 1 || len(inj.ups) != 0 {
		t.Fatalf("counter %d, %d frames injected", n, len(inj.ups))
	}
	// Another subscriber is installed in between: srg-1's active now
	// holds more than srg-2's, and the rule alone would say srg-2.
	if got := r.establish(t, fe, "up2", "ac-g/02:00:00:00:00:06"); got != "srg-2" {
		t.Fatalf("the subscriber in between placed in %q", got)
	}
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:08")
	// up1's copy of the first frame: the group that was pending for it.
	f = r.punt(fe, "up1")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("the active's copy: %v in %q", err, f.Group())
	}
	if got := f.Members(); len(got) != 2 {
		t.Fatalf("members %v", got)
	}
	if err := f.Reply([]byte{1}, "02:00:00:00:00:01"); err != nil {
		t.Fatal(err)
	}
	if inj.ups[0] != "up1" || inj.frames[0].GetSrgId() != "srg-1" {
		t.Fatalf("first reply through %s naming %q", inj.ups[0], inj.frames[0].GetSrgId())
	}
	// The attempt is a record with its group from the Admit.
	if _, err := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	if rec := r.live(t, journalv1.Kind_KIND_ADMISSION)[key]; rec.GetAdmission().GetResilienceGroup() != "srg-1" {
		t.Fatalf("admission record %v", rec)
	}
	// up2's copy of the next frame: dropped, counted.
	f2 := r.punt(fe, "up2")
	if err := f2.Place(key, ""); !errors.Is(err, ErrNotGroupsActive) {
		t.Fatalf("the other member's copy: %v", err)
	}
	if n := r.p.counted()["punts-dropped-not-the-groups-active"]; n != 2 {
		t.Fatalf("counter %d, want 2", n)
	}
	// up1's copy: placed in the same group though srg-2's active now
	// holds fewer sessions than it would after a commit elsewhere.
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:07")
	f3 := r.punt(fe, "up1")
	if err := f3.Place(key, ""); err != nil || f3.Group() != "srg-1" {
		t.Fatalf("the active's copy: %v in %q", err, f3.Group())
	}
	// A reply from a frame that did not arrive on the circuit (a relayed
	// server reply) and a frontend's own packet take the same path.
	if err := f3.Send(&cpriv1.CircuitRef{AcId: "ac-g"}, "02:00:00:00:00:01", []byte{2}); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Inject(Line{Circuit: "ac-g"}, "srg-2", "02:00:00:00:00:02", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, []byte{3}); err != nil {
		t.Fatal(err)
	}
	n := len(inj.ups)
	if inj.ups[n-2] != "up1" || inj.frames[n-2].GetSrgId() != "srg-1" || inj.ups[n-1] != "up2" || inj.frames[n-1].GetSrgId() != "srg-2" {
		t.Fatalf("send through %s naming %q, inject through %s naming %q", inj.ups[n-2], inj.frames[n-2].GetSrgId(), inj.ups[n-1], inj.frames[n-1].GetSrgId())
	}
}

// A group that names no active member (placement balanced) and has not
// been ordered yet, the moment between its commit and its first
// reconcile (contract.Serving): its first member forwards and every
// member's punt is taken, so nothing is dropped in that moment. A
// placement of nothing, which a circuit of a configuration stored
// before ADR 0149 with no group has, forwards through nobody.
func TestAGroupNotOrderedYetForwardsThroughItsFirstMember(t *testing.T) {
	pl := placement{group: "srg-b", members: []string{"up1", "up2"}}
	if pl.forwarding() != "up1" || !pl.isActive("up1") || !pl.isActive("up2") || pl.isActive("up3") {
		t.Fatalf("not ordered yet: forwarding %q, active up1 %v up2 %v up3 %v", pl.forwarding(), pl.isActive("up1"), pl.isActive("up2"), pl.isActive("up3"))
	}
	pl.active = "up2"
	if pl.forwarding() != "up2" || pl.isActive("up1") || !pl.isActive("up2") {
		t.Fatalf("ordered: forwarding %q", pl.forwarding())
	}
	var none placement
	if none.forwarding() != "" || none.isActive("up1") {
		t.Fatalf("a placement of nothing forwards through %q", none.forwarding())
	}
}

// ADR 0065 point 3, the record-first rule: a key with a session
// context, an attempt in flight or a group the protocol carried back is
// placed in that group whatever the load says; a carried group the
// circuit is not in is refused.
func TestPlaceFollowsTheRecordBeforeTheRule(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	// Three sessions on srg-1's active by way of the carried group (a
	// PPPoE cookie): the rule alone would have alternated.
	for i := 0; i < 3; i++ {
		key := "ac-g/02:00:00:00:01:0" + string(rune('1'+i))
		f := r.punt(fe, "up1")
		if err := f.Place(key, "srg-1"); err != nil || f.Group() != "srg-1" {
			t.Fatalf("carried: %v in %q", err, f.Group())
		}
		adm, err := f.Admit(key, key[len(key)-17:], Evidence{}, Credentials{})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, byte(20+i)), Bound: true}, pppoeFill); err != nil {
			t.Fatal(err)
		}
	}
	// An installed session: its record's group, with up1 at three
	// sessions and up2 at none.
	f := r.punt(fe, "up1")
	if err := f.Place("ac-g/02:00:00:00:01:01", ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("the session's record: %v in %q", err, f.Group())
	}
	// A carried group that is not the record's does not move it.
	f = r.punt(fe, "up1")
	if err := f.Place("ac-g/02:00:00:00:01:01", "srg-2"); err != nil || f.Group() != "srg-1" {
		t.Fatalf("carried against the record: %v in %q", err, f.Group())
	}
	// A carried group the circuit is not in.
	f = r.punt(fe, "up1")
	if err := f.Place("ac-g/02:00:00:00:01:09", "srg-9"); err == nil || !strings.Contains(err.Error(), "circuit ac-g is not in resilience-group srg-9") {
		t.Fatalf("an unknown carried group: %v", err)
	}
	// The record survives a restart of the core: a new pipeline over
	// the same journal resolves the session to its group.
	second := rigOver(t, r.ds, r.j, r.redis.Addr())
	second.store = r.store
	second.p.store = r.store
	// The stub indexes IPoE entities; the restore asks for these PPPoE
	// sessions by id and withdraws what the store lacks.
	for i := 0; i < 3; i++ {
		r.store.has[SessionID("ac-g/02:00:00:00:01:0"+string(rune('1'+i)))] = true
	}
	fe2 := &pppoeFrontend{}
	second.p.Register(fe2)
	if _, _, err := second.p.Restore(); err != nil {
		t.Fatal(err)
	}
	f = second.punt(fe2, "up1")
	if err := f.Place("ac-g/02:00:00:00:01:02", ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("after a restore: %v in %q", err, f.Group())
	}
	// And the load is recounted from the restored sessions: a new key
	// goes to srg-2, whose active has none.
	if f = second.placed(t, fe2, "up1", "ac-g/02:00:00:00:01:08", ""); f.Group() != "srg-2" {
		t.Fatalf("after a restore, a new key in %q", f.Group())
	}
}

// ADR 0065 point 2 (LB-4): one name pins the circuit's sessions to
// that group; a circuit in one group, or in none, is placed as before
// the session carried its group, a punt from any member answered
// through that member with no group named.
func TestACircuitInOneGroupBehavesAsBefore(t *testing.T) {
	r, fe := pppoeRig(t)
	inj := &recordingInjector{}
	r.p.injector = inj
	// One group, the frame from the backup member (a switchover's
	// window): placed, answered through the punting UP, unnamed.
	f := r.punt(fe, "up2")
	if err := f.Place("ac-g/02:00:00:00:00:01", ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("one group: %v in %q", err, f.Group())
	}
	if err := f.Reply([]byte{1}, "02:00:00:00:00:01"); err != nil || inj.ups[0] != "up2" || inj.frames[0].GetSrgId() != "" {
		t.Fatalf("one group: reply through %v naming %q (%v)", inj.ups, inj.frames[0].GetSrgId(), err)
	}
	if n := r.p.counted()["punts-dropped-not-the-groups-active"]; n != 0 {
		t.Fatalf("one group: %d punts dropped", n)
	}
	// The session carries its group all the same (4.4.3).
	if got := r.establish(t, fe, "up1", "ac-g/02:00:00:00:00:01"); got != "srg-1" {
		t.Fatalf("one group: placed in %q", got)
	}
	if e := r.store.entities[len(r.store.entities)-1].GetPppoeSession(); e == nil {
		t.Fatal("no entity")
	}
	// Two groups on the port and the circuit pinned to the second:
	// every session there, the load ignored, the punt from srg-2's
	// active alone answered once the session is on record.
	commit(t, r.ds, secondGroup)
	commit(t, r.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-g", "resilience-groups": ["srg-2"]}}]}}}`)
	for _, key := range []string{"ac-g/02:00:00:00:00:02", "ac-g/02:00:00:00:00:03"} {
		if got := r.establish(t, fe, "up2", key); got != "srg-2" {
			t.Fatalf("pinned: placed in %q", got)
		}
	}
	// The session placed before the pin keeps its record's group as
	// long as the port's groups hold it... here the circuit no longer
	// names srg-1, so it resolves to the circuit's one candidate.
	v := r.p.view()
	if got := v.placementOf("ac-g", "srg-1").group; got != "srg-2" {
		t.Fatalf("a record naming a group the circuit left resolves to %q", got)
	}
}

// ADR 0065 point 5 (LB-15; rfc2869 5.18): of the pools a profile names
// the one bound to the session's group is the session's, else the one
// bound to none; a pool the Accept names that is bound to another group
// refuses the admission by name; and a returning client whose bound
// lease lies in a group's pool is placed in that group (rfc2131 4.3.2,
// DH4-29).
func TestPoolsFollowTheSessionsGroup(t *testing.T) {
	groupOf := map[string]string{"a": "srg-1", "b": "srg-2", "loose": ""}
	pick := func(names []string, group string) string {
		return PickPool(names, group, func(n string) string { return groupOf[n] })
	}
	for _, c := range []struct {
		names []string
		group string
		want  string
	}{
		{[]string{"a", "b"}, "srg-1", "a"},
		{[]string{"a", "b"}, "srg-2", "b"},
		{[]string{"a", "loose"}, "srg-2", "loose"},
		{[]string{"loose", "a"}, "srg-1", "a"},
		{[]string{"a", "b"}, "", ""},
		{[]string{"loose"}, "", "loose"},
		{[]string{"a"}, "srg-2", ""},
		{nil, "srg-1", ""},
	} {
		if got := pick(c.names, c.group); got != c.want {
			t.Errorf("pick %v for %q: %q, want %q", c.names, c.group, got, c.want)
		}
	}

	r, fe := framedRig(t)
	commit(t, r.ds, secondGroup)
	commit(t, r.ds, `{"subscriber-management": {"ipv4-pools": {"ipv4-pool": [{"name": "homes2", "config": {"name": "homes2", "prefix": "10.1.2.0/24", "resilience-group": "srg-2"}}]},
	  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "ipv4-pool": ["homes", "homes2"]}}]}}}`)
	v := r.p.view()
	if got := v.profilePool("ipv4-pool", v.profilePools["homes"].ipv4, "srg-2"); got != "homes2" {
		t.Fatalf("the profile's pool for srg-2: %q", got)
	}
	// An Accept naming srg-2's pool for a session placed in srg-1.
	r.auth.res = AuthResult{IPv4Pool: "homes2"}
	f := r.punt(fe, "up1")
	key := "ac-g/02:00:00:00:00:01"
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("place: %v in %q", err, f.Group())
	}
	_, err := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err == nil || !strings.Contains(err.Error(), "ipv4 pool homes2 is bound to resilience-group srg-2 and the session is placed in srg-1") {
		t.Fatalf("a pool of another group: %v", err)
	}
	if n := r.p.counted()["pool-of-another-group-refused"]; n != 1 {
		t.Fatalf("counter %d", n)
	}
	if _, live := r.live(t, journalv1.Kind_KIND_ADMISSION)[key]; live {
		t.Fatal("the refused attempt is on record")
	}
	// The same Accept for a pool bound to no group, and for the group's
	// own, is admitted.
	for _, pool := range []string{"loose", "homes"} {
		r.auth.res = AuthResult{IPv4Pool: pool}
		f = r.punt(fe, "up1")
		if _, err := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil {
			t.Fatalf("pool %s: %v", pool, err)
		}
		f.Abandon(key)
	}
	// The placed frame's allocator stamps the group on a request.
	rec := &recordingAllocator{stubAllocator: r.alloc}
	r.p.allocator = rec
	f = r.punt(fe, "up2")
	if err := f.Place(key, "srg-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Allocator().Offer(AddressRequest{Key: key}, nil, t0); err != nil || rec.last.ResilienceGroup != "srg-2" {
		t.Fatalf("the request's group %q (%v)", rec.last.ResilienceGroup, err)
	}
	// A grant and an on-link question select a pool as an offer does.
	rec.last = AddressRequest{}
	if _, err := f.Allocator().Grant(AddressRequest{Key: key}, Grant{}, t0); err != nil || rec.last.Key != key || rec.last.ResilienceGroup != "srg-2" {
		t.Fatalf("the grant's request %+v (%v)", rec.last, err)
	}
	rec.last = AddressRequest{}
	if f.Allocator().OnLink6(AddressRequest{Key: key}, net.ParseIP("2001:db8::1")); rec.last.Key != key || rec.last.ResilienceGroup != "srg-2" {
		t.Fatalf("the on-link question's request %+v", rec.last)
	}
	// A bound lease in srg-2's pool: the key goes to srg-2 though the
	// rule says srg-1 (no sessions anywhere, ties to the first name).
	r.p.allocator = r.alloc
	returning := "ac-g/02:00:00:00:00:02"
	r.alloc.bound[returning] = Binding{Address: net.IPv4(10, 1, 2, 9), Pool: "homes2", Bound: true}
	f = r.punt(fe, "up2")
	if err := f.Place(returning, ""); err != nil || f.Group() != "srg-2" {
		t.Fatalf("a returning lease: %v in %q", err, f.Group())
	}
	// A lease merely offered, or from a pool bound to no group, says
	// nothing: the rule, which now sees two subscribers on their way to
	// srg-2 and none to srg-1.
	offered := "ac-g/02:00:00:00:00:03"
	r.alloc.bound[offered] = Binding{Address: net.IPv4(10, 1, 2, 10), Pool: "homes2"}
	f = r.punt(fe, "up1")
	if err := f.Place(offered, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("an offered lease: %v in %q", err, f.Group())
	}
}

// ADR 0065 point 3 under a burst (LB-8: the UPs' current load): the
// subscribers on their way to a session count with the installed ones,
// so the first frames of many subscribers arriving before any of them
// is installed split between the groups instead of all taking the one
// the installed sessions alone would name; a subscriber's second frame
// stays in its group whatever the load has become; an attempt that
// ends, and one that goes quiet, give their share back.
// The punt workers place different subscribers at the same instant
// (the nightly's tests/43 landed four and two of six): the choice and
// its pending entry are one step, so the split is even whatever the
// interleaving.
func TestFirstFramesPlacedAtTheSameInstantAreSplitEvenly(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	const n = 64
	frames := make([]*FrameContext, n)
	for i := range frames {
		frames[i] = r.punt(fe, "up1")
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, f := range frames {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// srg-2's copies are refused here (up1 is not its active);
			// the placement is pending all the same.
			if err := f.Place(fmt.Sprintf("ac-g/02:00:00:00:04:%02x", i), ""); err != nil && !errors.Is(err, ErrNotGroupsActive) {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	groups := map[string]int{}
	r.p.mu.Lock()
	for _, pend := range r.p.pending {
		groups[pend.group]++
	}
	r.p.mu.Unlock()
	if groups["srg-1"] != n/2 || groups["srg-2"] != n/2 {
		t.Fatalf("%d first frames placed together: %v", n, groups)
	}
}

func TestABurstOfFirstFramesIsSplitBetweenTheGroups(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	key := func(i int) string { return "ac-g/02:00:00:00:02:0" + string(rune('0'+i)) }
	groups := map[string]int{}
	placed := map[string]string{}
	for i := 0; i < 8; i++ {
		f := r.placed(t, fe, "up1", key(i), "")
		groups[f.Group()]++
		placed[key(i)] = f.Group()
	}
	if groups["srg-1"] != 4 || groups["srg-2"] != 4 {
		t.Fatalf("eight first frames with nothing installed: %v", groups)
	}
	// Each subscriber's next frame, from its group's active member, is
	// its own group's still.
	for i := 0; i < 8; i++ {
		up := "up1"
		if placed[key(i)] == "srg-2" {
			up = "up2"
		}
		f := r.punt(fe, up)
		if err := f.Place(key(i), ""); err != nil || f.Group() != placed[key(i)] {
			t.Fatalf("%s: second frame %v in %q, first in %q", key(i), err, f.Group(), placed[key(i)])
		}
	}
	// Two of srg-1's attempts end (an abandoned admission): the next
	// two subscribers take their place.
	ended := 0
	for i := 0; i < 8 && ended < 2; i++ {
		if placed[key(i)] == "srg-1" {
			r.p.endAdmission(key(i))
			ended++
		}
	}
	for _, k := range []string{"ac-g/02:00:00:00:03:01", "ac-g/02:00:00:00:03:02"} {
		f := r.punt(fe, "up1")
		if err := f.Place(k, ""); err != nil || f.Group() != "srg-1" {
			t.Fatalf("after two attempts ended: %s in %q (%v)", k, f.Group(), err)
		}
	}
	// Every attempt goes quiet: past the bound nothing weighs, and a
	// subscriber that returns after it is placed afresh.
	r.now = r.now.Add(pendingPlacementLife)
	r.p.Tick(r.now)
	r.p.mu.Lock()
	left := len(r.p.pending)
	r.p.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d pending placements outlived the bound", left)
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 0 || load["up2"] != 0 {
		t.Fatalf("the load after the bound: %v", load)
	}
}

// A session admitted before the record carried its group names none.
// While its circuit is in one group the restore writes that group to
// the record, so the name is there before a second group joins the
// port and the session keeps resolving to its own (LB-23).
func TestRestoreRecordsTheGroupOfASessionAdmittedBeforeTheRecordCarriedIt(t *testing.T) {
	r, fe := pppoeRig(t)
	key := "ac-g/02:00:00:00:00:01"
	r.establish(t, fe, "up1", key)
	id := SessionID(key)
	// The record as an earlier build wrote it.
	old := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	old.ResilienceGroup = ""
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: old}}); err != nil {
		t.Fatal(err)
	}
	second := rigOver(t, r.ds, r.j, r.redis.Addr())
	second.p.store = r.store
	r.store.has[id] = true
	fe2 := &pppoeFrontend{}
	second.p.Register(fe2)
	if n, _, err := second.p.Restore(); err != nil || n != 1 {
		t.Fatalf("restore: %d sessions, %v", n, err)
	}
	if got := second.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext().GetResilienceGroup(); got != "srg-1" {
		t.Fatalf("the restored record's group %q", got)
	}
	// A second group joins the port: the session is still srg-1's, a
	// frame of it from srg-2's active is the other group's copy, and a
	// new subscriber goes to srg-2, whose active holds none.
	commit(t, second.ds, secondGroup)
	f := second.punt(fe2, "up2")
	if err := f.Place(key, ""); !errors.Is(err, ErrNotGroupsActive) {
		t.Fatalf("the restored session's frame from the other member: %v", err)
	}
	f = second.punt(fe2, "up1")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("the restored session: %v in %q", err, f.Group())
	}
	if f = second.placed(t, fe2, "up1", "ac-g/02:00:00:00:00:02", ""); f.Group() != "srg-2" {
		t.Fatalf("a new subscriber in %q", f.Group())
	}
}

// recordingAllocator keeps the last Offer's request.
type recordingAllocator struct {
	*stubAllocator
	last AddressRequest
}

func (a *recordingAllocator) Offer(req AddressRequest, hint net.IP, until time.Time) (Binding, error) {
	a.last = req
	return Binding{}, nil
}

func (a *recordingAllocator) Grant(req AddressRequest, g Grant, until time.Time) (Binding, error) {
	a.last = req
	return Binding{}, nil
}

func (a *recordingAllocator) OnLink6(req AddressRequest, addr net.IP) (onLink, known bool) {
	a.last = req
	return false, false
}

// placingAllocator runs during once inside its next Lookup: the point
// of Place between its read of the key's pending placement and the
// rule, where another punt worker's copy of the same frame can land.
type placingAllocator struct {
	*stubAllocator
	during func()
}

func (a *placingAllocator) Lookup(key string) (Binding, bool) {
	if during := a.during; during != nil {
		a.during = nil
		during()
	}
	return a.stubAllocator.Lookup(key)
}

// pendingGroups is the group of every pending placement by key.
func (r *rig) pendingGroups() map[string]string {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	out := map[string]string{}
	for key, pend := range r.p.pending {
		out[key] = pend.group
	}
	return out
}

// ADR 0065 point 3 (LB-25), chooseAndHold: the key's pending placement
// is read again under the rule's lock, since the other member's copy of
// the same first frame may have been placed since Place looked. That
// copy is dropped as not its group's active and weighs on the load, so
// a choice made afresh for the active member's copy would name the
// other group and drop it too: the subscriber's first frame would be
// answered by nobody.
func TestACopyPlacedWhilePlaceLookedHoldsTheOtherCopyToItsGroup(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	key := "ac-g/02:00:00:00:05:01"
	mine, others := r.punt(fe, "up1"), r.punt(fe, "up2")
	var otherErr error
	r.p.allocator = &placingAllocator{stubAllocator: r.alloc, during: func() { otherErr = others.Place(key, "") }}
	if err := mine.Place(key, ""); err != nil || mine.Group() != "srg-1" {
		t.Fatalf("the active member's copy: %v in %q", err, mine.Group())
	}
	if !errors.Is(otherErr, ErrNotGroupsActive) {
		t.Fatalf("the other member's copy, placed in between: %v", otherErr)
	}
	if pend := r.pendingGroups(); len(pend) != 1 || pend[key] != "srg-1" {
		t.Fatalf("pending placements %v", pend)
	}
	// One subscriber on its way, counted once.
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 1 || load["up2"] != 0 {
		t.Fatalf("load %v", load)
	}
}

// ADR 0065 point 3, pendingPlacement: a placement no frame refreshed
// for pendingPlacementLife holds its subscriber to nothing, also before
// the timer has dropped it. The subscriber that returns is placed by
// the rule afresh, and its own dead attempt is out of the load the rule
// reads: on an empty port the tie goes to the first name again, where
// the stale entry counted against srg-1 would have named srg-2 (osvbng
// #513).
func TestAStalePendingPlacementDoesNotWeighOnItsOwnSubscribersReturn(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	key := "ac-g/02:00:00:00:06:01"
	if f := r.placed(t, fe, "up1", key, ""); f.Group() != "srg-1" {
		t.Fatalf("first placed in %q", f.Group())
	}
	r.now = r.now.Add(pendingPlacementLife)
	f := r.punt(fe, "up1")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("the returning subscriber: %v in %q", err, f.Group())
	}
	if pend := r.pendingGroups(); len(pend) != 1 || pend[key] != "srg-1" {
		t.Fatalf("pending placements %v", pend)
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 1 || load["up2"] != 0 {
		t.Fatalf("load %v", load)
	}
}

// placePending (ADR 0065 point 3): a stale placement the timer has not
// dropped yet is replaced, not refreshed, when the subscriber's next
// frame carries another group. The entry moves to that group and the
// load moves with it: the dead attempt leaves srg-1's member and the
// new one enters srg-2's, counted once.
func TestAStalePendingPlacementIsReplacedWhenTheNextFrameCarriesAnotherGroup(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	key := "ac-g/02:00:00:00:06:02"
	if f := r.placed(t, fe, "up1", key, ""); f.Group() != "srg-1" {
		t.Fatalf("first placed in %q", f.Group())
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 1 || load["up2"] != 0 {
		t.Fatalf("load before %v", load)
	}
	r.now = r.now.Add(pendingPlacementLife)
	if f := r.placed(t, fe, "up2", key, "srg-2"); f.Group() != "srg-2" {
		t.Fatalf("the frame that carries srg-2 placed in %q", f.Group())
	}
	if pend := r.pendingGroups(); len(pend) != 1 || pend[key] != "srg-2" {
		t.Fatalf("pending placements %v", pend)
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 0 || load["up2"] != 1 {
		t.Fatalf("load after %v", load)
	}
}

// sessionLoad (ADR 0065 point 3; ADR 0067 point 8): the load is valid
// for one view generation and is recounted on the first read after a
// group edit, the subscribers on their way with it. A pending placement
// of srg-1 weighs on the member that forwards for srg-1 now, not on the
// one that did when the frame was placed.
func TestTheLoadIsRecountedWithThePendingPlacementsAfterAGroupEdit(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	if f := r.placed(t, fe, "up1", "ac-g/02:00:00:00:07:01", ""); f.Group() != "srg-1" {
		t.Fatalf("placed in %q", f.Group())
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 1 || load["up2"] != 0 {
		t.Fatalf("load before the edit %v", load)
	}
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 0 || load["up2"] != 1 {
		t.Fatalf("load after the edit %v", load)
	}
}

// placementOf (ADR 0065; rule 8a): a session whose record names no
// group on a circuit that is in several is placed nowhere, nothing is
// guessed. The restore leaves such a record as it is (recordGroups
// writes a group only while the circuit has exactly one), no member
// forwards for the session, and it weighs on no member's load.
func TestASessionWithNoGroupOnACircuitInSeveralIsPlacedNowhere(t *testing.T) {
	r, fe := pppoeRig(t)
	key := "ac-g/02:00:00:00:00:01"
	r.establish(t, fe, "up1", key)
	id := SessionID(key)
	// The record as a build before the record carried the group wrote
	// it, and a second group on the port before the next start.
	old := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	old.ResilienceGroup = ""
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: old}}); err != nil {
		t.Fatal(err)
	}
	commit(t, r.ds, secondGroup)
	second := rigOver(t, r.ds, r.j, r.redis.Addr())
	second.p.store = r.store
	r.store.has[id] = true
	second.p.Register(&pppoeFrontend{})
	if n, _, err := second.p.Restore(); err != nil || n != 1 {
		t.Fatalf("restore: %d sessions, %v", n, err)
	}
	sc := second.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	if got := sc.GetResilienceGroup(); got != "" {
		t.Fatalf("a group was guessed for the record: %q", got)
	}
	v := second.p.view()
	if pl := v.placementFor(sc); pl.group != "" || pl.forwarding() != "" || len(pl.members) != 0 || pl.isActive("up1") || pl.isActive("up2") {
		t.Fatalf("placed at %+v", pl)
	}
	if load := second.p.activeSessions(v); len(load) != 0 {
		t.Fatalf("the session weighs on a member: %v", load)
	}
	// What the operator sees of it (vbng #513): the one row of the
	// session counts with neither a group nor a forwarding member.
	if n := second.p.sessionCounts()[sessionCount{status: "ESTABLISHED", protocol: sc.GetAccessProtocol()}]; n != 1 {
		t.Fatalf("session counts %v", second.p.sessionCounts())
	}
}

// recordGroups (vbng #485, LB-23): a write of the group the journal
// refuses does not fail the restore. The session resolves to its
// circuit's one group meanwhile, and the next start writes the record.
func TestRestoreSurvivesAJournalThatRefusesTheGroupsRecord(t *testing.T) {
	r, fe := pppoeRig(t)
	key := "ac-g/02:00:00:00:00:01"
	r.establish(t, fe, "up1", key)
	id := SessionID(key)
	old := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	old.ResilienceGroup = ""
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: old}}); err != nil {
		t.Fatal(err)
	}
	r.store.has[id] = true
	second := rigOver(t, r.ds, r.j, r.redis.Addr())
	second.p.store = r.store
	refusing := &halfJournal{Journal: r.j}
	second.p.j = refusing
	fe2 := &pppoeFrontend{}
	second.p.Register(fe2)
	if n, withdrawn, err := second.p.Restore(); err != nil || n != 1 || withdrawn != 0 {
		t.Fatalf("restore over a refusing journal: %d sessions, %d withdrawn, %v", n, withdrawn, err)
	}
	if refusing.seen != 1 {
		t.Fatalf("%d writes tried, want the one of the group", refusing.seen)
	}
	if got := second.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext().GetResilienceGroup(); got != "" {
		t.Fatalf("the refused write is on record: %q", got)
	}
	// The context in memory keeps the group, so the next write of it
	// for any reason puts the group on record (vbng #513).
	if got := second.p.sessions[id].sc.GetResilienceGroup(); got != "srg-1" {
		t.Fatalf("the context in memory names %q", got)
	}
	f := second.punt(fe2, "up1")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("the session meanwhile: %v in %q", err, f.Group())
	}
	// The next start, the journal taking writes again.
	third := rigOver(t, r.ds, r.j, r.redis.Addr())
	third.p.store = r.store
	third.p.Register(&pppoeFrontend{})
	if n, _, err := third.p.Restore(); err != nil || n != 1 {
		t.Fatalf("the next restore: %d sessions, %v", n, err)
	}
	if got := third.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext().GetResilienceGroup(); got != "srg-1" {
		t.Fatalf("the record after the next start: %q", got)
	}
}

// bindingGroup (ADR 0038 point 4: a pool is one group's; ADR 0065
// point 3, the record's last step): a returning client whose bound
// IPv6 arm lies in a group's pool is placed in that group, as one with
// a bound IPv4 lease is. An IPv4 arm merely offered from another
// group's pool says nothing.
func TestABoundIPv6ArmPlacesTheKeyInItsPoolsGroup(t *testing.T) {
	r, fe := framedRig(t)
	commit(t, r.ds, secondGroup)
	commit(t, r.ds, `{"subscriber-management": {"pd-pools": {"pd-pool": [{"name": "pd2", "config": {"name": "pd2", "prefix": "2001:db8:200::/40", "resilience-group": "srg-2"}}]}}}`)
	offered := Binding{Address: net.IPv4(10, 1, 1, 9), Pool: "homes"}
	bound := offered
	bound.PD = &Lease6{Pool: "pd2", Bound: true}
	v := r.p.view()
	if got := v.bindingGroup(bound); got != "srg-2" {
		t.Fatalf("the group of a bound prefix in pd2: %q", got)
	}
	if got := v.bindingGroup(Binding{Address: net.IPv4(10, 1, 1, 9), Pool: "homes", PD: &Lease6{Pool: "pd2"}}); got != "" {
		t.Fatalf("the group of arms merely offered: %q", got)
	}
	// Nothing is installed or on its way, so the rule alone says srg-1
	// (ties to the first name): the lease is what names srg-2.
	key := "ac-g/02:00:00:00:08:01"
	r.alloc.bound[key] = bound
	f := r.punt(fe, "up2")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-2" {
		t.Fatalf("a returning prefix: %v in %q", err, f.Group())
	}
}

// design/vxlan.md "The tree", ADR 0028 point 2: a circuit inside a VXLAN
// terminator is in the groups whose members list the terminator as a
// logical port, its name read exactly as a port's, so placement (ADR
// 0065) is unchanged; it is the parent the hierarchy gate reads too.
func TestACircuitInsideATerminatorIsPlacedByItsTerminatorAsByAPort(t *testing.T) {
	var a accessView
	err := json.Unmarshal([]byte(`{"circuits": {"circuit": [
	    {"config": {"id": "ac-vx"}, "handover": {"config": {"vxlan-terminator": "vx1"}}},
	    {"config": {"id": "ac-p"}, "handover": {"config": {"port": "access0"}}}]},
	  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"},
	    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0", "vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0", "vx1"]}}]}}]}}`), &a)
	if err != nil {
		t.Fatal(err)
	}
	cands, _ := a.candidates(nil)
	for _, ac := range []string{"ac-vx", "ac-p"} {
		c := cands[ac]
		if len(c) != 1 || c[0].group != "srg-1" || c[0].active != "up2" || len(c[0].members) != 2 {
			t.Fatalf("%s: %v", ac, c)
		}
	}
	if a.Circuits.Circuit[0].parent() != "vx1" || a.Circuits.Circuit[1].parent() != "access0" {
		t.Fatalf("parents %q, %q", a.Circuits.Circuit[0].parent(), a.Circuits.Circuit[1].parent())
	}
}

// CircuitGroups is what another module's verifier reads: every
// circuit's candidates by name, a circuit in no group absent.
func TestCircuitGroupsNamesTheCandidates(t *testing.T) {
	r, _ := pppoeRig(t)
	commit(t, r.ds, secondGroup)
	tree, _ := r.ds.Running()
	got := CircuitGroups(tree)
	if g := got["ac-g"]; len(g) != 2 || g[0] != "srg-1" || g[1] != "srg-2" {
		t.Fatalf("ac-g: %v", g)
	}
	if g := got["ac-1"]; len(g) != 1 || g[0] != "srg-0" {
		t.Fatalf("ac-1 names no group and its port is in srg-0 alone: %v", got)
	}
	commit(t, r.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-g", "resilience-groups": ["srg-2"]}}]}}}`)
	tree, _ = r.ds.Running()
	if g := CircuitGroups(tree)["ac-g"]; len(g) != 1 || g[0] != "srg-2" {
		t.Fatalf("ac-g pinned: %v", g)
	}
}

// ADR 0067 point 7 (SWR-18): the pipeline follows the member that
// serves a group by the CP's orders, not the configured leaf. While a
// switchover of srg-1 onto up2 is held (the leaf says up2, the CP has
// requested nothing and up1 still holds the role) a session of srg-1
// is answered through up1, up2's copy of its frames is still the other
// member's, and the load and the session counts stay with up1; when
// the order runs, with no configuration generation, all of it moves.
func TestThePipelineFollowsTheMemberThatServesNotTheConfiguredLeaf(t *testing.T) {
	r, fe, inj := twoGroupRig(t)
	active, backup := upv1.Srg_REQUESTED_STATE_ACTIVE, upv1.Srg_REQUESTED_STATE_BACKUP
	r.store.requested = map[string]upv1.Srg_RequestedState{
		"up1/srg-1": active, "up2/srg-1": backup, "up1/srg-2": backup, "up2/srg-2": active,
	}
	r.store.orders++
	key := "ac-g/02:00:00:00:00:01"
	if got := r.establish(t, fe, "up1", key); got != "srg-1" {
		t.Fatalf("placed in %q", got)
	}
	served := func(want string) {
		t.Helper()
		f := r.punt(fe, want)
		if err := f.Place(key, ""); err != nil {
			t.Fatalf("the serving member's copy: %v", err)
		}
		if err := f.Reply([]byte{1}, "02:00:00:00:00:01"); err != nil {
			t.Fatal(err)
		}
		if up := inj.ups[len(inj.ups)-1]; up != want {
			t.Fatalf("reply through %s, want %s", up, want)
		}
		other := "up1"
		if want == "up1" {
			other = "up2"
		}
		if err := r.punt(fe, other).Place(key, ""); !errors.Is(err, ErrNotGroupsActive) {
			t.Fatalf("the other member's copy: %v", err)
		}
		if counts := r.p.sessionCounts(); counts[sessionCount{"ESTABLISHED", "PPPOE", "srg-1", want}] != 1 {
			t.Fatalf("session counts %v, want srg-1 on %s", counts, want)
		}
		if load := r.p.activeSessions(r.p.view()); load[want] != 1 || load[other] != 0 {
			t.Fatalf("load %v, want the session on %s", load, want)
		}
	}
	served("up1")

	// The operator's commit, held: the configuration names up2.
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	served("up1")

	// The order runs: up2 requested ACTIVE, then up1 BACKUP.
	r.store.requested["up2/srg-1"] = active
	r.store.orders++
	served("up2")
	r.store.requested["up1/srg-1"] = backup
	r.store.orders++
	served("up2")
}

// Unplace (pendingPlacement: dropped when the attempt ends; osvbng
// #513): an attempt placed and refused before the Authenticate stage
// gives its placement back and weighs on its group no longer; the
// placement of a key with an admission in flight is that attempt's and
// stays.
func TestUnplaceGivesBackAPlacementNoAdmissionHolds(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	refused := "ac-g/02:00:00:00:08:01"
	f := r.placed(t, fe, "up1", refused, "")
	if pend := r.pendingGroups(); pend[refused] != "srg-1" {
		t.Fatalf("pending placements %v", pend)
	}
	f.Unplace(refused)
	if pend := r.pendingGroups(); len(pend) != 0 {
		t.Fatalf("pending placements after the refusal %v", pend)
	}
	if load := r.p.activeSessions(r.p.view()); load["up1"] != 0 || load["up2"] != 0 {
		t.Fatalf("load after the refusal %v", load)
	}

	admitted := "ac-g/02:00:00:00:08:02"
	f = r.placed(t, fe, "up1", admitted, "")
	if _, err := f.Admit(admitted, admitted[len(admitted)-17:], Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	f.Unplace(admitted)
	if pend := r.pendingGroups(); len(pend) != 1 || pend[admitted] != "srg-1" {
		t.Fatalf("the placement of an admission in flight: %v", pend)
	}
}

// ADR 0065 point 3, the record's order: an attempt whose record names
// a group its circuit no longer has cannot go on there, so its next
// frame is placed as a first frame is, and the session's record
// carries the group it was installed in, not the one the attempt began
// in (vbng #513: a configuration change in mid-exchange moves the
// attempt, by intent).
func TestAnAttemptWhoseGroupLeftItsCircuitIsPlacedAfresh(t *testing.T) {
	r, fe, _ := twoGroupRig(t)
	key := "ac-g/02:00:00:00:09:01"
	mac := key[len(key)-17:]
	f := r.placed(t, fe, "up1", key, "")
	if _, err := f.Admit(key, mac, Evidence{}, Credentials{}); err != nil || f.Group() != "srg-1" {
		t.Fatalf("admit: %v in %q", err, f.Group())
	}
	commit(t, r.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-g", "resilience-groups": ["srg-2"]}}]}}}`)
	f = r.punt(fe, "up2")
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-2" {
		t.Fatalf("the attempt's next frame: %v in %q", err, f.Group())
	}
	adm, err := f.Admit(key, mac, Evidence{}, Credentials{})
	if err != nil || adm.ResilienceGroup != "srg-2" {
		t.Fatalf("the admission again: %v in %q", err, adm.ResilienceGroup)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	if got := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key)].GetSessionContext().GetResilienceGroup(); got != "srg-2" {
		t.Fatalf("the session's record names %q", got)
	}
}
