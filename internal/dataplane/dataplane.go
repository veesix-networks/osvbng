// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dataplane selects and constructs the UP's dataplane driver.
//
// It exists so the agent binary contains no dataplane-specific
// knowledge at all: no VPP flags, no VPP types, no per-driver lifecycle
// special case. Adding a dataplane adds a case HERE and a package under
// this one, and changes nothing above. That boundary is the v0 lesson
// stated positively: v0's control logic consumed VPP's own formats, so
// every layer knew VPP and none of it could have run on anything else.
package dataplane

import (
	"context"
	"fmt"
	"log/slog"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/agent"
	"github.com/veesix-networks/osvbng/internal/dataplane/mock"
	"github.com/veesix-networks/osvbng/internal/dataplane/nosaic"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp"
	"github.com/veesix-networks/osvbng/internal/settings"
)

// HealthyLife is how long a dataplane life must last for its end to be
// a first failure, for the loop that restarts it (vpp.HealthyLife says
// what a driver does with a life that was shorter).
const HealthyLife = vpp.HealthyLife

// Driver is a dataplane the agent can drive: reconcile state into it,
// take punted frames from it, inject frames back, and run whatever
// connection it needs. Run is part of the interface precisely so no
// caller has to know which drivers have a lifecycle.
type Driver interface {
	agent.Dataplane

	// Run owns one connection lifetime and returns when it ends or ctx
	// is cancelled. The caller retries; a driver with nothing to
	// connect to blocks until ctx ends.
	Run(ctx context.Context) error
}

// Open builds the named driver from an opaque, driver-defined settings
// string ("k=v,k=v"). The agent passes it through without reading it:
// what the keys mean is the driver's business.
//
// onEpoch fires when the driver has attached and can program (first
// attach and every reattach), never when an attachment ends: a resync
// fired before the driver is back would race the re-applies into a
// detached dataplane (up-contract.md, dataplane epochs). identity
// names the dataplane's current life (a VPP punt region's device and
// inode); the agent compares it with its mirror to tell an adopted
// dataplane from a new one (ADR 0022). It is node-local and never
// leaves the UP. May be nil.
//
// onSrgChange fires when a resilience group's operational state changes
// in the dataplane, so the agent reports it at once (TR-459 R-117).
// May be nil.
//
// onPortChange fires when a port's link changed, so the agent reports
// the port status at once (TR-459 R-35, R-117). May be nil.
//
// onSessionEvent fires when the dataplane detected a fact about a
// session the CP must act on (a keepalive timeout, TR-459 4.5.39),
// already in contract form: the driver resolved its own session handle
// to the entity id at its edge. May be nil.
func Open(log *slog.Logger, name, config string, onEpoch func(identity string), onSrgChange, onPortChange func(), onSessionEvent func(*upv1.SessionEvent)) (Driver, error) {
	kv, err := settings.Parse(config)
	if err != nil {
		return nil, err
	}

	switch name {
	case "mock":
		return mock.Open(log, kv, onEpoch, onSrgChange, onPortChange, onSessionEvent)
	case "vpp":
		return vpp.Open(log, kv, onEpoch, onSrgChange, onPortChange, onSessionEvent)
	case "nosaic":
		// SPIKE, never merged: a switch chip behind NOSaic's daemon.
		return nosaic.Open(log, kv, onEpoch, onSrgChange, onPortChange, onSessionEvent)
	default:
		return nil, fmt.Errorf("unknown dataplane %q (mock, vpp, nosaic)", name)
	}
}
