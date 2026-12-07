// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The LAC: the pipeline's handoff provider for rfc2868 Tunnel-Type 3
// (ADR 0071 points 3 to 5; design/l2tp.md "A LAC session, step by
// step", steps 4 to 9) and the ICRQ and ICCN a LAC builds (rfc2661 6.6,
// 6.8; ADR 0077 points 4 and 5; ADR 0078 point 3).
//
// Everything below the four provider methods runs on the component's
// own goroutine (component.go, Run), which is the one place that
// serialises the selector, the sessions and the tunnels of a key
// (select.go asks for exactly that).

// The PPP Protocol field values of the two authentication protocols,
// as ppp.Record carries what LCP agreed (rfc1334 section 2; rfc1994
// section 3), and the Proxy Authen Type they map to (rfc2661 4.4.5:
// "2 - PPP CHAP", "3 - PPP PAP").
const (
	pppPAP  = 0xc023
	pppCHAP = 0xc223

	proxyAuthenCHAP = 2
	proxyAuthenPAP  = 3
)

// The provider is found by its tunnel type, and losing the optional
// interface would silently stop a circuit's own set from being used.
var (
	_ pipeline.HandoffProvider = (*Component)(nil)
	_ pipeline.CircuitTunnels  = (*Component)(nil)
)

// TunnelType is rfc2868 3.1's value for L2TP.
func (c *Component) TunnelType() uint32 { return tunnelTypeL2TP }

// Serves is whether the circuit is a LAC: it has a binding, which is
// the lac container's tunnel-profile being set (ADR 0075 point 10). A
// tunnel set from AAA on any other circuit is a reject (ADR 0071 point
// 3, L2TP-RAD-4).
func (c *Component) Serves(circuit string) bool {
	_, ok := c.current().lacBindings[circuit]
	return ok
}

// CircuitTunnels is the binding's own tunnel set, what the session of
// an answer that named none is handed off by (ADR 0075 points 10 and
// 11); nil for a circuit that is no LAC or whose binding names no set,
// whose sessions then terminate here.
func (c *Component) CircuitTunnels(circuit string) []pipeline.TunnelSet {
	v := c.current()
	return v.tunnelSets[v.lacBindings[circuit].tunnelSet]
}

// UserTunnels is a LOCAL user's tunnel set (ADR 0075 point 6), for the
// aaa component's LOCAL identity, which answers with it as with the
// user's other leaves; nil for a user that names none.
func (c *Component) UserTunnels(username string) []pipeline.TunnelSet {
	v := c.current()
	return v.tunnelSets[v.userTunnelSets[username]]
}

// Open takes a session the pipeline hands off. It runs under the
// session's key, so it only queues: the answer comes from the
// provider goroutine.
func (c *Component) Open(h pipeline.Handoff) {
	c.post(func() { c.opened(h) })
}

// Release is the access side ending a handed-off session (a PADT, a
// timeout, an operator): the provider sends the CDN (ADR 0071 point 5;
// rows A3, A9 and A12).
func (c *Component) Release(key string, cause journalv1.TerminateCause) {
	c.post(func() { c.released(key, cause) })
}

// heldTunnel is a tunnel as the component holds it, and the host its
// goroutine reports to (tunnelHost). What a tunnel says of a call is
// queued for the provider goroutine with the tunnel that said it.
type heldTunnel struct {
	c   *Component
	t   *tunnel
	cfg tunnelConfig
	key tunnelKey
	// The Vrf entity id of the tunnel's instance (entity.go).
	vrf string
	// A resumed tunnel that was authenticated and whose secret the
	// restore could not rebuild (component.go, resume).
	secretLost bool
	// The l2tp profile of a tunnel group's tunnel, by name (ADR 0075
	// point 9); empty for a LAC's.
	l2tpProfile string

	// The provider goroutine's: the sessions it has put on the tunnel,
	// waiting ones included (ADR 0076 point 2), whether the tunnel has
	// left selection, and whether its peer was put in its dead time for
	// it.
	sessions int
	ended    bool
	blamed   bool
}

