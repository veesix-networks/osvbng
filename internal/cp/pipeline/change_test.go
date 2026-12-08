// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// bound is onlineAs with the allocator holding the session's address,
// which the change's entity is built over.
func (r *rig) bound(t *testing.T, i int, username string, res AuthResult) *journalv1.SessionContext {
	t.Helper()
	key := fmt.Sprintf("ac-1/02:00:00:00:00:%02x", i)
	res.Username = username
	r.auth.res = res
	f := r.frame("ac-1")
	adm, err := f.Admit(key, fmt.Sprintf("02:00:00:00:00:%02x", i), Evidence{CircuitID: fmt.Sprintf("c%d", i)}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	bind := Binding{Address: net.IPv4(10, 1, 1, byte(10+i)), Bound: true}
	r.alloc.bound[key] = bind
	if err := f.Commit(adm, bind, noFill); err != nil {
		t.Fatal(err)
	}
	sc, _ := f.Context(key)
	return sc
}

func (r *rig) context(sc *journalv1.SessionContext) *journalv1.SessionContext {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	return proto.Clone(r.p.sessions[SessionID(sc.GetSubscriberKey())].sc).(*journalv1.SessionContext)
}

func u32(v uint32) *uint32 { return &v }

func scope(sc *journalv1.SessionContext) []string { return []string{sc.GetAaaPolicy()} }

// DA-25 (rfc5176 2.2, 3.6 Note 3): what the change carries replaces the
// session's value and what it omits stays; a profile change brings the
// new profile's timers where the AAA layer set none (ADR 0045 point 9).
// unchangeableFrontend is a frontend whose sessions take no policy, as
// an L2GW line's (ADR 0091 point 5).
type unchangeableFrontend struct{ captureFrontend }

func (*unchangeableFrontend) Changeable() bool { return false }

// rfc5176 3.5: a CoA that matches a session of a frontend that takes no
// policy is refused whole (405 Unsupported Service), nothing changed;
// one that matches nothing is ErrNoSession first.
func TestChangeOfAnUnchangeableSessionIsRefused(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{})
	r.p.byAccess[sc.GetAccessProtocol()] = &unchangeableFrontend{}
	if _, err := r.p.Change(Match{UserName: "nobody", Policies: scope(sc)}, Change{ServiceProfile: "limited"}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("no match: %v", err)
	}
	_, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{ServiceProfile: "limited"})
	if !errors.Is(err, ErrUnchangeable) || !strings.Contains(err.Error(), sc.GetAccessProtocol()) {
		t.Fatalf("change of an unchangeable session: %v", err)
	}
	if now := r.context(sc); now.GetServiceProfile() == "limited" {
		t.Fatal("the refused change was applied")
	}
}

func TestChangeReplacesWhatIsPresent(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{Class: [][]byte{[]byte("accept")}})
	if sc.GetIdleTimeoutSeconds() != 600 || sc.GetSessionTimeoutAt() != nil {
		t.Fatalf("basic at commit: %v", sc)
	}
	got, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{ServiceProfile: "limited"})
	if err != nil || got.Changed != 1 {
		t.Fatalf("change: %+v %v", got, err)
	}
	now := r.context(sc)
	if now.GetServiceProfile() != "limited" || now.GetIdleTimeoutSeconds() != 0 ||
		!now.GetSessionTimeoutAt().AsTime().Equal(sc.GetEstablishedAt().AsTime().Add(100*time.Second)) || string(now.GetClass()[0]) != "accept" {
		t.Fatalf("after the profile change: %v", now)
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{Class: [][]byte{[]byte("a"), []byte("b")}}); err != nil {
		t.Fatal(err)
	}
	if now = r.context(sc); now.GetServiceProfile() != "limited" || len(now.GetClass()) != 2 || string(now.GetClass()[1]) != "b" {
		t.Fatalf("after the class change: %v", now)
	}
	// The entity follows the context: the push period is the profile's
	// default under no interim and no idle timeout.
	last := r.store.entities[len(r.store.entities)-1].GetIpoeSession()
	if last.GetServices().GetStatsIntervalSeconds() != defaultStatsInterval || last.GetAddressing().GetIpv4Address() != "10.1.1.11" {
		t.Fatalf("entity %v", last)
	}
	// The idle timeout the provider set survives a profile change; 0
	// lifts it whatever the profile says.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{IdleTimeout: u32(30)}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{ServiceProfile: "basic"}); err != nil {
		t.Fatal(err)
	}
	if now = r.context(sc); now.GetIdleTimeoutSeconds() != 30 || now.GetSessionTimeoutAt() != nil {
		t.Fatalf("aaa idle over basic: %v", now)
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{IdleTimeout: u32(0)}); err != nil {
		t.Fatal(err)
	}
	if now = r.context(sc); now.GetIdleTimeoutSeconds() != 0 || !now.GetAaaTimers().GetIdleTimeoutLifted() {
		t.Fatalf("idle lifted under basic's 600: %v", now)
	}
}

