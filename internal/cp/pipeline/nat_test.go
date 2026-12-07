// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// A pool in the default instance and a service profile naming it,
// committed over the rig's document; "homes" keeps "basic" (no pool),
// so a translated session is one whose Accept names "translated".
const natDocument = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "nat": {"pools": {"pool": [
    {"config": {"name": "cgn-1", "id": 1, "outside-network-instance": "default", "block-size": 256, "max-blocks-per-subscriber": 2, "max-sessions-per-subscriber": 2000, "max-sessions": 100000},
     "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "10.1.1.0/24", "network-instance": "default"}}]},
     "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "100.64.0.0/30"}}]}},
    {"config": {"name": "cgn-2", "id": 2, "outside-network-instance": "default", "block-size": 256, "max-sessions-per-subscriber": 2000, "max-sessions": 100000},
     "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "10.1.1.0/24", "network-instance": "default"}}]},
     "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "100.64.1.0/30"}}]}}]}},
  "subscriber-management": {"service-profiles": {"service-profile": [
    {"config": {"name": "translated"}, "nat": {"config": {"pool": "cgn-1"}}}]}}
}`

// stubNat is the services stage's allocator in the tests: one block
// per call from a counter, the mapping by session id, the calls
// recorded.
type stubNat struct {
	mappings  map[string]*upv1.NatMapping
	next      uint32
	exhausted bool
	calls     []string
}

func newStubNat() *stubNat { return &stubNat{mappings: map[string]*upv1.NatMapping{}, next: 1024} }

func (s *stubNat) block(outside string) *upv1.NatBlock {
	b := &upv1.NatBlock{OutsideIp: outside, PortStart: s.next, PortEnd: s.next + 255}
	s.next += 256
	return b
}

func (s *stubNat) outside(pool string) string {
	if pool == "cgn-2" {
		return "100.64.1.1"
	}
	return "100.64.0.1"
}

func (s *stubNat) Allocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	s.calls = append(s.calls, "allocate "+pool+" "+inside)
	if m, ok := s.mappings[sessionID]; ok {
		return m, nil
	}
	if s.exhausted {
		return nil, fmt.Errorf("pool %s: %w", pool, ErrNatPoolExhausted)
	}
	m := &upv1.NatMapping{Id: sessionID, PoolId: pool, InsideIp: inside, SessionId: sessionID, AcId: circuit, NetworkInstance: instance,
		Blocks: []*upv1.NatBlock{s.block(s.outside(pool))}}
	s.mappings[sessionID] = m
	return m, nil
}

func (s *stubNat) Reallocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	s.calls = append(s.calls, "reallocate "+pool+" "+inside)
	if s.exhausted {
		return nil, fmt.Errorf("pool %s: %w", pool, ErrNatPoolExhausted)
	}
	delete(s.mappings, sessionID)
	return s.Allocate(pool, instance, inside, sessionID, circuit)
}

func (s *stubNat) Extend(sessionID string) (*upv1.NatMapping, error) {
	s.calls = append(s.calls, "extend "+sessionID)
	m, ok := s.mappings[sessionID]
	if !ok || s.exhausted {
		return nil, fmt.Errorf("%w", ErrNatPoolExhausted)
	}
	m.Blocks = append(m.Blocks, s.block(m.Blocks[0].GetOutsideIp()))
	return m, nil
}

func (s *stubNat) Release(sessionID string) {
	if _, ok := s.mappings[sessionID]; ok {
		s.calls = append(s.calls, "release "+sessionID)
	}
	delete(s.mappings, sessionID)
}

func (s *stubNat) Lookup(sessionID string) (*upv1.NatMapping, bool) {
	m, ok := s.mappings[sessionID]
	return m, ok
}

func (s *stubNat) RecordPortsExhausted(sessionID string, protocol uint32) {
	s.calls = append(s.calls, fmt.Sprintf("ports-exhausted %s proto %d", sessionID, protocol))
}

func (s *stubNat) RecordQuota(sessionID string, protocol uint32) {
	s.calls = append(s.calls, fmt.Sprintf("quota %s proto %d", sessionID, protocol))
}

func natRig(t *testing.T) (*rig, *stubNat) {
	t.Helper()
	r := newRig(t)
	commit(t, r.ds, natDocument)
	n := newStubNat()
	r.p.SetNatAllocator(n)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}}
	return r, n
}

// natEntities is every NatMapping entity the store received, in order.
func natEntities(s *stubStore) []*upv1.NatMapping {
	var out []*upv1.NatMapping
	for _, e := range s.entities {
		if m := e.GetNatMapping(); m != nil {
			out = append(out, m)
		}
	}
	return out
}

func natDeletions(s *stubStore) int {
	n := 0
	for _, d := range s.deletions {
		if d.GetEntityType() == natMappingType {
			n++
		}
	}
	return n
}

// CGN-8, CGN-9, CGN-19 (ADR 0062 point 8): a session whose profile names
// a pool is allocated a block at Commit and the NatMapping is installed
// in the one Apply beside the session entity, with the session's id,
// circuit, instance and address; a renewal re-asserts without a second
// allocation; a session whose profile names no pool gets none; the
// Accept's Veesix-Nat-Pool wins over the profile's pool (point 10).
func TestCommitEmitsNatMapping(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	ms := natEntities(r.store)
	if len(ms) != 1 || ms[0].GetId() != id || ms[0].GetPoolId() != "cgn-1" || ms[0].GetInsideIp() != "10.1.1.11" || ms[0].GetAcId() != "ac-1" || len(ms[0].GetBlocks()) != 1 {
		t.Fatalf("mapping entities %v", ms)
	}
	if r.store.applies != 1 {
		t.Fatalf("the session and its mapping took %d applies, want one", r.store.applies)
	}
	// The mapping and the session ride the same Apply, the mapping
	// first: a session programmed before its mapping would forward its
	// first packets untranslated.
	if last := r.store.entities[len(r.store.entities)-1]; last.GetIpoeSession() == nil || r.store.entities[len(r.store.entities)-2].GetNatMapping() == nil {
		t.Fatalf("the apply's entities: %v", r.store.entities)
	}
	// A renewal: the same entities, no second allocation.
	f := r.frame("ac-1")
	adm, err := f.Admit(sc.GetSubscriberKey(), sc.GetMacAddress(), Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	bind, _ := r.alloc.Lookup(sc.GetSubscriberKey())
	if err := f.Commit(adm, bind, noFill); err != nil {
		t.Fatal(err)
	}
	if len(natEntities(r.store)) != 2 || len(n.mappings) != 1 || strings.Count(strings.Join(n.calls, ","), "allocate") != 1 {
		t.Fatalf("renewal: entities %d mappings %d calls %v", len(natEntities(r.store)), len(n.mappings), n.calls)
	}
	// No pool, no mapping.
	r.bound(t, 2, "bob", AuthResult{})
	if len(n.mappings) != 1 || len(natEntities(r.store)) != 2 {
		t.Fatalf("an untranslated session allocated: %v", n.calls)
	}
	// The Accept's pool over the profile's.
	sc3 := r.bound(t, 3, "carol", AuthResult{ServiceProfile: "translated", NatPool: "cgn-2"})
	if m := n.mappings[SessionID(sc3.GetSubscriberKey())]; m == nil || m.GetPoolId() != "cgn-2" || sc3.GetAaaNatPool() != "cgn-2" {
		t.Fatalf("the accept's pool: %v, layer %q", m, sc3.GetAaaNatPool())
	}
}

// CGN-19's refusal and the counter: a pool with no block refuses the
// admission before the record is written, so no session exists and the
// frontend sends no acknowledgement; nat-pool-exhausted counts it.
func TestExhaustedPoolRefusesTheAdmission(t *testing.T) {
	r, n := natRig(t)
	n.exhausted = true
	r.auth.res = AuthResult{ServiceProfile: "translated", Username: "dave"}
	f := r.frame("ac-1")
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	bind := Binding{Address: net.IPv4(10, 1, 1, 11), Bound: true}
	r.alloc.bound[key1] = bind
	if err := f.Commit(adm, bind, noFill); err == nil || !strings.Contains(err.Error(), "nat pool cgn-1") {
		t.Fatalf("an exhausted pool committed: %v", err)
	}
	if f.Installed(key1) || len(r.store.entities) != 0 || r.p.counted()["nat-pool-exhausted"] != 1 {
		t.Fatalf("installed %v entities %d counted %v", f.Installed(key1), len(r.store.entities), r.p.counted())
	}
}

// TR-459.2 4.1.3 step 5: terminate releases the block and withdraws the
// mapping beside the session entity; a session without a mapping
// deletes nothing extra.
func TestTerminateReleasesTheMapping(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	r.bound(t, 2, "bob", AuthResult{})
	if err := r.p.Terminate(sc.GetSubscriberKey(), userRequest); err != nil {
		t.Fatal(err)
	}
	if len(n.mappings) != 0 || natDeletions(r.store) != 1 || !strings.Contains(strings.Join(n.calls, ","), "release") {
		t.Fatalf("mappings %d deletions %d calls %v", len(n.mappings), natDeletions(r.store), n.calls)
	}
	if err := r.p.Terminate("ac-1/02:00:00:00:00:02", userRequest); err != nil {
		t.Fatal(err)
	}
	if natDeletions(r.store) != 1 {
		t.Fatalf("an untranslated session's ending deleted a mapping: %v", r.store.deletions)
	}
}

// CGN-27 (ADR 0040 point 2): the IPv4 arm leaving a dual-stack session
// releases the block and withdraws the mapping while the session
// continues on IPv6; the arm joining again allocates.
func TestNarrowReleasesTheMapping(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	key := sc.GetSubscriberKey()
	r.alloc.bound[key] = Binding{NA: &Lease6{Address: net.ParseIP("2001:db8::1"), Bound: true}}
	ended, err := r.p.Narrow(key, userRequest)
	if err != nil || ended {
		t.Fatalf("narrow: ended %v err %v", ended, err)
	}
	if len(n.mappings) != 0 || natDeletions(r.store) != 1 {
		t.Fatalf("the arm left: mappings %d deletions %d", len(n.mappings), natDeletions(r.store))
	}
	r.alloc.bound[key] = Binding{Address: net.IPv4(10, 1, 1, 11), Bound: true, NA: &Lease6{Address: net.ParseIP("2001:db8::1"), Bound: true}}
	if _, err := r.p.Narrow(key, userRequest); err != nil {
		t.Fatal(err)
	}
	if len(n.mappings) != 1 || len(natEntities(r.store)) != 2 {
		t.Fatalf("the arm back: mappings %d entities %d", len(n.mappings), len(natEntities(r.store)))
	}
}

// ADR 0062 point 8 (ADR 0032 point 5's pattern; rule 10): an admission
// under a profile that names a pool is refused, counted and logged when
// a member of the circuit's placement does not advertise CP_CENTRIC; a
// member not associated is skipped; a profile without a pool is
// admitted on any member; a pool the configuration lacks refuses too.
func TestNatProfileIsGatedOnEveryMembersMode(t *testing.T) {
	r, _ := natRig(t)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {}}
	r.auth.res = AuthResult{ServiceProfile: "translated"}
	f := r.frame("ac-1")
	if _, err := f.Admit("ac-1/02:00:00:00:00:31", "02:00:00:00:00:31", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "does not advertise nat_mode CP_CENTRIC") {
		t.Fatalf("admitted on a member without the mode: %v", err)
	}
	if n := r.p.counted()["nat-pool-refused"]; n != 1 {
		t.Fatalf("counted %d", n)
	}
	r.auth.res = AuthResult{}
	if _, err := f.Admit("ac-1/02:00:00:00:00:32", "02:00:00:00:00:32", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	r.auth.res = AuthResult{ServiceProfile: "translated", NatPool: "cgn-9"}
	r.store.caps["up1"] = &upv1.Capabilities{NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}
	if _, err := f.Admit("ac-1/02:00:00:00:00:33", "02:00:00:00:00:33", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "cgn-9 is not configured") {
		t.Fatalf("an unknown pool admitted: %v", err)
	}
	r.store.caps["up1"] = &upv1.Capabilities{}
	r.store.away = "up1"
	r.auth.res = AuthResult{ServiceProfile: "translated"}
	if _, err := f.Admit("ac-1/02:00:00:00:00:34", "02:00:00:00:00:34", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
}

// ADR 0062 point 10 (ADR 0045 point 8 amended): a CoA's pool moves the
// session's block to the new pool in one batch with the session entity
// (one mapping upsert); a pool the configuration lacks is refused by
// name; an exhausted new pool is refused with the session untouched; a
// profile without a pool releases the block and withdraws the mapping;
// a change that keeps the pool sends no mapping.
func TestChangePoolMovesBlock(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	applies := r.store.applies
	got, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{NatPool: "cgn-2"})
	if err != nil || got.Changed != 1 || r.store.applies != applies+1 {
		t.Fatalf("change: %+v %v applies %d", got, err, r.store.applies-applies)
	}
	ms := natEntities(r.store)
	if m := ms[len(ms)-1]; m.GetPoolId() != "cgn-2" || m.GetId() != id || n.mappings[id].GetPoolId() != "cgn-2" || r.context(sc).GetAaaNatPool() != "cgn-2" {
		t.Fatalf("after the move: %v, layer %q", m, r.context(sc).GetAaaNatPool())
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{NatPool: "cgn-9"}); err == nil || !strings.Contains(err.Error(), "unknown nat pool") {
		t.Fatalf("an unknown pool: %v", err)
	}
	// The same pool again changes nothing; a timer change beside it
	// sends the session entity and no mapping.
	before := len(natEntities(r.store))
	if got, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{NatPool: "cgn-2"}); err != nil || got.Unchanged != 1 {
		t.Fatalf("same pool: %+v %v", got, err)
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{IdleTimeout: u32(30)}); err != nil {
		t.Fatal(err)
	}
	if len(natEntities(r.store)) != before {
		t.Fatal("a change that kept the pool re-sent the mapping")
	}
	// An exhausted new pool: NAK, the session untouched.
	n.exhausted = true
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{NatPool: "cgn-1"}); err == nil || !strings.Contains(err.Error(), "nat pool cgn-1") {
		t.Fatalf("an exhausted pool: %v", err)
	}
	if n.mappings[id].GetPoolId() != "cgn-2" || r.context(sc).GetAaaNatPool() != "cgn-2" {
		t.Fatal("a refused change moved the session")
	}
	n.exhausted = false
	// A profile without a pool: the block released, the mapping withdrawn
	// in the batch.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{ServiceProfile: "basic"}); err != nil {
		t.Fatal(err)
	}
	// The AAA layer still names cgn-2, so the mapping stays: the layer
	// wins over the profile (there is no lift).
	if _, ok := n.mappings[id]; !ok {
		t.Fatal("the layer's pool was dropped with the profile")
	}
	// Bob is translated by the profile alone; his profile change to
	// "basic" withdraws the mapping.
	bob := r.bound(t, 2, "bob", AuthResult{ServiceProfile: "translated"})
	dels := natDeletions(r.store)
	if _, err := r.p.Change(Match{UserName: "bob", Policies: scope(bob)}, Change{ServiceProfile: "basic"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.mappings[SessionID(bob.GetSubscriberKey())]; ok || natDeletions(r.store) != dels+1 {
		t.Fatalf("a profile without a pool kept the mapping: %v", n.mappings)
	}
}

// ADR 0062 point 12 (rfc8158 4.6.6, 4.6.7.3): a refused extension is the
// Ports Exhausted record with the event's protocol; the session-limit
// event is the quota record, counted, nothing allocated; a backup's
// session-limit event and one for a session not on record are dropped.
func TestNatRefusalsAreRecordedForExport(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	n.exhausted = true
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED, Detail: "cgn-1", Protocol: 17}})
	if last := n.calls[len(n.calls)-1]; last != "ports-exhausted "+id+" proto 17" {
		t.Fatalf("a refused extension recorded %q", last)
	}
	n.exhausted = false
	calls := len(n.calls)
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT, Detail: "cgn-1", Protocol: 6}})
	if len(n.calls) != calls+1 || n.calls[calls] != "quota "+id+" proto 6" || r.p.counted()["nat-session-limit"] != 1 || len(n.mappings[id].GetBlocks()) != 1 {
		t.Fatalf("the session limit: calls %v, counted %v, blocks %d", n.calls[calls:], r.p.counted(), len(n.mappings[id].GetBlocks()))
	}
	r.p.OnSessionEvent(bus.Event{Key: "up9", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: "nobody", Type: upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT}})
	r.p.onNatSessionLimit("ac-1/02:00:00:00:00:99", &upv1.SessionEvent{}, "up1")
	if len(n.calls) != calls+1 {
		t.Fatalf("a dropped event reached the allocator: %v", n.calls[calls:])
	}
	r.redis.Close()
	r.p.onNatSessionLimit(sc.GetSubscriberKey(), &upv1.SessionEvent{}, "up1")
	if len(n.calls) != calls+1 {
		t.Fatal("an event without the lock reached the allocator")
	}
}

// CGN-10, CGN-15, CGN-21 (TR-459.2 3.3.3): the forwarding member's
// exhaustion event extends the mapping with the next block from the
// same address and re-asserts it as one upsert; a refusal is counted
// and the mapping untouched; a backup's event and one for a session not
// on record are dropped.
func TestPortsExhaustedEventExtendsTheMapping(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	applies := r.store.applies
	ev := bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED, Detail: "cgn-1"}}
	r.p.OnSessionEvent(ev)
	ms := natEntities(r.store)
	m := ms[len(ms)-1]
	if len(m.GetBlocks()) != 2 || m.GetBlocks()[1].GetOutsideIp() != m.GetBlocks()[0].GetOutsideIp() || r.store.applies != applies+1 {
		t.Fatalf("after the event: %v applies %d", m, r.store.applies-applies)
	}
	n.exhausted = true
	r.p.OnSessionEvent(ev)
	if r.p.counted()["nat-pool-exhausted"] != 1 || len(n.mappings[id].GetBlocks()) != 2 || r.store.applies != applies+1 {
		t.Fatalf("a refused extension: counted %v blocks %d applies %d", r.p.counted(), len(n.mappings[id].GetBlocks()), r.store.applies-applies)
	}
	n.exhausted = false
	r.p.OnSessionEvent(bus.Event{Key: "up9", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: "nobody", Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED}})
	if len(n.mappings[id].GetBlocks()) != 2 {
		t.Fatal("a backup's or an unknown session's event extended the mapping")
	}
}

// CGN-89, CGN-91: the counters block carries the nat block with the
// mapping's pool and blocks and the forwarding member's last report of
// it; the counters are absent until a report carries them; a session
// without a mapping has no block.
func TestNatBlockFollowsTheLastReport(t *testing.T) {
	m := &upv1.NatMapping{PoolId: "cgn-1", Blocks: []*upv1.NatBlock{{OutsideIp: "100.64.0.1", PortStart: 1024, PortEnd: 1279}}}
	c := &acctClocks{last: map[string]*upv1.SessionCounters{}}
	obj := map[string]any{}
	natBlock(obj, nil, c, "up1")
	if _, ok := obj["counters"]; ok {
		t.Fatal("a block without a mapping")
	}
	natBlock(obj, m, c, "up1")
	nat := obj["counters"].(map[string]any)["nat"].(map[string]any)
	if nat["pool"] != "cgn-1" || len(nat["blocks"].(map[string]any)["block"].([]map[string]any)) != 1 {
		t.Fatalf("the block before a report: %v", nat)
	}
	if _, ok := nat["active-sessions"]; ok {
		t.Fatal("counters before a report")
	}
	c.last["up1"] = &upv1.SessionCounters{Nat: &upv1.NatCounters{ActiveSessions: 3, PortsInUse: 5, In2OutPackets: 7, Out2InPackets: 9, PortExhaustionDrops: 1, SessionLimitDrops: 2}}
	obj = map[string]any{}
	natBlock(obj, m, c, "up1")
	nat = obj["counters"].(map[string]any)["nat"].(map[string]any)
	if nat["active-sessions"] != uint32(3) || nat["ports-in-use"] != uint32(5) || nat["translations-in2out"] != uint64(7) || nat["translations-out2in"] != uint64(9) ||
		nat["port-exhaustion-drops"] != uint64(1) || nat["session-limit-drops"] != uint64(2) {
		t.Fatalf("the counters: %v", nat)
	}
	// Another member's report is not the forwarding member's.
	obj = map[string]any{}
	natBlock(obj, m, c, "up2")
	if _, ok := obj["counters"].(map[string]any)["nat"].(map[string]any)["active-sessions"]; ok {
		t.Fatal("a backup's counters shown")
	}
}

// CGN-89, CGN-91 (rfc8342 5.3): the mapping's pool and blocks are in the
// subscriber's state tree from the allocation, before the forwarding
// member's first report; the counter leaves are absent until then.
// tests/36 read the state in that window and found no counters block.
func TestNatBlockIsInTheStateBeforeTheFirstReport(t *testing.T) {
	sr := newStateRig(t)
	commit(t, sr.ds, natDocument)
	n := newStubNat()
	sr.p.SetNatAllocator(n)
	sr.store.caps = map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}}
	sc := sr.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	if _, held := n.Lookup(id); !held {
		t.Fatal("no mapping allocated")
	}
	leaf := sr.read(t, "/subscriber-management/subscribers")
	nat := "/subscriber-management/subscribers/subscriber[id=" + id + "]/state/counters/nat/"
	if got := leaf(nat + "pool"); got != "cgn-1" {
		t.Fatalf("pool before the first report: %q", got)
	}
	b := n.mappings[id].GetBlocks()[0]
	block := fmt.Sprintf("%sblocks/block[outside-address=%s][port-start=%d]/state/", nat, b.GetOutsideIp(), b.GetPortStart())
	if got := leaf(block + "port-end"); got != fmt.Sprint(b.GetPortEnd()) {
		t.Fatalf("block before the first report: %q", got)
	}
	if got := leaf(nat + "active-sessions"); got != "<absent>" {
		t.Fatalf("counters before a report: %q", got)
	}
}

// ADR 0022: a restored session whose mapping record the allocator holds
// and whose entity the desired state lacks has the entity re-asserted
// from the record; one whose entity is there sends nothing.
func TestRestoreReassertsAMappingWithoutItsEntity(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.p.SetNatAllocator(n)
	r2.store.has = map[string]bool{id: true}
	if _, _, err := r2.p.Restore(); err != nil {
		t.Fatal(err)
	}
	if ms := natEntities(r2.store); len(ms) != 1 || !proto.Equal(ms[0], n.mappings[id]) {
		t.Fatalf("re-asserted %v", ms)
	}
	r3 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r3.p.SetNatAllocator(n)
	r3.store.has = map[string]bool{id: true, natMappingType + "/" + id: true}
	if _, _, err := r3.p.Restore(); err != nil {
		t.Fatal(err)
	}
	if len(natEntities(r3.store)) != 0 {
		t.Fatal("an entity the state holds was re-asserted")
	}
}
