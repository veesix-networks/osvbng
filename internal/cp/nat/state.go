// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"errors"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The pool's state (ADR 0044 point 7; design/cgnat.md "The tree"): the
// allocator's occupancy (rfc7659 3.3.6), whether the port key exists
// (never the key), and each UP's last report of the pool as its
// user-planes/user-plane[name]/state. The config leaves the state
// container re-exports are the config component's. One provider at
// the list's wrapper, ipam's poolProvider shape, so a read of the
// subscribers reaches none of it.

var (
	poolsPath = config.MustParsePath("/nat/pools")
	poolList  = config.MustParsePath("/nat/pools/pool")
)

// StateProvider serves /nat/pools/pool[name]/state; main adds it once
// the allocator exists, after the journal is open.
func (a *Allocator) StateProvider() config.StateProvider { return poolProvider{a: a} }

type poolProvider struct{ a *Allocator }

func (poolProvider) Prefix() config.Path { return poolsPath }

func (p poolProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	occupancy := p.a.Occupancy()
	reports := p.a.reports()
	var errs []error
	shapes := p.a.detShapes()
	for _, entry := range v.Entries(poolList) {
		name := entry[len(entry)-1].Keys["name"]
		obj := map[string]any{"port-key-set": p.a.keys.Set(name)}
		if o, ok := occupancy[name]; ok {
			obj["addresses"] = o.Addresses
			obj["blocks-total"] = o.BlocksTotal
			obj["blocks-allocated"] = o.BlocksAllocated
			obj["subscribers"] = o.Subscribers
			obj["usage-percent"] = int(o.UsagePercent)
			obj["utilisation-alarm-raised"] = o.AlarmRaised
		}
		if rs := reports[name]; len(rs) > 0 {
			var ups []any
			for _, r := range rs {
				ups = append(ups, map[string]any{"name": r.up, "state": upState(r.up, r.st)})
			}
			obj["user-planes"] = map[string]any{"user-plane": ups}
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), obj))
		// The derived deterministic variables (rfc7422 2; design/cgnat.md,
		// the third section's tree), so an operator computes a block by
		// hand and checks the reverse action against it.
		if s, ok := shapes[name]; ok {
			det := map[string]any{"compression-ratio": uint32(s.C), "ports-per-subscriber": uint32(s.S), "inside-addresses": uint32(s.insideAddresses)}
			if s.D > 0 {
				det["dynamic-range-start"] = uint32(s.dynamicStart)
			}
			errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "deterministic"}, config.Elem{Name: "state"}), det))
		}
	}
	return errors.Join(errs...)
}

// detShapes is every deterministic pool's derived shape by name.
func (a *Allocator) detShapes() map[string]*detShape {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refresh()
	out := map[string]*detShape{}
	for name, p := range a.pools {
		if p.Det != nil {
			out[name] = p.Det
		}
	}
	return out
}

// upState is the user-plane-pool-state grouping from one report.
func upState(up string, st *upv1.NatPoolStatus) map[string]any {
	return map[string]any{
		"name":                        up,
		"sessions":                    st.GetSessions(),
		"max-sessions":                st.GetMaxSessions(),
		"translations-in2out":         st.GetTranslationsIn2Out(),
		"translations-out2in":         st.GetTranslationsOut2In(),
		"sessions-created":            st.GetSessionsCreated(),
		"sessions-expired":            st.GetSessionsExpired(),
		"port-exhaustion-drops":       st.GetPortExhaustionDrops(),
		"session-limit-drops":         st.GetSessionLimitDrops(),
		"rate-limit-drops":            st.GetRateLimitDrops(),
		"handoffs":                    st.GetHandoffs(),
		"handoff-congestion-drops":    st.GetHandoffCongestionDrops(),
		"no-mapping-drops":            st.GetNoMappingDrops(),
		"icmp-unsupported-drops":      st.GetIcmpUnsupportedDrops(),
		"icmp-error-no-mapping-drops": st.GetIcmpErrorNoMappingDrops(),
		"icmp-errors-translated":      st.GetIcmpErrorsTranslated(),
		"hairpinned":                  st.GetHairpinned(),
		"fragments":                   st.GetFragments(),
		"bypassed":                    st.GetBypassed(),
	}
}