// lacSession is one handed-off session as the provider holds it, from
// Open until it is released, ended or failed.
type lacSession struct {
	key string
	// h is nil for a session a restore found established: its Handoff
	// died with the leader that held it.
	h       pipeline.Handoff
	profile tunnelProfile
	record  ppp.Record
	attempt *attempt
	// The candidate being tried, the tunnel its call is on and the key
	// that call has there. A call key is used once: what a tunnel
	// reports of a call that is over can then never be taken for the
	// same subscriber's next one.
	candidate candidate
	tunnel    *heldTunnel
	callKey   string
	// What the ICRQ and ICCN said, for the session's record once the
	// call is established.
	evidence    *journalv1.L2TpEvidence
	established bool
}

// failureNames is a failure for a log line.
var failureNames = map[failure]string{
	failExhausted:         "retransmission exhausted",
	failStoppedInExchange: "StopCCN during establishment",
	failAuthentication:    "tunnel authentication failed",
	failTunnelRefused:     "tunnel refused",
	failCallRefused:       "call refused",
	failCallUnacceptable:  "call answer not acceptable",
	failNoSyncFraming:     "no synchronous framing",
	failTunnelClosed:      "tunnel closed",
	failWithdrawn:         "withdrawn at a restore",
	failLocal:             "local failure",
	failStalled:           "acknowledged and never answered",
}

// deadReasons is ADR 0076 point 6's three causes by the failure a
// tunnel reports. An exchange the LNS acknowledged and never answered
// is, for the candidate, exactly an exhausted one (ADR 0087 point 13):
// the LNS did not answer for one cycle, it enters its dead time and
// the sessions move on. Only the reason it is listed with differs (ADR
// 0087 point 20).
var deadReasons = map[failure]deadReason{
	failExhausted:         deadRetransmissionExhausted,
	failStalled:           deadExchangeStalled,
	failStoppedInExchange: deadStoppedDuringEstablishment,
	failAuthentication:    deadAuthenticationFailed,
}

func (ht *heldTunnel) now() time.Time { return ht.c.clock() }

func (ht *heldTunnel) transmit(id string, b []byte) {
	ht.c.transmit(id, ht.cfg.resilienceGroup, b)
}

func (ht *heldTunnel) deleteTunnel(string) {
	ht.c.post(func() { ht.c.removed(ht) })
}

func (ht *heldTunnel) tunnelEnded(_ string, why failure) {
	ht.c.post(func() { ht.c.tunnelEnded(ht, why) })
}

func (ht *heldTunnel) callEstablished(key string, call establishedCall) {
	ht.c.post(func() { ht.c.callEstablished(key, call) })
}

// callFailed: a call of ours did not establish. A peer's call that
// ends before its ICCN is accepted has no owner yet: nothing was
// placed for it and the frontend never heard of it.
func (ht *heldTunnel) callFailed(key string, why failure) {
	if ht.lns() {
		return
	}
	ht.c.post(func() { ht.c.callFailed(ht, key, why) })
}

func (ht *heldTunnel) callEnded(key string, e callEnd) {
	if ht.lns() {
		ht.c.post(func() { ht.c.lnsEnded(key, e) })
		return
	}
	ht.c.post(func() { ht.c.callEnded(key, e) })
}

// lns says the tunnel is a tunnel group's, opened by a peer.
func (ht *heldTunnel) lns() bool {
	return ht.cfg.role == journalv1.L2TpTunnelRecord_ROLE_LNS
}

// serves: the frontend is attached before Run and never changes, so
// a tunnel's goroutine may read it.
func (ht *heldTunnel) serves() bool { return ht.c.lns != nil }

func (ht *heldTunnel) sequences() bool {
	return ht.c.sequences(ht.c.current(), ht.cfg.resilienceGroup)
}

func (ht *heldTunnel) callConnected(call connectedCall) {
	ht.c.post(func() { ht.c.lnsEstablished(ht, call) })
}

