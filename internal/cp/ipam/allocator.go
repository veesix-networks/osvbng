// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ipam owns IPv4 address management on the CP (TR-459 R-64 to
// R-66): the pools of the osvbng-ipam module (module.go) and the Address
// stage provider of the admission pipeline (stage 4,
// cp-admission-pipeline.md), which allocates from those pools and
// owns the journal's lease record (ADR 0031 point 1).
package ipam

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// Journal is what the allocator needs of the shard journal (ADR 0031):
// the lease kind is its record, written on every binding change before
// the reply that announces it (RS-2) and replayed on start (RS-3).
type Journal interface {
	Append(rec *journalv1.Record) (uint64, error)
	Delete(kind journalv1.Kind, key string) (uint64, error)
	Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error
}

// Allocator is the Address stage provider (DH4-26, DH4-27): one
// binding per subscriber key from the configured pools, the selection
// order of rfc2131 4.3.1 and the retention of 4.3.4, keyed by the
// circuit plus client identity and never by a UP (rule 5), so a
// renewal arriving through the other member of a group finds the same
// lease. The pool is chosen by the precedence of
// design/subscriber-management.md: the user's static address, else
// the user's pool, else the subscriber profile's pool, else the
// admission is refused with the reason. A static address is served
// inside the pool the precedence selects, whose prefix, DNS servers
// and instance apply to it; outside that prefix it is refused.
//
// The journal holds the binding; memory is the index (RS-7). What is
// not in the record and so not restored: a key's previous address
// (4.3.4 SHOULD, a convenience) and the declined-address holds (4.3.3,
// live state that time rebuilds).
//
// Ownership (issue #286; design/cp-performance-and-logging.md, the
// concurrency rules): the punts of every UP call in on 32 workers, so
// no one lock guards the allocator. The pools' view is an immutable
// snapshot behind an atomic pointer (rule 3). A key's lease lives in
// one of keyShards maps whose lock covers a map access and nothing
// else; a lease value is never changed once stored, a writer stores a
// new one, so Lookup and OnLink6 read without waiting on any writer.
// Each address space (a pool of one kind, or the static addresses of
// no pool) indexes what it holds under its own lock (rule 5), and a
// writer claims the address there before its journal append, so two
// writers never pick the same address and a refused append drops the
// claim, leaving the address free. A key's writers are ordered by its
// owner lock, the one lock held across the append: only the same
// key's writers take it (the punt workers already serialize a key, so
// it orders them against the expiry tick and the operator), the
// writer-only ordering lock of the SCi server's applyMu and the
// pipeline's jmu.
type Allocator struct {
	log *slog.Logger
	ds  *config.Datastore
	j   Journal

	view   atomic.Pointer[poolsView]
	viewMu sync.Mutex // renders a new generation's view, nothing else

	keys   [keyShards]keyShard
	spaces sync.Map // space name -> *space
}

// keyShards spreads the keys' maps so their short sections do not
// meet: a power of two well above the punt workers.
const keyShards = 256

type keyShard struct {
	mu       sync.Mutex
	byKey    map[string]*lease
	previous map[string]net.IP // key -> the address it last held (4.3.4)
	owners   map[string]*owner
}

// owner orders one key's writers; refs counts the holder and the
// waiters, and the last one out removes it.
type owner struct {
	mu   sync.Mutex
	refs int
}

// space is one address space: an ipv4-pool by its name, an ipv6-pool
// by key6 and its name, a pd-pool by keyPD and its name, and the empty
// name of each for the static addresses and grants of no pool, so an
// IPv6 address or a prefix never collides with an IPv4 address of the
// same text. inUse holds what a key holds or has claimed for its
// append in flight.
type space struct {
	mu       sync.Mutex
	inUse    map[string]string    // address or prefix -> key
	withheld map[string]time.Time // address -> until (4.3.3 DECLINE, rfc9915 18.3.8)
	cursor   uint32               // ipv4: the next candidate, 0 for the range's start
	cursor6  net.IP               // ipv6-pool: the next candidate, nil for the first
	cursorPD uint64               // pd-pool: the next candidate prefix index
}

// lease is one key's binding with the identity the record carries and
// a static address's own mask and DNS servers, nil when the pool's
// defaults apply.
type lease struct {
	pipeline.Binding
	circuit, identity string
	netmask           net.IPMask
	dns               []net.IP
	// instance is a granted address's network instance, the circuit's
	// (ADR 0039 point 4); a pool's lease takes the pool's and leaves
	// this empty.
	instance string
}

func New(log *slog.Logger, ds *config.Datastore, j Journal) *Allocator {
	a := &Allocator{log: log, ds: ds, j: j}
	for i := range a.keys {
		a.keys[i] = keyShard{byKey: map[string]*lease{}, previous: map[string]net.IP{}, owners: map[string]*owner{}}
	}
	return a
}

// shard is the key's shard by FNV-1a, inline so a call allocates
// nothing.
func (a *Allocator) shard(key string) *keyShard {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return &a.keys[h%keyShards]
}

