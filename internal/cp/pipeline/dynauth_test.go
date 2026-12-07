// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// onlineAs admits and commits a session on ac-1 under its own key,
// MAC, address, username and circuit id.
func (r *rig) onlineAs(t *testing.T, i int, username string) *journalv1.SessionContext {
	t.Helper()
	key := fmt.Sprintf("ac-1/02:00:00:00:00:%02x", i)
	r.auth.res = AuthResult{Username: username}
	f := r.frame("ac-1")
	adm, err := f.Admit(key, fmt.Sprintf("02:00:00:00:00:%02x", i), Evidence{CircuitID: fmt.Sprintf("c%d", i), RemoteID: "r"}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, byte(10+i)), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	sc, _ := f.Context(key)
	return sc
}

func (r *rig) connected(id string) bool {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	return r.p.sessions[id] != nil
}

// DA-16, DA-23 (rfc5176 2.1, 3; ADR 0045 points 5 and 7): every live
// session in scope that matches every attribute present ends through
// the routine with Admin Reset; the others stay.
func TestDisconnectEndsEveryMatchingSession(t *testing.T) {
	r, _ := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	b := r.onlineAs(t, 2, "alice")
	c := r.onlineAs(t, 3, "bob")
	scope := []string{a.GetAaaPolicy()}
	got, err := r.p.Disconnect(Match{UserName: "alice", Policies: scope}, nil)
	if err != nil || got.Ended != 2 || got.Ending != 0 {
		t.Fatalf("disconnect: %+v %v", got, err)
	}
	if r.connected(SessionID(a.GetSubscriberKey())) || r.connected(SessionID(b.GetSubscriberKey())) || !r.connected(SessionID(c.GetSubscriberKey())) {
		t.Fatal("the wrong sessions ended")
	}
	for _, e := range r.fe.endings {
		if e.cause != adminReset {
			t.Fatalf("ending %+v", e)
		}
	}
	if len(r.fe.endings) != 2 {
		t.Fatalf("endings %+v", r.fe.endings)
	}
	if _, err := r.p.Disconnect(Match{UserName: "carol", Policies: scope}, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("no match: %v", err)
	}
}

// DA-16 (rfc5176 3): the attributes are ANDed; one that disagrees
// leaves the session alone (v0 defect 7 matched on the first).
func TestDisconnectMatchIsAndAcrossAttributes(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.onlineAs(t, 1, "alice")
	scope := []string{sc.GetAaaPolicy()}
	mac, _ := net.ParseMAC(sc.GetMacAddress())
	for _, m := range []Match{
		{AcctSessionID: sc.GetAccountingSessionId(), UserName: "bob"},
		{AcctSessionID: "another", UserName: "alice"},
		{IPv4: netip.MustParseAddr("10.1.1.99")},
		{MAC: net.HardwareAddr{2, 0, 0, 0, 0, 9}},
		{CircuitID: "c9"},
		{RemoteID: "other"},
		{NASPortID: "nope"},
		{IPv6Address: netip.MustParseAddr("2001:db8::1")},
		{IPv6Prefix: netip.MustParsePrefix("2001:db8::/56")},
	} {
		m.Policies = scope
		if _, err := r.p.Disconnect(m, nil); !errors.Is(err, ErrNoSession) {
			t.Fatalf("%+v matched: %v", m, err)
		}
	}
	got, err := r.p.Disconnect(Match{AcctSessionID: sc.GetAccountingSessionId(), UserName: "alice", IPv4: netip.MustParseAddr("10.1.1.11"),
		MAC: mac, CircuitID: "c1", RemoteID: "r", NASPortID: sc.GetNasPortId(), Policies: scope}, nil)
	if err != nil || got.Ended != 1 {
		t.Fatalf("every attribute agreeing: %+v %v", got, err)
	}
}

