// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// selectNow is the instant the selection tests start at; select.go
// reads no clock, so every later instant is this plus an offset.
var selectNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// lns is one set toward an address with a Tunnel-Preference.
func lns(endpoint string, preference uint32) pipeline.TunnelSet {
	return pipeline.TunnelSet{Type: tunnelTypeL2TP, ServerEndpoint: endpoint, Preference: preference, HasPreference: true}
}

// lnsNoPreference is a set that carried no Tunnel-Preference.
func lnsNoPreference(endpoint string) pipeline.TunnelSet {
	return pipeline.TunnelSet{Type: tunnelTypeL2TP, ServerEndpoint: endpoint}
}

func peerOf(endpoint string) peerKey {
	return peerKey{"wholesale", netip.MustParseAddr(endpoint)}
}

// admitSets starts an attempt as a circuit bound to instance wholesale
// and profile tp-1 would, for a session of srg-1.
func admitSets(s *selector, sets ...pipeline.TunnelSet) *attempt {
	return s.admit(sets, "wholesale", "srg-1", "tp-1")
}

// tryAll drains an attempt with nothing changing between its failures
// and returns the endpoints in the order they were given.
func tryAll(a *attempt, now time.Time, sessions map[peerKey]int) []string {
	var order []string
	for {
		c, ok := a.next(now, sessions)
		if !ok {
			return order
		}
		order = append(order, c.set.ServerEndpoint)
	}
}

func wantOrder(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// ADR 0076 point 1, L2TP-RAD-17: the lowest Tunnel-Preference first,
// whatever order the sets arrive in, and a set without one after every
// set that has one.
func TestPreferenceLevelsAreTriedLowestFirst(t *testing.T) {
	a := admitSets(newSelector(),
		lnsNoPreference("192.0.2.9"), lns("192.0.2.3", 30), lns("192.0.2.1", 0), lns("192.0.2.2", 20))
	// The load is on the preferred LNS: a level is never left for a
	// lighter candidate of a later one.
	sessions := map[peerKey]int{peerOf("192.0.2.1"): 500}
	wantOrder(t, tryAll(a, selectNow, sessions), "192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.9")
}

// ADR 0076 points 1 and 2, L2TP-RAD-17: in a level the fewest sessions
// toward the LNS address in the instance win, and equal counts are
// told apart by the admission's rotation.
func TestFewestSessionsWinsWithinALevelAndTiesRotate(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 10), lns("192.0.2.2", 10), lns("192.0.2.3", 10)}
	sessions := map[peerKey]int{
		peerOf("192.0.2.1"): 7,
		peerOf("192.0.2.2"): 3,
		peerOf("192.0.2.3"): 3,
		// The same address in another instance is another LNS.
		{"default", netip.MustParseAddr("192.0.2.1")}: 0,
	}
	var first []string
	for range 4 {
		c, ok := admitSets(s, sets...).next(selectNow, sessions)
		if !ok {
			t.Fatal("no candidate")
		}
		first = append(first, c.set.ServerEndpoint)
	}
	wantOrder(t, first, "192.0.2.2", "192.0.2.3", "192.0.2.2", "192.0.2.3")

	// The count is per peer, not per key: the candidate's group,
	// assignment id and client name are not asked about.
	c, _ := admitSets(s, sets...).next(selectNow, map[peerKey]int{peerOf("192.0.2.1"): 1, peerOf("192.0.2.2"): 1})
	if c.set.ServerEndpoint != "192.0.2.3" {
		t.Fatalf("got %s, want the one LNS with no session", c.set.ServerEndpoint)
	}
}

// ADR 0076 point 1 and Consequences, the handover's gotcha: N
// admissions on a fresh box, every count zero and none committed yet,
// are spread over the level and not put on the first name.
func TestABurstOnAFreshBoxIsSpreadOverTheLevel(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 0), lns("192.0.2.2", 0), lns("192.0.2.3", 0)}
	got := map[string]int{}
	for range 300 {
		c, ok := admitSets(s, sets...).next(selectNow, nil)
		if !ok {
			t.Fatal("no candidate")
		}
		got[c.set.ServerEndpoint]++
	}
	want := map[string]int{"192.0.2.1": 100, "192.0.2.2": 100, "192.0.2.3": 100}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("burst landed as %v, want %v", got, want)
	}
}