// ADR 0045 point 8: Session-Timeout counts from the change, so the
// session ends with Session Timeout at the new instant; 0 lifts the
// limit, the profile's as well.
func TestChangeSessionTimeoutFromReceipt(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{SessionTimeout: 3600})
	if !sc.GetSessionTimeoutAt().AsTime().Equal(t0.Add(time.Hour)) || !sc.GetAaaTimers().GetSessionTimeoutAt().AsTime().Equal(t0.Add(time.Hour)) {
		t.Fatalf("accept deadline %v", sc)
	}
	r.now = t0.Add(50 * time.Second)
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{SessionTimeout: u32(20)}); err != nil {
		t.Fatal(err)
	}
	r.p.Tick(t0.Add(69 * time.Second))
	if !r.connected(SessionID(sc.GetSubscriberKey())) {
		t.Fatal("ended before the new deadline")
	}
	r.p.Tick(t0.Add(70 * time.Second))
	if r.connected(SessionID(sc.GetSubscriberKey())) || r.fe.endings[0].cause != journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT {
		t.Fatalf("not ended at the new deadline: %+v", r.fe.endings)
	}
	b := r.bound(t, 2, "bob", AuthResult{ServiceProfile: "limited"})
	if b.GetSessionTimeoutAt() == nil {
		t.Fatal("limited sets no deadline")
	}
	if _, err := r.p.Change(Match{UserName: "bob", Policies: scope(b)}, Change{SessionTimeout: u32(0)}); err != nil {
		t.Fatal(err)
	}
	if now := r.context(b); now.GetSessionTimeoutAt() != nil || !now.GetAaaTimers().GetSessionTimeoutLifted() {
		t.Fatalf("not lifted: %v", now)
	}
	r.p.Tick(t0.Add(time.Hour))
	if !r.connected(SessionID(b.GetSubscriberKey())) {
		t.Fatal("a lifted limit ended the session")
	}
}

// DA-37 (rfc2869 2.1, 5.16): the interval replaces the provider's, the
// profile's local value still overrides it, and the next interim is
// re-armed from the change.
func TestChangeInterimUnderTheProfile(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{AcctInterimInterval: 60})
	r.now = t0.Add(10 * time.Second)
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{AcctInterimInterval: u32(120)}); err != nil {
		t.Fatal(err)
	}
	id := SessionID(sc.GetSubscriberKey())
	r.p.mu.Lock()
	iv, next := r.p.sessions[id].sc.GetAcctInterimIntervalSeconds(), r.p.sessions[id].acct.nextInterimAt
	r.p.mu.Unlock()
	if iv != 120 || !next.Equal(t0.Add(130*time.Second)) {
		t.Fatalf("interval %d next %v", iv, next)
	}
	if e := r.store.entities[len(r.store.entities)-1].GetIpoeSession(); e.GetServices().GetStatsIntervalSeconds() != 60 {
		t.Fatalf("push period %d, want the profile's 60 under 120", e.GetServices().GetStatsIntervalSeconds())
	}
	acct.interval = 300
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{AcctInterimInterval: u32(90)}); err != nil {
		t.Fatal(err)
	}
	if now := r.context(sc); now.GetAcctInterimIntervalSeconds() != 300 || now.GetAaaTimers().GetInterimIntervalSeconds() != 90 {
		t.Fatalf("the profile's override: %v", now)
	}
	acct.enabled = false
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{AcctInterimInterval: u32(600)}); err != nil {
		t.Fatal(err)
	}
	if now := r.context(sc); now.GetAcctInterimIntervalSeconds() != 300 {
		t.Fatalf("a plan without accounting moved the interval: %v", now)
	}
}

