// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// ErrPoolExhausted is an allocation the pool cannot serve: no free
// block for a new subscriber (rfc6888 REQ-11's Addresses Exhausted
// event; the pipeline refuses the admission and counts
// nat-pool-exhausted), or no further block for one that holds its
// maximum or whose address is full (the subscriber keeps what it has;
// TR-459.2 3.3.3). The message names the pool.
var ErrPoolExhausted = errors.New("nat pool exhausted")

// Allocator is the PBA allocator of TR-459.2 3.3.1 (design/cgnat.md
// "The allocator"): one block of outside ports per translated
// subscriber from the pool's usable addresses, paired (rfc4787 REQ-2:
// every block of a subscriber from one address), the next block from
// the same address on exhaustion when the pool allows. The journal
// holds every mapping (KIND_NAT_MAPPING by session id, ADR 0022) and
// memory is the index: the per-address block bitmap is rebuilt from the
// records on Restore and from the tree's pools on every generation.
//
// Ownership: the pipeline serializes a session key, so one mutex here
// orders the keys against each other and against the view's rebuild
// and the state read; nothing on a packet path waits on it (the UP
// translates on the blocks it holds). A released block rests for the
// pool's port-reuse-timeout before it is handed out again (rfc6888
// REQ-8 at the CP, Brandon 2026-11-21), so a late packet of the old
// subscriber never reaches the new one through the CP's choice.
// Nothing here knows a worker, a table or a handle (rule 5).
type Allocator struct {
	log  *slog.Logger
	ds   *config.Datastore
	j    Journal
	keys *Keys

	// events is the IPFIX export log (events.go), written beside the
	// mapping record and the log line; nil before main binds one.
	events *Events

	mu       sync.Mutex
	gen      uint64
	pools    map[string]*Pool // the running generation's pools, nil before the first use
	mappings map[string]*mapping
	// byInside is the key (a session id or a static mapping's key)
	// holding each (instance, inside address): the UP holds one
	// mapping per (table, address), so a second holder is refused by
	// name (ADR 0062 point 10: a static mapping and a session on one
	// address never contend).
	byInside map[string]string
	addrs    map[addrKey]*addrState
	// alarm is each pool's utilisation alarm as last evaluated (rfc7422
	// 2.2, CGN-71): true while usage is above the pool's threshold; a
	// crossing logs once each way.
	alarm map[string]bool

	// status is each UP's last NatPoolStatus by pool, what state's
	// user-planes list renders; its own lock, since a status report
	// never waits on an allocation.
	statusMu sync.Mutex
	status   map[string]map[string]*upv1.NatPoolStatus // up -> pool -> status
}

type addrKey struct {
	pool string
	addr netip.Addr
}

// addrState is one outside address of one pool: a bit per block and
// the instant each block was last released, zero for never.
type addrState struct {
	bits     []uint64
	released []time.Time
	// noneBefore is the instant before which the address has no free
	// block, as firstFree's last search of it found: the soonest end of
	// a rest among its blocks, or never while all are held. Zero is not
	// known. Without it every allocation walked every held and resting
	// block ahead of the first free one, under the allocator's lock:
	// 50,000 subscribers returning inside the rest of the blocks they
	// had just released took 18.6 s of it where 50,000 on an untouched
	// pool took 2.3 (research/cgnat-at-scale.md). A block freed at once
	// (clear) forgets it; a release moves it to the end of that block's
	// rest when that is sooner (Allocator.release).
	noneBefore time.Time
}

// never is noneBefore of an address whose every block is held.
var never = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func newAddrState(blocks int) *addrState {
	return &addrState{bits: make([]uint64, (blocks+63)/64), released: make([]time.Time, blocks)}
}

func (s *addrState) has(i int) bool { return s.bits[i/64]&(1<<(uint(i)%64)) != 0 }
func (s *addrState) set(i int)      { s.bits[i/64] |= 1 << (uint(i) % 64) }
func (s *addrState) clear(i int) {
	s.bits[i/64] &^= 1 << (uint(i) % 64)
	s.noneBefore = time.Time{}
}

// free reports whether block i may be handed out now: not held, and
// not released within the rest.
func (s *addrState) free(i int, now time.Time, rest time.Duration) bool {
	return !s.has(i) && (s.released[i].IsZero() || !now.Before(s.released[i].Add(rest)))
}

// mapping is one session's blocks as the record holds them, or a static
// mapping's (key `static:<instance>/<inside>`, no session, no circuit;
// design/cgnat.md, the fourth section's "The static mappings").
type mapping struct {
	pool, instance, inside, circuit, session string
	blocks                                   []block
}

// staticPrefix marks a static mapping's key; the record's key is the
// one durable sign of what it is.
const staticPrefix = "static:"

// StaticKey is the mapping key of a static mapping.
func StaticKey(instance, inside string) string {
	return staticPrefix + orDefaultName(instance) + "/" + inside
}

