// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Dynamic authorization on the core (ADR 0045 points 1, 3, 5 and 7;
// design/pppoe-and-radius.md "Dynamic authorization and Disconnect"):
// the protocol-generic half of rfc5176. The RADIUS provider's DAS
// decodes a request into a Match and maps the outcome to a reply; the
// core owns everything about sessions: the match against the records,
// the scope, the key locks and the one routine. Nothing here names an
// access protocol (rule 9): a PPPoE and an IPoE session take one path,
// and a later policy source calls the same function.

// Match is a request's session identification (research/
// coa-disconnect.md, the identification set): each field is absent
// when zero, and every field present must match (AND, rfc5176 3).
type Match struct {
	AcctSessionID string
	// UserName is compared with the name our accounting records carry:
	// the Accept's when it gave one, else the policy's (rfc2865 5.1).
	UserName    string
	IPv4        netip.Addr
	IPv6Address netip.Addr
	// IPv6Prefix matches the delegated prefix, the SLAAC prefix, or the
	// IA_NA address as the /128 our accounting also sends it as.
	IPv6Prefix netip.Prefix
	MAC        net.HardwareAddr
	NASPortID  string
	CircuitID  string
	RemoteID   string
	// NetworkInstance names the instance the session is routed in (ADR
	// 0124 point 3; Cisco's vrf-id beside Framed-IP-Address as a session
	// key): an address is unique within its instance only. vrf is its
	// vrf_id convention, rendered by Change and Disconnect from the view
	// before matching.
	NetworkInstance string
	vrf             *string
	// Policies is the requester's scope (ADR 0045 point 3): only
	// sessions admitted under one of these AAA policies match. Empty
	// matches nothing; a session out of scope is invisible.
	Policies []string
}

// matches reports whether the context is in scope and every value
// present equals the session's.
func (m Match) matches(sc *journalv1.SessionContext) bool {
	inScope := false
	for _, pol := range m.Policies {
		if pol == sc.GetAaaPolicy() {
			inScope = true
			break
		}
	}
	if !inScope {
		return false
	}
	if m.AcctSessionID != "" && m.AcctSessionID != sc.GetAccountingSessionId() {
		return false
	}
	if m.UserName != "" {
		name := sc.GetAccountingUsername()
		if name == "" {
			name = sc.GetUsername()
		}
		if m.UserName != name {
			return false
		}
	}
	if m.IPv4.IsValid() && !addrIs(sc.GetIpv4Address(), m.IPv4) {
		return false
	}
	if m.IPv6Address.IsValid() && !addrIs(sc.GetIpv6Address(), m.IPv6Address) {
		return false
	}
	if m.IPv6Prefix.IsValid() && !prefixIs(sc.GetDelegatedPrefix(), m.IPv6Prefix) && !prefixIs(sc.GetSlaacPrefix(), m.IPv6Prefix) &&
		!(m.IPv6Prefix.Bits() == 128 && addrIs(sc.GetIpv6Address(), m.IPv6Prefix.Addr())) {
		return false
	}
	if m.MAC != nil {
		mac, err := net.ParseMAC(sc.GetMacAddress())
		if err != nil || !bytes.Equal(mac, m.MAC) {
			return false
		}
	}
	if m.NASPortID != "" && m.NASPortID != sc.GetNasPortId() {
		return false
	}
	if m.CircuitID != "" && m.CircuitID != sc.GetAuthEvidence().GetCircuitId() {
		return false
	}
	if m.RemoteID != "" && m.RemoteID != sc.GetAuthEvidence().GetRemoteId() {
		return false
	}
	if m.vrf != nil && *m.vrf != sc.GetNetworkInstance() {
		return false
	}
	return true
}

// withInstance renders the match's instance in the view's vrf_id
// convention (ADR 0124 point 3); false for a name no instance has,
// which matches no session.
func (m Match) withInstance(v *profilesView) (Match, bool) {
	if m.NetworkInstance == "" {
		return m, true
	}
	vrf, ok := v.instances[m.NetworkInstance]
	if !ok {
		return m, false
	}
	m.vrf = &vrf
	return m, true
}

func addrIs(s string, want netip.Addr) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a == want
}

func prefixIs(s string, want netip.Prefix) bool {
	p, err := netip.ParsePrefix(s)
	return err == nil && p.Masked() == want.Masked()
}

// Disconnected is what a Disconnect did: sessions ended by the routine,
// and sessions that matched already ending (their Stop pending).
type Disconnected struct {
	Ended, Ending int
}

// ErrNoSession: no session in the requester's scope matches (rfc5176
// 3.5, Session Context Not Found).
var ErrNoSession = errors.New("no session in scope matches")

