// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"cmp"
	"net/netip"
	"slices"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// LNS selection (ADR 0076; design/l2tp.md "A LAC session, step by
// step", steps 4, 5 and 8): the order a session's tunnel sets are
// tried in, the key a tunnel is shared by, what the two limits allow
// and the dead list. Everything here is a decision over what its one
// caller, the handoff provider, tells it: the sessions this CP holds
// toward each LNS, the tunnels of a key, the time. It starts no
// goroutine, takes no lock and reads no clock, so the caller is the
// one place that serialises a selector and its attempts.

// peerKey is an LNS as the session count and the dead list know it:
// an address in a network instance, across every resilience group and
// tunnel (ADR 0076 points 2 and 6).
type peerKey struct {
	instance string
	address  netip.Addr
}

// tunnelKey is ADR 0076 point 3's key (design/l2tp.md reading 4): the
// sessions of one key share a tunnel and no other session joins it.
// assignmentID is empty for a set that names none, so a session
// without a Tunnel-Assignment-ID never has the key of a named tunnel
// (rfc2868 3.7, L2TP-RAD-15, L2TP-RAD-16). clientName is the set's
// Tunnel-Client-Auth-ID as it was given, empty when the profile's Host
// Name is used: the profile is in the key too, so either way a tunnel
// runs under the Host Name its sessions asked for. The password is
// not in the key (point 3).
type tunnelKey struct {
	instance     string
	address      netip.Addr
	group        string
	assignmentID string
	profile      string
	clientName   string
}

func (k tunnelKey) peer() peerKey { return peerKey{k.instance, k.address} }

// candidate is one set of a session with the key of the tunnel that
// would carry the session to it.
type candidate struct {
	set pipeline.TunnelSet
	key tunnelKey
}

// deadReason is why a peer entered its dead time, by the names of the
// dead-peer list's `reason` leaf (yang/osvbng-l2tp.yang): ADR 0076 point
// 6's three causes, and the stall of ADR 0087 point 13, which has a
// reason of its own "so state tells a peer that hangs from one that is
// unreachable" (ADR 0087 point 20). A CDN that answers our ICRQ is not
// one of them.
type deadReason string

const (
	deadRetransmissionExhausted    deadReason = "RETRANSMISSION_EXHAUSTED"
	deadStoppedDuringEstablishment deadReason = "STOPPED_DURING_ESTABLISHMENT"
	deadAuthenticationFailed       deadReason = "AUTHENTICATION_FAILED"
	deadExchangeStalled            deadReason = "EXCHANGE_STALLED"
)

type deadEntry struct {
	reason deadReason
	until  time.Time
}

// selector is what selection keeps between sessions: the rotation and
// the dead list. Both are this CP's memory only; a new leader starts
// with neither and pays one failed establishment per dead peer (ADR
// 0076 point 8).
type selector struct {
	admissions uint64
	dead       map[peerKey]deadEntry
}

func newSelector() *selector {
	return &selector{dead: map[peerKey]deadEntry{}}
}

// attempt is one session's walk over its sets. A candidate leaves it
// when next returns it, so a failed one is never offered to the same
// session again and an attempt that returns false is exhausted: the
// session ends, it is never given another set (ADR 0076 point 9).
type attempt struct {
	s        *selector
	rotation uint64
	// levels holds the candidates not yet tried, one slice per
	// preference level in the order the levels are tried; peers is every
	// candidate's peer, tried or not, which is what "every candidate of
	// a set" in point 7 is asked of.
	levels [][]candidate
	peers  []peerKey
	// unusable counts the sets left out because their endpoint is not
	// an address literal (ADR 0074 point 3: the FQDN form is refused in
	// the first build), for the caller's drop counter.
	unusable int
	// lastResort is set once point 7's one candidate has been given.
	lastResort bool
}

// level is a set's place in the order: its Tunnel-Preference, lowest
// first, and above every value a preference can take when the set has
// none (rfc2868 3.8, L2TP-RAD-17; ADR 0074 point 5).
func level(set pipeline.TunnelSet) uint64 {
	if !set.HasPreference {
		return 1 << 32
	}
	return uint64(set.Preference)
}

// admit starts a session's attempt over its sets: instance and profile
// are its circuit's LAC binding, group is the session's resilience
// group. Each admission takes the next rotation value, which is what
// breaks a tie between equally loaded candidates (ADR 0076 point 1):
// a fresh box has every count at zero, and a tie broken by position
// would put every session of a burst on the first name.
func (s *selector) admit(sets []pipeline.TunnelSet, instance, group, profile string) *attempt {
	a := &attempt{s: s, rotation: s.admissions}
	s.admissions++
	ordered := slices.Clone(sets)
	slices.SortStableFunc(ordered, func(x, y pipeline.TunnelSet) int {
		return cmp.Compare(level(x), level(y))
	})
	var last uint64
	for _, set := range ordered {
		address, err := netip.ParseAddr(set.ServerEndpoint)
		if err != nil {
			a.unusable++
			continue
		}
		c := candidate{set: set, key: tunnelKey{
			instance: instance, address: address, group: group,
			assignmentID: set.AssignmentID, profile: profile, clientName: set.ClientAuthID,
		}}
		if l := level(set); len(a.levels) == 0 || l != last {
			a.levels = append(a.levels, nil)
			last = l
		}
		a.levels[len(a.levels)-1] = append(a.levels[len(a.levels)-1], c)
		a.peers = append(a.peers, c.key.peer())
	}
	return a
}