// ADR 0076 point 1, L2TP-RAD-2: the sets are alternatives; a failed
// candidate moves the session to the next of its level, then to the
// next level, and never back.
func TestAFailedCandidateMovesToTheNextOfItsLevelThenTheNextLevel(t *testing.T) {
	a := admitSets(newSelector(), lns("192.0.2.1", 1), lns("192.0.2.2", 1), lns("192.0.2.3", 2))
	sessions := map[peerKey]int{peerOf("192.0.2.1"): 1}
	wantOrder(t, tryAll(a, selectNow, sessions), "192.0.2.2", "192.0.2.1", "192.0.2.3")
}

// rfc2661 4.4.2, L2TP-41: on error 7, "try another", a LAC that knows
// other LNSs tries one. Selection is not told the code: the move is
// next, as after any failure (design/l2tp.md row R6). In a CDN the
// refusing LNS stays alive for others (row R3); in a StopCCN during
// the exchange it also enters its dead time (row R1).
func TestAReceivedError7MovesTheSessionToTheNextLns(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 1), lns("192.0.2.2", 1)}

	a := admitSets(s, sets...)
	refused, _ := a.next(selectNow, nil)
	moved, ok := a.next(selectNow, nil)
	if !ok || moved.set.ServerEndpoint == refused.set.ServerEndpoint {
		t.Fatalf("after %s refused the call the session got %v, %v", refused.set.ServerEndpoint, moved.set.ServerEndpoint, ok)
	}
	if len(s.deadPeers(selectNow)) != 0 {
		t.Fatal("a CDN put a peer in its dead time")
	}

	b := admitSets(s, sets...)
	stopped, _ := b.next(selectNow, nil)
	s.markDead(stopped.key.peer(), deadStoppedDuringEstablishment, time.Minute, selectNow)
	moved, ok = b.next(selectNow, nil)
	if !ok || moved.set.ServerEndpoint == stopped.set.ServerEndpoint {
		t.Fatalf("after %s stopped the tunnel the session got %v, %v", stopped.set.ServerEndpoint, moved.set.ServerEndpoint, ok)
	}
	// And the sessions that follow skip it.
	for range 3 {
		c, _ := admitSets(s, sets...).next(selectNow, nil)
		if c.set.ServerEndpoint != moved.set.ServerEndpoint {
			t.Fatalf("a later session was given the dead %s", c.set.ServerEndpoint)
		}
	}
}

// ADR 0076 point 9: an attempt holds one set's candidates and nothing
// else; when each has failed the session has nowhere to go.
func TestAnExhaustedSetGivesNoCandidate(t *testing.T) {
	a := admitSets(newSelector(), lns("192.0.2.1", 1), lns("192.0.2.2", 1))
	if got := tryAll(a, selectNow, nil); len(got) != 2 {
		t.Fatalf("got %v, want both candidates once", got)
	}
	if c, ok := a.next(selectNow, nil); ok {
		t.Fatalf("an exhausted set gave %s", c.set.ServerEndpoint)
	}
	if c, ok := admitSets(newSelector()).next(selectNow, nil); ok {
		t.Fatalf("no set gave %s", c.set.ServerEndpoint)
	}
}

// ADR 0074 point 3: the endpoint is an address literal and the FQDN
// form is refused in the first build. A set that reaches selection
// with anything else is never a candidate and is counted.
func TestASetWhoseEndpointIsNotAnAddressIsNeverACandidate(t *testing.T) {
	a := admitSets(newSelector(), lns("lns1.example.net", 0), lns("", 0), lns("2001:db8::1", 5))
	if a.unusable != 2 {
		t.Fatalf("unusable %d, want 2", a.unusable)
	}
	wantOrder(t, tryAll(a, selectNow, nil), "2001:db8::1")
}