// callLinkInfo: a Set-Link-Info's AVPs are recorded on the session's
// state with rfc3437's (lcpopts.go, vbng #563); its ACCM is applied to
// nothing, a PPPoE access having none (design reading 23).
func (ht *heldTunnel) callLinkInfo(string, []avp) {}

func (ht *heldTunnel) count(leaf string, n uint64) { ht.c.count(leaf, n) }

func (ht *heldTunnel) drop(reason string) { ht.c.drop(reason) }

// opened starts a handed-off session's walk over its sets (step 4).
func (c *Component) opened(h pipeline.Handoff) {
	v := c.current()
	key := h.Key()
	// A session of the same subscriber the provider still holds was
	// never released: its call is cleared before the new one is placed,
	// so no call is left at an LNS with nothing behind it.
	if old := c.sessions[key]; old != nil {
		c.leave(old, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE)
	}
	binding, ok := v.lacBindings[h.Circuit()]
	if !ok {
		// The binding left the tree after Serves was asked.
		c.fail(&lacSession{key: key, h: h}, "the circuit has no LAC binding")
		return
	}
	// A frontend that hands over no PPP record forwards nothing of a
	// link: the session then carries no proxy AVP.
	record, _ := h.Link().(ppp.Record)
	s := &lacSession{key: key, h: h, profile: v.tunnelProfiles[binding.tunnelProfile], record: record}
	// rfc2661 6.8: (Tx) Connect Speed "MUST be present" in the ICCN,
	// and its one source until vbng #563 is the profile's leaf (ADR
	// 0078 point 3). The l2tp-lac-binding verifier holds the leaf; a
	// stored tree that predates the rule is refused here, by name.
	if s.profile.txConnectSpeed == nil {
		c.fail(s, "tunnel profile "+binding.tunnelProfile+" has no tx-connect-speed")
		return
	}
	c.mu.Lock()
	s.attempt = c.sel.admit(h.Tunnels(), binding.networkInstance, h.ResilienceGroup(), binding.tunnelProfile)
	c.mu.Unlock()
	// ADR 0074 points 3 and 11: the FQDN form of an endpoint is
	// refused in the first build and counted (L2TP-RAD-9).
	for range s.attempt.unusable {
		c.drop(dropEndpoint)
	}
	if s.attempt.unusable > 0 {
		c.sample.Warn("l2tp: tunnel sets left out, the endpoint is not an address", "key", key, "sets", s.attempt.unusable)
	}
	c.sessions[key] = s
	c.try(s)
}

// try moves a session to the next candidate of its set until one
// takes it (steps 4 and 8; ADR 0076 points 1 and 9). An exhausted set
// ends the session: it is never given the other set.
func (c *Component) try(s *lacSession) {
	for {
		c.mu.Lock()
		next, ok := s.attempt.next(c.clock(), c.peerSessions())
		c.mu.Unlock()
		if !ok {
			delete(c.sessions, s.key)
			c.fail(s, "every LNS of the set has failed")
			return
		}
		s.candidate = next
		if c.place(s) {
			return
		}
	}
}

// peerSessions is ADR 0076 point 2's count: every session from this
// CP to each LNS address in an instance, across every group and
// tunnel in service, the ones waiting on a tunnel in its exchange
// included, so a burst is spread by more than the rotation.
func (c *Component) peerSessions() map[peerKey]int {
	out := map[peerKey]int{}
	for key, tunnels := range c.byKey {
		for _, ht := range tunnels {
			out[key.peer()] += ht.sessions
		}
	}
	return out
}