func (m *mapping) static() bool { return strings.HasPrefix(m.session, staticPrefix) }

func insideKey(instance, inside string) string { return orDefaultName(instance) + "/" + inside }

// block is (outside address, first port, last port); its index in the
// address's bitmap follows from the pool's current shape, so a block
// allocated under a shape the tree no longer holds is simply not in
// any bitmap (the classifier made that change entity-disruptive).
type block struct {
	addr        netip.Addr
	start, end  int
	allocatedAt time.Time
}

func (m *mapping) proto() *upv1.NatMapping {
	out := &upv1.NatMapping{Id: m.session, PoolId: m.pool, InsideIp: m.inside, SessionId: m.session, AcId: m.circuit, NetworkInstance: m.instance}
	if m.static() {
		// A static mapping names no session and no circuit: the driver
		// enables the inside instance's routed interfaces for it.
		out.SessionId = ""
	}
	for _, b := range m.blocks {
		out.Blocks = append(out.Blocks, &upv1.NatBlock{OutsideIp: b.addr.String(), PortStart: uint32(b.start), PortEnd: uint32(b.end)})
	}
	return out
}

func NewAllocator(log *slog.Logger, ds *config.Datastore, j Journal, k *Keys) *Allocator {
	return &Allocator{log: log, ds: ds, j: j, keys: k, mappings: map[string]*mapping{}, byInside: map[string]string{}, addrs: map[addrKey]*addrState{},
		alarm: map[string]bool{}, status: map[string]map[string]*upv1.NatPoolStatus{}}
}

// SetEvents binds the export log (ADR 0062 point 12): every allocation,
// release and refusal from here on is an event beside its log line.
func (a *Allocator) SetEvents(e *Events) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = e
}

// event writes one export event when a log is bound. Caller holds mu.
func (a *Allocator) event(rec *journalv1.NatEventRecord) {
	if a.events != nil {
		a.events.Record(rec)
	}
}

// refresh renders the running generation's pools when it changed and
// re-marks the bitmaps from the mappings under the new shape, carrying
// the rest instants of the addresses whose shape did not change. The
// verifier accepted the tree, so Pools cannot fail on it. Caller holds
// mu.
func (a *Allocator) refresh() {
	gen := a.ds.RunningGeneration()
	if a.pools != nil && gen == a.gen {
		return
	}
	tree, gen := a.ds.Running()
	pools, _ := Pools(tree)
	old := a.addrs
	a.addrs = map[addrKey]*addrState{}
	a.gen, a.pools = gen, pools
	for k, st := range old {
		if p, ok := pools[k.pool]; ok && len(st.released) == p.BlocksPerAddress {
			a.addrs[k] = st
			for i := range st.bits {
				st.bits[i] = 0
			}
			// The rest may be another length in the new tree.
			st.noneBefore = time.Time{}
		}
	}
	for _, m := range a.mappings {
		a.mark(m)
	}
	for name := range pools {
		a.checkAlarm(name)
	}
}

// state is the address's bitmap in the pool, created at the pool's
// current shape on first use.
func (a *Allocator) state(p *Pool, addr netip.Addr) *addrState {
	k := addrKey{p.Name, addr}
	st, ok := a.addrs[k]
	if !ok {
		st = newAddrState(p.BlocksPerAddress)
		a.addrs[k] = st
	}
	return st
}

// index is the block's position in its address's bitmap under the
// pool's current shape; false for a block the shape does not hold,
// and for a deterministic range (a block below the dynamic range, or
// of another length): the ranges are configuration, never allocated,
// so they are in no bitmap and no occupancy.
func index(p *Pool, b block) (int, bool) {
	if p == nil || b.start < p.PortRangeStart || p.BlockSize == 0 {
		return 0, false
	}
	off := b.start - p.PortRangeStart
	i := off / p.BlockSize
	if off%p.BlockSize != 0 || i >= p.BlocksPerAddress || i < p.FirstDynamicBlock || b.end != b.start+p.BlockSize-1 {
		return 0, false
	}
	return i, true
}

// mark sets the bits of every block of the mapping the current shape
// holds; a mapping of a pool the tree no longer has (an orphan) marks
// nothing and waits for its Release.
func (a *Allocator) mark(m *mapping) {
	p := a.pools[m.pool]
	for _, b := range m.blocks {
		if i, ok := index(p, b); ok {
			a.state(p, b.addr).set(i)
		}
	}
}

// firstFree is the first free block of the first address with one,
// address then block order, over the pool's usable addresses and the
// blocks the PBA allocator may hand out (every block under PBA, the
// dynamic range's under DETERMINISTIC).
func (a *Allocator) firstFree(p *Pool, now time.Time) (netip.Addr, int, bool) {
	for _, addr := range p.Addresses {
		st := a.state(p, addr)
		if now.Before(st.noneBefore) {
			continue
		}
		soonest := never
		for i := p.FirstDynamicBlock; i < p.BlocksPerAddress; i++ {
			if st.free(i, now, p.PortReuseTimeout) {
				return addr, i, true
			}
			if !st.has(i) {
				if end := st.released[i].Add(p.PortReuseTimeout); end.Before(soonest) {
					soonest = end
				}
			}
		}
		st.noneBefore = soonest
	}
	return netip.Addr{}, 0, false
}

