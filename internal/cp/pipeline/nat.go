// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

// The NAT half of the services stage (ADR 0062 points 8 and 10;
// context/design/cgnat.md "The services stage, the AAA layer and the
// CoA"). A service profile names a pool; the AAA layer of the session
// context (an Accept's or a CoA's Veesix-Nat-Pool) names one for the
// session alone. A session with a pool and a bound IPv4 address is
// allocated a block at Commit, before its record is written, so a
// refusal ends the admission and no untranslated packet of a NAT
// subscriber is ever forwarded (TR-459.2 4.1.1 step 3); the mapping is
// the NatMapping entity installed beside the session entity in the one
// Apply and withdrawn beside it (stage 6: the session entity and its
// supporting entities), the same message on every member (rule 10).
// The frontends know nothing of it (rule 9): a second access protocol
// touches no line here.

// NatAllocator is the nat component's block allocator as the core
// uses it (internal/cp/nat): one writer per subscriber key, under the
// key's lock the pipeline already holds.
type NatAllocator interface {
	// Allocate is the session's mapping, idempotent by session id: a
	// mapping on record is returned as is, else the first free block of
	// the pool is journaled and returned; ErrNatPoolExhausted when the
	// pool has none.
	Allocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error)
	// Reallocate moves the session to another pool: the new block is
	// taken before the old is released, so a refusal leaves the session
	// as it was.
	Reallocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error)
	// Extend is the next block from the same outside address (TR-459.2
	// 3.3.3), refused with ErrNatPoolExhausted at the pool's
	// max-blocks-per-subscriber or when the address has none left.
	Extend(sessionID string) (*upv1.NatMapping, error)
	// Release returns the session's blocks; nothing held is nothing done.
	Release(sessionID string)
	Lookup(sessionID string) (*upv1.NatMapping, bool)
	// RecordPortsExhausted and RecordQuota are the IPFIX records of a
	// UP's refusals (rfc8158 4.6.6, 4.6.7.3; ADR 0062 point 12): the
	// subscriber's block had no free port and no further block could be
	// given, or the subscriber holds its session limit. Rate limited by
	// the nat component.
	RecordPortsExhausted(sessionID string, protocol uint32)
	RecordQuota(sessionID string, protocol uint32)
}

// ErrNatPoolExhausted is the allocator's refusal: no free block in the
// pool for a new mapping, or none left for a second block. It is the
// nat component's sentinel under the core's name, so the DAS matches
// it without importing the component.
var ErrNatPoolExhausted = nat.ErrPoolExhausted

// ErrUnknownNatPool: a change names a pool the running configuration
// does not hold (a CoA's Veesix-Nat-Pool, 407 as a profile the
// configuration lacks is).
var ErrUnknownNatPool = errors.New("unknown nat pool")

// natMappingType is the entity type name of the mapping the services
// stage installs beside the session.
const natMappingType = "nat_mapping"

// noNat is the allocator before main binds one (the compose rig and
// the tests that do not care): every session is untranslated.
type noNat struct{}

func (noNat) Allocate(string, string, string, string, string) (*upv1.NatMapping, error) {
	return nil, errors.New("no nat allocator is bound")
}
func (noNat) Reallocate(string, string, string, string, string) (*upv1.NatMapping, error) {
	return nil, errors.New("no nat allocator is bound")
}
func (noNat) Extend(string) (*upv1.NatMapping, error) {
	return nil, errors.New("no nat allocator is bound")
}
func (noNat) Release(string)                         {}
func (noNat) Lookup(string) (*upv1.NatMapping, bool) { return nil, false }
func (noNat) RecordPortsExhausted(string, uint32)    {}
func (noNat) RecordQuota(string, uint32)             {}

// SetNatAllocator binds the nat component's allocator (ADR 0062 point
// 8), before the restore.
func (p *Pipeline) SetNatAllocator(a NatAllocator) { p.nat = a }

// natPool resolves the session's pool: the AAA layer's when set, else
// the profile's, else none (ADR 0062 point 10: the attribute is a
// name, there is no lift; a CoA that wants the profile's pool back
// names it).
func natPool(sc *journalv1.SessionContext, sp serviceProfile) string {
	if pool := sc.GetAaaNatPool(); pool != "" {
		return pool
	}
	return sp.natPool
}

