// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package system

import (
	"context"
	"errors"
	"sort"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

var (
	systemPath     = config.MustParsePath("/system")
	convergedPath  = config.MustParsePath("/system/state/converged")
	replicaPath    = config.MustParsePath("/system/state/replica")
	componentsPath = config.MustParsePath("/system/components/component")
)

// provider serves system/state/converged and system/components from
// the reconcile drivers' status the view carries (ADR 0044 point 6,
// OS-24): the config component computes both on every run and this
// module is where the operator reads them. The system module's own
// re-exports (name, description) are the config component's render.
// system/state/replica is the Lease candidate's view (ADR 0055 point
// 8), or single without one.
type provider struct{ rep Replica }

func (provider) Prefix() config.Path { return systemPath }

func (p provider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	var errs []error
	if err := v.Set(convergedPath, lexBool(v.Converged())); err != nil { // covskip: a boolean lexical always parses
		errs = append(errs, err)
	}
	if err := v.Merge(replicaPath, p.replica()); err != nil { // covskip: every value is typed from replica.State
		errs = append(errs, err)
	}
	statuses := v.Components()
	names := make([]string, 0, len(statuses))
	for name := range statuses {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		st := statuses[name]
		entry := append(append(config.Path(nil), componentsPath[:len(componentsPath)-1]...),
			config.Elem{Name: "component", Keys: map[string]string{"name": name}}, config.Elem{Name: "state"})
		obj := map[string]any{
			"name":               name,
			"applied-generation": st.Generation,
			"desired-generation": st.Desired,
			"last-diff-size":     st.LastDiff,
			"runs":               st.Runs,
			"failures":           st.Failures,
		}
		if st.LastError != "" {
			obj["last-error"] = st.LastError
		}
		if !st.LastRun.IsZero() {
			obj["last-run-at"] = st.LastRun.UnixNano()
		}
		if err := v.Merge(entry, obj); err != nil { // covskip: every value is typed from Status and the name parsed as a component name at registration
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// replica is the state container's content: the role, the names, and
// the term and instant only while leading (an absent leaf is nothing
// in use, rfc8342 5.3).
func (p provider) replica() map[string]any {
	if p.rep == nil {
		return map[string]any{"role": "SINGLE"}
	}
	st := p.rep.State()
	obj := map[string]any{"role": "FOLLOWER", "name": st.Name}
	if st.Holder != "" {
		obj["holder"] = st.Holder
	}
	if st.Leading {
		obj["role"], obj["term"], obj["acquired-at"] = "LEADER", st.Term, st.AcquiredAt.UnixNano()
	}
	// The followers the shipper feeds (ADR 0055 point 8): the
	// watermark each acknowledged, its lag, and when it last did.
	var followers []map[string]any
	for _, f := range p.rep.Followers() {
		st := map[string]any{"name": f.Name, "acknowledged-generation": f.Acked, "lag": f.Lag}
		if !f.LastAckAt.IsZero() {
			st["last-ack-at"] = f.LastAckAt.UnixNano()
		}
		followers = append(followers, map[string]any{"name": f.Name, "state": st})
	}
	if len(followers) > 0 {
		obj["followers"] = map[string]any{"follower": followers}
	}
	return obj
}

func lexBool(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