// get is the key's lease; the value is never changed in place.
func (a *Allocator) get(key string) (*lease, bool) {
	s := a.shard(key)
	s.mu.Lock()
	l, ok := s.byKey[key]
	s.mu.Unlock()
	return l, ok
}

// put stores the key's new lease, nil to remove it. Caller owns key.
func (a *Allocator) put(key string, l *lease) {
	s := a.shard(key)
	s.mu.Lock()
	if l == nil {
		delete(s.byKey, key)
	} else {
		s.byKey[key] = l
	}
	s.mu.Unlock()
}

func (a *Allocator) previousOf(key string) (net.IP, bool) {
	s := a.shard(key)
	s.mu.Lock()
	ip, ok := s.previous[key]
	s.mu.Unlock()
	return ip, ok
}

// setPrevious records the key's last IPv4 address, nil to forget it.
func (a *Allocator) setPrevious(key string, ip net.IP) {
	s := a.shard(key)
	s.mu.Lock()
	if ip == nil {
		delete(s.previous, key)
	} else {
		s.previous[key] = ip
	}
	s.mu.Unlock()
}

// own takes the key's writer lock and returns its release.
func (a *Allocator) own(key string) func() {
	s := a.shard(key)
	s.mu.Lock()
	o := s.owners[key]
	if o == nil {
		o = &owner{}
		s.owners[key] = o
	}
	o.refs++
	s.mu.Unlock()
	o.mu.Lock()
	return func() {
		o.mu.Unlock()
		s.mu.Lock()
		if o.refs--; o.refs == 0 {
			delete(s.owners, key)
		}
		s.mu.Unlock()
	}
}

func (a *Allocator) space(name string) *space {
	if sp, ok := a.spaces.Load(name); ok {
		return sp.(*space)
	}
	sp, _ := a.spaces.LoadOrStore(name, &space{inUse: map[string]string{}, withheld: map[string]time.Time{}})
	return sp.(*space)
}

// claim takes a free address (held by no key, withheld by no decline)
// for the key, false when it is not free.
func (sp *space) claim(addr, key string) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.claimLocked(addr, key)
}

func (sp *space) claimLocked(addr, key string) bool {
	if _, held := sp.inUse[addr]; held {
		return false
	}
	if _, withheld := sp.withheld[addr]; withheld {
		return false
	}
	sp.inUse[addr] = key
	return true
}

// set indexes an address for the key whatever holds it: a grant, whose
// authority is the one allocator of its range, and the restore.
func (sp *space) set(addr, key string) {
	sp.mu.Lock()
	sp.inUse[addr] = key
	sp.mu.Unlock()
}

// drop frees an address the key holds; one another key holds stays.
func (sp *space) drop(addr, key string) {
	sp.mu.Lock()
	if sp.inUse[addr] == key {
		delete(sp.inUse, addr)
	}
	sp.mu.Unlock()
}

func (sp *space) withhold(addr string, until time.Time) {
	sp.mu.Lock()
	sp.withheld[addr] = until
	sp.mu.Unlock()
}

// index records every arm of a restored lease in its space.
func (a *Allocator) index(key string, l *lease) {
	if l.Address != nil {
		a.space(l.Pool).set(l.Address.String(), key)
	}
	if l.NA != nil {
		a.space(key6+l.NA.Pool).set(l.NA.Address.String(), key)
	}
	if l.PD != nil {
		a.space(keyPD+l.PD.Pool).set(l.PD.Prefix.String(), key)
	}
	if l.SLAAC != nil {
		a.space(keyPD+l.SLAAC.Pool).set(l.SLAAC.Prefix.String(), key)
	}
}

// unindex frees every arm the lease holds in its spaces.
func (a *Allocator) unindex(key string, l *lease) {
	if l.Address != nil {
		a.space(l.Pool).drop(l.Address.String(), key)
	}
	if l.NA != nil {
		a.space(key6+l.NA.Pool).drop(l.NA.Address.String(), key)
	}
	if l.PD != nil {
		a.space(keyPD+l.PD.Pool).drop(l.PD.Prefix.String(), key)
	}
	if l.SLAAC != nil {
		a.space(keyPD+l.SLAAC.Pool).drop(l.SLAAC.Prefix.String(), key)
	}
}

// The running tree's pools and the subscriber profiles' pool, rendered
// once per configuration generation.
type pool struct {
	name     string
	prefix   *net.IPNet
	lo, hi   uint32 // the allocatable range, host order
	dns      []net.IP
	instance string // empty in the default instance: the entity's vrf_id convention
	group    string // the resilience group the pool is bound to, "" for none
}