// Disconnect ends every live session the match names through the one
// routine with Admin Reset (ADR 0045 point 7, rfc5176 2.1, TR-459
// 4.5.45). Every matched key's lock is taken in sorted key order
// before anything ends, so a lock refused changes nothing (rfc5176
// 2.3: a Disconnect that fails for any session MUST change none). A
// Class in the request replaces the context's before the routine
// writes STOP_PENDING, so the Stop carries it (rfc5176 3.6 Note 4). A
// matched context whose Stop is already pending counts as
// disconnected and is left as it is: nothing of it remains on a UP.
// It returns once every deletion is journaled; the Stop follows the
// active member's final report as for every ending (ADR 0033 point 5).
// A routine that fails stops the walk and returns the error; the
// sessions ended before it stay ended.
func (p *Pipeline) Disconnect(m Match, class [][]byte) (Disconnected, error) {
	var keys []string
	var out Disconnected
	m, ok := m.withInstance(p.view())
	if !ok {
		return out, ErrNoSession
	}
	p.mu.Lock()
	for _, s := range p.sessions {
		if m.matches(s.sc) {
			keys = append(keys, s.key)
		}
	}
	for _, st := range p.stopping {
		if m.matches(st.sc) {
			out.Ending++
		}
	}
	p.mu.Unlock()
	if len(keys) == 0 && out.Ending == 0 {
		return out, ErrNoSession
	}
	unlock, err := p.lockAll(keys)
	if err != nil {
		return Disconnected{}, fmt.Errorf("disconnect: %w", err)
	}
	defer unlock()
	for _, key := range keys {
		// Matched again under the lock: a session that ended meanwhile
		// is no longer connected, which is what the request asked.
		p.mu.Lock()
		s := p.sessions[SessionID(key)]
		still := s != nil && m.matches(s.sc)
		if still && len(class) > 0 {
			s.sc.Class = append([][]byte(nil), class...)
		}
		p.mu.Unlock()
		if !still {
			continue
		}
		if err := p.terminate(key, adminReset); err != nil {
			return out, err
		}
		out.Ended++
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("session disconnected by dynamic authorization", "key", key, "cause", adminReset)
		}
	}
	return out, nil
}

