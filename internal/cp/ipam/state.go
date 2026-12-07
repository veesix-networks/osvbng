// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// StateProvider fills the ipv4-lease and ipv6-lease blocks of the
// subscribers tree (osvbng-ipam's augment; OS-29, rfc8987 4.4: the
// delegated prefixes with the client identifier and the remaining
// lifetimes; design/operational-state.md "The subscribers tree") from
// the bindings this allocator holds, one per subscriber key the core's
// records name. The core's provider renders the entry; this one adds
// what the lease records say.
func (a *Allocator) StateProvider(core pipeline.Records) config.StateProvider {
	return leaseProvider{a: a, core: core}
}

type leaseProvider struct {
	a    *Allocator
	core pipeline.Records
}

func (leaseProvider) Prefix() config.Path { return pipeline.SubscribersPath }

func (lp leaseProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	return pipeline.Blocks(lp.core, prefix, v, func(r pipeline.Record) map[string]any {
		// Lookup takes the allocator's lock under the core's; the
		// allocator never calls into the core, so the order is fixed.
		b, ok := lp.a.Lookup(r.Key)
		if !ok {
			return nil
		}
		blocks := map[string]any{}
		if b.Address != nil {
			blocks["ipv4-lease"] = leaseState(b)
		}
		v6 := map[string]any{}
		if b.NA != nil {
			v6["ia-na"] = armState(b.NA, b.NA.Address.String())
		}
		if b.PD != nil {
			v6["ia-pd"] = armState(b.PD, b.PD.Prefix.String())
		}
		if len(v6) > 0 {
			blocks["ipv6-lease"] = v6
		}
		return blocks
	})
}

// leaseState is the ipv4-lease-state grouping from the binding: the
// instants are absolute (ADR 0031) and absent when the record holds
// none (a PPP lease held for the session's life).
func leaseState(b pipeline.Binding) map[string]any {
	obj := map[string]any{"address": b.Address.String(), "status": status(b.Bound, false)}
	if b.Pool != "" {
		obj["pool"] = b.Pool
	}
	stamp(obj, "expires-at", b.ExpiresAt)
	stamp(obj, "renewal-at", b.RenewalAt)
	stamp(obj, "rebinding-at", b.RebindingAt)
	return obj
}

// armState is the ipv6-lease-arm-state grouping for one arm; the DUID
// is hex, opaque as rfc9915 21.2 has it.
func armState(l *pipeline.Lease6, address string) map[string]any {
	obj := map[string]any{"address": address, "status": status(l.Bound, l.Retired), "iaid": l.IAID}
	if l.Pool != "" {
		obj["pool"] = l.Pool
	}
	if len(l.DUID) > 0 {
		obj["duid"] = hex.EncodeToString(l.DUID)
	}
	stamp(obj, "preferred-until", l.PreferredUntil)
	stamp(obj, "expires-at", l.ExpiresAt)
	stamp(obj, "renewal-at", l.RenewalAt)
	stamp(obj, "rebinding-at", l.RebindingAt)
	return obj
}

// status is the arm's place in the exchange as the schema names it:
// RETIRED outranks the rest (the server ended it, the client still
// holds it), BOUND is a committed arm, anything else is OFFERED.
func status(bound, retired bool) string {
	switch {
	case retired:
		return "RETIRED"
	case bound:
		return "BOUND"
	}
	return "OFFERED"
}

func stamp(obj map[string]any, name string, t time.Time) {
	if !t.IsZero() {
		obj[name] = uint64(t.UnixNano())
	}
}

// The pools' occupancy (ADR 0044 point 7, OS-38; design/operational-
// state.md "The pools"): allocated is every address or prefix a lease
// holds in the pool, offered or bound, a RETIRED arm included; free is
// the range or prefix size less the allocated and the addresses a
// DECLINE withholds (rfc2131 4.3.3), never below zero, an IPv6 size
// capped at the leaf's uint32. One provider per pool kind, each at its
// list's wrapper so a read of the subscribers reaches none of them.

var poolKinds = []struct {
	wrapper, list string
}{{"ipv4-pools", "ipv4-pool"}, {"ipv6-pools", "ipv6-pool"}, {"pd-pools", "pd-pool"}}

// PoolProviders serves ipv4-pool, ipv6-pool and pd-pool state.
func (a *Allocator) PoolProviders() []config.StateProvider {
	var out []config.StateProvider
	for _, k := range poolKinds {
		out = append(out, poolProvider{a: a, wrapper: k.wrapper, list: k.list})
	}
	return out
}

type poolProvider struct {
	a             *Allocator
	wrapper, list string
}

func (p poolProvider) Prefix() config.Path {
	return config.Path{{Name: "subscriber-management"}, {Name: p.wrapper}}
}

func (p poolProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	occupancy := p.a.occupancy()
	var errs []error
	for _, entry := range v.Entries(append(p.Prefix(), config.Elem{Name: p.list})) {
		o, ok := occupancy[p.list+"/"+entry[len(entry)-1].Keys["name"]]
		if !ok {
			continue // not in the allocator's view yet: nothing is in use
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}),
			map[string]any{"allocated": o.allocated, "free": o.free}))
	}
	return errors.Join(errs...)
}

type poolOccupancy struct{ allocated, free uint32 }

// occupancy counts every pool's leases and withheld addresses, one
// space at a time; a claim whose record is in flight counts as
// allocated.
func (a *Allocator) occupancy() map[string]poolOccupancy {
	v := a.refresh()
	allocated, withheld := map[string]uint64{}, map[string]uint64{}
	a.spaces.Range(func(name, s any) bool {
		sp := s.(*space)
		sp.mu.Lock()
		allocated[name.(string)] = uint64(len(sp.inUse))
		withheld[name.(string)] = uint64(len(sp.withheld))
		sp.mu.Unlock()
		return true
	})
	out := make(map[string]poolOccupancy, len(v.pools)+len(v.pools6)+len(v.pdPools))
	for name, p := range v.pools {
		out["ipv4-pool/"+name] = occupancyOf(uint64(p.hi-p.lo)+1, allocated[name], withheld[name])
	}
	for name, p := range v.pools6 {
		ones, _ := p.prefix.Mask.Size()
		out["ipv6-pool/"+name] = occupancyOf(prefixSize(128-ones), allocated[key6+name], withheld[key6+name])
	}
	for name, p := range v.pdPools {
		ones, _ := p.prefix.Mask.Size()
		out["pd-pool/"+name] = occupancyOf(prefixSize(p.delegatedLen-ones), allocated[keyPD+name], 0)
	}
	return out
}

// prefixSize is 2^bits capped at the leaf's uint32.
func prefixSize(bits int) uint64 {
	if bits >= 32 {
		return math.MaxUint32
	}
	return uint64(1) << uint(bits)
}

func occupancyOf(size, allocated, withheld uint64) poolOccupancy {
	free := uint64(0)
	if size > allocated+withheld {
		free = size - allocated - withheld
	}
	return poolOccupancy{allocated: uint32(min(allocated, math.MaxUint32)), free: uint32(min(free, math.MaxUint32))}
}