// The profiles' pools are a list per kind (ADR 0065 point 5): one pool
// per resilience group, of which a request allocates from the one
// bound to its session's group (profile4 and its siblings).
type poolsView struct {
	generation  uint64
	pools       map[string]*pool
	profilePool map[string][]string
	// The IPv6 kinds (ADR 0040 point 7) and the profiles' choice of each.
	pools6       map[string]*pool6
	pdPools      map[string]*pdPool
	profilePool6 map[string][]string
	profilePD    map[string][]string
	// profileSLAAC is the subscriber profile's slaac-pools, pd-pools of
	// delegated-length 64 (issue #205; the ipv6-pool-range verifier
	// holds the length).
	profileSLAAC map[string][]string
	// interfaces6 is every IPv6 address an interface holds, keyed by
	// its instance in the pools' convention ("" the default): the
	// gateway inside a pool's prefix, which next6 steps over
	// (design/dhcpv6-ipoe.md, "The group's gateway inside the pool
	// prefix").
	interfaces6 map[string]map[string]bool
}

var smPath = config.MustParsePath("/subscriber-management")

// refresh is the view of the running generation, rendered by the first
// caller to see a new one while the rest wait on viewMu alone.
func (a *Allocator) refresh() *poolsView {
	if v := a.current(); v != nil {
		return v
	}
	a.viewMu.Lock()
	defer a.viewMu.Unlock()
	return a.render()
}

// current is the view if it is of the running generation, else nil.
func (a *Allocator) current() *poolsView {
	if v := a.view.Load(); v != nil && v.generation == a.ds.RunningGeneration() {
		return v
	}
	return nil
}

// render builds and stores the running generation's view; the caller
// holds viewMu. A caller that waited on the lock behind another's
// render takes that one. Separate from refresh so that wait is a case
// a test can make, not a race it hopes for (the hosted runner's
// coverage missed it, vbng #302).
func (a *Allocator) render() *poolsView {
	if v := a.current(); v != nil {
		return v
	}
	tree, gen := a.ds.Running()
	var sm struct {
		SubscriberProfiles profilesConfig `json:"subscriber-profiles"`
		Ipv4Pools          poolsConfig    `json:"ipv4-pools"`
		Ipv6Pools          pools6Config   `json:"ipv6-pools"`
		PdPools            pdPoolsConfig  `json:"pd-pools"`
	}
	// The module is compiled in and the path is its own; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(smPath, &sm)
	var instances instancesConfig6
	_ = tree.Decode(instancesPath, &instances)
	// The verifier accepted this tree, so the default instance exists
	// and every span parses.
	defaultInstance, _ := netinst.DefaultInstance(tree)
	v := &poolsView{generation: gen, pools: map[string]*pool{}, profilePool: map[string][]string{},
		pools6: map[string]*pool6{}, pdPools: map[string]*pdPool{}, profilePool6: map[string][]string{}, profilePD: map[string][]string{},
		profileSLAAC: map[string][]string{}, interfaces6: map[string]map[string]bool{}}
	for _, sp := range sm.SubscriberProfiles.SubscriberProfile {
		v.profilePool[sp.Config.Name] = sp.Config.Ipv4Pool
		v.profilePool6[sp.Config.Name] = sp.Config.Ipv6Pool
		v.profilePD[sp.Config.Name] = sp.Config.PdPool
		v.profileSLAAC[sp.Config.Name] = sp.Config.SlaacPool
	}
	instanceOf := func(name string) string {
		if name == "" || name == defaultInstance {
			return ""
		}
		return name
	}
	for _, pc := range sm.Ipv6Pools.Ipv6Pool {
		c := pc.Config
		_, prefix, _ := net.ParseCIDR(c.Prefix) // vt:ipv6-prefix admits only what ParseCIDR parses
		v.pools6[c.Name] = &pool6{name: c.Name, prefix: prefix, instance: instanceOf(c.NetworkInstance), group: c.ResilienceGroup}
	}
	for _, ni := range instances.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			for _, a := range i.Config.Ipv6Address {
				ip, _, err := net.ParseCIDR(a)
				if err != nil { // covskip: vt:ipv6-prefix admits only what ParseCIDR parses
					continue
				}
				inst := instanceOf(ni.Config.Name)
				if v.interfaces6[inst] == nil {
					v.interfaces6[inst] = map[string]bool{}
				}
				v.interfaces6[inst][ip.String()] = true
			}
		}
	}
	for _, pc := range sm.PdPools.PdPool {
		c := pc.Config
		_, prefix, _ := net.ParseCIDR(c.Prefix)
		v.pdPools[c.Name] = &pdPool{name: c.Name, prefix: prefix, delegatedLen: int(c.DelegatedLength), instance: instanceOf(c.NetworkInstance), group: c.ResilienceGroup}
	}
	for _, pc := range sm.Ipv4Pools.Ipv4Pool {
		c := pc.Config
		s, _ := poolSpan(c.Name, c.Prefix, c.RangeStart, c.RangeEnd)
		_, prefix, _ := net.ParseCIDR(c.Prefix)
		p := &pool{name: c.Name, prefix: prefix, lo: s.lo, hi: s.hi, group: c.ResilienceGroup}
		if c.NetworkInstance != "" && c.NetworkInstance != defaultInstance {
			p.instance = c.NetworkInstance
		}
		for _, d := range c.DNSServer {
			p.dns = append(p.dns, net.ParseIP(d).To4())
		}
		v.pools[c.Name] = p
	}
	a.view.Store(v)
	return v
}