// The IPv6 identification: the delegated prefix, the SLAAC prefix, the
// IA_NA address and that address as a /128 prefix.
func TestDisconnectMatchesTheIPv6Identification(t *testing.T) {
	sc := &journalv1.SessionContext{AaaPolicy: "p", Ipv6Address: "2001:db8:2::100", DelegatedPrefix: "2001:db8:100:aa00::/56", SlaacPrefix: "2001:db8:3:1::/64"}
	for _, m := range []Match{
		{IPv6Address: netip.MustParseAddr("2001:db8:2::100")},
		{IPv6Prefix: netip.MustParsePrefix("2001:db8:100:aa00::/56")},
		{IPv6Prefix: netip.MustParsePrefix("2001:db8:3:1::/64")},
		{IPv6Prefix: netip.MustParsePrefix("2001:db8:2::100/128")},
	} {
		m.Policies = []string{"p"}
		if !m.matches(sc) {
			t.Errorf("%+v does not match", m)
		}
	}
	if (Match{IPv6Prefix: netip.MustParsePrefix("2001:db8:100:aa00::/48"), Policies: []string{"p"}}).matches(sc) {
		t.Error("a shorter prefix matched the delegated /56")
	}
}

// DA-31 (rfc5176 6.1; ADR 0045 point 3): a session whose policy is not
// in the requester's scope does not match, and an empty scope matches
// nothing.
func TestDisconnectScope(t *testing.T) {
	r, _ := acctRig(t)
	sc := r.onlineAs(t, 1, "alice")
	for _, scope := range [][]string{nil, {"another"}} {
		if _, err := r.p.Disconnect(Match{UserName: "alice", Policies: scope}, nil); !errors.Is(err, ErrNoSession) {
			t.Fatalf("scope %v: %v", scope, err)
		}
	}
	if !r.connected(SessionID(sc.GetSubscriberKey())) {
		t.Fatal("a session out of scope ended")
	}
}

// DA-18 (rfc5176 2.3): the locks come before any ending, so a lock
// refused ends nothing and is an error the DAS NAKs 506.
func TestDisconnectIsAtomicOnALockFailure(t *testing.T) {
	r, _ := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	b := r.onlineAs(t, 2, "alice")
	r.redisAway()
	if _, err := r.p.Disconnect(Match{UserName: "alice", Policies: []string{a.GetAaaPolicy()}}, nil); err == nil || errors.Is(err, ErrNoSession) {
		t.Fatalf("lock refused: %v", err)
	}
	if !r.connected(SessionID(a.GetSubscriberKey())) || !r.connected(SessionID(b.GetSubscriberKey())) || len(r.fe.endings) != 0 {
		t.Fatal("a session ended with a lock refused")
	}
}

// hookLocker runs a hook before the first lock it grants.
type hookLocker struct {
	Locker
	once sync.Once
	hook func()
}

func (h *hookLocker) Lock(ctx context.Context, key string) (func(), error) {
	h.once.Do(h.hook)
	return h.Locker.Lock(ctx, key)
}

// A session that ends between the match and its lock is no longer
// connected, which is what the request asked: the Disconnect succeeds
// without running the routine again. A routine that fails is the
// error the DAS NAKs 506.
func TestDisconnectAfterTheMatchAndARoutineThatFails(t *testing.T) {
	r, _ := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	scope := []string{a.GetAaaPolicy()}
	r.p.locker = &hookLocker{Locker: r.p.locker, hook: func() {
		if err := r.p.terminate(a.GetSubscriberKey(), journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
			t.Error(err)
		}
	}}
	got, err := r.p.Disconnect(Match{UserName: "alice", Policies: scope}, nil)
	if err != nil || got.Ended != 0 || len(r.fe.endings) != 1 || r.fe.endings[0].cause != journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST {
		t.Fatalf("ended meanwhile: %+v %v endings %+v", got, err, r.fe.endings)
	}
	b := r.onlineAs(t, 2, "bob")
	r.store.err = errors.New("journal refused")
	if _, err := r.p.Disconnect(Match{UserName: "bob", Policies: scope}, nil); err == nil || errors.Is(err, ErrNoSession) {
		t.Fatalf("routine refused: %v", err)
	}
	if !r.connected(SessionID(b.GetSubscriberKey())) {
		t.Fatal("a session whose withdrawal was refused left the index")
	}
}