// place puts a session's call on a tunnel of its candidate's key
// (step 5; ADR 0076 points 3 and 4; rows C1 and C13). False means the
// candidate cannot take this session: nothing was sent and no peer is
// blamed.
func (c *Component) place(s *lacSession) bool {
	key := s.candidate.key
	tunnels := c.byKey[key]
	counts := make([]int, len(tunnels))
	for i, ht := range tunnels {
		counts[i] = ht.sessions
	}
	var ht *heldTunnel
	switch where, i := place(counts, c.peerTunnels(key.peer()), s.profile); where {
	case placeJoin:
		ht = tunnels[i]
	case placeOpen:
		var err error
		if ht, err = c.openTunnel(s); err != nil {
			c.sample.Warn("l2tp: tunnel not opened", "key", s.key, "peer", key.address.String(), "network_instance", key.instance, "error", err)
			return false
		}
	default:
		c.sample.Log(slog.LevelInfo, "l2tp: LNS at its limits for this session", "key", s.key, "peer", key.address.String(), "network_instance", key.instance)
		return false
	}
	icrq, iccn, evidence := s.avps(ht)
	s.tunnel, s.callKey, s.evidence = ht, c.callKey(s.key), evidence
	c.calls[s.callKey] = s
	ht.sessions++
	if ht.t.open(s.callKey, icrq, iccn) {
		return true
	}
	// The tunnel's goroutine has ended and its word of that is still
	// on its way. The tunnel leaves selection now and the same
	// candidate is placed again: a tunnel of ours that was already
	// gone is no failure of the LNS's.
	c.unseat(s)
	c.retire(ht)
	return c.place(s)
}

// peerTunnels is "the profile's tunnel limit per peer" counted: the
// tunnels in service this CP holds with one address in an instance,
// whatever their key (select.go, place) and whichever end opened them
// (the leaf: "The most tunnels held with one peer").
func (c *Component) peerTunnels(peer peerKey) int {
	n := len(c.inbound[peer])
	for k, list := range c.byKey {
		if k.peer() == peer {
			n += len(list)
		}
	}
	return n
}

// callKey names one call of a session on a tunnel.
func (c *Component) callKey(key string) string {
	c.callSeq++
	return key + "#" + strconv.FormatUint(c.callSeq, 10)
}

// openTunnel is row C1's Local Open request for the session's
// candidate (step 5): "the tunnel's local address is the group's in
// the binding's instance, of the endpoint's family, and a group with
// none there is the refusal of ADR 0069 point 3", as is a RADIUS
// Tunnel-Client-Endpoint that names another address. The members'
// capabilities are held before anything is written or placed
// (entity.go). The tunnel's secret is the opening session's set's,
// and its Host Name check that set's Tunnel-Server-Auth-ID (ADR 0076
// point 3: "The password is not in the key: it is used when a tunnel
// is opened").
func (c *Component) openTunnel(s *lacSession) (*heldTunnel, error) {
	v := c.current()
	key, set := s.candidate.key, s.candidate.set
	local, ok := v.localAddresses[localAddressKey{key.group, key.instance, key.address.Is6()}]
	if !ok {
		return nil, fmt.Errorf("resilience group %s has no local address of %s's family in network instance %s (ADR 0069 point 3)", key.group, key.address, key.instance)
	}
	if set.ClientEndpoint != "" {
		if named, err := netip.ParseAddr(set.ClientEndpoint); err != nil || named != local {
			return nil, fmt.Errorf("Tunnel-Client-Endpoint %q is not resilience group %s's local address %s (ADR 0069 point 3)", set.ClientEndpoint, key.group, local)
		}
	}
	if err := c.refuse(v, key.group, journalv1.L2TpTunnelRecord_ROLE_LAC, s.profile, key.address); err != nil {
		return nil, err
	}
	ht := &heldTunnel{c: c, key: key, vrf: vrfOf(v, key.instance)}
	ht.cfg = c.config(c.newID(), key, local, s.profile, set.ServerAuthID, []byte(set.Password))
	t, ok := newTunnel(ht.cfg, ht, c.clock())
	if !ok {
		return nil, errors.New("no tunnel id is free for this local address")
	}
	ht.t = t
	c.hold(ht)
	c.log.Info("l2tp: tunnel opened", "tunnel", ht.cfg.id, "peer", key.address.String(), "local", local.String(),
		"network_instance", key.instance, "resilience_group", key.group, "tunnel_profile", key.profile)
	go t.run()
	return ht, nil
}