// The pool of a kind a request allocates from when neither the user
// nor the Accept named one: of the pools its subscriber profile names,
// the one bound to the session's resilience group, else the one bound
// to no group (pipeline.PickPool, ADR 0065 point 5). "" when the
// profile names none that serves the group, which each caller answers
// as a profile without a pool of the kind.
func (v *poolsView) profile4(req pipeline.AddressRequest) string {
	return pipeline.PickPool(v.profilePool[req.SubscriberProfile], req.ResilienceGroup, func(name string) string {
		p := v.pools[name]
		if p == nil { // covskip: the profile's ipv4-pool leafref refuses a name that is not a configured pool, and the view is rendered from one validated tree
			return ""
		}
		return p.group
	})
}

func (v *poolsView) profile6(req pipeline.AddressRequest) string {
	return pipeline.PickPool(v.profilePool6[req.SubscriberProfile], req.ResilienceGroup, func(name string) string {
		p := v.pools6[name]
		if p == nil { // covskip: the profile's ipv6-pool leafref refuses a name that is not a configured pool, and the view is rendered from one validated tree
			return ""
		}
		return p.group
	})
}

func (v *poolsView) profilePDPool(req pipeline.AddressRequest, names map[string][]string) string {
	return pipeline.PickPool(names[req.SubscriberProfile], req.ResilienceGroup, func(name string) string {
		p := v.pdPools[name]
		if p == nil { // covskip: the profile's pd-pool and slaac-pool leafrefs refuse a name that is not a configured pool, and the view is rendered from one validated tree
			return ""
		}
		return p.group
	})
}

// resolve fills the binding with its subnet, DNS servers and instance:
// the pool's defaults from the current view, overridden by a static
// address's own mask and servers. A pool the operator removed or
// reshaped (an entity-disruptive change the operator acknowledged)
// leaves what it supplied empty; the lease holds until its release
// instant and the frontend refuses to serve it meanwhile.
func (v *poolsView) resolve(l *lease) pipeline.Binding {
	b := l.Binding
	if p := v.pools[b.Pool]; p != nil && b.Address != nil {
		b.Network = &net.IPNet{IP: b.Address.Mask(p.prefix.Mask), Mask: p.prefix.Mask}
		b.DNS = p.dns
		b.NetworkInstance = p.instance
	}
	// A key with no IPv4 arm is routed in its IPv6 pools' instance (the
	// pool-instances verifier keeps a profile's pools in one).
	if b.Address == nil {
		if b.NA != nil {
			if p := v.pools6[b.NA.Pool]; p != nil {
				b.NetworkInstance = p.instance
			}
		} else if b.PD != nil {
			if p := v.pdPools[b.PD.Pool]; p != nil {
				b.NetworkInstance = p.instance
			}
		} else if b.SLAAC != nil {
			if p := v.pdPools[b.SLAAC.Pool]; p != nil {
				b.NetworkInstance = p.instance
			}
		}
	}
	if l.netmask != nil {
		b.Network = &net.IPNet{IP: b.Address.Mask(l.netmask), Mask: l.netmask}
	}
	if l.dns != nil {
		b.DNS = l.dns
	}
	if l.instance != "" {
		b.NetworkInstance = l.instance
	}
	return b
}

// Grant records what an external authority allocated for the key
// (ADR 0039 point 4, DH4-59): the key's lease becomes the grant with
// its upstream arm, offered until the instant given; a lease already
// bound to the same address stays bound (a renewal's ACK refreshes the
// arm and the instants Bind then sets) and a bound lease on another
// address is replaced, the authority having moved the client. The
// address is indexed under no pool; nothing checks it is free, since
// the authority is the one allocator of its range (ADR 0039 point 9:
// one allocator per mode). Durable before it returns (RS-2).
func (a *Allocator) Grant(req pipeline.AddressRequest, g pipeline.Grant, until time.Time) (pipeline.Binding, error) {
	v := a.refresh()
	if g.Address == nil || g.Address.To4() == nil {
		return pipeline.Binding{}, fmt.Errorf("grant for %s names no ipv4 address", req.Key)
	}
	defer a.own(req.Key)()
	addr := g.Address.To4()
	l := &lease{
		Binding:  pipeline.Binding{Address: addr, ExpiresAt: until, ReleaseAt: until},
		circuit:  req.Circuit,
		identity: req.ClientIdentity,
		netmask:  g.Netmask,
		dns:      g.DNS,
		instance: g.NetworkInstance,
	}
	prev, ok := a.get(req.Key)
	replaced := ok && prev.Address != nil && !(prev.Bound && prev.Address.Equal(addr))
	if ok {
		if prev.Bound && prev.Address.Equal(addr) {
			l.Binding = prev.Binding
		}
		// The IPv6 arms ride along, the SLAAC prefix among them (a
		// session a Router Solicitation started holds one before any
		// lease, ADR 0105): the grant is the IPv4 arm's.
		l.NA, l.PD, l.SLAAC, l.DNS6 = prev.NA, prev.PD, prev.SLAAC, prev.DNS6
	}
	l.UpstreamServer, l.UpstreamExpiresAt, l.UpstreamRenewalAt = g.Server, g.ExpiresAt, g.RenewalAt
	if err := a.write(req.Key, l); err != nil {
		return pipeline.Binding{}, err
	}
	if replaced {
		a.space(prev.Pool).drop(prev.Address.String(), req.Key)
	}
	a.space("").set(addr.String(), req.Key)
	a.put(req.Key, l)
	return v.resolve(l), nil
}