// DA-38 (rfc2865 5.25): the next Accounting-Request carries the Class
// of the change.
func TestChangeClassReachesTheNextInterim(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{AcctInterimInterval: 60, Class: [][]byte{[]byte("accept")}})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: sc.GetSubscriberKey(), AcctSessionID: sc.GetAccountingSessionId()})
	r.now = t0.Add(60 * time.Second)
	r.report("up1", SessionID(sc.GetSubscriberKey()), counters(100), false)
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{Class: [][]byte{[]byte("coa")}}); err != nil {
		t.Fatal(err)
	}
	r.p.Tick(t0.Add(64 * time.Second))
	acct.mu.Lock()
	defer acct.mu.Unlock()
	if acct.lastInterim == nil || len(acct.lastInterim.GetClass()) != 1 || string(acct.lastInterim.GetClass()[0]) != "coa" {
		t.Fatalf("interim %v calls %v", acct.lastInterim, acct.calls)
	}
}

// DA-33 (TR-459 4.5.33 step 2): a change equal to the session's state
// is answered without a record and without an Apply.
func TestChangeEqualIsAckedWithoutAnApply(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{})
	m := Match{UserName: "alice", Policies: scope(sc)}
	if _, err := r.p.Change(m, Change{Class: [][]byte{[]byte("x")}}); err != nil {
		t.Fatal(err)
	}
	applies, records := r.store.applies, len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT))
	got, err := r.p.Change(m, Change{Class: [][]byte{[]byte("x")}, ServiceProfile: "basic"})
	if err != nil || got.Changed != 0 || got.Unchanged != 1 || r.store.applies != applies || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != records {
		t.Fatalf("equal change: %+v %v applies %d", got, err, r.store.applies)
	}
}

// DA-33, DA-36 (rfc5176 3; ADR 0045 point 6): every matching session
// changes, their entities go in one Apply, one generation, and the
// others are untouched.
func TestChangeIsOneBatchAcrossSessions(t *testing.T) {
	r := newRig(t)
	var alice []*journalv1.SessionContext
	for i := 1; i <= 3; i++ {
		alice = append(alice, r.bound(t, i, "alice", AuthResult{}))
	}
	bob := r.bound(t, 4, "bob", AuthResult{})
	applies, entities := r.store.applies, len(r.store.entities)
	got, err := r.p.Change(Match{UserName: "alice", Policies: scope(bob)}, Change{ServiceProfile: "limited"})
	if err != nil || got.Changed != 3 {
		t.Fatalf("change: %+v %v", got, err)
	}
	if r.store.applies != applies+1 || len(r.store.entities) != entities+3 {
		t.Fatalf("%d applies, %d entities", r.store.applies-applies, len(r.store.entities)-entities)
	}
	for _, sc := range alice {
		if r.context(sc).GetServiceProfile() != "limited" {
			t.Fatalf("%s unchanged", sc.GetSubscriberKey())
		}
		rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(sc.GetSubscriberKey())]
		if rec.GetSessionContext().GetServiceProfile() != "limited" {
			t.Fatalf("record of %s unchanged", sc.GetSubscriberKey())
		}
	}
	if r.context(bob).GetServiceProfile() != "basic" {
		t.Fatal("bob changed")
	}
}

// rfc5176 2.3: a request that cannot apply to every session changes
// none. A profile the configuration lacks and a lock refused are
// refused before any write; no session in scope is ErrNoSession.
func TestChangeIsAtomic(t *testing.T) {
	r := newRig(t)
	a := r.bound(t, 1, "alice", AuthResult{})
	b := r.bound(t, 2, "alice", AuthResult{})
	m := Match{UserName: "alice", Policies: scope(a)}
	applies := r.store.applies
	if _, err := r.p.Change(m, Change{ServiceProfile: "gold"}); !errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("unknown profile: %v", err)
	}
	if _, err := r.p.Change(Match{UserName: "carol", Policies: scope(a)}, Change{ServiceProfile: "limited"}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("no session: %v", err)
	}
	if _, err := r.p.Change(Match{UserName: "alice"}, Change{ServiceProfile: "limited"}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("out of scope: %v", err)
	}
	r.redisAway()
	if _, err := r.p.Change(m, Change{ServiceProfile: "limited"}); err == nil || errors.Is(err, ErrNoSession) {
		t.Fatalf("lock refused: %v", err)
	}
	if r.store.applies != applies || r.context(a).GetServiceProfile() != "basic" || r.context(b).GetServiceProfile() != "basic" {
		t.Fatal("a refused change wrote something")
	}
}