// nextFree is the next free block of one address, for the second and
// later blocks of a subscriber (paired pooling).
func (a *Allocator) nextFree(p *Pool, addr netip.Addr, now time.Time) (int, bool) {
	st := a.state(p, addr)
	for i := p.FirstDynamicBlock; i < p.BlocksPerAddress; i++ {
		if st.free(i, now, p.PortReuseTimeout) {
			return i, true
		}
	}
	return 0, false
}

// deterministicBlock is rfc7422 2 step 2 for a session: the range the
// pool's variables give its inside address, a whole number of blocks
// as one block entry (the UP takes the range as one, cgnat.api 1.2).
// An address in none of the pool's inside prefixes in the session's
// instance is refused by name: an ipam pool wider than the nat pool's
// inside prefix is learned at the first session, never silently.
func deterministicBlock(p *Pool, instance, inside string, now time.Time) (block, error) {
	addr, err := netip.ParseAddr(inside)
	if err != nil || !addr.Is4() {
		return block{}, fmt.Errorf("pool %s: inside address %q is not an IPv4 address", p.Name, inside)
	}
	n, ok := p.Det.index(instance, addr)
	if !ok {
		return block{}, fmt.Errorf("pool %s: inside address %s in network-instance %q is in none of the pool's inside prefixes, so no deterministic block exists for it (rfc7422 2)", p.Name, inside, orDefaultName(instance))
	}
	k, start, end := p.Det.forward(n, p.PortRangeStart)
	if k >= uint64(len(p.Addresses)) { // covskip: C = ceil(N_I / N_O) puts every index under an address
		return block{}, fmt.Errorf("pool %s: inside address %s maps past the outside addresses", p.Name, inside)
	}
	return block{addr: p.Addresses[k], start: start, end: end, allocatedAt: now}, nil
}

func orDefaultName(instance string) string {
	if instance == "" {
		return "default"
	}
	return instance
}

func (p *Pool) block(addr netip.Addr, i int, now time.Time) block {
	start := p.PortRangeStart + i*p.BlockSize
	return block{addr: addr, start: start, end: start + p.BlockSize - 1, allocatedAt: now}
}

// Allocate is the session's mapping: the one on record when the
// session already holds one (idempotent by session id: a retried
// Commit allocates nothing), else the first free block of the pool for
// a new one. The record is appended before anything is returned, so a
// CP that dies between the allocation and the entity's apply restores
// the block and re-asserts the entity (ADR 0022); a refused append
// drops the claim and returns the error.
func (a *Allocator) Allocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	if m, ok := a.mappings[sessionID]; ok {
		return m.proto(), nil
	}
	m, err := a.allocate(pool, instance, inside, sessionID, circuit)
	if err != nil {
		return nil, err
	}
	a.mappings[sessionID] = m
	a.checkAlarm(pool)
	return m.proto(), nil
}

// allocate claims the pool's first free block for a new mapping, or
// computes the deterministic range (rfc7422 2 step 2), and journals
// it; the caller stores the mapping. Caller holds mu.
func (a *Allocator) allocate(pool, instance, inside, sessionID, circuit string) (*mapping, error) {
	p, ok := a.pools[pool]
	if !ok {
		return nil, fmt.Errorf("nat pool %q is not configured", pool)
	}
	// A static mapping and a session never share an (instance, inside
	// address) (ADR 0062 point 10): the UP holds one mapping per
	// (table, address) and would keep whichever came last. The session
	// is refused by name here; the static mapping by the verifier and
	// allocatePinned. Two sessions on one address are ipam's to refuse,
	// not this allocator's.
	if holder, held := a.byInside[insideKey(instance, inside)]; held && strings.HasPrefix(holder, staticPrefix) && holder != sessionID {
		return nil, fmt.Errorf("inside address %s in network-instance %q is a static mapping (%s)", inside, orDefaultName(instance), holder)
	}
	now := time.Now()
	if p.Det != nil {
		b, err := deterministicBlock(p, instance, inside, now)
		if err != nil {
			return nil, err
		}
		m := &mapping{pool: pool, instance: instance, inside: inside, circuit: circuit, session: sessionID, blocks: []block{b}}
		if err := a.record(m); err != nil {
			return nil, err
		}
		a.byInside[insideKey(instance, inside)] = sessionID
		a.logBlock("nat block allocated", m, b)
		return m, nil
	}
	addr, i, ok := a.firstFree(p, now)
	if !ok {
		// rfc8158 4.6.5: the pool has no address with a free block.
		a.event(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_ADDRESSES_EXHAUSTED, Pool: pool, PoolId: p.Entity.GetNatInstanceId(),
			NetworkInstance: instance, InsideAddress: inside})
		return nil, fmt.Errorf("%w: pool %s has no free block for %s", ErrPoolExhausted, pool, inside)
	}
	st := a.state(p, addr)
	st.set(i)
	m := &mapping{pool: pool, instance: instance, inside: inside, circuit: circuit, session: sessionID, blocks: []block{p.block(addr, i, now)}}
	if err := a.record(m); err != nil {
		st.clear(i)
		return nil, err
	}
	a.byInside[insideKey(instance, inside)] = sessionID
	a.logBlock("nat block allocated", m, m.blocks[0])
	return m, nil
}