// aaaNatPool is the Accept's pool as the context's AAA layer; "" when
// the provider gave none.
func aaaNatPool(r AuthResult) string { return r.NatPool }

// natMappingEntity wraps a mapping as the entity Apply takes.
func natMappingEntity(m *upv1.NatMapping) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: m}}
}

// allocateNat is stage 5's block for a session whose pool and bound
// IPv4 address are known (design/cgnat.md: after the timers, before
// the record): the allocation, idempotent by session id, in the
// binding's instance. A session without a pool, or without an IPv4
// arm (a v6-only IPoE session: NAT44 translates IPv4), allocates
// nothing and the arm joining later allocates then (Commit's second
// branch through install). A refusal is the caller's error, counted.
func (p *Pipeline) allocateNat(sc *journalv1.SessionContext, key, circuit string, bind Binding, sp serviceProfile) error {
	pool := natPool(sc, sp)
	if pool == "" || bind.Address == nil || !bind.Bound {
		return nil
	}
	id := SessionID(key)
	if _, ok := p.nat.Lookup(id); ok {
		return nil
	}
	m, err := p.nat.Allocate(pool, bind.NetworkInstance, bind.Address.String(), id, circuit)
	if err != nil {
		if errors.Is(err, ErrNatPoolExhausted) {
			p.count("nat-pool-exhausted")
		}
		p.sample.Warn("admission refused, nat block allocation failed", "key", key, "ac", circuit, "pool", pool, "err", err)
		return fmt.Errorf("services stage: nat pool %s: %w", pool, err)
	}
	if p.log.Enabled(context.Background(), slog.LevelDebug) {
		p.log.Debug("nat block allocated", "key", key, "pool", pool, "inside", m.GetInsideIp(), "blocks", len(m.GetBlocks()))
	}
	return nil
}

// natEntities is the mapping's part of an install (stage 6): the
// NatMapping upsert beside the session entity when the allocator holds
// one for a session whose IPv4 arm is bound, the deletion of the
// mapping when the arm left (narrow, ADR 0040 point 2: the block is
// released and the session continues on IPv6, TR-459.2 4.1.3 step 2),
// and the allocation of an arm that joined an installed session. The
// deletion list is built from the allocator's answer, never guessed.
func (p *Pipeline) natEntities(s *session, bind Binding) (*upv1.Entity, *upv1.Deletion, error) {
	id := SessionID(s.key)
	v4 := bind.Address != nil && bind.Bound
	m, held := p.nat.Lookup(id)
	switch {
	case held && !v4:
		p.nat.Release(id)
		return nil, &upv1.Deletion{EntityType: natMappingType, EntityId: id}, nil
	case !held && v4:
		if err := p.allocateNat(s.sc, s.key, s.circuit, bind, p.view().services[s.sc.GetServiceProfile()]); err != nil {
			return nil, nil, err
		}
		if m, held = p.nat.Lookup(id); !held {
			return nil, nil, nil
		}
	case !held:
		return nil, nil, nil
	}
	return natMappingEntity(m), nil, nil
}

// natDeletions is terminate's: the mapping withdrawn beside the session
// entity when the allocator held one, its blocks released (TR-459.2
// 4.1.3 step 5); nothing for a session that had none.
func (p *Pipeline) natDeletions(id string) []*upv1.Deletion {
	if _, held := p.nat.Lookup(id); !held {
		return nil
	}
	p.nat.Release(id)
	return []*upv1.Deletion{{EntityType: natMappingType, EntityId: id}}
}

// natChange is the services stage re-run by a CoA (ADR 0062 point 10;
// ADR 0045 point 8 amended): a resolved pool that differs from the
// mapping's moves the session to a block of the new pool (the new
// taken before the old is released, both logged by the allocator), a
// profile without a pool releases the block and withdraws the mapping,
// and a change that keeps the pool changes nothing of it. Returns the
// mapping upsert or the deletion the batch carries, or neither; an
// exhausted new pool is the error, the session untouched.
func (p *Pipeline) natChange(next *journalv1.SessionContext, key, circuit string, bind Binding, sp serviceProfile) (*upv1.Entity, *upv1.Deletion, error) {
	id := SessionID(key)
	pool := natPool(next, sp)
	cur, held := p.nat.Lookup(id)
	v4 := bind.Address != nil && bind.Bound
	switch {
	case pool == "" && held:
		p.nat.Release(id)
		return nil, &upv1.Deletion{EntityType: natMappingType, EntityId: id}, nil
	case pool == "" || !v4:
		return nil, nil, nil
	case held && cur.GetPoolId() == pool:
		return nil, nil, nil
	}
	var m *upv1.NatMapping
	var err error
	if held {
		m, err = p.nat.Reallocate(pool, bind.NetworkInstance, bind.Address.String(), id, circuit)
	} else {
		m, err = p.nat.Allocate(pool, bind.NetworkInstance, bind.Address.String(), id, circuit)
	}
	if err != nil {
		if errors.Is(err, ErrNatPoolExhausted) {
			p.count("nat-pool-exhausted")
		}
		return nil, nil, fmt.Errorf("nat pool %s: %w", pool, err)
	}
	return natMappingEntity(m), nil, nil
}

