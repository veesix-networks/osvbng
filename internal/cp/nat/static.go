// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// nat/static-mappings (ADR 0062 points 8, 10 and 13; design/cgnat.md,
// the fourth section's "The static mappings"): the standalone path's
// mappings, allocated by the same allocator under the key
// `static:<instance>/<inside>` and projected as the same NatMapping
// entity to every user plane of the inside instance, so a standalone
// CGNAT user plane (no session plugin) translates what the tree names.
// Placed by instance, not by interface (reading 1): an interface is one
// member's, a mapping is the group's.

// staticTree is the running tree's nat/static-mappings as JSON decodes
// it.
type staticTree struct {
	StaticMapping []staticEntry `json:"static-mapping"`
}

type staticEntry struct {
	Config struct {
		NetworkInstance string  `json:"network-instance"`
		InsideAddress   string  `json:"inside-address"`
		Pool            string  `json:"pool"`
		Description     string  `json:"description"`
		OutsideAddress  string  `json:"outside-address"`
		PortStart       *uint32 `json:"port-start"`
	} `json:"config"`
	// prefix is the static-prefix this entry was made from, empty for
	// an entry of the tree's own (static-prefixes below).
	prefix string
}

// nat/static-prefixes (ADR 0062 point 13 as amended 2026-12-15, osvbng
// #681): an inside prefix whose every host address is a static mapping
// of its pool. A routed network behind a standalone user plane has no
// session to name its hosts, and one entry an address does not scale
// past a handful. The prefix is expanded here, where the tree is
// read, so the verifier and the reconciler see its addresses as the
// mappings they are and nothing after this knows the difference: the
// same key, the same allocation, the same entity. An address that has
// its own static-mapping keeps it, pin and pool, and the prefix adds
// nothing for it.
type staticPrefixTree struct {
	StaticPrefix []staticPrefixEntry `json:"static-prefix"`
}

type staticPrefixEntry struct {
	Config struct {
		NetworkInstance string `json:"network-instance"`
		Prefix          string `json:"prefix"`
		Pool            string `json:"pool"`
	} `json:"config"`
}

// minStaticPrefixLen bounds what one prefix expands to: a /16 is
// 65,534 mappings, each an entity on every user plane of the instance
// and a block of the pool. A shorter one is refused by the verifier
// and expands to nothing.
const minStaticPrefixLen = 16

var staticPrefixesPath = config.MustParsePath("/nat/static-prefixes")

func decodeStaticPrefixes(t *config.Tree) ([]staticPrefixEntry, error) {
	var cfg staticPrefixTree
	if err := t.Decode(staticPrefixesPath, &cfg); err != nil && !errors.Is(err, config.ErrNoNode) && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: as decodeStatics
		return nil, err
	}
	return cfg.StaticPrefix, nil
}

// staticPrefixHosts is the addresses a static prefix translates: every
// host address, which for a /31 and a /32 is every address (rfc3021)
// and otherwise leaves out the network's own and its broadcast.
func staticPrefixHosts(pfx netip.Prefix) []netip.Addr {
	pfx = pfx.Masked()
	if pfx.Bits() < minStaticPrefixLen {
		return nil
	}
	var out []netip.Addr
	for a := pfx.Addr(); pfx.Contains(a); a = a.Next() {
		out = append(out, a)
	}
	if pfx.Bits() < 31 {
		out = out[1 : len(out)-1]
	}
	return out
}

func decodeStatics(t *config.Tree) (staticTree, error) {
	var cfg staticTree
	if err := t.Decode(staticsPath, &cfg); err != nil && !errors.Is(err, config.ErrNoNode) && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the only decode failures on this path are the two handled here
		return cfg, err
	}
	prefixes, err := decodeStaticPrefixes(t)
	if err != nil { // covskip: decode only fails in the marked way
		return cfg, err
	}
	own := map[string]bool{}
	for _, e := range cfg.StaticMapping {
		own[e.Config.NetworkInstance+"/"+e.Config.InsideAddress] = true
	}
	for _, p := range prefixes {
		pfx, err := netip.ParsePrefix(p.Config.Prefix)
		if err != nil { // covskip: vt:ipv4-prefix admits only what ParsePrefix parses
			continue
		}
		for _, a := range staticPrefixHosts(pfx) {
			if own[p.Config.NetworkInstance+"/"+a.String()] {
				continue
			}
			own[p.Config.NetworkInstance+"/"+a.String()] = true
			var e staticEntry
			e.Config.NetworkInstance, e.Config.InsideAddress, e.Config.Pool = p.Config.NetworkInstance, a.String(), p.Config.Pool
			e.prefix = pfx.String()
			cfg.StaticMapping = append(cfg.StaticMapping, e)
		}
	}
	slices.SortFunc(cfg.StaticMapping, func(a, b staticEntry) int {
		if c := strings.Compare(a.Config.NetworkInstance, b.Config.NetworkInstance); c != 0 {
			return c
		}
		return strings.Compare(a.Config.InsideAddress, b.Config.InsideAddress)
	})
	return cfg, nil
}