// AllocateStatic is the static-mapping reconciler's allocation
// (design/cgnat.md, the fourth section's "The static mappings"): the
// mapping under its key `static:<instance>/<inside>` in the pool, a
// pinned block claimed exactly (pin set) or the first free one as a
// session's, a deterministic pool's computed range; idempotent while
// the pool, the pin and the pool's shape are what the record holds, a
// release and a new allocation otherwise (the reconciler is a static
// mapping's re-admission after a pool reshape). A pin held by another
// mapping, or an address a session holds, is refused by name.
func (a *Allocator) AllocateStatic(pool, instance, inside string, pin netip.Addr, pinStart int) (*upv1.NatMapping, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	key := StaticKey(instance, inside)
	p, ok := a.pools[pool]
	if !ok {
		return nil, fmt.Errorf("nat pool %q is not configured", pool)
	}
	if m, held := a.mappings[key]; held {
		if m.pool == pool && a.staticCurrent(p, m, pin, pinStart) {
			return m.proto(), nil
		}
		a.release(m)
		delete(a.mappings, key)
		delete(a.byInside, insideKey(instance, inside))
		if _, err := a.j.Delete(journalv1.Kind_KIND_NAT_MAPPING, key); err != nil {
			a.log.Error("nat mapping deletion record failed", "session", key, "err", err)
		}
	}
	// The reverse of allocate's rule: a session holding the address
	// refuses the static mapping (the verifier catches the configured
	// case; this is the session admitted between the verifier and the
	// reconcile).
	if holder, held := a.byInside[insideKey(instance, inside)]; held && holder != key {
		return nil, fmt.Errorf("inside address %s in network-instance %q is held by session %s", inside, orDefaultName(instance), holder)
	}
	var m *mapping
	var err error
	if pin.IsValid() {
		m, err = a.allocatePinned(p, instance, inside, key, pin, pinStart)
	} else {
		m, err = a.allocate(pool, instance, inside, key, "")
	}
	if err != nil {
		return nil, err
	}
	a.mappings[key] = m
	a.checkAlarm(pool)
	return m.proto(), nil
}

// staticCurrent reports whether a static mapping's blocks still fit the
// pool's shape and its pin: under PBA the block is in the bitmap (the
// shape holds it) and is the pinned one when a pin is set; under
// DETERMINISTIC the computed range is the recorded one.
func (a *Allocator) staticCurrent(p *Pool, m *mapping, pin netip.Addr, pinStart int) bool {
	if len(m.blocks) == 0 {
		return false
	}
	if p.Det != nil {
		b, err := deterministicBlock(p, m.instance, m.inside, time.Time{})
		return err == nil && b.addr == m.blocks[0].addr && b.start == m.blocks[0].start && b.end == m.blocks[0].end
	}
	if _, ok := index(p, m.blocks[0]); !ok {
		return false
	}
	if pin.IsValid() && (m.blocks[0].addr != pin || m.blocks[0].start != pinStart) {
		return false
	}
	return true
}

// allocatePinned claims the one block of a pinned static mapping: the
// address a usable one of the pool, the start a block boundary of the
// range (the verifier checked both), the block free (not held by any
// mapping, pinned or not). Caller holds mu.
func (a *Allocator) allocatePinned(p *Pool, instance, inside, key string, pin netip.Addr, pinStart int) (*mapping, error) {
	if holder, held := a.byInside[insideKey(instance, inside)]; held && holder != key {
		return nil, fmt.Errorf("inside address %s in network-instance %q is held by session %s", inside, orDefaultName(instance), holder)
	}
	if !slices.Contains(p.Addresses, pin) {
		return nil, fmt.Errorf("pool %s: %s is not a usable outside address of the pool", p.Name, pin)
	}
	b := block{addr: pin, start: pinStart, end: pinStart + p.BlockSize - 1, allocatedAt: time.Now()}
	i, ok := index(p, b)
	if !ok {
		return nil, fmt.Errorf("pool %s: port %d is not a block boundary of the pool's range", p.Name, pinStart)
	}
	st := a.state(p, pin)
	if st.has(i) {
		holder := "another mapping"
		for k, other := range a.mappings {
			for _, ob := range other.blocks {
				if ob.addr == pin && ob.start == pinStart {
					holder = k
				}
			}
		}
		return nil, fmt.Errorf("pool %s: block %s:%d-%d is held by %s", p.Name, pin, b.start, b.end, holder)
	}
	st.set(i)
	m := &mapping{pool: p.Name, instance: instance, inside: inside, session: key, blocks: []block{b}}
	if err := a.record(m); err != nil {
		st.clear(i)
		return nil, err
	}
	a.byInside[insideKey(instance, inside)] = key
	a.logBlock("nat block allocated", m, b)
	return m, nil
}