// unseat takes a session off the tunnel its call was on.
func (c *Component) unseat(s *lacSession) {
	delete(c.calls, s.callKey)
	s.tunnel.sessions--
	s.tunnel = nil
}

// leave ends a session the provider holds from our side: it is
// forgotten and its call released, which sends the CDN of row S25, or
// nothing for a call still waiting for its tunnel (row S26).
func (c *Component) leave(s *lacSession, cause journalv1.TerminateCause) {
	ht := s.tunnel
	delete(c.sessions, s.key)
	c.unseat(s)
	ht.t.release(s.callKey, cause)
}

// released is Release on the provider goroutine. A key that is not
// held is a session the provider already ended, or never had.
func (c *Component) released(key string, cause journalv1.TerminateCause) {
	if s := c.sessions[key]; s != nil {
		c.leave(s, cause)
	}
}

// fail ends a session whose handoff could not be made (step 8; ADR
// 0076 point 10: "The provider reports the failure and the pipeline
// terminates the session through its one teardown routine; the
// frontend sends a Terminate-Request with no authentication verdict").
// No text names the terminate cause of a handoff that never was: it
// is Lost Service, what the frontend ends a session with whose
// service could not be provided after its credential was accepted.
func (c *Component) fail(s *lacSession, why string) {
	c.count("handoffs-failed", 1)
	c.sample.Warn("l2tp: handoff failed", "key", s.key, "reason", why)
	c.finish(s, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE)
}

// finish runs the one teardown routine for a session the provider
// ends (ADR 0071 point 5): through its Handoff, which is refused for
// a session that is already over, or through the core for a session a
// restore found, which has none.
func (c *Component) finish(s *lacSession, cause journalv1.TerminateCause) {
	var err error
	if s.h != nil {
		err = s.h.Ended(cause)
	} else {
		err = c.core.Terminate(s.key, cause)
	}
	if err != nil {
		c.log.Info("l2tp: session was not ended by the provider", "key", s.key, "cause", cause.String(), "error", err)
	}
}

// retire takes a tunnel out of service: out of selection, or for a
// tunnel a peer opened out of that peer's count.
func (c *Component) retire(ht *heldTunnel) {
	if ht.ended {
		return
	}
	ht.ended = true
	same := func(other *heldTunnel) bool { return other == ht }
	if ht.lns() {
		peer := ht.key.peer()
		c.inbound[peer] = slices.DeleteFunc(c.inbound[peer], same)
		return
	}
	c.byKey[ht.key] = slices.DeleteFunc(c.byKey[ht.key], same)
	if len(c.byKey[ht.key]) == 0 {
		delete(c.byKey, ht.key)
	}
}

// blame puts a tunnel's LNS in its dead time when the tunnel ended
// for one of ADR 0076 point 6's three causes, once per tunnel, with
// the dead-time of the profile the tunnel ran under (zero is none).
// A tunnel says why it ended to each waiting call first and for
// itself after, and the first word must mark the peer: a session that
// moves on asks the selector at once, and whether every candidate of
// its set is dead decides what it is given (point 7).
//
// A tunnel a peer opened marks nothing: the dead time is of "an LNS
// address ... skipped by every session" a LAC places (ADR 0076 point
// 6), and that peer is no LNS of ours.
func (c *Component) blame(ht *heldTunnel, why failure) {
	reason, dead := deadReasons[why]
	deadTime := ht.cfg.profile.deadTime
	if !dead || ht.blamed || deadTime == 0 || ht.lns() {
		return
	}
	ht.blamed = true
	peer := ht.key.peer()
	c.mu.Lock()
	c.sel.markDead(peer, reason, deadTime, c.clock())
	c.mu.Unlock()
	c.count("peers-marked-dead", 1)
	c.log.Info("l2tp: peer marked dead", "peer", peer.address.String(), "network_instance", peer.instance, "reason", string(reason), "dead_time", deadTime.String())
}