// next is the candidate to try now, the first time and after each
// failure, whatever failed: a received error 7, "try another", is the
// same move (rfc2661 4.4.2, L2TP-41). sessions is the count of ADR
// 0076 point 2 per peer, derived by the caller from the tunnels it
// holds.
//
// The levels are walked lowest first; in a level the candidates in
// their dead time are skipped, the one with the fewest sessions is
// taken and equals are told apart by the admission's rotation (point
// 1). A level with nothing left gives way to the next. When that finds
// nobody and every candidate of the set is in its dead time, the one
// whose dead time ends soonest is given, once (point 7: "the one").
// False means the set is exhausted for this session.
func (a *attempt) next(now time.Time, sessions map[peerKey]int) (candidate, bool) {
	for l, cands := range a.levels {
		var tied []int
		fewest := 0
		for i, c := range cands {
			peer := c.key.peer()
			if a.s.isDead(peer, now) {
				continue
			}
			n := sessions[peer]
			if len(tied) == 0 || n < fewest {
				tied, fewest = append(tied[:0], i), n
			} else if n == fewest {
				tied = append(tied, i)
			}
		}
		if len(tied) > 0 {
			return a.take(l, tied[a.rotation%uint64(len(tied))]), true
		}
	}
	if a.lastResort {
		return candidate{}, false
	}
	for _, peer := range a.peers {
		if !a.s.isDead(peer, now) {
			return candidate{}, false
		}
	}
	at, index, found := 0, 0, false
	var soonest time.Time
	for l, cands := range a.levels {
		for i, c := range cands {
			if until := a.s.dead[c.key.peer()].until; !found || until.Before(soonest) {
				at, index, found, soonest = l, i, true, until
			}
		}
	}
	if !found {
		return candidate{}, false
	}
	a.lastResort = true
	return a.take(at, index), true
}

func (a *attempt) take(level, index int) candidate {
	c := a.levels[level][index]
	a.levels[level] = slices.Delete(a.levels[level], index, index+1)
	return c
}

// placement is what the limits allow a session on one candidate.
type placement int

const (
	// placeJoin: a tunnel of the key has room.
	placeJoin placement = iota
	// placeOpen: every tunnel of the key is full, or there is none, and
	// the peer is below the tunnel limit.
	placeOpen
	// placeUnavailable: this LNS cannot take this session; the session
	// moves on and the peer does not enter its dead time.
	placeUnavailable
)

// place is ADR 0076 point 4 for one session on one candidate.
// keySessions is the session count of each tunnel of the candidate's
// key, in the caller's order; peerTunnels is how many tunnels are held
// with the candidate's peer. With placeJoin the index is the first
// tunnel of keySessions below the profile's session limit. The
// profile's limits are already the protocol's 65535 where the operator
// set none (renderTunnelProfile).
func place(keySessions []int, peerTunnels int, profile tunnelProfile) (placement, int) {
	for i, n := range keySessions {
		if n < int(profile.sessionLimit) {
			return placeJoin, i
		}
	}
	if peerTunnels < int(profile.tunnelLimit) {
		return placeOpen, 0
	}
	return placeUnavailable, 0
}

// markDead puts a peer in its dead time for one of point 6's reasons.
// deadTime is the dead-time of the profile the failed tunnel ran
// under, and zero is no dead time at all. A peer already listed takes
// the new reason and the new end.
func (s *selector) markDead(peer peerKey, reason deadReason, deadTime time.Duration, now time.Time) {
	if deadTime <= 0 {
		return
	}
	s.dead[peer] = deadEntry{reason: reason, until: now.Add(deadTime)}
}

// isDead also forgets an entry whose time has run out, so the list
// holds no peer longer than its dead time plus the wait for the next
// reader.
func (s *selector) isDead(peer peerKey, now time.Time) bool {
	e, ok := s.dead[peer]
	if !ok {
		return false
	}
	if !now.Before(e.until) {
		delete(s.dead, peer)
		return false
	}
	return true
}

// deadPeer is one row of the state tree's dead-peer list (ADR 0076
// point 8).
type deadPeer struct {
	instance    string
	address     netip.Addr
	reason      deadReason
	secondsLeft uint32
}

// deadPeers is the dead list at now, by instance and address. The
// seconds left are rounded up: a peer still skipped never reads zero.
func (s *selector) deadPeers(now time.Time) []deadPeer {
	var out []deadPeer
	for peer, e := range s.dead {
		if !s.isDead(peer, now) {
			continue
		}
		left := e.until.Sub(now)
		out = append(out, deadPeer{
			instance: peer.instance, address: peer.address, reason: e.reason,
			secondsLeft: uint32((left + time.Second - 1) / time.Second),
		})
	}
	slices.SortFunc(out, func(x, y deadPeer) int {
		return cmp.Or(cmp.Compare(x.instance, y.instance), x.address.Compare(y.address))
	})
	return out
}