// Lookup reports the binding held for a key, if any. It waits on no
// writer (the Allocator's ownership): the punt path's most frequent
// call.
func (a *Allocator) Lookup(key string) (pipeline.Binding, bool) {
	l, ok := a.get(key)
	if !ok {
		return pipeline.Binding{}, false
	}
	return a.refresh().resolve(l), true
}

// Offer selects per rfc2131 4.3.1: the current binding (a bound one
// unchanged, an offered one re-reserved until the new instant), else
// the key's previous address if free in the selected pool, else the
// hint if valid and free, else a new address from the pool's range.
// The offer holds the address until the instant given (4.3.1: the
// server SHOULD NOT reuse an offered address before the client
// responds; DH4-3) and is journaled before it is announced.
func (a *Allocator) Offer(req pipeline.AddressRequest, hint net.IP, until time.Time) (pipeline.Binding, error) {
	v := a.refresh()
	defer a.own(req.Key)()

	cur, held := a.get(req.Key)
	if held && cur.Address != nil {
		if cur.Bound {
			return v.resolve(cur), nil
		}
		next := *cur
		next.ExpiresAt, next.ReleaseAt = until, until
		if err := a.write(req.Key, &next); err != nil {
			return pipeline.Binding{}, err
		}
		a.put(req.Key, &next)
		return v.resolve(&next), nil
	}

	name := req.Pool
	if name == "" {
		name = v.profile4(req)
	}
	p := v.pools[name]
	if name != "" && p == nil {
		return pipeline.Binding{}, fmt.Errorf("ipv4 pool %s is not configured", name)
	}
	if req.Address != nil {
		// A static assignment (Brandon, 2026-10-18): the address is
		// the user's or RADIUS's whatever any pool holds; its mask and
		// DNS servers are its own when set, else the defaults of the
		// pool that applies, whose instance it is routed in; with no
		// pool and no mask nothing says its subnet, so it is refused.
		// A clash with an address another client holds is refused,
		// never shared.
		if p == nil && req.Netmask == nil {
			return pipeline.Binding{}, fmt.Errorf("static address %s has no netmask and subscriber profile %s has no ipv4-pool", req.Address, req.SubscriberProfile)
		}
		if !a.space(name).claim(req.Address.To4().String(), req.Key) {
			return pipeline.Binding{}, fmt.Errorf("static address %s is held by another client", req.Address)
		}
		return a.offer(v, req, cur, name, req.Address.To4(), until)
	}
	if p == nil {
		return pipeline.Binding{}, fmt.Errorf("subscriber profile %s has no ipv4-pool", req.SubscriberProfile)
	}
	sp := a.space(name)
	if prev, ok := a.previousOf(req.Key); ok && p.contains(prev) && sp.claim(prev.String(), req.Key) {
		return a.offer(v, req, cur, name, prev, until)
	}
	if hint != nil && hint.To4() != nil && p.contains(hint) && sp.claim(hint.To4().String(), req.Key) {
		return a.offer(v, req, cur, name, hint.To4(), until)
	}
	if addr, ok := sp.next4(p, req.Key); ok {
		return a.offer(v, req, cur, name, addr, until)
	}
	return pipeline.Binding{}, fmt.Errorf("pool %s exhausted", name)
}

// contains: inside the pool's allocatable range.
func (p *pool) contains(ip net.IP) bool {
	v := u32(ip)
	return v >= p.lo && v <= p.hi
}

// next4 claims the pool's next free address: the cursor to the end of
// the range, then from its start for the holes released or freed since
// (the cursor alone would leak every released address forever). The
// cursor moves in both, so it is circular, next fit: once it had run
// off the end, the sweep from the start without it rescanned every
// address the wave had taken for each new one, and a pool's second
// pass cost a wave of n subscribers n squared lookups (tests/55's
// IPoE and PPPoE subscribers together, after the ramps, at a fifth of
// the setup rate, ipam's prefix search 55 percent of the CP's CPU). A
// just-released address is also the last to be handed out again.
func (sp *space) next4(p *pool, key string) (net.IP, bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	cur := sp.cursor
	if cur == 0 {
		cur = p.lo
	}
	for ; cur <= p.hi && cur >= p.lo; cur++ {
		sp.cursor = cur + 1
		if ip := ip4(cur); sp.claimLocked(ip.String(), key) {
			return ip, true
		}
	}
	for cur := p.lo; cur <= p.hi && cur >= p.lo; cur++ {
		sp.cursor = cur + 1
		if ip := ip4(cur); sp.claimLocked(ip.String(), key) {
			return ip, true
		}
	}
	return nil, false
}