// DA-34 (TR-459 4.5.33): changes to one session apply in order, each
// over the last; concurrent ones serialize on the key lock and leave
// the memory and the record equal.
func TestChangeSuccessiveAppliesInOrder(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{})
	m := Match{UserName: "alice", Policies: scope(sc)}
	if _, err := r.p.Change(m, Change{ServiceProfile: "limited"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.Change(m, Change{IdleTimeout: u32(45)}); err != nil {
		t.Fatal(err)
	}
	if now := r.context(sc); now.GetServiceProfile() != "limited" || now.GetIdleTimeoutSeconds() != 45 {
		t.Fatalf("second over the first: %v", now)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := r.p.Change(m, Change{Class: [][]byte{{byte(i)}}}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(sc.GetSubscriberKey())]
	if !proto.Equal(rec.GetSessionContext(), r.context(sc)) {
		t.Fatal("the record and the memory disagree")
	}
}

// A session that ended between the match and its lock, or whose lease
// is gone, is not changed; a journal refusal midway applies what was
// written and is the error; an Apply refused is the error.
func TestChangeSkipsAndRefusals(t *testing.T) {
	r := newRig(t)
	a := r.bound(t, 1, "alice", AuthResult{})
	m := Match{UserName: "alice", Policies: scope(a)}
	r.p.locker = &hookLocker{Locker: r.p.locker, hook: func() {
		if err := r.p.terminate(a.GetSubscriberKey(), userRequest); err != nil {
			t.Error(err)
		}
	}}
	if got, err := r.p.Change(m, Change{ServiceProfile: "limited"}); err != nil || got.Changed != 0 {
		t.Fatalf("ended meanwhile: %+v %v", got, err)
	}
	b := r.bound(t, 2, "bob", AuthResult{})
	delete(r.alloc.bound, b.GetSubscriberKey())
	if got, err := r.p.Change(Match{UserName: "bob", Policies: scope(b)}, Change{ServiceProfile: "limited"}); err != nil || got.Changed != 0 {
		t.Fatalf("no lease: %+v %v", got, err)
	}
	c := r.bound(t, 3, "carol", AuthResult{})
	d := r.bound(t, 4, "carol", AuthResult{})
	applies, entities := r.store.applies, len(r.store.entities)
	r.p.j = &halfJournal{Journal: r.j, failAfter: 1}
	got, err := r.p.Change(Match{UserName: "carol", Policies: scope(c)}, Change{ServiceProfile: "limited"})
	if err == nil || got.Changed != 1 || r.store.applies != applies+1 || len(r.store.entities) != entities+1 {
		t.Fatalf("append refused midway: %+v %v", got, err)
	}
	if r.context(c).GetServiceProfile() != "limited" || r.context(d).GetServiceProfile() != "basic" {
		t.Fatal("the memory left the journal")
	}
	r.p.j = r.j
	r.store.err = errors.New("journal refused")
	if _, err := r.p.Change(Match{UserName: "carol", Policies: scope(c)}, Change{ServiceProfile: "limited"}); err == nil {
		t.Fatal("apply refused")
	}
}

// ADR 0045 point 9: the AAA layer is on the record at Commit and comes
// back with it at restore, the deadline absolute.
func TestCommitAndRestoreKeepTheAaaLayer(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{SessionTimeout: 3600, IdleTimeout: 30, AcctInterimInterval: 120})
	want := &journalv1.AaaTimers{IdleTimeoutSeconds: 30, InterimIntervalSeconds: 120}
	got := proto.Clone(sc.GetAaaTimers()).(*journalv1.AaaTimers)
	if got.GetSessionTimeoutAt().AsTime() != t0.Add(time.Hour) {
		t.Fatalf("deadline %v", got)
	}
	got.SessionTimeoutAt = nil
	if !proto.Equal(got, want) || sc.GetIdleTimeoutSeconds() != 30 {
		t.Fatalf("aaa layer %v", sc)
	}
	if none := r.bound(t, 2, "bob", AuthResult{}); none.GetAaaTimers() != nil {
		t.Fatalf("an Accept with no timers wrote a layer: %v", none.GetAaaTimers())
	}
	for _, e := range r.store.entities {
		r.store.has[e.GetIpoeSession().GetId()] = true
	}
	r.now = t0.Add(time.Minute)
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{SessionTimeout: u32(60)}); err != nil {
		t.Fatal(err)
	}
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.store.has = r.store.has
	if _, _, err := r2.p.Restore(); err != nil {
		t.Fatal(err)
	}
	r2.p.mu.Lock()
	s := r2.p.sessions[SessionID(sc.GetSubscriberKey())]
	r2.p.mu.Unlock()
	if !s.timeoutAt.Equal(t0.Add(2*time.Minute)) || s.sc.GetAaaTimers().GetIdleTimeoutSeconds() != 30 {
		t.Fatalf("restored %v %v", s.timeoutAt, s.sc.GetAaaTimers())
	}
}