// tunnelEnded: the tunnel left service (rows R1 and R2, S18; ADR 0076
// points 6 and 11). It stays for the dispatch until it is removed, so
// the retention of rfc2661 5.7 can acknowledge.
func (c *Component) tunnelEnded(ht *heldTunnel, why failure) {
	c.retire(ht)
	c.blame(ht, why)
	c.log.Info("l2tp: tunnel ended", "tunnel", ht.cfg.id, "peer", ht.key.address.String(), "reason", failureNames[why])
}

// removed: the tunnel is gone, the last thing it says. Its entity is
// deleted here, on the queue its calls' ends came through, so every
// session that named the tunnel has been ended, and its bridge member
// with it, before the tunnel it names goes (the driver refuses to
// delete a tunnel that still holds sessions).
func (c *Component) removed(ht *heldTunnel) {
	c.retire(ht)
	c.unplace(ht.cfg.id)
	c.mu.Lock()
	delete(c.tunnels, ht.cfg.id)
	c.mu.Unlock()
}

// callEstablished: the LNS acknowledged the ICCN (step 7; ADR 0071
// point 4; row A5). The session's record gains its l2tp evidence, the
// core applies the entity again, from which the frontend builds the
// bridge member, and the frontend sends the held reply.
func (c *Component) callEstablished(callKey string, call establishedCall) {
	s := c.calls[callKey]
	if s == nil {
		// Released while the ICCN was in flight; the tunnel has the
		// release behind this and sends the CDN.
		return
	}
	ev := s.evidence
	ev.LocalSessionId, ev.PeerSessionId, ev.CallSerialNumber = uint32(call.localSessionID), uint32(call.peerSessionID), call.callSerialNumber
	tun := lacView(s.tunnel.cfg, s.candidate, call.callSerialNumber).attributes()
	if err := s.h.Established(func(sc *journalv1.SessionContext) { sc.L2Tp, sc.Tunnel = ev, tun }); err != nil {
		// The session ended meanwhile, or its record or entity could
		// not be written. Either way no subscriber is behind the call:
		// it is cleared, and a session the core still holds, which has
		// no member and no reply, is ended (the core refuses that for
		// one that is over). The CDN's result is row S25's for a cause
		// that is not the subscriber's own: the true cause, if there
		// is one, is on a release that is still on its way.
		c.log.Warn("l2tp: session not established on the access side, call cleared", "key", s.key, "tunnel", s.tunnel.cfg.id, "error", err)
		c.leave(s, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE)
		c.finish(s, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE)
		return
	}
	s.established = true
	c.log.Info("l2tp: session established", "key", s.key, "tunnel", ev.GetTunnelId(),
		"local_session_id", ev.GetLocalSessionId(), "peer_session_id", ev.GetPeerSessionId(), "call_serial_number", ev.GetCallSerialNumber())
}

// callFailed: a call ended before it was established (step 8; rows
// R1, R3 and R6; readings 19 and 25). The session moves to the next
// candidate of its set, whatever failed; the three causes of ADR 0076
// point 6 put the LNS in its dead time first.
//
// One case is not a failed candidate. A tunnel that had already left
// service when it was handed the call (the tunnel said so before it
// said this, and its reason is our own close: an empty tunnel's idle
// rule, a clear) never tried the LNS for this session, so the session
// is placed on the same candidate again, on a tunnel that is in
// service or a new one. A tunnel that closed under a call that was
// waiting on it tells the call first, and that is a failed candidate
// like step 8's StopCCN during the exchange.
func (c *Component) callFailed(ht *heldTunnel, callKey string, why failure) {
	s := c.calls[callKey]
	if s == nil {
		// Released meanwhile, or a call a restore withdrew, whose
		// session the restore ends.
		return
	}
	c.blame(ht, why)
	c.unseat(s)
	c.sample.Log(slog.LevelInfo, "l2tp: candidate failed", "key", s.key, "peer", ht.key.address.String(), "tunnel", ht.cfg.id, "reason", failureNames[why])
	if ht.ended && why == failTunnelClosed && c.place(s) {
		return
	}
	c.try(s)
}

