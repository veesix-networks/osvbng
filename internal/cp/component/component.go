// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package component is the CP's managed-lifecycle unit (ADR 0016,
// context/design/cp-component-architecture.md). A component owns one
// domain, starts and stops under the orchestrator, and couples to
// other components only through the bus and provider interfaces,
// never by calling into their structs.
//
// The interface family is v0's (pkg/component, Brandon-authored),
// carried as-is: a one-shot Ready channel that gates the
// orchestrator's start sequence, and a State that a component flips
// across its lifetime (NotReady, Restoring, Ready, Draining) so punt
// handlers can refuse new admissions while it replays state.
//
// Every component package documents its resilience contract (rule
// 10): what it projects to backup group members, what changes on SGRP
// state change, what survives CP failover through the journal and
// what is rebuilt from Redis.
package component

import (
	"context"
	"sync"
	"sync/atomic"
)

// Component is the managed lifecycle every CP domain implements.
type Component interface {
	Name() string
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// ReadyNotifier is implemented by components whose Start returns
// before they can serve; the channel closes once, when they can.
type ReadyNotifier interface {
	Ready() <-chan struct{}
}

// State is the admission-side lifecycle stage a component reports.
// Distinct from Ready, which fires once: State moves more than once.
type State int32

const (
	// StateNotReady: constructed, Start has not finished.
	StateNotReady State = iota
	// StateRestoring: Start has begun and the component is replaying
	// durable state; new admissions are refused so replay does not race
	// fresh subscriber events.
	StateRestoring
	// StateReady: steady state.
	StateReady
	// StateDraining: shutdown has begun; existing sessions keep
	// forwarding, new admissions are refused.
	StateDraining
)

func (s State) String() string {
	switch s {
	case StateNotReady:
		return "not_ready"
	case StateRestoring:
		return "restoring"
	case StateReady:
		return "ready"
	case StateDraining:
		return "draining"
	}
	return "unknown"
}

// StateReporter is implemented by components that embed Base.
type StateReporter interface {
	State() State
}

// Base carries the name, the one-shot Ready channel and the State for
// a component. Embed it; call SignalReady when Start's work is done.
type Base struct {
	name  string
	state atomic.Int32
	ready chan struct{}
	once  sync.Once
}

// NewBase constructs a Base in the given initial state. A component
// with no restore phase starts at StateReady; one that replays state
// starts at StateNotReady and moves through StateRestoring itself.
func NewBase(name string, initial State) *Base {
	b := &Base{name: name, ready: make(chan struct{})}
	b.state.Store(int32(initial))
	return b
}

func (b *Base) Name() string { return b.name }

func (b *Base) Ready() <-chan struct{} { return b.ready }

// SignalReady closes the Ready channel once and moves a component that
// is still NotReady or Restoring to Ready. A component already
// Draining keeps that state: readiness never undoes a shutdown.
func (b *Base) SignalReady() {
	b.once.Do(func() {
		for {
			cur := State(b.state.Load())
			if cur == StateDraining || cur == StateReady {
				break
			}
			if b.state.CompareAndSwap(int32(cur), int32(StateReady)) {
				break
			}
		}
		close(b.ready)
	})
}

func (b *Base) SetState(s State) { b.state.Store(int32(s)) }

func (b *Base) State() State { return State(b.state.Load()) }