// ReleaseStatic returns a static mapping's block when the tree dropped
// it; nothing held is nothing done.
func (a *Allocator) ReleaseStatic(instance, inside string) { a.Release(StaticKey(instance, inside)) }

// Holder is the key holding an (instance, inside address): a session id
// or a static key; the verifier's read for the collision refusal.
func (a *Allocator) Holder(instance, inside string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k, ok := a.byInside[insideKey(instance, inside)]
	return k, ok
}

// RecordPortsExhausted is the Ports Exhausted record (rfc8158 4.6.6,
// CGN-80) for a session whose UP reported no free port and whose
// Extend was refused: the mapping's outside address and the refused
// flow's protocol, rate limited by the log.
func (a *Allocator) RecordPortsExhausted(sessionID string, protocol uint32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := a.mappings[sessionID]
	if !ok || len(m.blocks) == 0 {
		return
	}
	p := a.pools[m.pool]
	a.event(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_PORTS_EXHAUSTED, Pool: m.pool, PoolId: p.Entity.GetNatInstanceId(),
		NetworkInstance: m.instance, InsideAddress: m.inside, OutsideAddress: m.blocks[0].addr.String(), Protocol: protocol})
}

// RecordQuota is the per-user quota record (rfc8158 4.6.7.3, CGN-80)
// for a session whose UP reported the session limit: the pool's
// max-sessions-per-subscriber as maxEntriesPerUser.
func (a *Allocator) RecordQuota(sessionID string, protocol uint32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := a.mappings[sessionID]
	if !ok {
		return
	}
	p := a.pools[m.pool]
	a.event(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_QUOTA, Pool: m.pool, PoolId: p.Entity.GetNatInstanceId(),
		NetworkInstance: m.instance, InsideAddress: m.inside, Protocol: protocol, Limit: p.Entity.GetMaxSessionsPerSubscriber()})
}

// Extend gives the session its next block from the same outside
// address (TR-459.2 3.3.3; rfc7857 section 4's paired pooling), on the
// UP's exhaustion event. Refused with ErrPoolExhausted when the pool's
// max-blocks-per-subscriber is reached or the address has no block
// left: the subscriber is never moved to another address. The record
// is rewritten before the new block is returned.
func (a *Allocator) Extend(sessionID string) (*upv1.NatMapping, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	m, ok := a.mappings[sessionID]
	if !ok {
		return nil, fmt.Errorf("session %s holds no nat mapping", sessionID)
	}
	p, ok := a.pools[m.pool]
	if !ok {
		return nil, fmt.Errorf("session %s: nat pool %q is no longer configured", sessionID, m.pool)
	}
	if len(m.blocks) >= p.MaxBlocks {
		if p.Det != nil {
			return nil, fmt.Errorf("%w: pool %s: session %s holds its deterministic range and the %d overflow blocks max-ports %d allows (rfc7422 2 step 4)", ErrPoolExhausted, m.pool, sessionID, p.MaxBlocks-1, p.Det.M)
		}
		return nil, fmt.Errorf("%w: pool %s: session %s holds its maximum of %d blocks", ErrPoolExhausted, m.pool, sessionID, p.MaxBlocks)
	}
	now := time.Now()
	addr := m.blocks[0].addr
	i, ok := a.nextFree(p, addr, now)
	if !ok {
		return nil, fmt.Errorf("%w: pool %s: outside address %s has no free block for session %s", ErrPoolExhausted, m.pool, addr, sessionID)
	}
	st := a.state(p, addr)
	st.set(i)
	b := p.block(addr, i, now)
	m.blocks = append(m.blocks, b)
	if err := a.record(m); err != nil {
		st.clear(i)
		m.blocks = m.blocks[:len(m.blocks)-1]
		return nil, err
	}
	a.logBlock("nat block allocated", m, b)
	a.checkAlarm(m.pool)
	return m.proto(), nil
}

// Reallocate moves a session to another pool for a CoA (ADR 0062 point
// 10): the new pool's block is taken and journaled under the same
// session id before the old blocks are released, so a refusal leaves
// the old mapping untouched and the UP keeps translating on it. A
// session without a mapping is allocated; one already in the pool is
// returned as it is (a profile change that keeps the pool changes
// nothing, CGN-99).
func (a *Allocator) Reallocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	old, ok := a.mappings[sessionID]
	if ok && old.pool == pool {
		return old.proto(), nil
	}
	m, err := a.allocate(pool, instance, inside, sessionID, circuit)
	if err != nil {
		return nil, err
	}
	if ok {
		a.release(old)
	}
	a.mappings[sessionID] = m
	a.checkAlarm(pool)
	if ok {
		a.checkAlarm(old.pool)
	}
	return m.proto(), nil
}