// callEnded: the far end ended an established call, or its tunnel
// ended under it (step 9; rows R2 and R4; ADR 0071 point 5). The
// session is terminated through the routine with the cause the tunnel
// read, and no CDN answers a CDN (reading 18). The code and text are
// logged; an ended session has no state entry to show them on.
func (c *Component) callEnded(callKey string, e callEnd) {
	s := c.calls[callKey]
	if s == nil {
		return
	}
	tunnel := s.tunnel.cfg.id
	delete(c.sessions, s.key)
	c.unseat(s)
	msg, how := e.line("session")
	c.log.Info(msg, append([]any{"key", s.key, "tunnel", tunnel}, how...)...)
	c.finish(s, e.cause)
}

// avps builds the session's part of the ICRQ and the ICCN for a call
// on one tunnel, and the evidence that says what was sent (rfc2661
// 6.6, 6.8; rows A4 and A5). The tunnel adds what a call owns: the
// Assigned Session ID, the Call Serial Number, Bearer Type with
// neither bit and Framing Type sync (call.go). Physical Channel ID is
// never sent: it is a node-local handle by nature (rule 5; L2TP-81).
// Sequencing Required is never sent (ADR 0069 point 6).
func (s *lacSession) avps(ht *heldTunnel) (icrq, iccn []avp, ev *journalv1.L2TpEvidence) {
	p, set := s.profile, s.candidate.set
	ev = &journalv1.L2TpEvidence{Role: journalv1.L2TpTunnelRecord_ROLE_LAC, TunnelId: ht.cfg.id, PrivateGroupId: set.PrivateGroupID}

	// 4.4.4: Calling Number, Called Number and Sub-Address are ASCII
	// strings whose meaning the two administrators agree. Each is its
	// format over what the username-format expands over (ADR 0075
	// point 5); an unset leaf, or a format with nothing to say for
	// this session, sends no AVP (ADR 0075 point 4).
	outer, inner := s.h.Vlans()
	req := pipeline.AuthRequest{ClientMAC: s.h.ClientMAC(), OuterVlan: outer, InnerVlan: inner, Evidence: s.h.Evidence()}
	for _, n := range []struct {
		typ    attr
		format string
		kept   *string
	}{
		{attrCallingNumber, p.callingNumberFormat, &ev.CallingNumber},
		{attrCalledNumber, p.calledNumberFormat, &ev.CalledNumber},
		{attrSubAddress, p.subAddressFormat, &ev.SubAddress},
	} {
		if number := aaa.Expand(n.format, req); number != "" {
			icrq = append(icrq, avpOctets(n.typ, []byte(number)))
			*n.kept = number
		}
	}
	// vbng #563 adds here: the Access Line AVPs of rfc5515 for each
	// value the session's evidence holds, filtered by access-line-avps
	// (ADR 0078 point 2), and the Session DS AVP of rfc3308 when
	// session-dscp is set (ADR 0078 point 7).

	// 4.4.5, 6.8: (Tx) Connect Speed "MUST be present"; Rx Connect
	// Speed when it differs or is known. Design reading 5: "from the
	// PPPoE tag or the profile". The pppoe codec does not keep the
	// tag's rates yet (vbng #563, ADR 0078 point 1), so the profile's
	// leaves are the one source here.
	ev.TxConnectSpeed = uint64(*p.txConnectSpeed)
	iccn = append(iccn, avpU32(attrTxConnectSpeed, *p.txConnectSpeed))
	if p.rxConnectSpeed != nil {
		ev.RxConnectSpeed = uint64(*p.rxConnectSpeed)
		iccn = append(iccn, avpU32(attrRxConnectSpeed, *p.rxConnectSpeed))
	}

	// 4.4.5: each LCP CONFREQ AVP "is a copy of the body of the ...
	// CONFREQ ..., starting at the first option within the body of the
	// LCP message": the record's raw packet from its fifth octet
	// (rfc1661 5.1; L2TP-84 to L2TP-86). ADR 0077 point 4:
	// send-proxy-lcp. A request the link never saw has no AVP.
	ev.ProxyLcp = journalv1.L2TpEvidence_PROXY_NOT_SENT
	if p.sendProxyLCP {
		ev.ProxyLcp = journalv1.L2TpEvidence_PROXY_SENT
		for _, q := range []struct {
			typ attr
			raw []byte
		}{
			{attrInitialReceivedConfreq, s.record.FirstReceived},
			{attrLastSentConfreq, s.record.LastSent},
			{attrLastReceivedConfreq, s.record.LastReceived},
		} {
			if len(q.raw) >= 4 {
				iccn = append(iccn, avpOctets(q.typ, q.raw[4:]))
			}
		}
	}
	ev.ProxyAuthentication = journalv1.L2TpEvidence_PROXY_NOT_SENT
	if proxy := s.proxyAuthentication(ht); len(proxy) > 0 {
		ev.ProxyAuthentication = journalv1.L2TpEvidence_PROXY_SENT
		iccn = append(iccn, proxy...)
	}
	// vbng #563 adds here: LCP Want Options and LCP Allow Options of
	// rfc3437 by send-lcp-options (ADR 0077 point 9).

	// 4.4.5: "A LAC MAY determine the Private Group ID from a RADIUS
	// response"; the set's, RADIUS's or a configured entry's (ADR 0074
	// point 7; L2TP-82, L2TP-RAD-13).
	if set.PrivateGroupID != "" {
		iccn = append(iccn, avpOctets(attrPrivateGroupID, []byte(set.PrivateGroupID)))
	}
	return icrq, iccn, ev
}