// lockAll takes every key's lock in sorted key order, so two requests
// over overlapping sessions never deadlock; a lock refused releases
// the ones held and nothing has been touched (rfc5176 2.3: a request
// that fails for any session MUST change none). The keys are sorted in
// place.
func (p *Pipeline) lockAll(keys []string) (func(), error) {
	sort.Strings(keys)
	var unlocks []func()
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, key := range keys {
		unlock, err := p.lockKey(key)
		if err != nil {
			release()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}

// Change is a CoA's authorization change (ADR 0045 point 8, the
// CoA-mutable set): every field absent is unchanged and every field
// present replaces the session's value (rfc5176 3.6 Note 3).
type Change struct {
	// ServiceProfile names a configured service profile; empty is
	// unchanged.
	ServiceProfile string
	// SessionTimeout is N more seconds from the change (accel-ppp's
	// meaning; rfc2865 5.27 defines the attribute for the Accept only)
	// and IdleTimeout replaces the idle limit; 0 lifts either.
	SessionTimeout *uint32
	IdleTimeout    *uint32
	// AcctInterimInterval replaces the provider's interval, already
	// floored at 60 by the provider (rfc2869 5.16); the service
	// profile's local value still overrides it (2.1).
	AcctInterimInterval *uint32
	// Class replaces every Class for later accounting (rfc2865 5.25);
	// nil is unchanged.
	Class [][]byte
	// UpstreamBps and DownstreamBps replace the AAA layer's rate for
	// that direction (ADR 0060 point 7; bits per second, the provider
	// having converted the attribute's kbps); 0 lifts an earlier
	// override, so the profile's rate applies again, as a timer's 0
	// lifts.
	UpstreamBps, DownstreamBps *uint64
	// NatPool replaces the AAA layer's pool (ADR 0062 point 10): a
	// configured pool's name; empty is unchanged. There is no lift: a
	// CoA that wants the profile's pool back names it.
	NatPool string
	// Bfd replaces the AAA layer's word on the session's BFD session
	// (ADR 0109 point 5): false turns it off and true on, over the
	// service profile's leaf; nil is unchanged. There is no lift: a CoA
	// that wants the other answer sends it.
	Bfd *bool
	// The QoS policy by name (ADR 0124 point 4): a configured policer
	// replaces the AAA layer's upstream policer; a downstream policer or
	// scheduler replaces the AAA layer's downstream treatment, the other
	// one cleared, so the one named is what the session gets that way.
	// Empty is unchanged; there is no lift, as for the NAT pool.
	UpstreamPolicer, DownstreamPolicer, DownstreamScheduler string
}

// ErrUnknownQos: the change names a policer or scheduler profile the
// running configuration lacks, both a policer and a scheduler
// downstream, or a scheduler with no rate to shape to (rfc5176 3.5,
// Invalid Attribute Value, 407).
var ErrUnknownQos = errors.New("qos policy cannot be applied")

// Changed is what a Change did: sessions whose context changed, and
// sessions the change left as they were.
type Changed struct {
	Changed, Unchanged int
}

// ErrUnknownProfile: the change names a service profile the running
// configuration lacks (rfc5176 3.5, Invalid Attribute Value, 407).
var ErrUnknownProfile = errors.New("no such service profile")

// ErrUnchangeable is a CoA that matched a session whose frontend takes
// no policy change (Changeable false).
var ErrUnchangeable = errors.New("sessions that take no change of policy")

// Change applies a change of authorization to every live session the
// match names, atomically (ADR 0045 points 6 and 9; rfc5176 2.3;
// TR-459 4.5.33). Every check runs before anything is written: the
// profile exists and some session matches. Then every matched key's
// lock is taken in sorted order (a refusal changes nothing), each
// session's next context is the change applied to the AAA layer and
// the timers re-resolved over the profile, the changed contexts are
// journaled, and their entities, built by the services stage, are
// asserted in one Apply batch to every member placement names (DA-36).
// A context equal to the current one is not written and draws no Apply
// (TR-459 4.5.33 step 2, DA-33). It returns once the batch is
// journaled; the reply does not wait for a UP (ADR 0045 point 6). A
// journal append refused midway asserts the entities already written,
// so memory, journal and entities agree, and returns the error; the
// requester's retransmission converges the rest, every change being a
// replace. The key locks are held across the whole change, so changes
// to one session apply in the order received (DA-34).
func (p *Pipeline) Change(m Match, c Change) (Changed, error) {
	v := p.view()
	if c.ServiceProfile != "" {
		if _, ok := v.services[c.ServiceProfile]; !ok {
			return Changed{}, fmt.Errorf("%w: %s", ErrUnknownProfile, c.ServiceProfile)
		}
	}
	if c.NatPool != "" && !v.natPools[c.NatPool] {
		return Changed{}, fmt.Errorf("%w: %s", ErrUnknownNatPool, c.NatPool)
	}
	for _, n := range []string{c.UpstreamPolicer, c.DownstreamPolicer} {
		if n != "" && v.policers[n] == nil {
			return Changed{}, fmt.Errorf("%w: no policer %s", ErrUnknownQos, n)
		}
	}
	if c.DownstreamScheduler != "" && !v.schedulers[c.DownstreamScheduler] {
		return Changed{}, fmt.Errorf("%w: no scheduler profile %s", ErrUnknownQos, c.DownstreamScheduler)
	}
	if c.DownstreamScheduler != "" && c.DownstreamPolicer != "" {
		return Changed{}, fmt.Errorf("%w: a downstream policer and a downstream scheduler", ErrUnknownQos)
	}
	// The instance a request names identifies (ADR 0124 point 3).
	m, ok := m.withInstance(v)
	if !ok {
		return Changed{}, ErrNoSession
	}
	// A STOP_PENDING context never matches a CoA: nothing of it remains
	// to change (research/coa-disconnect.md, Decisions 8 of round 2).
	// A frontend whose sessions take no policy (an L2GW line, ADR 0091
	// point 5: the retail BNG's policy, not ours) refuses the whole
	// request, nothing changed (rfc5176 3.5: 405 Unsupported Service).
	// Judged in the same hold as the match, so a session matched is the
	// session judged.
	var keys []string
	unchangeable, unshapeable := "", ""
	p.mu.Lock()
	for _, s := range p.sessions {
		if !m.matches(s.sc) {
			continue
		}
		keys = append(keys, s.key)
		if fe, ok := p.byAccess[s.sc.GetAccessProtocol()].(interface{ Changeable() bool }); ok && !fe.Changeable() {
			unchangeable = s.sc.GetAccessProtocol()
		}
		// A scheduler needs a rate to shape to (ADR 0060 point 4): the
		// change's, the session's AAA rate, or the profile's
		// downstream-rate; judged here so a refusal changes nothing.
		if c.DownstreamScheduler != "" && (c.DownstreamBps == nil || *c.DownstreamBps == 0) && s.sc.GetAaaRates().GetDownstreamBps() == 0 {
			profile := s.sc.GetServiceProfile()
			if c.ServiceProfile != "" {
				profile = c.ServiceProfile
			}
			if v.services[profile].downstreamRate == 0 {
				unshapeable = profile
			}
		}
	}
	p.mu.Unlock()
	if len(keys) == 0 {
		return Changed{}, ErrNoSession
	}
	if unchangeable != "" {
		return Changed{}, fmt.Errorf("%w: %s sessions", ErrUnchangeable, unchangeable)
	}
	if unshapeable != "" {
		return Changed{}, fmt.Errorf("%w: scheduler %s has no rate under service profile %s", ErrUnknownQos, c.DownstreamScheduler, unshapeable)
	}
	unlock, err := p.lockAll(keys)
	if err != nil {
		return Changed{}, fmt.Errorf("change: %w", err)
	}
	defer unlock()
	now := p.now()
	var out Changed
	var entities []*upv1.Entity
	var deletions []*upv1.Deletion
	var ids []string
	var werr error
	for _, key := range keys {
		id := SessionID(key)
		p.mu.Lock()
		s := p.sessions[id]
		var cur *journalv1.SessionContext
		if s != nil && m.matches(s.sc) {
			cur = proto.Clone(s.sc).(*journalv1.SessionContext)
		}
		p.mu.Unlock()
		if cur == nil {
			// Ended between the match and the lock.
			continue
		}
		bind, held := p.allocator.Lookup(key)
		if (!held || !bind.Leased()) && !p.byAccess[cur.GetAccessProtocol()].LinkHeld(cur) {
			// No bound arm left on a session that is its leases: the
			// lease timer's narrow ends it. A link held by its frontend
			// stands with nothing bound (narrow) and takes the change
			// like any other session (vbng #601).
			continue
		}
		next := proto.Clone(cur).(*journalv1.SessionContext)
		applyChange(next, c, now)
		resolveTimers(next, v.services[next.GetServiceProfile()])
		p.discardUnpolicedRates(next, v.sessionQos(next.GetAaaQos(), v.services[next.GetServiceProfile()]))
		if p.acct != nil && next.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED {
			// The provider's rule over the new AAA interval and profile
			// (rfc2869 2.1: the profile's local value overrides).
			if plan := p.acct.Plan(next, next.GetAaaTimers().GetInterimIntervalSeconds()); plan.Enabled {
				next.AcctInterimIntervalSeconds = plan.Interval
			}
		}
		if proto.Equal(cur, next) {
			out.Unchanged++
			continue
		}
		// The NAT half of the services stage (nat.go): a pool that
		// differs from the mapping's moves the block before anything is
		// written, so an exhausted pool refuses the change and leaves the
		// session as it was (407 at the DAS).
		natEntity, natDeletion, err := p.natChange(next, key, s.circuit, bind, v.services[next.GetServiceProfile()])
		if err != nil {
			werr = fmt.Errorf("change: %w", err)
			break
		}
		// The authorization fields are written onto the live context
		// under the mutex rather than replacing it: the accounting tick
		// rewrites the baseline fields of the same record meanwhile.
		// The record is written before the memory moves, so a refused
		// write leaves the session as it was; jmu keeps the accounting
		// tick's rewrite of the same record from interleaving, and mu
		// is not held across the write (rule 2).
		p.jmu.Lock()
		p.mu.Lock()
		rec := proto.Clone(s.sc).(*journalv1.SessionContext)
		p.mu.Unlock()
		setAuthorization(rec, next)
		_, err = p.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: rec}})
		p.mu.Lock()
		if err == nil {
			if rec.GetAcctInterimIntervalSeconds() != s.sc.GetAcctInterimIntervalSeconds() {
				// The next interim at the new interval from the change
				// (no jitter: one change is not a storm of Starts).
				s.acct.nextInterimAt = time.Time{}
				if iv := rec.GetAcctInterimIntervalSeconds(); iv != 0 {
					s.acct.nextInterimAt = now.Add(time.Duration(iv) * time.Second)
				}
			}
			setAuthorization(s.sc, rec)
			s.timeoutAt = at(s.sc.GetSessionTimeoutAt())
		}
		p.mu.Unlock()
		p.jmu.Unlock()
		if err != nil {
			werr = fmt.Errorf("change: session context record: %w", err)
			break
		}
		entities = append(entities, p.entity(rec, key, s.circuit, bind))
		if natEntity != nil {
			entities = append(entities, natEntity)
		}
		if natDeletion != nil {
			deletions = append(deletions, natDeletion)
		}
		ids = append(ids, id)
		out.Changed++
		var remaining int64
		if rec.GetSessionTimeoutAt() != nil {
			remaining = int64(rec.GetSessionTimeoutAt().AsTime().Sub(now) / time.Second)
		}
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("session changed by dynamic authorization", "key", key, "service_profile", rec.GetServiceProfile(),
				"session_timeout_remaining", remaining, "idle_timeout", rec.GetIdleTimeoutSeconds(),
				"interim_interval", rec.GetAcctInterimIntervalSeconds(), "classes", len(rec.GetClass()))
		}
	}
	if len(entities) > 0 || len(deletions) > 0 {
		if _, err := p.store.Apply(entities, deletions); err != nil && werr == nil {
			werr = fmt.Errorf("change: %w", err)
		}
	}
	for _, id := range ids {
		p.changed(id)
	}
	return out, werr
}