// Release returns the session's blocks to their bitmaps with the
// release instant and deletes the record (a refused deletion is
// logged: the blocks are free in memory and the stale record is
// replaced by the session's next mapping or ends with its session).
// Each block's release is logged (TR-459.2 4.1.3 step 5; CGN-12). A
// session without a mapping releases nothing.
func (a *Allocator) Release(sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	m, ok := a.mappings[sessionID]
	if !ok {
		return
	}
	a.release(m)
	delete(a.mappings, sessionID)
	if a.byInside[insideKey(m.instance, m.inside)] == sessionID {
		delete(a.byInside, insideKey(m.instance, m.inside))
	}
	a.checkAlarm(m.pool)
	if _, err := a.j.Delete(journalv1.Kind_KIND_NAT_MAPPING, sessionID); err != nil {
		a.log.Error("nat mapping deletion record failed", "session", sessionID, "err", err)
	}
}

// release frees the mapping's blocks in memory and logs each. Caller
// holds mu and owns the record.
func (a *Allocator) release(m *mapping) {
	now := time.Now()
	p := a.pools[m.pool]
	for _, b := range m.blocks {
		if i, ok := index(p, b); ok {
			st := a.state(p, b.addr)
			none := st.noneBefore
			st.clear(i)
			st.released[i] = now
			if end := now.Add(p.PortReuseTimeout); !none.IsZero() {
				st.noneBefore = none
				if end.Before(none) {
					st.noneBefore = end
				}
			}
		}
		a.logBlock("nat block released", m, b)
	}
}

// kind is how a block was allocated, for the log line and the reverse
// answer (rfc7422 2 steps 3 and 4: a deterministic range needs no
// record, a dynamic block must be logged): DETERMINISTIC for a range
// of a deterministic pool, DYNAMIC for a block the PBA path handed out.
func kind(p *Pool, b block) string {
	if p != nil && p.Det != nil && b.start < p.Det.dynamicStart {
		return "DETERMINISTIC"
	}
	return "DYNAMIC"
}

// checkAlarm evaluates the pool's utilisation alarm (rfc7422 2.2,
// CGN-71; Brandon 2026-11-23): one line when usage crosses the
// threshold upward, one when it crosses back, nothing in between.
// Caller holds mu.
func (a *Allocator) checkAlarm(pool string) {
	p, ok := a.pools[pool]
	if !ok || p.AlarmPercent == 0 {
		delete(a.alarm, pool)
		return
	}
	o := a.occupancy(p)
	raised := int(o.UsagePercent) > p.AlarmPercent
	if raised == a.alarm[pool] {
		return
	}
	a.alarm[pool] = raised
	if raised {
		a.log.Warn("nat pool utilisation above threshold", "pool", pool, "usage-percent", o.UsagePercent, "threshold-percent", p.AlarmPercent,
			"blocks-allocated", o.BlocksAllocated, "blocks-total", o.BlocksTotal)
	} else {
		a.log.Warn("nat pool utilisation back below threshold", "pool", pool, "usage-percent", o.UsagePercent, "threshold-percent", p.AlarmPercent,
			"blocks-allocated", o.BlocksAllocated, "blocks-total", o.BlocksTotal)
	}
}

// Lookup is the session's mapping as the contract carries it.
func (a *Allocator) Lookup(sessionID string) (*upv1.NatMapping, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := a.mappings[sessionID]
	if !ok {
		return nil, false
	}
	return m.proto(), true
}

// Restore replays the mapping kind on start into the mappings and the
// bitmaps (CGN-102). A record naming a pool the tree no longer holds
// is kept as an orphan, in no bitmap, and released when the pipeline
// withdraws its session (ADR 0022: the journal is the truth, the tree
// the shape). Returns the number of mappings restored.
func (a *Allocator) Restore() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	n := 0
	err := a.j.Replay(journalv1.Kind_KIND_NAT_MAPPING, func(rec *journalv1.Record) error {
		key := rec.GetKey()
		if m, ok := a.mappings[key]; ok {
			a.unmark(m)
			delete(a.mappings, key)
			if a.byInside[insideKey(m.instance, m.inside)] == key {
				delete(a.byInside, insideKey(m.instance, m.inside))
			}
			n--
		}
		if rec.GetDeleted() {
			return nil
		}
		r := rec.GetNatMapping()
		m := &mapping{pool: r.GetPool(), instance: r.GetNetworkInstance(), inside: r.GetInsideAddress(), circuit: r.GetCircuit(), session: key}
		for _, b := range r.GetBlocks() {
			addr, err := netip.ParseAddr(b.GetOutsideAddress())
			if err != nil {
				return fmt.Errorf("nat mapping record %s: bad outside address %q", key, b.GetOutsideAddress())
			}
			m.blocks = append(m.blocks, block{addr: addr, start: int(b.GetPortStart()), end: int(b.GetPortEnd()), allocatedAt: b.GetAllocatedAt().AsTime()})
		}
		a.mark(m)
		a.mappings[key] = m
		a.byInside[insideKey(m.instance, m.inside)] = key
		n++
		return nil
	})
	if err != nil {
		return 0, err
	}
	a.log.Info("nat mappings restored", "count", n)
	return n, nil
}