// offer journals the IPv4 arm on the address the key has claimed in
// the pool's space; a refused record drops the claim (the address
// stays free) and nothing moves. Caller owns the key; cur is its lease
// before, nil for none.
func (a *Allocator) offer(v *poolsView, req pipeline.AddressRequest, cur *lease, pool string, addr net.IP, until time.Time) (pipeline.Binding, error) {
	l := &lease{
		Binding:  pipeline.Binding{Address: addr, Pool: pool, ExpiresAt: until, ReleaseAt: until},
		circuit:  req.Circuit,
		identity: req.ClientIdentity,
		netmask:  req.Netmask,
		dns:      req.DNS,
	}
	// A static address no pool applies to is routed where the provider
	// said (ADR 0151, osvbng #1076); a pool's lease takes the pool's
	// instance, which the Accept's was already held to.
	if v.pools[pool] == nil {
		l.instance = req.NetworkInstance
	}
	// A key that already holds IPv6 arms (the other family came first)
	// keeps them: the IPv4 arm joins the same lease.
	if cur != nil {
		l.NA, l.PD, l.SLAAC, l.DNS6 = cur.NA, cur.PD, cur.SLAAC, cur.DNS6
	}
	if err := a.write(req.Key, l); err != nil {
		a.space(pool).drop(addr.String(), req.Key)
		return pipeline.Binding{}, err
	}
	a.put(req.Key, l)
	return v.resolve(l), nil
}

// Bind acknowledges the key's address with its lease instants: the
// offered binding becomes bound, a bound one is extended (4.3.2
// RENEWING, REBINDING, INIT-REBOOT). The record is written before the
// ACK that announces it (RS-2, DH4-27).
func (a *Allocator) Bind(key string, expires, release, renewal, rebinding time.Time) (pipeline.Binding, error) {
	v := a.refresh()
	defer a.own(key)()
	l, ok := a.get(key)
	if !ok {
		return pipeline.Binding{}, fmt.Errorf("no binding for %s", key)
	}
	next := *l
	next.Bound = true
	next.ExpiresAt, next.ReleaseAt, next.RenewalAt, next.RebindingAt = expires, release, renewal, rebinding
	if err := a.write(key, &next); err != nil {
		return pipeline.Binding{}, err
	}
	a.put(key, &next)
	return v.resolve(&next), nil
}

// Release frees the key's address and keeps it as the key's previous
// address, the record 4.3.4 says the server SHOULD retain for reuse.
func (a *Allocator) Release(key string) {
	defer a.own(key)()
	l, ok := a.get(key)
	if !ok {
		return
	}
	a.unindex(key, l)
	if l.Address != nil {
		a.setPrevious(key, l.Address)
	}
	a.put(key, nil)
	a.erase(key)
}

// Decline withholds an address a client reported in use elsewhere
// until the instant given (4.3.3: the server MUST mark it not
// available) in every pool whose prefix holds it; the key's IPv4 arm
// goes without becoming its previous address, since the client found
// it unusable, and its IPv6 arms stay.
func (a *Allocator) Decline(key string, ip net.IP, until time.Time) {
	addr := ip.To4().String()
	for _, p := range a.refresh().pools {
		if p.prefix.Contains(ip) {
			a.space(p.name).withhold(addr, until)
		}
	}
	defer a.own(key)()
	if l, ok := a.get(key); ok && l.Address != nil && l.Address.Equal(ip) {
		a.releaseArm(key, pipeline.ArmIPv4)
		a.setPrevious(key, nil)
	}
}

// Expire frees every arm whose release instant has passed (an offer
// the client never selected, a lease past its expiry plus grace, an
// IPv6 arm past its valid lifetime), one report per arm with what the
// key still holds, and lifts the holds whose time is up. The keys due
// are found shard by shard and each is judged again under its owner,
// since a writer may have renewed it between.
func (a *Allocator) Expire(now time.Time) []pipeline.Expired {
	v := a.refresh()
	var out []pipeline.Expired
	var due []string
	for i := range a.keys {
		s := &a.keys[i]
		s.mu.Lock()
		for key, l := range s.byKey {
			if len(dueArms(l, now)) > 0 {
				due = append(due, key)
			}
		}
		s.mu.Unlock()
	}
	for _, key := range due {
		release := a.own(key)
		if l, ok := a.get(key); ok {
			for _, d := range dueArms(l, now) {
				a.releaseArm(key, d.arm)
				var remaining pipeline.Binding
				if rest, ok := a.get(key); ok {
					remaining = v.resolve(rest)
				}
				out = append(out, pipeline.Expired{Key: key, Arm: d.arm, WasBound: d.bound, Remaining: remaining})
			}
		}
		release()
	}
	a.spaces.Range(func(_, s any) bool {
		sp := s.(*space)
		sp.mu.Lock()
		for k, until := range sp.withheld {
			if !now.Before(until) {
				delete(sp.withheld, k)
			}
		}
		sp.mu.Unlock()
		return true
	})
	return out
}