// proxyAuthentication is the five Proxy Authen AVPs of rfc2661 4.4.5
// for the link's authentication, by send-proxy-authentication (ADR
// 0077 point 4), or none:
//
//   - a link that authenticated nothing sends none whatever the leaf
//     says (design choice 4; rfc2809 4.1.2.3, L2TP-RAD-44);
//   - ADR 0077 point 5: the AVPs are hidden when the tunnel has a
//     secret and avp-hiding covers them (design reading 11), and a
//     PAP Response is the password, 4.4.5's "clear text password
//     received from the client", so where it would not be hidden no
//     proxy authentication AVP is sent unless
//     proxy-authentication-cleartext allows it. The LNS then
//     authenticates the subscriber itself (4.4.5: without the Type AVP
//     "it is assumed that this peer cannot perform proxy
//     authentication");
//   - a resumed tunnel that had a secret this CP no longer holds sends
//     none, since it can hide nothing.
func (s *lacSession) proxyAuthentication(ht *heldTunnel) []avp {
	p, rec := s.profile, s.record
	if !p.sendProxyAuthentication || ht.secretLost {
		return nil
	}
	hidden := p.hideProxyAuthentication && len(ht.cfg.secret) > 0
	var avps []avp
	switch rec.AuthenticationProtocol {
	case pppPAP:
		if !hidden && !p.proxyAuthenticationCleartext {
			return nil
		}
		// "For 3, it is the Identifier value of the
		// Authenticate-Request."
		avps = []avp{
			avpU16(attrProxyAuthenType, proxyAuthenPAP),
			avpOctets(attrProxyAuthenName, []byte(rec.Name)),
			avpU16(attrProxyAuthenID, uint16(rec.Identifier)),
			avpOctets(attrProxyAuthenResponse, rec.Response),
		}
	case pppCHAP:
		// "This AVP MUST be present for Proxy Authen Types 2 and 5":
		// the Challenge the LAC presented, its ID with a zero high
		// octet, and the response value received (L2TP-89 to L2TP-92).
		avps = []avp{
			avpU16(attrProxyAuthenType, proxyAuthenCHAP),
			avpOctets(attrProxyAuthenName, []byte(rec.Name)),
			avpOctets(attrProxyAuthenChallenge, rec.Challenge),
			avpU16(attrProxyAuthenID, uint16(rec.Identifier)),
			avpOctets(attrProxyAuthenResponse, rec.Response),
		}
	}
	for i := range avps {
		avps[i].hide = p.hideProxyAuthentication
	}
	return avps
}