// DA-24 (rfc5176 3.6 Note 4): the request's Class replaces the
// context's before the routine writes STOP_PENDING, so the Stop
// carries it; a request without one leaves the Accept's.
func TestDisconnectCarriesTheClassIntoTheStop(t *testing.T) {
	r, _ := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	b := r.onlineAs(t, 2, "bob")
	scope := []string{a.GetAaaPolicy()}
	if _, err := r.p.Disconnect(Match{UserName: "alice", Policies: scope}, [][]byte{[]byte("dac-class")}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.Disconnect(Match{UserName: "bob", Policies: scope}, nil); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	st := r.p.stopping[a.GetAccountingSessionId()]
	if st == nil || len(st.sc.GetClass()) != 1 || string(st.sc.GetClass()[0]) != "dac-class" || st.sc.GetTerminateCause() != adminReset {
		t.Fatalf("stop pending %+v", st)
	}
	if st := r.p.stopping[b.GetAccountingSessionId()]; st == nil || len(st.sc.GetClass()) != 0 {
		t.Fatalf("a Disconnect without Class changed the Stop's: %+v", st)
	}
}

// ADR 0045 point 7: a session whose Stop is already pending matches and
// counts as disconnected, untouched.
func TestDisconnectOfAnEndingSessionIsAcked(t *testing.T) {
	r, acct := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	scope := []string{a.GetAaaPolicy()}
	if _, err := r.p.Disconnect(Match{AcctSessionID: a.GetAccountingSessionId(), Policies: scope}, nil); err != nil {
		t.Fatal(err)
	}
	calls := len(acct.calls)
	got, err := r.p.Disconnect(Match{AcctSessionID: a.GetAccountingSessionId(), Policies: scope}, [][]byte{[]byte("late")})
	if err != nil || got.Ended != 0 || got.Ending != 1 {
		t.Fatalf("second disconnect: %+v %v", got, err)
	}
	r.p.mu.Lock()
	cls := r.p.stopping[a.GetAccountingSessionId()].sc.GetClass()
	r.p.mu.Unlock()
	if len(cls) != 0 || len(acct.calls) != calls || len(r.fe.endings) != 1 {
		t.Fatalf("the pending Stop was touched: class %q, calls %v", cls, acct.calls)
	}
}

// DA-35 (TR-459 4.1 case 3, 4.5.45, 4.5.46): the Disconnect deletes the
// entity through the journal before it returns, and the Stop follows
// the active member's final report with Admin Reset.
func TestDisconnectDeletesThenStops(t *testing.T) {
	r, acct := acctRig(t)
	a := r.onlineAs(t, 1, "alice")
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: a.GetSubscriberKey(), AcctSessionID: a.GetAccountingSessionId()})
	if _, err := r.p.Disconnect(Match{UserName: "alice", Policies: []string{a.GetAaaPolicy()}}, nil); err != nil {
		t.Fatal(err)
	}
	if len(r.store.deletions) != 1 || r.store.deletions[0].GetEntityId() != SessionID(a.GetSubscriberKey()) {
		t.Fatalf("deletions %+v", r.store.deletions)
	}
	if acct.last() == fmt.Sprintf("stop:%s:100:6", a.GetAccountingSessionId()) {
		t.Fatal("the Stop left before the final report")
	}
	r.report("up1", SessionID(a.GetSubscriberKey()), counters(100), true)
	if acct.last() != fmt.Sprintf("stop:%s:100:6", a.GetAccountingSessionId()) {
		t.Fatalf("stop %q", acct.last())
	}
}