type dueArm struct {
	arm   pipeline.Arm
	bound bool
}

// dueArms is every arm of the lease whose release instant has passed.
func dueArms(l *lease, now time.Time) []dueArm {
	var out []dueArm
	due := func(t time.Time) bool { return !t.IsZero() && !now.Before(t) }
	if l.Address != nil && due(l.ReleaseAt) {
		out = append(out, dueArm{pipeline.ArmIPv4, l.Bound})
	}
	if l.NA != nil && due(l.NA.ReleaseAt) {
		out = append(out, dueArm{pipeline.ArmNA, l.NA.Bound})
	}
	if l.PD != nil && due(l.PD.ReleaseAt) {
		out = append(out, dueArm{pipeline.ArmPD, l.PD.Bound})
	}
	// A bound SLAAC arm has zero instants and never expires here; a
	// reserved one is an IPv6CP that never opened.
	if l.SLAAC != nil && due(l.SLAAC.ReleaseAt) {
		out = append(out, dueArm{pipeline.ArmSLAAC, l.SLAAC.Bound})
	}
	return out
}

// write journals the lease under its key; the caller applies the
// change in memory only once the record is in the journal.
func (a *Allocator) write(key string, l *lease) error {
	rec := &journalv1.Lease{
		Pool:           l.Pool,
		ClientIdentity: l.identity,
		Circuit:        l.circuit,
		Status:         journalv1.LeaseStatus_LEASE_STATUS_OFFERED,
		ExpiresAt:      ts(l.ExpiresAt),
		RenewalAt:      ts(l.RenewalAt),
		RebindingAt:    ts(l.RebindingAt),
		ReleaseAt:      ts(l.ReleaseAt),
		IaNa:           lease6Record(l.NA),
		IaPd:           lease6Record(l.PD),
		Slaac:          lease6Record(l.SLAAC),
	}
	if l.Address != nil {
		rec.Address = l.Address.String()
	}
	for _, d := range l.DNS6 {
		rec.Dns6Servers = append(rec.Dns6Servers, d.String())
	}
	if l.netmask != nil {
		rec.Netmask = net.IP(l.netmask).String()
	}
	for _, d := range l.dns {
		rec.DnsServers = append(rec.DnsServers, d.String())
	}
	if l.Bound {
		rec.Status = journalv1.LeaseStatus_LEASE_STATUS_BOUND
		rec.SessionId = pipeline.SessionID(key)
	}
	if l.UpstreamServer != nil {
		rec.UpstreamServer = l.UpstreamServer.String()
		rec.UpstreamExpiresAt = ts(l.UpstreamExpiresAt)
		rec.UpstreamRenewalAt = ts(l.UpstreamRenewalAt)
	}
	rec.NetworkInstance = l.instance
	_, err := a.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: key, Body: &journalv1.Record_Lease{Lease: rec}})
	if err != nil {
		return fmt.Errorf("lease record: %w", err)
	}
	return nil
}

// lease6Record is one IPv6 arm as the record holds it; nil for none.
func lease6Record(arm *pipeline.Lease6) *journalv1.Lease6 {
	if arm == nil {
		return nil
	}
	r := &journalv1.Lease6{
		Pool: arm.Pool, Iaid: arm.IAID, Duid: arm.DUID, Retired: arm.Retired,
		Status:         journalv1.LeaseStatus_LEASE_STATUS_OFFERED,
		PreferredUntil: ts(arm.PreferredUntil), ExpiresAt: ts(arm.ExpiresAt), ReleaseAt: ts(arm.ReleaseAt),
		RenewalAt: ts(arm.RenewalAt), RebindingAt: ts(arm.RebindingAt),
		UpstreamDuid: arm.UpstreamDUID, UpstreamExpiresAt: ts(arm.UpstreamExpiresAt), UpstreamRenewalAt: ts(arm.UpstreamRenewalAt),
		UpstreamPreferredUntil: ts(arm.UpstreamPreferredUntil),
	}
	if arm.Address != nil {
		r.Address = arm.Address.String()
	} else if arm.Prefix != nil {
		r.Address = arm.Prefix.String()
	}
	if arm.Bound {
		r.Status = journalv1.LeaseStatus_LEASE_STATUS_BOUND
	}
	return r
}