// ADR 0076 point 3, reading 4: the key is the instance, the LNS
// address, the group, the assignment id, the tunnel profile and the
// client name, and nothing else of the set.
func TestTunnelKeyHoldsTheAssignmentIdWhenNamed(t *testing.T) {
	s := newSelector()
	set := pipeline.TunnelSet{
		Type: tunnelTypeL2TP, ServerEndpoint: "192.0.2.1", AssignmentID: "gold", ClientAuthID: "lac-a",
		Password: "one", ServerAuthID: "lns-a", PrivateGroupID: "vrf-7",
	}
	keyOf := func(set pipeline.TunnelSet, instance, group, profile string) tunnelKey {
		c, ok := s.admit([]pipeline.TunnelSet{set}, instance, group, profile).next(selectNow, nil)
		if !ok {
			t.Fatal("no candidate")
		}
		return c.key
	}
	base := keyOf(set, "wholesale", "srg-1", "tp-1")
	want := tunnelKey{
		instance: "wholesale", address: netip.MustParseAddr("192.0.2.1"), group: "srg-1",
		assignmentID: "gold", profile: "tp-1", clientName: "lac-a",
	}
	if base != want {
		t.Fatalf("key %+v, want %+v", base, want)
	}

	// The password is used when a tunnel is opened and is not in the
	// key; the server name and the private group are the call's.
	same := set
	same.Password, same.ServerAuthID, same.PrivateGroupID = "two", "lns-b", "vrf-8"
	same.Preference, same.HasPreference = 9, true
	if keyOf(same, "wholesale", "srg-1", "tp-1") != base {
		t.Fatal("a member outside ADR 0076 point 3 changed the key")
	}

	other := map[string]tunnelKey{
		"instance": keyOf(set, "default", "srg-1", "tp-1"),
		"group":    keyOf(set, "wholesale", "srg-2", "tp-1"),
		"profile":  keyOf(set, "wholesale", "srg-1", "tp-2"),
	}
	for member, change := range map[string]func(*pipeline.TunnelSet){
		"address":       func(s *pipeline.TunnelSet) { s.ServerEndpoint = "192.0.2.2" },
		"assignment id": func(s *pipeline.TunnelSet) { s.AssignmentID = "silver" },
		"client name":   func(s *pipeline.TunnelSet) { s.ClientAuthID = "lac-b" },
	} {
		changed := set
		change(&changed)
		other[member] = keyOf(changed, "wholesale", "srg-1", "tp-1")
	}
	for member, key := range other {
		if key == base {
			t.Errorf("a different %s gave the same key", member)
		}
	}
}

// rfc2868 3.7, L2TP-RAD-15 and L2TP-RAD-16: a session without a
// Tunnel-Assignment-ID has the unnamed tunnel's key, which is no named
// tunnel's, and sessions that name the same id between the same
// endpoints have one key.
func TestASessionWithoutAnAssignmentIdNeverJoinsANamedTunnel(t *testing.T) {
	s := newSelector()
	named, unnamed := lns("192.0.2.1", 0), lns("192.0.2.1", 0)
	named.AssignmentID = "gold"
	keyOf := func(set pipeline.TunnelSet) tunnelKey {
		c, _ := admitSets(s, set).next(selectNow, nil)
		return c.key
	}
	tunnels := map[tunnelKey]string{keyOf(named): "the named tunnel"}
	if got, ok := tunnels[keyOf(unnamed)]; ok {
		t.Fatalf("a session without an assignment id found %s", got)
	}
	if _, ok := tunnels[keyOf(named)]; !ok {
		t.Fatal("a second session naming the id did not find its tunnel")
	}
	tunnels[keyOf(unnamed)] = "the unnamed tunnel"
	if got := tunnels[keyOf(unnamed)]; got != "the unnamed tunnel" {
		t.Fatalf("a later session without an assignment id found %q", got)
	}
}

// ADR 0076 point 4, L2TP-96 (rfc2661 5.0: several sessions on one
// tunnel): a tunnel of the key below its session limit takes the
// session.
func TestSessionsOfOneKeyShareATunnel(t *testing.T) {
	profile := renderTunnelProfile(tunnelProfileLeaves{SessionLimit: 3, TunnelLimit: 2})
	for sessions := range 3 {
		if got, index := place([]int{sessions}, 1, profile); got != placeJoin || index != 0 {
			t.Fatalf("with %d sessions on the tunnel: %v, %d, want a join of tunnel 0", sessions, got, index)
		}
	}
	// No tunnel of the key yet: the first session opens it.
	if got, _ := place(nil, 0, profile); got != placeOpen {
		t.Fatalf("with no tunnel: %v, want open", got)
	}
}

// ADR 0076 point 4, L2TP-96 (rfc2661 5.3: several tunnels between one
// pair): the first tunnel at its session limit is full and a second of
// the same key is opened; the second then takes the sessions.
func TestASecondTunnelOfTheSameKeyOpensWhenTheFirstIsFull(t *testing.T) {
	profile := renderTunnelProfile(tunnelProfileLeaves{SessionLimit: 3, TunnelLimit: 2})
	if got, _ := place([]int{3}, 1, profile); got != placeOpen {
		t.Fatalf("with the first tunnel full: %v, want open", got)
	}
	if got, index := place([]int{3, 1}, 2, profile); got != placeJoin || index != 1 {
		t.Fatalf("with a second tunnel: %v, %d, want a join of tunnel 1", got, index)
	}
}

