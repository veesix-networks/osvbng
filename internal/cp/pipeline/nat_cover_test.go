// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"net"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// Before main binds the nat component (the compose rig), every session
// is untranslated: the placeholder allocator holds nothing and refuses
// every allocation by name.
func TestNoNatAllocatorHoldsNothing(t *testing.T) {
	var n noNat
	if _, err := n.Allocate("cgn-1", "default", "10.1.1.11", "s-1", "ac-1"); err == nil {
		t.Fatal("allocated without an allocator")
	}
	if _, err := n.Reallocate("cgn-1", "default", "10.1.1.11", "s-1", "ac-1"); err == nil {
		t.Fatal("reallocated without an allocator")
	}
	if _, err := n.Extend("s-1"); err == nil {
		t.Fatal("extended without an allocator")
	}
	n.Release("s-1")
	if _, held := n.Lookup("s-1"); held {
		t.Fatal("a mapping without an allocator")
	}
}

// ADR 0062 point 8 and point 12: before main binds the nat component
// the refusal events of a session are still consumed. The exhaustion
// finds no further block and is counted, the session limit is counted,
// and the placeholder's export records are nothing: no mapping is
// applied and the session stays as it was.
func TestNatEventsBeforeAnAllocatorIsBoundAreCountedAndChangeNothing(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key1)
	applies := r.store.applies
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED, Detail: "cgn-1", Protocol: 17}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT, Detail: "cgn-1", Protocol: 6}})
	if n := r.p.counted(); n["nat-pool-exhausted"] != 1 || n["nat-session-limit"] != 1 {
		t.Fatalf("counters %v", n)
	}
	if r.store.applies != applies || len(natEntities(r.store)) != 0 {
		t.Fatalf("the events applied something: %d applies, %d mappings", r.store.applies-applies, len(natEntities(r.store)))
	}
	if _, live := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id]; !live {
		t.Fatal("the session did not survive the events")
	}
}

// Commit's allocation is idempotent by session id: a re-commit of a
// session whose mapping is on record allocates nothing more.
func TestAllocateNatIsIdempotentForAHeldMapping(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	calls := len(n.calls)
	bind, _ := r.alloc.Lookup(sc.GetSubscriberKey())
	if err := r.p.allocateNat(sc, sc.GetSubscriberKey(), "ac-1", bind, r.p.view().services["translated"]); err != nil {
		t.Fatal(err)
	}
	if len(n.calls) != calls {
		t.Fatalf("a held mapping was allocated again: %v", n.calls[calls:])
	}
}

// An IPv4 arm that joins an installed session allocates at install; an
// exhausted pool refuses the install and the session stays as it was
// (TR-459.2 4.1.1 step 3: nothing untranslated is forwarded).
func TestInstallRefusedWhenTheJoiningArmFindsThePoolExhausted(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	n.Release(id)
	n.exhausted = true
	r.p.mu.Lock()
	s := r.p.sessions[id]
	r.p.mu.Unlock()
	bind, _ := r.alloc.Lookup(sc.GetSubscriberKey())
	if _, _, err := r.p.natEntities(s, bind); !errors.Is(err, ErrNatPoolExhausted) {
		t.Fatalf("natEntities: %v", err)
	}
	if err := r.p.install(s, bind); err == nil || !strings.Contains(err.Error(), "install stage") {
		t.Fatalf("install: %v", err)
	}
}

// A CoA that names a pool for a session without one allocates its first
// block (ADR 0062 point 10: the AAA layer over the profile).
func TestChangeGivesAnUntranslatedSessionAPool(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "basic"})
	id := SessionID(sc.GetSubscriberKey())
	if _, held := n.Lookup(id); held {
		t.Fatal("basic has a pool")
	}
	got, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{NatPool: "cgn-1"})
	if err != nil || got.Changed != 1 {
		t.Fatalf("change %+v %v", got, err)
	}
	if m, held := n.Lookup(id); !held || m.GetPoolId() != "cgn-1" {
		t.Fatalf("mapping after the change: %v %v", m, held)
	}
}

// The exhaustion event's edges: a session not on record is discarded, a
// pool at its maximum counts and leaves the subscriber what it has, a
// store that refuses the re-assert is logged, and a lock that cannot be
// taken is discarded.
func TestNatExhaustionEventEdges(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	key := sc.GetSubscriberKey()
	ev := &upv1.SessionEvent{Type: upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED, Detail: "cgn-1"}
	before := len(n.calls)
	r.p.onNatPortsExhausted("ac-1/02:00:00:00:00:99", ev, "up1")
	if len(n.calls) != before {
		t.Fatalf("an unknown session reached the allocator: %v", n.calls[before:])
	}
	n.exhausted = true
	applies := r.store.applies
	r.p.onNatPortsExhausted(key, ev, "up1")
	if r.store.applies != applies {
		t.Fatal("a refused extension was applied")
	}
	n.exhausted = false
	r.store.err = errors.New("store down")
	r.p.onNatPortsExhausted(key, ev, "up1")
	r.store.err = nil
	if m, _ := n.Lookup(SessionID(key)); len(m.GetBlocks()) != 2 {
		t.Fatalf("the extension was not taken: %v", m)
	}
	r.redis.Close()
	r.p.onNatPortsExhausted(key, ev, "up1")
	if m, _ := n.Lookup(SessionID(key)); len(m.GetBlocks()) != 2 {
		t.Fatalf("an event without the lock reached the allocator: %v", m)
	}
}

// ADR 0022: a mapping record whose re-assert the store refuses at
// restore is logged and left for the next restore, the rest go on.
func TestRestoreLogsAMappingTheStoreRefuses(t *testing.T) {
	r, n := natRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "translated"})
	id := SessionID(sc.GetSubscriberKey())
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.p.SetNatAllocator(n)
	r2.store.has = map[string]bool{id: true}
	if _, _, err := r2.p.Restore(); err != nil {
		t.Fatal(err)
	}
	r2.p.mu.Lock()
	restored := r2.p.sessions[id] != nil
	r2.p.mu.Unlock()
	if !restored {
		t.Fatal("the session was not restored")
	}
	// The desired state lost the entity again and the store is down:
	// the re-assert is refused and nothing is applied.
	r2.store.has = map[string]bool{}
	r2.store.err = errors.New("store down")
	before := len(natEntities(r2.store))
	if n := r2.p.restoreNatMappings(); n != 0 {
		t.Fatalf("%d re-asserted through a refusing store", n)
	}
	if ms := natEntities(r2.store); len(ms) != before {
		t.Fatalf("applied through a refusing store: %v", ms)
	}
}