// applyChange writes the change onto the context's AAA layer and its
// service profile and Class (ADR 0045 point 8).
func applyChange(sc *journalv1.SessionContext, c Change, now time.Time) {
	if c.ServiceProfile != "" {
		sc.ServiceProfile = c.ServiceProfile
	}
	if c.Class != nil {
		sc.Class = append([][]byte(nil), c.Class...)
	}
	if c.NatPool != "" {
		sc.AaaNatPool = c.NatPool
	}
	if c.Bfd != nil {
		sc.AaaBfd = aaaBfd(c.Bfd)
	}
	if c.UpstreamPolicer != "" || c.DownstreamPolicer != "" || c.DownstreamScheduler != "" {
		cur := sc.GetAaaQos()
		q := &journalv1.AaaQos{UpstreamPolicer: cur.GetUpstreamPolicer(), DownstreamPolicer: cur.GetDownstreamPolicer(), DownstreamScheduler: cur.GetDownstreamScheduler()}
		if c.UpstreamPolicer != "" {
			q.UpstreamPolicer = c.UpstreamPolicer
		}
		if c.DownstreamPolicer != "" {
			q.DownstreamPolicer, q.DownstreamScheduler = c.DownstreamPolicer, ""
		}
		if c.DownstreamScheduler != "" {
			q.DownstreamScheduler, q.DownstreamPolicer = c.DownstreamScheduler, ""
		}
		sc.AaaQos = q
	}
	if c.UpstreamBps != nil || c.DownstreamBps != nil {
		rates := sc.GetAaaRates()
		if rates == nil {
			rates = &journalv1.AaaRates{}
		}
		if c.UpstreamBps != nil {
			rates.UpstreamBps = *c.UpstreamBps
		}
		if c.DownstreamBps != nil {
			rates.DownstreamBps = *c.DownstreamBps
		}
		// Both lifted is no layer at all, as an Accept without rates.
		sc.AaaRates = rates
		if rates.UpstreamBps == 0 && rates.DownstreamBps == 0 {
			sc.AaaRates = nil
		}
	}
	if c.SessionTimeout == nil && c.IdleTimeout == nil && c.AcctInterimInterval == nil {
		return
	}
	if sc.AaaTimers == nil {
		sc.AaaTimers = &journalv1.AaaTimers{}
	}
	t := sc.AaaTimers
	if c.SessionTimeout != nil {
		t.SessionTimeoutLifted, t.SessionTimeoutAt = *c.SessionTimeout == 0, nil
		if *c.SessionTimeout != 0 {
			t.SessionTimeoutAt = timestamppb.New(now.Add(time.Duration(*c.SessionTimeout) * time.Second))
		}
	}
	if c.IdleTimeout != nil {
		t.IdleTimeoutLifted, t.IdleTimeoutSeconds = *c.IdleTimeout == 0, *c.IdleTimeout
	}
	if c.AcctInterimInterval != nil {
		t.InterimIntervalSeconds = *c.AcctInterimInterval
	}
}

// setAuthorization copies the fields a change may write from src onto
// dst, and nothing else.
func setAuthorization(dst, src *journalv1.SessionContext) {
	dst.ServiceProfile = src.GetServiceProfile()
	dst.Class = src.GetClass()
	dst.AaaTimers = src.GetAaaTimers()
	dst.AaaRates = src.GetAaaRates()
	dst.AaaNatPool = src.GetAaaNatPool()
	dst.AaaBfd = src.GetAaaBfd()
	dst.AaaQos = src.GetAaaQos()
	dst.SessionTimeoutAt = src.GetSessionTimeoutAt()
	dst.IdleTimeoutSeconds = src.GetIdleTimeoutSeconds()
	dst.AcctInterimIntervalSeconds = src.GetAcctInterimIntervalSeconds()
}