// ADR 0076 point 4, L2TP-RAD-14 to 16: the second tunnel is of the
// same key, so a named tunnel that is full is followed by another
// tunnel of that name, up to the tunnel limit per peer; past it the
// LNS is unavailable for this session and nobody enters a dead time.
func TestAFullTunnelOpensASecondOfTheSameKey(t *testing.T) {
	s := newSelector()
	profile := renderTunnelProfile(tunnelProfileLeaves{SessionLimit: 2, TunnelLimit: 2})
	named := lns("192.0.2.1", 0)
	named.AssignmentID = "gold"
	a := admitSets(s, named, lns("192.0.2.2", 1))
	c, _ := a.next(selectNow, nil)

	tunnels := map[tunnelKey][]int{c.key: {2}}
	if got, _ := place(tunnels[c.key], 1, profile); got != placeOpen {
		t.Fatalf("with the named tunnel full: %v, want open", got)
	}
	tunnels[c.key] = append(tunnels[c.key], 2)
	if got, _ := place(tunnels[c.key], 2, profile); got != placeUnavailable {
		t.Fatalf("at the tunnel limit: %v, want unavailable", got)
	}
	// The limit is per peer: a tunnel of another key toward the same
	// LNS counts against it.
	if got, _ := place(nil, 2, profile); got != placeUnavailable {
		t.Fatalf("a first tunnel of a key past the peer's limit: %v, want unavailable", got)
	}
	// Unavailable is for this session only: it moves on, and the LNS
	// is in nobody's dead time.
	if moved, ok := a.next(selectNow, nil); !ok || moved.set.ServerEndpoint != "192.0.2.2" {
		t.Fatalf("the session moved to %v, %v", moved.set.ServerEndpoint, ok)
	}
	if len(s.deadPeers(selectNow)) != 0 {
		t.Fatal("a limit put a peer in its dead time")
	}
}

// ADR 0076 point 4, ADR 0131: a profile with neither limit set, or one
// set past them, is bounded by the ids there are: 61,440 session ids
// a tunnel and 4,095 tunnel ids.
func TestUnsetLimitsAreTheProtocols(t *testing.T) {
	for _, leaves := range []tunnelProfileLeaves{{}, {SessionLimit: 65535, TunnelLimit: 65535}} {
		profile := renderTunnelProfile(leaves)
		if got, _ := place([]int{sessionIDs - 1}, 1, profile); got != placeJoin {
			t.Fatalf("below %d sessions: %v, want join", sessionIDs, got)
		}
		if got, _ := place([]int{sessionIDs}, tunnelIDs-1, profile); got != placeOpen {
			t.Fatalf("at %d sessions: %v, want open", sessionIDs, got)
		}
		if got, _ := place([]int{sessionIDs}, tunnelIDs, profile); got != placeUnavailable {
			t.Fatalf("at %d tunnels: %v, want unavailable", tunnelIDs, got)
		}
	}
}

// ADR 0076 point 6: a peer in its dead time is skipped by every
// session, in its instance only, until the profile's dead-time has
// run; then it is a candidate again.
func TestADeadPeerIsSkippedForTheDeadTime(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 1), lns("192.0.2.2", 2)}
	s.markDead(peerOf("192.0.2.1"), deadRetransmissionExhausted, 60*time.Second, selectNow)

	wantOrder(t, tryAll(admitSets(s, sets...), selectNow.Add(59*time.Second), nil), "192.0.2.2")
	other := s.admit(sets, "default", "srg-1", "tp-1")
	wantOrder(t, tryAll(other, selectNow.Add(59*time.Second), nil), "192.0.2.1", "192.0.2.2")
	wantOrder(t, tryAll(admitSets(s, sets...), selectNow.Add(60*time.Second), nil), "192.0.2.1", "192.0.2.2")
}

// ADR 0076 point 6: a dead-time of 0 is no dead time.
func TestADeadTimeOfZeroIsNone(t *testing.T) {
	s := newSelector()
	s.markDead(peerOf("192.0.2.1"), deadAuthenticationFailed, 0, selectNow)
	if got := s.deadPeers(selectNow); len(got) != 0 {
		t.Fatalf("dead list %v, want none", got)
	}
	wantOrder(t, tryAll(admitSets(s, lns("192.0.2.1", 1)), selectNow, nil), "192.0.2.1")
}

