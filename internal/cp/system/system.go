// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package system owns the system root of the configuration tree
// (context/design/cp-config-and-reconcile.md): the module, its impact
// classes and the reconciler that realizes it. It exists so the first
// product module is a real component in the ADR 0019 shape, not a
// special case in main.
//
// Resilience contract (rule 10): the instance identity is read from
// running by every CP replica; nothing here is projected to a UP and
// nothing changes on an SGRP state change.
package system

import (
	"context"
	_ "embed"
	"errors"
	"sync"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/replica"
)

//go:embed yang/osvbng-system.yang
var systemYANG string

// Module is the system YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-system", YANG: systemYANG}

// LaterModules is empty in every build but one made with the e2elater
// tag: the module a later release adds, which tests/56-host-packages
// updates to over a configuration the first release wrote (#860).
var LaterModules []config.Module

// LaterVerifiers is nil in every build but that one: the rule a later
// release adds, which the first release's configuration does not pass
// and `osvbng update plan` refuses the update for (#1072).
var LaterVerifiers map[string]config.Verifier

// Identity is the applied instance identity: what the reconciler has
// realized from running, read by the gNMI target check. It is applied
// state, not configuration, so a reader never sees a committed but
// unreconciled value.
type Identity struct {
	mu          sync.RWMutex
	name        string
	description string
}

// Name is the applied instance name, empty until one is committed.
func (i *Identity) Name() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.name
}

// Description is the applied operator description.
func (i *Identity) Description() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.description
}

// Replica is what the state provider reads for /system/state/replica
// (ADR 0055 point 8): the Lease candidate on a CP that runs one. Nil
// is a CP without a Lease, the single replica of its shard.
type Replica interface {
	State() replica.State
	// Followers is the leader's list of the followers it feeds, empty
	// on a follower and on a single.
	Followers() []replica.Follower
}

// Registration is what main hands the config component for this
// module.
func Registration(id *Identity, rep Replica) config.Registration {
	return config.Registration{
		Component:   "system",
		Modules:     append([]config.Module{Module}, LaterModules...),
		Verifiers:   LaterVerifiers,
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{&reconciler{id: id}},
		State:       []config.StateProvider{provider{rep: rep}},
	}
}

// classify: every system leaf is hitless today because the only
// consumer of the name is the gNMI target check. When the name becomes
// the identity UPs associate with, a name change becomes entity
// disruptive for every associated UP and this classifier says so;
// that is an ADR, not a quiet edit here.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}

var (
	namePath        = config.MustParsePath("/system/config/name")
	descriptionPath = config.MustParsePath("/system/config/description")
)

type reconciler struct{ id *Identity }

func (r *reconciler) Name() string  { return "identity" }
func (r *reconciler) Priority() int { return 0 }

// Reconcile copies the committed identity into the applied one and
// reports how many leaves changed, so a second run with nothing to do
// is what convergence means (CFG-46).
func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	name, err := leaf(committed, namePath)
	if err != nil {
		return 0, err
	}
	desc, err := leaf(committed, descriptionPath)
	if err != nil {
		return 0, err
	}
	r.id.mu.Lock()
	defer r.id.mu.Unlock()
	applied := 0
	if r.id.name != name {
		r.id.name = name
		applied++
	}
	if r.id.description != desc {
		r.id.description = desc
		applied++
	}
	return applied, nil
}

// leaf reads one leaf's lexical value, empty when unset.
func leaf(t *config.Tree, p config.Path) (string, error) {
	n, err := t.Get(p)
	if errors.Is(err, config.ErrNoNode) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return n.Lexical(), nil
}