// refuseNat is the capability gate's fifth question (ADR 0062 point 8;
// ADR 0032 point 5's pattern), asked after refuseQos: a profile that
// names a pool (the Accept's pool or the profile's) is admitted only
// when every associated member the circuit's placement names
// advertises NAT_MODE_CP_CENTRIC, because a backup without it could not
// take the session over translated (rule 10). A member that is not
// associated is skipped (SGA-1 to SGA-3). A pool the configuration
// does not hold refuses too: the Accept named a pool that is not
// there, as an unknown service profile is refused.
func (p *Pipeline) refuseNat(key, acID string, members []string, subscriberProfile string, res *AuthResult) error {
	v := p.view()
	profile := res.ServiceProfile
	if profile == "" {
		profile = v.service[subscriberProfile]
	}
	pool := res.NatPool
	if pool == "" {
		pool = v.services[profile].natPool
	}
	if pool == "" {
		return nil
	}
	if !v.natPools[pool] {
		p.count("nat-pool-refused")
		return fmt.Errorf("nat pool %s is not configured", pool)
	}
	for _, up := range members {
		caps, ok := p.store.Capabilities(up)
		if !ok {
			continue
		}
		if !hasNatMode(caps, upv1.NatMode_NAT_MODE_CP_CENTRIC) {
			p.count("nat-pool-refused")
			p.sample.Warn("admission refused, user plane does not advertise nat_mode CP_CENTRIC", "key", key, "ac", acID, "service_profile", profile, "pool", pool, "logical_up", up)
			return fmt.Errorf("service profile %s names nat pool %s and user plane %s does not advertise nat_mode CP_CENTRIC", profile, pool, up)
		}
	}
	return nil
}

func hasNatMode(caps *upv1.Capabilities, mode upv1.NatMode) bool {
	for _, m := range caps.GetNatModes() {
		if m == mode {
			return true
		}
	}
	return false
}

// onNatPortsExhausted is the exhaustion event's consumer (ADR 0062
// point 3; rfc6888 REQ-11; TR-459.2 3.3.3): under the key's lock the
// allocator extends the mapping with the next block from the same
// outside address when the pool allows, and the mapping is re-asserted
// as one upsert that reaches every member (CGN-99); a refusal (the
// pool's maximum, the address full) is counted and the subscriber
// keeps what it has, never moved. The UP sends one event per mapping
// per second at most, so a hammered block is one line a second here.
func (p *Pipeline) onNatPortsExhausted(key string, e *upv1.SessionEvent, logicalUP string) {
	unlock, err := p.lockKey(key)
	if err != nil {
		p.discard("nat exhaustion refused: " + err.Error())
		return
	}
	defer unlock()
	id := SessionID(key)
	p.mu.Lock()
	_, live := p.sessions[id]
	p.mu.Unlock()
	if !live {
		p.discard("nat exhaustion for a session not on record")
		return
	}
	m, err := p.nat.Extend(id)
	if err != nil {
		p.count("nat-pool-exhausted")
		p.sample.Warn("nat ports exhausted, no further block", "key", key, "logical_up", logicalUP, "pool", e.GetDetail(), "err", err)
		// rfc8158 4.6.6: the subscriber's outside address is out of
		// ports for the protocol and nothing more can be given.
		p.nat.RecordPortsExhausted(id, e.GetProtocol())
		return
	}
	if _, err := p.store.Apply([]*upv1.Entity{natMappingEntity(m)}, nil); err != nil {
		p.sample.Error("nat mapping re-assert failed", "key", key, "err", err)
		return
	}
	p.changed(id)
	if p.log.Enabled(context.Background(), slog.LevelDebug) {
		p.log.Debug("nat block added on exhaustion", "key", key, "pool", m.GetPoolId(), "blocks", len(m.GetBlocks()))
	}
}