// Static is the static-mapping reconciler's state: the allocator and
// the placer it is bound to after main builds them (the verifier and
// the reconciler are registered before the allocator exists), and the
// UPs each mapping was last placed on, for state.
type Static struct {
	mu     sync.Mutex
	alloc  *Allocator
	placer Placer
	placed map[string][]string
}

func NewStatic() *Static { return &Static{placed: map[string][]string{}} }

// Bind hands the reconciler and the verifier the allocator and the
// placer; before it the reconciler places nothing and the verifier
// checks the tree alone.
func (s *Static) Bind(a *Allocator, p Placer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alloc, s.placer = a, p
}

func (s *Static) bound() (*Allocator, Placer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alloc, s.placer
}

// verifyStatics (osvbng:validate "nat-static-mapping") refuses at commit
// (design/cgnat.md, the fourth section's "What the verifier refuses at
// commit"): an instance no network-instances entry holds, an inside
// address outside every inside prefix of the pool in that instance
// (its packets would never enter the pool's cgnat-in2out), a pin on a
// deterministic pool (the range is computed), port-start without
// outside-address, a pinned address that is not a usable one of the
// pool, a pinned port that is not a block boundary of the range, two
// static mappings on one pinned block, and an address a live session
// holds (the allocator's holder, when bound).
func (s *Static) verify(t *config.Tree) error {
	cfg, err := decodeStatics(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	// A prefix too large to map expands to nothing (staticPrefixHosts),
	// so it is refused here by itself, before the mappings are read.
	prefixes, err := decodeStaticPrefixes(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	for _, p := range prefixes {
		if pfx, err := netip.ParsePrefix(p.Config.Prefix); err == nil && pfx.Bits() < minStaticPrefixLen {
			return fmt.Errorf("static-prefix %s/%s: a /%d is more addresses than one prefix maps, no shorter than a /%d", p.Config.NetworkInstance, p.Config.Prefix, pfx.Bits(), minStaticPrefixLen)
		}
	}
	if len(cfg.StaticMapping) == 0 {
		return nil
	}
	pools, err := Pools(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	var instances instancesConfig
	if err := t.Decode(instancesPath, &instances); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	known := map[string]bool{}
	for _, ni := range instances.NetworkInstance {
		known[ni.Config.Name] = true
	}
	alloc, _ := s.bound()
	type pinKey struct {
		addr  string
		start uint32
	}
	pins := map[pinKey]string{}
	// Every static mapping holds a block from the commit on, a
	// prefix's addresses included, so a pool with fewer blocks than
	// the mappings drawn from it is refused here with the arithmetic,
	// not left to fail one address at a time in the reconciler. A
	// deterministic pool's ranges are computed from its inside
	// prefixes and its own verifier sizes them.
	drawn := map[string]int{}
	for _, e := range cfg.StaticMapping {
		c := e.Config
		name := fmt.Sprintf("static-mapping %s/%s", c.NetworkInstance, c.InsideAddress)
		if e.prefix != "" {
			name = fmt.Sprintf("static-prefix %s/%s: address %s", c.NetworkInstance, e.prefix, c.InsideAddress)
		}
		drawn[c.Pool]++
		if !known[c.NetworkInstance] {
			return fmt.Errorf("%s: network-instance %q does not exist", name, c.NetworkInstance)
		}
		p, ok := pools[c.Pool]
		if !ok { // covskip: the leafref refuses an unknown pool before the verifier runs
			return fmt.Errorf("%s: pool %q is not configured", name, c.Pool)
		}
		inst := c.NetworkInstance
		if inst == defaultInstance {
			inst = ""
		}
		inside, err := netip.ParseAddr(c.InsideAddress)
		if err != nil { // covskip: vt:ipv4-address admits only what ParseAddr parses
			return fmt.Errorf("%s: %w", name, err)
		}
		covered := false
		for _, ip := range p.Entity.GetInsidePrefixesV2() {
			if pfx, err := netip.ParsePrefix(ip.GetPrefix()); err == nil && ip.GetNetworkInstance() == inst && pfx.Contains(inside) {
				covered = true
			}
		}
		if !covered {
			return fmt.Errorf("%s: %s is in none of pool %s's inside prefixes in that instance, so its packets would never be translated", name, inside, c.Pool)
		}
		// A static mapping has no circuit, so the user plane translates
		// on every routed interface of its instance. When that is also
		// the pool's outside instance the outside interface is one of
		// them: a reply arriving there is taken for an inside packet
		// with no mapping and dropped, so the mapping translates
		// outward and nothing ever comes back. Found on a standalone
		// box whose inside link and uplink shared the default instance.
		if p.Entity.GetOutsideNetworkInstance() == inst {
			return fmt.Errorf("%s: %q is also pool %s's outside-network-instance: a static mapping translates on every interface of its instance, so replies arriving on the outside would be dropped as inside packets with no mapping; put the inside interface in a network instance of its own", name, c.NetworkInstance, c.Pool)
		}
		if c.PortStart != nil && c.OutsideAddress == "" {
			return fmt.Errorf("%s: port-start is set without outside-address", name)
		}
		if c.OutsideAddress != "" {
			if p.Det != nil {
				return fmt.Errorf("%s: a pinned block on deterministic pool %s, whose range is computed from the inside address (rfc7422 2)", name, c.Pool)
			}
			pin, err := netip.ParseAddr(c.OutsideAddress)
			if err != nil { // covskip: as the inside address
				return fmt.Errorf("%s: %w", name, err)
			}
			if !slices.Contains(p.Addresses, pin) {
				return fmt.Errorf("%s: outside-address %s is not a usable address of pool %s", name, pin, c.Pool)
			}
			if c.PortStart != nil {
				start := int(*c.PortStart)
				off := start - p.PortRangeStart
				if off < 0 || off%p.BlockSize != 0 || off/p.BlockSize >= p.BlocksPerAddress {
					return fmt.Errorf("%s: port-start %d is not a block boundary of pool %s's range %d-%d in blocks of %d", name, start, c.Pool, p.PortRangeStart, p.Entity.GetPortRangeEnd(), p.BlockSize)
				}
				k := pinKey{pin.String(), *c.PortStart}
				if other, dup := pins[k]; dup {
					return fmt.Errorf("%s: block %s:%d is also pinned by %s", name, pin, start, other)
				}
				pins[k] = name
			}
		}
		if alloc != nil {
			if holder, held := alloc.Holder(inst, c.InsideAddress); held && !strings.HasPrefix(holder, staticPrefix) {
				return fmt.Errorf("%s: %s is held by live session %s", name, inside, holder)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(drawn)) {
		p := pools[name]
		if blocks := len(p.Addresses) * p.BlocksPerAddress; p.Det == nil && drawn[name] > blocks {
			return fmt.Errorf("pool %s: %d static mappings, its static-prefixes' addresses among them, and the pool has %d blocks (%d outside addresses of %d blocks each): every static mapping holds one", name, drawn[name], blocks, len(p.Addresses), p.BlocksPerAddress)
		}
	}
	return nil
}

// staticReconciler allocates every static mapping of the committed tree,
// releases the ones it dropped, and projects each as a NatMapping to
// the user planes of its inside instance, the pool reconciler's
// placement rule and diff shape. Priority 2: after the pools (the pool
// must be programmed before its mapping) and the collectors.
type staticReconciler struct{ s *Static }

func (r *staticReconciler) Name() string  { return "nat-static-mappings" }
func (r *staticReconciler) Priority() int { return 2 }

func (r *staticReconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	alloc, placer := r.s.bound()
	if alloc == nil {
		return 0, nil
	}
	cfg, err := decodeStatics(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	pools, err := Pools(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	defaultInstance, err := netinst.DefaultInstance(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	instancesByUP, err := instanceUPs(committed)
	if err != nil { // covskip: the path is a compiled-in module's
		return 0, err
	}
	ups, err := userplanes.Names(committed)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return 0, err
	}
	slices.Sort(ups)
	var errs []error
	wanted := map[string]bool{}
	byUP := map[string][]*upv1.Entity{}
	placedOn := map[string][]string{}
	for _, e := range cfg.StaticMapping {
		c := e.Config
		inst := c.NetworkInstance
		if inst == defaultInstance {
			inst = ""
		}
		key := StaticKey(inst, c.InsideAddress)
		wanted[key] = true
		var pin netip.Addr
		start := 0
		if c.OutsideAddress != "" {
			pin, _ = netip.ParseAddr(c.OutsideAddress)
			if c.PortStart != nil {
				start = int(*c.PortStart)
			} else if p, ok := pools[c.Pool]; ok {
				start = p.PortRangeStart
			}
		}
		m, err := alloc.AllocateStatic(c.Pool, inst, c.InsideAddress, pin, start)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			continue
		}
		entity := &upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: m}}
		for _, up := range ups {
			if inst == "" || instancesByUP[inst][up] {
				byUP[up] = append(byUP[up], entity)
				placedOn[key] = append(placedOn[key], up)
			}
		}
	}
	// The mappings the tree dropped: released here (the entity leaves
	// in the diff below) and forgotten by state.
	for _, key := range alloc.staticKeys() {
		if !wanted[key] {
			alloc.Release(key)
		}
	}
	applied := 0
	for _, up := range ups {
		desired := byUP[up]
		if len(desired) > 0 {
			if caps, known := placer.Capabilities(up); known && !slices.Contains(caps.GetNatModes(), upv1.NatMode_NAT_MODE_CP_CENTRIC) {
				errs = append(errs, fmt.Errorf("user-plane %s does not advertise nat_mode CP_CENTRIC; its static mappings are not placed", up))
				continue
			}
		}
		n, err := placeStatics(placer, up, desired)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	r.s.mu.Lock()
	r.s.placed = placedOn
	r.s.mu.Unlock()
	return applied, errors.Join(errs...)
}

// staticKeys is every static mapping the allocator holds.
func (a *Allocator) staticKeys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for key, m := range a.mappings {
		if m.static() {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// placeStatics converges one UP's static NatMapping entities: those
// with the static key prefix alone, since the pipeline's session
// mappings share the type on the same UP.
func placeStatics(placer Placer, up string, desired []*upv1.Entity) (int, error) {
	want := map[string]*upv1.Entity{}
	for _, e := range desired {
		_, id, _ := contract.EntityKey(e)
		want[id] = e
	}
	have := map[string]*upv1.Entity{}
	for _, e := range placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if typeName == mappingType && strings.HasPrefix(id, staticPrefix) {
			have[id] = e
		}
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var upserts []*upv1.Entity
	var dels []*upv1.Deletion
	for _, id := range ids {
		if cur, ok := have[id]; !ok || !proto.Equal(cur, want[id]) {
			upserts = append(upserts, want[id])
		}
	}
	for id := range have {
		if _, ok := want[id]; !ok {
			dels = append(dels, &upv1.Deletion{EntityType: mappingType, EntityId: id})
		}
	}
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %q: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}

const mappingType = "nat_mapping"

// StateProvider serves /nat/static-mappings/static-mapping/state: the
// mapping as allocated and the user planes it is placed on.
func (s *Static) StateProvider() config.StateProvider { return staticProvider{s: s} }

type staticProvider struct{ s *Static }

func (staticProvider) Prefix() config.Path { return staticsPath }

func (p staticProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	alloc, _ := p.s.bound()
	p.s.mu.Lock()
	placed := p.s.placed
	p.s.mu.Unlock()
	var errs []error
	for _, entry := range v.Entries(staticList) {
		keys := entry[len(entry)-1].Keys
		inst := keys["network-instance"]
		if alloc == nil {
			continue
		}
		// StaticKey spells the default instance by its shown name, as
		// the tree's key does; a mapping not yet allocated has no state.
		m, ok := alloc.Lookup(StaticKey(inst, keys["inside-address"]))
		if !ok {
			continue
		}
		var blocks []map[string]any
		for _, b := range m.GetBlocks() {
			blocks = append(blocks, map[string]any{
				"outside-address": b.GetOutsideIp(), "port-start": b.GetPortStart(),
				"state": map[string]any{"outside-address": b.GetOutsideIp(), "port-start": b.GetPortStart(), "port-end": b.GetPortEnd()},
			})
		}
		obj := map[string]any{"blocks": map[string]any{"block": blocks}}
		if ups := placed[m.GetId()]; len(ups) > 0 {
			obj["user-planes"] = ups
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), obj))
	}
	return errors.Join(errs...)
}
