// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"context"
	"errors"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The provider's own state (ADR 0044 point 7; design/http-aaa.md "The
// state"): every endpoint's dead-since and counters under the entry
// the re-export created, the policy's refused for every policy whose
// provider is HTTP, and the module's drops list. The subscribers
// tree's accounting block is the radius module's and shows the
// lifecycle unchanged, the record being the core's.
var (
	aaaRoot       = config.MustParsePath("/subscriber-management/aaa")
	httpRoot      = config.MustParsePath("/subscriber-management/aaa/http")
	endpointsList = config.MustParsePath("/subscriber-management/aaa/http/endpoints/endpoint")
	policiesList  = config.MustParsePath("/subscriber-management/aaa/policies/policy")
)

// endpointEntry is the path of one endpoint's list entry, what a
// state.changed names when its dead-since moves.
func endpointEntry(name string) config.Path {
	return config.Path{{Name: "subscriber-management"}, {Name: "aaa"}, {Name: "http"}, {Name: "endpoints"},
		{Name: "endpoint", Keys: map[string]string{"name": name}}}
}

// StateProvider serves the provider's own subtree under aaa.
func (pr *Provider) StateProvider() config.StateProvider { return stateProvider{pr} }

type stateProvider struct{ pr *Provider }

func (stateProvider) Prefix() config.Path { return aaaRoot }

func (sp stateProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	pr := sp.pr
	counts, drops, endpoints := pr.snapshot()
	errs := []error{pipeline.MergeDrops(v, httpRoot, drops)}
	for _, entry := range v.Entries(endpointsList) {
		name := entry[len(entry)-1].Keys["name"]
		e, ok := endpoints[name]
		if !ok {
			continue // never sent to: nothing is in use
		}
		obj := map[string]any{"counters": pipeline.Counters(e.counters)}
		if !e.deadSince.IsZero() {
			obj["dead-since"] = uint64(e.deadSince.UnixNano())
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "state"}), obj))
	}
	policies := pr.current().policies
	for _, entry := range v.Entries(policiesList) {
		name := entry[len(entry)-1].Keys["name"]
		if policies[name].provider != "HTTP" {
			continue
		}
		errs = append(errs, v.Merge(append(append(config.Path(nil), entry...), config.Elem{Name: "http"}, config.Elem{Name: "state"}),
			map[string]any{"counters": map[string]any{"refused": counts["policy/"+name+"/refused"]}}))
	}
	return errors.Join(errs...)
}

// endpointState is an endpoint's counters and dead marking copied out
// under its lock.
type endpointState struct {
	counters  map[string]uint64
	deadSince time.Time
}

// snapshot copies the provider's and every endpoint's counters out
// under their locks so the merges run without them (OS-35).
func (pr *Provider) snapshot() (counts, drops map[string]uint64, endpoints map[string]endpointState) {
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
	endpoints = make(map[string]endpointState, len(pr.endpoints))
	for name, e := range pr.endpoints {
		e.mu.Lock()
		st := endpointState{counters: make(map[string]uint64, len(e.counters)), deadSince: e.deadSince}
		for k, n := range e.counters {
			st.counters[k] = n
		}
		e.mu.Unlock()
		endpoints[name] = st
	}
	return counts, drops, endpoints
}