// onNatSessionLimit is the session-limit event's consumer (ADR 0062
// point 12; rfc6888 REQ-4 a; rfc8158 4.6.7.3): the subscriber holds
// its pool's max-sessions-per-subscriber and the UP refused a flow, so
// the per-user quota record is written; nothing changes, the limit is
// the operator's. Under the key's lock as the exhaustion is, so the
// record never races the session's end.
func (p *Pipeline) onNatSessionLimit(key string, e *upv1.SessionEvent, logicalUP string) {
	unlock, err := p.lockKey(key)
	if err != nil {
		p.discard("nat session limit refused: " + err.Error())
		return
	}
	defer unlock()
	id := SessionID(key)
	p.mu.Lock()
	_, live := p.sessions[id]
	p.mu.Unlock()
	if !live {
		p.discard("nat session limit for a session not on record")
		return
	}
	p.count("nat-session-limit")
	p.nat.RecordQuota(id, e.GetProtocol())
	if p.log.Enabled(context.Background(), slog.LevelDebug) {
		p.log.Debug("nat session limit reported", "key", key, "logical_up", logicalUP, "pool", e.GetDetail(), "protocol", e.GetProtocol())
	}
}

// restoreNatMappings re-asserts the mapping of every restored session
// whose record the allocator holds and whose entity the desired state
// lacks: the crash fell between the allocator's record and the Apply
// (ADR 0022: the journal is the truth), so the entity is applied from
// the record rather than the block leaked or the session left
// untranslated. Nothing is read from a UP.
func (p *Pipeline) restoreNatMappings() int {
	n := 0
	p.mu.Lock()
	ids := make([]string, 0, len(p.sessions))
	for id := range p.sessions {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	for _, id := range ids {
		m, held := p.nat.Lookup(id)
		if !held || p.store.HasEntity(natMappingType, id) {
			continue
		}
		if _, err := p.store.Apply([]*upv1.Entity{natMappingEntity(m)}, nil); err != nil {
			p.sample.Error("nat mapping re-assert at restore failed", "session", id, "err", err)
			continue
		}
		n++
	}
	return n
}

// natBlock adds the nat block to the counters block (CGN-89, CGN-91):
// the mapping the allocator holds (the pool and the blocks) with the
// forwarding member's last report of it as it stands, never folded
// (the translation sessions are each member's own); absent for a
// session without a mapping. The counters are absent, not zero, until
// the member has reported them (rfc8342 5.3).
func natBlock(obj map[string]any, m *upv1.NatMapping, c *acctClocks, member string) {
	if m == nil {
		return
	}
	block, _ := obj["counters"].(map[string]any)
	if block == nil {
		block = map[string]any{}
		obj["counters"] = block
	}
	blocks := make([]map[string]any, 0, len(m.GetBlocks()))
	for _, b := range m.GetBlocks() {
		blocks = append(blocks, map[string]any{
			"outside-address": b.GetOutsideIp(), "port-start": b.GetPortStart(),
			"state": map[string]any{"outside-address": b.GetOutsideIp(), "port-start": b.GetPortStart(), "port-end": b.GetPortEnd()},
		})
	}
	nat := map[string]any{"pool": m.GetPoolId(), "blocks": map[string]any{"block": blocks}}
	if last := c.last[member]; last.GetNat() != nil {
		nc := last.GetNat()
		nat["active-sessions"] = nc.GetActiveSessions()
		nat["ports-in-use"] = nc.GetPortsInUse()
		nat["translations-in2out"] = nc.GetIn2OutPackets()
		nat["translations-out2in"] = nc.GetOut2InPackets()
		nat["port-exhaustion-drops"] = nc.GetPortExhaustionDrops()
		nat["session-limit-drops"] = nc.GetSessionLimitDrops()
		nat["portless-drops"] = nc.GetPortlessDrops()
	}
	block["nat"] = nat
}

// natMappingOf is the mapping of a record's session for the state
// provider, or nil.
func (p *Pipeline) natMappingOf(id string) *upv1.NatMapping {
	m, ok := p.nat.Lookup(id)
	if !ok {
		return nil
	}
	return proto.Clone(m).(*upv1.NatMapping)
}