// lease6From reads one IPv6 arm back; nil for none, an error for a
// record that names no address or prefix.
func lease6From(r *journalv1.Lease6, prefix bool) (*pipeline.Lease6, error) {
	if r == nil {
		return nil, nil
	}
	arm := &pipeline.Lease6{
		Pool: r.GetPool(), IAID: r.GetIaid(), DUID: r.GetDuid(), Retired: r.GetRetired(),
		Bound:          r.GetStatus() == journalv1.LeaseStatus_LEASE_STATUS_BOUND,
		PreferredUntil: at(r.GetPreferredUntil()), ExpiresAt: at(r.GetExpiresAt()), ReleaseAt: at(r.GetReleaseAt()),
		RenewalAt: at(r.GetRenewalAt()), RebindingAt: at(r.GetRebindingAt()),
		UpstreamDUID: r.GetUpstreamDuid(), UpstreamExpiresAt: at(r.GetUpstreamExpiresAt()), UpstreamRenewalAt: at(r.GetUpstreamRenewalAt()),
		UpstreamPreferredUntil: at(r.GetUpstreamPreferredUntil()),
	}
	if prefix {
		_, pfx, err := net.ParseCIDR(r.GetAddress())
		if err != nil {
			return nil, fmt.Errorf("bad delegated prefix %q", r.GetAddress())
		}
		arm.Prefix = pfx
	} else {
		ip := net.ParseIP(r.GetAddress())
		if ip == nil || ip.To4() != nil {
			return nil, fmt.Errorf("bad ipv6 address %q", r.GetAddress())
		}
		arm.Address = ip.To16()
	}
	return arm, nil
}

// erase journals the withdrawal of a key's lease. A deletion the
// journal refuses is logged: the address is free in memory and the
// stale record is replaced by the key's next lease or outlived by its
// own instants on replay.
func (a *Allocator) erase(key string) {
	if _, err := a.j.Delete(journalv1.Kind_KIND_LEASE, key); err != nil {
		a.log.Error("lease deletion record failed", "key", key, "err", err)
	}
}

// Restore replays the lease kind on start (RS-3): every live record
// becomes a binding with its instants, so an offer times out, a lease
// expires and its session ends on the same clock a restart interrupted
// (DH4-17), and a renewal after the restart is answered from the same
// record (DH4-27). Nothing is read from a UP or from the session
// entities. Returns the number of leases restored.
// It runs before the first punt, so it owns no key.
func (a *Allocator) Restore() (int, error) {
	n := 0
	err := a.j.Replay(journalv1.Kind_KIND_LEASE, func(rec *journalv1.Record) error {
		key := rec.GetKey()
		if l, ok := a.get(key); ok {
			a.unindex(key, l)
			a.put(key, nil)
			n--
		}
		if rec.GetDeleted() {
			return nil
		}
		r := rec.GetLease()
		na, err := lease6From(r.GetIaNa(), false)
		if err != nil {
			return fmt.Errorf("lease record %s: %w", key, err)
		}
		pd, err := lease6From(r.GetIaPd(), true)
		if err != nil {
			return fmt.Errorf("lease record %s: %w", key, err)
		}
		slaac, err := lease6From(r.GetSlaac(), true)
		if err != nil {
			return fmt.Errorf("lease record %s: %w", key, err)
		}
		var ip net.IP
		if r.GetAddress() != "" || (na == nil && pd == nil && slaac == nil) {
			ip = net.ParseIP(r.GetAddress()).To4()
			if ip == nil {
				return fmt.Errorf("lease record %s: bad address %q", key, r.GetAddress())
			}
		}
		l := &lease{
			Binding: pipeline.Binding{
				Address:     ip,
				Pool:        r.GetPool(),
				Bound:       ip != nil && r.GetStatus() == journalv1.LeaseStatus_LEASE_STATUS_BOUND,
				ExpiresAt:   at(r.GetExpiresAt()),
				ReleaseAt:   at(r.GetReleaseAt()),
				RenewalAt:   at(r.GetRenewalAt()),
				RebindingAt: at(r.GetRebindingAt()),
				NA:          na,
				PD:          pd,
				SLAAC:       slaac,
			},
			circuit:  r.GetCircuit(),
			identity: r.GetClientIdentity(),
			instance: r.GetNetworkInstance(),
		}
		for _, d := range r.GetDns6Servers() {
			l.DNS6 = append(l.DNS6, net.ParseIP(d))
		}
		if r.GetUpstreamServer() != "" {
			l.UpstreamServer = net.ParseIP(r.GetUpstreamServer()).To4()
			l.UpstreamExpiresAt = at(r.GetUpstreamExpiresAt())
			l.UpstreamRenewalAt = at(r.GetUpstreamRenewalAt())
		}
		if r.GetNetmask() != "" {
			l.netmask = net.IPMask(net.ParseIP(r.GetNetmask()).To4())
		}
		for _, d := range r.GetDnsServers() {
			l.dns = append(l.dns, net.ParseIP(d).To4())
		}
		a.index(key, l)
		a.put(key, l)
		n++
		return nil
	})
	if err != nil {
		return 0, err
	}
	a.log.Info("leases restored", "count", n)
	return n, nil
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func at(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

func u32(ip net.IP) uint32 { return binary.BigEndian.Uint32(ip.To4()) }

func ip4(v uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}