// ADR 0076 point 7 and Consequences: with every candidate of the set
// in its dead time the one whose dead time ends soonest is tried,
// whatever its level, so a deployment with one LNS recovers when the
// LNS does. It is the one: when it fails too the session ends.
func TestWhenEveryCandidateIsDeadTheOneThatEndsSoonestIsTried(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 1), lns("192.0.2.2", 1), lns("192.0.2.3", 2)}
	s.markDead(peerOf("192.0.2.1"), deadRetransmissionExhausted, 60*time.Second, selectNow)
	s.markDead(peerOf("192.0.2.2"), deadRetransmissionExhausted, 50*time.Second, selectNow)
	s.markDead(peerOf("192.0.2.3"), deadRetransmissionExhausted, 40*time.Second, selectNow)
	now := selectNow.Add(10 * time.Second)

	a := admitSets(s, sets...)
	c, ok := a.next(now, nil)
	if !ok || c.set.ServerEndpoint != "192.0.2.3" {
		t.Fatalf("got %v, %v, want the peer whose dead time ends soonest", c.set.ServerEndpoint, ok)
	}
	s.markDead(c.key.peer(), deadRetransmissionExhausted, 60*time.Second, now)
	if c, ok := a.next(now, nil); ok {
		t.Fatalf("after the one failed the session was given %s", c.set.ServerEndpoint)
	}

	one := newSelector()
	one.markDead(peerOf("192.0.2.1"), deadStoppedDuringEstablishment, time.Minute, selectNow)
	wantOrder(t, tryAll(admitSets(one, lns("192.0.2.1", 1)), selectNow, nil), "192.0.2.1")
}

// ADR 0076 point 7 reads "every candidate of a set": a set with a
// candidate that is alive, and has refused this session, is not all
// dead, so its dead candidates stay skipped. When the candidates a
// session tried have all gone dead behind it the rule holds again.
func TestADeadCandidateIsNotTriedWhileAnotherOfTheSetIsAlive(t *testing.T) {
	s := newSelector()
	sets := []pipeline.TunnelSet{lns("192.0.2.1", 1), lns("192.0.2.2", 1)}
	s.markDead(peerOf("192.0.2.2"), deadRetransmissionExhausted, time.Minute, selectNow)

	a := admitSets(s, sets...)
	wantOrder(t, tryAll(a, selectNow, nil), "192.0.2.1")

	b := admitSets(s, sets...)
	c, _ := b.next(selectNow, nil)
	later := selectNow.Add(time.Second)
	s.markDead(c.key.peer(), deadAuthenticationFailed, time.Minute, later)
	if c, ok := b.next(later, nil); !ok || c.set.ServerEndpoint != "192.0.2.2" {
		t.Fatalf("with both dead the session got %v, %v", c.set.ServerEndpoint, ok)
	}

	// Every candidate tried and every one dead: nothing is left to give.
	d := admitSets(s, lns("192.0.2.9", 1))
	c, _ = d.next(later, nil)
	s.markDead(c.key.peer(), deadRetransmissionExhausted, time.Minute, later)
	if c, ok := d.next(later, nil); ok {
		t.Fatalf("a set with nothing untried gave %s", c.set.ServerEndpoint)
	}
}

// ADR 0076 point 8: the list as the state tree shows it, by instance
// and address, with the leaf's reason names and the seconds left; an
// entry whose time has run is gone, and a peer that fails again takes
// the new reason and the new end.
func TestTheDeadListIsListedWithReasonAndSecondsLeft(t *testing.T) {
	s := newSelector()
	v6 := peerKey{"default", netip.MustParseAddr("2001:db8::1")}
	s.markDead(peerOf("192.0.2.2"), deadStoppedDuringEstablishment, 60*time.Second, selectNow)
	s.markDead(peerOf("192.0.2.1"), deadRetransmissionExhausted, 30*time.Second, selectNow)
	s.markDead(v6, deadAuthenticationFailed, 20*time.Second, selectNow)

	got := s.deadPeers(selectNow.Add(9500 * time.Millisecond))
	want := []deadPeer{
		{"default", v6.address, "AUTHENTICATION_FAILED", 11},
		{"wholesale", netip.MustParseAddr("192.0.2.1"), "RETRANSMISSION_EXHAUSTED", 21},
		{"wholesale", netip.MustParseAddr("192.0.2.2"), "STOPPED_DURING_ESTABLISHMENT", 51},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dead list %+v, want %+v", got, want)
	}

	s.markDead(peerOf("192.0.2.1"), deadAuthenticationFailed, 60*time.Second, selectNow.Add(25*time.Second))
	got = s.deadPeers(selectNow.Add(30 * time.Second))
	want = []deadPeer{
		{"wholesale", netip.MustParseAddr("192.0.2.1"), "AUTHENTICATION_FAILED", 55},
		{"wholesale", netip.MustParseAddr("192.0.2.2"), "STOPPED_DURING_ESTABLISHMENT", 30},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dead list %+v, want %+v", got, want)
	}
	if got := newSelector().deadPeers(selectNow); len(got) != 0 {
		t.Fatalf("a new leader's dead list %v, want none", got)
	}
}