// unmark clears the bits of a mapping replaced during replay, without
// a release instant: nothing on a UP held it.
func (a *Allocator) unmark(m *mapping) {
	p := a.pools[m.pool]
	for _, b := range m.blocks {
		if i, ok := index(p, b); ok {
			a.state(p, b.addr).clear(i)
		}
	}
}

// PoolOccupancy is the allocator's view of one pool for state (rfc7659
// 3.3.6): the usable addresses, the blocks it can allocate (every
// block under PBA, the dynamic range's under DETERMINISTIC), the
// blocks held, the subscribers holding a mapping, the held ports over
// the available ones in whole percent, and the alarm.
type PoolOccupancy struct {
	Addresses, BlocksTotal, BlocksAllocated, Subscribers int
	UsagePercent                                         uint8
	AlarmRaised                                          bool
}

// occupancy is one pool's; caller holds mu.
func (a *Allocator) occupancy(p *Pool) PoolOccupancy {
	o := PoolOccupancy{Addresses: len(p.Addresses), BlocksTotal: len(p.Addresses) * (p.BlocksPerAddress - p.FirstDynamicBlock), AlarmRaised: a.alarm[p.Name]}
	for _, m := range a.mappings {
		if m.pool != p.Name {
			continue
		}
		o.Subscribers++
		for _, b := range m.blocks {
			if _, ok := index(p, b); ok {
				o.BlocksAllocated++
			}
		}
	}
	if o.BlocksTotal > 0 {
		// Blocks are uniform, so held ports over available ports is
		// held blocks over total blocks; capped at 100 for blocks of
		// a shape the tree no longer holds.
		o.UsagePercent = uint8(min(o.BlocksAllocated*100/o.BlocksTotal, 100))
	}
	return o
}

// Occupancy is every configured pool's occupancy by name.
func (a *Allocator) Occupancy() map[string]PoolOccupancy {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	out := make(map[string]PoolOccupancy, len(a.pools))
	for name, p := range a.pools {
		out[name] = a.occupancy(p)
	}
	return out
}

// record journals the mapping under its session id, replacing any
// earlier record of the session.
func (a *Allocator) record(m *mapping) error {
	rec := &journalv1.NatMappingRecord{Pool: m.pool, NetworkInstance: m.instance, InsideAddress: m.inside, Circuit: m.circuit}
	for _, b := range m.blocks {
		rec.Blocks = append(rec.Blocks, &journalv1.NatMappingRecord_Block{OutsideAddress: b.addr.String(), PortStart: uint32(b.start), PortEnd: uint32(b.end), AllocatedAt: timestamppb.New(b.allocatedAt)})
	}
	if _, err := a.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_MAPPING, Key: m.session, Body: &journalv1.Record_NatMapping{NatMapping: rec}}); err != nil {
		return fmt.Errorf("nat mapping record for session %s: %w", m.session, err)
	}
	return nil
}

// logBlock is the allocation and release line of TR-459.2 4.1.1 step 5
// and 4.1.3 step 5 (CGN-12): the pool, the inside address in its
// instance, the outside address and ports, the session and the
// circuit, so the line answers "who held this port at this time" until
// the IPFIX records of issue 4 do. The allocation kind says whether the
// line is the record rfc7422 2 step 4 demands (a DYNAMIC block) or one
// step 3 says the operator need not keep (a DETERMINISTIC range, which
// the configuration record and the reverse function answer for).
func (a *Allocator) logBlock(msg string, m *mapping, b block) {
	a.log.Info(msg, "pool", m.pool, "network-instance", m.instance, "inside", m.inside,
		"outside", b.addr.String(), "port-start", b.start, "port-end", b.end, "allocation", kind(a.pools[m.pool], b),
		"session", m.session, "circuit", m.circuit)
	// The IPFIX record beside the line (rfc8158 4.6.10; ADR 0062 point
	// 12): the allocation's instant is the block's, the release's now.
	if p := a.pools[m.pool]; p != nil {
		ev := blockEvent(journalv1.NatEventRecord_KIND_ALLOCATION, p, m, b)
		if msg == "nat block released" {
			ev.Kind = journalv1.NatEventRecord_KIND_DEALLOCATION
		} else if !b.allocatedAt.IsZero() {
			ev.At = timestamppb.New(b.allocatedAt)
		}
		a.event(ev)
	}
}

