// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"errors"
	"net"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// NewStateProvider fills the dhcpv4 and dhcpv6 blocks of the
// subscribers tree (osvbng-ipoe's augment) from the evidence arms the
// frontend put on the session context at Commit (ADR 0040 point 2):
// one container per family the session was admitted by, absent for
// the other. The core reads neither arm (rule 9); this module renders
// its own block, which is the extension recipe of YM-20 on the read
// side (design/operational-state.md "The subscribers tree").
func NewStateProvider(core pipeline.Records) config.StateProvider { return evidenceProvider{core} }

type evidenceProvider struct{ core pipeline.Records }

func (evidenceProvider) Prefix() config.Path { return pipeline.SubscribersPath }

func (ep evidenceProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	return pipeline.Blocks(ep.core, prefix, v, func(r pipeline.Record) map[string]any {
		blocks := map[string]any{}
		if e := r.Context.GetDhcpv4(); e != nil {
			obj := map[string]any{}
			put(obj, "profile", e.GetProfile())
			put(obj, "client-identifier", e.GetClientIdentifier())
			put(obj, "hostname", e.GetHostname())
			put(obj, "vendor-class", e.GetVendorClass())
			put(obj, "agent-circuit-id", e.GetAgentCircuitId())
			put(obj, "agent-remote-id", e.GetAgentRemoteId())
			blocks["dhcpv4"] = obj
		}
		if e := r.Context.GetDhcpv6(); e != nil {
			obj := map[string]any{"iaid-na": e.GetIaidNa(), "iaid-pd": e.GetIaidPd()}
			put(obj, "profile", e.GetProfile())
			put(obj, "duid", e.GetDuid())
			put(obj, "link-local", e.GetLinkLocal())
			put(obj, "hostname", e.GetHostname())
			put(obj, "vendor-class", e.GetVendorClass())
			blocks["dhcpv6"] = obj
		}
		return blocks
	})
}

// put sets a string leaf the evidence carries; an empty one is not in
// use and stays absent (a typed leaf such as link-local would refuse
// the empty string, OS-20).
func put(obj map[string]any, name, val string) {
	if val != "" {
		obj[name] = val
	}
}

// The frontend's own state (ADR 0044 point 7, OS-38; design/
// operational-state.md "The ipoe profile's servers, the frontends'
// counters, the drops lists"): ipoe/statistics/state/counters from the
// closed set the frontend counts by leaf name, ipoe/drops from the
// open-ended reasons, and the relay's per-server counters under every
// profile's servers/server[address]/state the re-export created. A
// server named by two profiles shows the same counters under both:
// the relay counts per address, which is what a transaction knows.

var (
	ipoeRoot     = config.MustParsePath("/subscriber-management/ipoe")
	ipoeProfiles = config.MustParsePath("/subscriber-management/ipoe/profiles/profile")
)

// StateProvider serves the frontend's own subtree.
func (f *Frontend) StateProvider() config.StateProvider { return statisticsProvider{f} }

type statisticsProvider struct{ f *Frontend }

func (statisticsProvider) Prefix() config.Path { return ipoeRoot }

func (sp statisticsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	counts, drops, servers := sp.f.snapshot()
	errs := []error{
		v.Merge(pipeline.StatisticsPath(ipoeRoot), map[string]any{"counters": pipeline.Counters(counts)}),
		pipeline.MergeDrops(v, ipoeRoot, drops),
	}
	for _, profile := range v.Entries(ipoeProfiles) {
		for _, family := range []string{"ipv4", "ipv6"} {
			list := append(append(config.Path(nil), profile...), config.Elem{Name: family}, config.Elem{Name: "servers"}, config.Elem{Name: "server"})
			for _, entry := range v.Entries(list) {
				// The key is the operator's lexical; the relay keys its
				// counters by the address as net.IP prints it.
				ip := net.ParseIP(entry[len(entry)-1].Keys["address"])
				if ip == nil { // covskip: the address type admits only what ParseIP parses
					continue
				}
				s, ok := servers[ip.String()]
				if !ok {
					continue // never forwarded to: nothing is in use
				}
				obj := map[string]any{"counters": map[string]any{"forwarded": s.forwarded, "replies": s.replies, "timeouts": s.timeouts}}
				if !s.lastReply.IsZero() {
					obj["last-reply-at"] = uint64(s.lastReply.UnixNano())
				}
				errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), obj))
			}
		}
	}
	return errors.Join(errs...)
}

// snapshot copies the counters out under the lock so the merges run
// without it (OS-35).
func (f *Frontend) snapshot() (counts, drops map[string]uint64, servers map[string]relayServer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	counts = make(map[string]uint64, len(f.counts))
	for k, n := range f.counts {
		counts[k] = n
	}
	drops = make(map[string]uint64, len(f.drops))
	for k, n := range f.drops {
		drops[k] = n
	}
	servers = make(map[string]relayServer, len(f.servers))
	for k, s := range f.servers {
		servers[k] = *s
	}
	return counts, drops, servers
}
