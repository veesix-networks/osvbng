// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// NewStateProvider fills the accounting block of the subscribers tree
// (osvbng-radius's augment) from the accounting fields of the session
// context (ADR 0033 point 2): the record is the core's, the block is
// this module's (design/pppoe-and-radius.md "The tree"), on every
// entry with a context, NONE for a policy that names no accounting
// group. The username is the one every Accounting-Request carries
// (accounting.go: the Accept's, else the policy's); the cause is set
// once the ending is STOP_PENDING and reads as the schema's enum, the
// journal's name without its prefix.
func NewStateProvider(core pipeline.Records) config.StateProvider { return accountingProvider{core} }

type accountingProvider struct{ core pipeline.Records }

func (accountingProvider) Prefix() config.Path { return pipeline.SubscribersPath }

func (ap accountingProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	return pipeline.Blocks(ap.core, prefix, v, func(r pipeline.Record) map[string]any {
		sc := r.Context
		if sc == nil {
			return nil
		}
		obj := map[string]any{"state": accountingState(sc.GetAccountingState()), "interim-interval": sc.GetAcctInterimIntervalSeconds()}
		if id := sc.GetAccountingSessionId(); id != "" {
			obj["session-id"] = id
		}
		if name := accountingUsername(sc); name != "" {
			obj["username"] = name
		}
		if sc.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING && sc.GetTerminateCause() != journalv1.TerminateCause_TERMINATE_CAUSE_UNSPECIFIED {
			obj["terminate-cause"] = strings.TrimPrefix(sc.GetTerminateCause().String(), "TERMINATE_CAUSE_")
		}
		return map[string]any{"accounting": obj}
	})
}

// accountingState is the schema's enumeration for the record's state:
// UNSPECIFIED is NONE, the rest share their names.
func accountingState(s journalv1.AccountingState) string {
	if s == journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED {
		return "NONE"
	}
	return strings.TrimPrefix(s.String(), "ACCOUNTING_STATE_")
}

// The provider's own state (ADR 0044 point 7, OS-38; design/
// operational-state.md "The RADIUS state"): every server's dead-since
// and counters under the entry the re-export created, the group's
// refused and queue-overflow (the latter summed over its servers,
// where the identifier space lives), the policy's refused for every
// policy whose provider is RADIUS, and the radius drops list.
var (
	aaaRoot      = config.MustParsePath("/subscriber-management/aaa")
	radiusRoot   = config.MustParsePath("/subscriber-management/aaa/radius")
	groupsPath   = config.MustParsePath("/subscriber-management/aaa/radius/server-groups/server-group")
	policiesList = config.MustParsePath("/subscriber-management/aaa/policies/policy")
	mapsList     = config.MustParsePath("/subscriber-management/aaa/radius/attribute-maps/attribute-map")
	ruleCounters = []string{"matched", "shadowed", "unusable", "omitted"}
)

// serverEntry is the path of one server's list entry, what a
// state.changed names when its dead-since moves.
func serverEntry(group, address string) config.Path {
	return config.Path{{Name: "subscriber-management"}, {Name: "aaa"}, {Name: "radius"}, {Name: "server-groups"},
		{Name: "server-group", Keys: map[string]string{"name": group}}, {Name: "servers"}, {Name: "server", Keys: map[string]string{"address": address}}}
}

// StateProvider serves the provider's own subtree under aaa.
func (pr *Provider) StateProvider() config.StateProvider { return serversProvider{pr} }

type serversProvider struct{ pr *Provider }

func (serversProvider) Prefix() config.Path { return aaaRoot }

func (sp serversProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	pr := sp.pr
	counts, drops, servers := pr.snapshot()
	errs := []error{pipeline.MergeDrops(v, radiusRoot, drops)}
	for _, entry := range v.Entries(groupsPath) {
		group := entry[len(entry)-1].Keys["name"]
		var overflow uint64
		for _, se := range v.Entries(append(append(config.Path(nil), entry...), config.Elem{Name: "servers"}, config.Elem{Name: "server"})) {
			s, ok := servers[group+"/"+se[len(se)-1].Keys["address"]]
			if !ok {
				continue // never sent to: nothing is in use
			}
			overflow += s.counters["queue-overflow"]
			obj := map[string]any{"counters": pipeline.Counters(s.counters)}
			delete(obj["counters"].(map[string]any), "queue-overflow")
			if !s.deadSince.IsZero() {
				obj["dead-since"] = uint64(s.deadSince.UnixNano())
			}
			errs = append(errs, v.Merge(append(append(config.Path(nil), se...), config.Elem{Name: "state"}), obj))
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}),
			map[string]any{"counters": map[string]any{"refused": counts[group+"/refused"], "queue-overflow": overflow}}))
	}
	// Each attribute map rule's counters (ADR 0123 point 7, RAM-12):
	// zero until the rule first acts, so a rule that never matches
	// reads as one.
	for _, me := range v.Entries(mapsList) {
		name := me[len(me)-1].Keys["name"]
		for _, entry := range v.Entries(append(append(config.Path(nil), me...), config.Elem{Name: "rules"}, config.Elem{Name: "rule"})) {
			key := "map/" + name + "/" + entry[len(entry)-1].Keys["id"] + "/"
			obj := map[string]any{}
			for _, leaf := range ruleCounters {
				obj[leaf] = counts[key+leaf]
			}
			errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), map[string]any{"counters": obj}))
		}
	}
	radiusPolicies := pr.current().policies
	for _, entry := range v.Entries(policiesList) {
		name := entry[len(entry)-1].Keys["name"]
		if radiusPolicies[name].provider != "RADIUS" {
			continue
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "radius"}, config.Elem{Name: "state"}),
			map[string]any{"counters": map[string]any{"refused": counts["policy/"+name+"/refused"]}}))
	}
	return errors.Join(errs...)
}