// ReverseAnswer is rfc7422 2's function 2 as the action and the CLI
// render it (design/cgnat.md, the third section's tree).
type ReverseAnswer struct {
	Pool, Allocation, NetworkInstance, InsideAddress, SessionID, Circuit, Reason string
}

// Reverse answers who is behind an outside address and port (rfc7422 2,
// CGN-69): the pool whose outside prefix holds the address (outside
// prefixes are never shared), then for a deterministic pool the
// computed subscriber of a port inside a range (DETERMINISTIC, with
// the live session when one holds the mapping), else the live mapping
// holding a block that contains the port (DYNAMIC: an overflow block
// or any PBA block), else NONE with the reason. A scan of the live
// mappings is an operator's action, never a packet path's.
func (a *Allocator) Reverse(outside netip.Addr, port int) ReverseAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	var p *Pool
	k := -1
	for _, cand := range a.pools {
		for i, addr := range cand.Addresses {
			if addr == outside {
				p, k = cand, i
			}
		}
	}
	if p == nil {
		for _, cand := range a.pools {
			for _, pfx := range cand.Entity.GetOutsidePrefixes() {
				if n, err := netip.ParsePrefix(pfx); err == nil && n.Contains(outside) {
					return ReverseAnswer{Pool: cand.Name, Allocation: "NONE", Reason: fmt.Sprintf("%s is excluded from pool %s's allocation", outside, cand.Name)}
				}
			}
		}
		return ReverseAnswer{Allocation: "NONE", Reason: fmt.Sprintf("%s is in no pool's outside prefixes", outside)}
	}
	ans := ReverseAnswer{Pool: p.Name, Allocation: "NONE"}
	if port < p.PortRangeStart || port > int(p.Entity.GetPortRangeEnd()) {
		ans.Reason = fmt.Sprintf("port %d is outside pool %s's port range %d-%d, a reserved port (rfc7422 2 step 1)", port, p.Name, p.PortRangeStart, p.Entity.GetPortRangeEnd())
		return ans
	}
	if p.Det != nil {
		n, dynamic, ok := p.Det.reverseSlot(uint64(k), port, p.PortRangeStart)
		if ok {
			instance, inside, _ := p.Det.address(n)
			ans.Allocation, ans.NetworkInstance, ans.InsideAddress = "DETERMINISTIC", instance, inside.String()
			for _, m := range a.mappings {
				if m.pool == p.Name && m.instance == instance && m.inside == inside.String() {
					ans.SessionID, ans.Circuit = m.session, m.circuit
					return ans
				}
			}
			ans.Reason = "no live session holds the mapping now; the range is the subscriber's whenever it is online"
			return ans
		}
		if !dynamic {
			ans.Reason = fmt.Sprintf("%s:%d is a slot beyond the inside addresses of pool %s, assigned to nobody", outside, port, p.Name)
			return ans
		}
	}
	for _, m := range a.mappings {
		if m.pool != p.Name {
			continue
		}
		for _, b := range m.blocks {
			if b.addr == outside && port >= b.start && port <= b.end {
				return ReverseAnswer{Pool: p.Name, Allocation: "DYNAMIC", NetworkInstance: m.instance, InsideAddress: m.inside, SessionID: m.session, Circuit: m.circuit}
			}
		}
	}
	ans.Reason = fmt.Sprintf("no live mapping holds %s:%d; the allocation log is the record of who held it before (rfc7422 2 step 4)", outside, port)
	return ans
}

// RecordStatus stores a UP's last report of its pools by pool id (the
// pool name, the entity's id), what state's user-planes list renders;
// an empty report (the UP's association ended) drops the UP's entry.
func (a *Allocator) RecordStatus(logicalUP string, st []*upv1.NatPoolStatus) {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	if len(st) == 0 {
		delete(a.status, logicalUP)
		return
	}
	byPool := make(map[string]*upv1.NatPoolStatus, len(st))
	for _, s := range st {
		byPool[s.GetPoolId()] = s
	}
	a.status[logicalUP] = byPool
}

// OnUpStatus is the bus handler for TopicUpStatus (main subscribes it;
// cmd/ is wiring only): the report's nat pools become the UP's last
// status; the typed nil the server publishes when a UP's stream ends
// clears it.
func (a *Allocator) OnUpStatus(ev bus.Event) {
	r, ok := ev.Msg.(*upv1.StatusReport)
	if !ok {
		return
	}
	a.RecordStatus(ev.Key, r.GetNatPools())
}

// report is one UP's last status of one pool.
type report struct {
	up string
	st *upv1.NatPoolStatus
}

// reports is the last reports by pool, the UPs in name order, for the
// state provider.
func (a *Allocator) reports() map[string][]report {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	ups := make([]string, 0, len(a.status))
	for up := range a.status {
		ups = append(ups, up)
	}
	slices.Sort(ups)
	out := map[string][]report{}
	for _, up := range ups {
		for pool, st := range a.status[up] {
			out[pool] = append(out[pool], report{up, st})
		}
	}
	return out
}