// The DAS's state (ADR 0045 point 2, design/pppoe-and-radius.md
// "Dynamic authorization and Disconnect"): the discards with no client
// on the container, each configured client's counters and its NAKs by
// Error-Cause under the entry the re-export created.
var (
	dasRoot     = config.MustParsePath("/subscriber-management/aaa/radius/dynamic-authorization")
	dasClients  = config.MustParsePath("/subscriber-management/aaa/radius/dynamic-authorization/clients/client")
	dasCounters = []string{"disconnect-requests", "disconnect-acks", "disconnect-naks", "coa-requests", "coa-acks", "coa-naks", "duplicates", "invalid-authenticator", "stale-timestamps"}
)

// StateProvider serves the dynamic-authorization subtree.
func (d *DAS) StateProvider() config.StateProvider { return dasProvider{d} }

type dasProvider struct{ d *DAS }

func (dasProvider) Prefix() config.Path { return dasRoot }

func (dp dasProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	d := dp.d
	d.mu.Lock()
	drops := map[string]any{"unknown-source": d.drops["unknown-source"], "malformed": d.drops["malformed"], "invalid-code": d.drops["invalid-code"]}
	counts := map[string]map[string]any{}
	causes := map[string]map[uint32]uint64{}
	for client, c := range d.counts {
		counts[client] = pipeline.Counters(c)
	}
	for client, c := range d.causes {
		causes[client] = map[uint32]uint64{}
		for code, n := range c {
			causes[client][code] = n
		}
	}
	d.mu.Unlock()
	errs := []error{v.Merge(append(append(config.Path(nil), dasRoot...), config.Elem{Name: "state"}), map[string]any{"counters": drops})}
	for _, entry := range v.Entries(dasClients) {
		client := entry[len(entry)-1].Keys["address"]
		obj := counts[client]
		if obj == nil {
			obj = map[string]any{}
		}
		for _, leaf := range dasCounters {
			if _, ok := obj[leaf]; !ok {
				obj[leaf] = uint64(0)
			}
		}
		state := append(append(config.Path(nil), entry...), config.Elem{Name: "state"})
		errs = append(errs, v.Merge(state, map[string]any{"counters": obj}))
		for code, n := range causes[client] {
			key := strconv.FormatUint(uint64(code), 10)
			p := append(append(config.Path(nil), state...), config.Elem{Name: "error-causes"}, config.Elem{Name: "error-cause", Keys: map[string]string{"code": key}}, config.Elem{Name: "state"})
			errs = append(errs, v.Merge(p, map[string]any{"code": code, "count": n}))
		}
	}
	return errors.Join(errs...)
}

// serverState is a server's counters and dead marking copied out under
// its lock.
type serverState struct {
	counters  map[string]uint64
	deadSince time.Time
}

// snapshot copies the provider's and every server's counters out under
// their locks so the merges run without them (OS-35).
func (pr *Provider) snapshot() (counts, drops map[string]uint64, servers map[string]serverState) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	counts = make(map[string]uint64, len(pr.counts))
	for k, n := range pr.counts {
		counts[k] = n
	}
	drops = make(map[string]uint64, len(pr.drops))
	for k, n := range pr.drops {
		drops[k] = n
	}
	servers = make(map[string]serverState, len(pr.servers))
	for key, s := range pr.servers {
		s.mu.Lock()
		st := serverState{counters: make(map[string]uint64, len(s.counters)), deadSince: s.deadSince}
		for k, n := range s.counters {
			st.counters[k] = n
		}
		s.mu.Unlock()
		servers[key] = st
	}
	return counts, drops, servers
}
