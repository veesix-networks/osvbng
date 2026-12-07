// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package component

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// Orchestrator starts components in registration order, stops them in
// reverse, and reports their states. Registration order is the
// dependency order: a component that consumes another's events or
// providers registers after it. There is no dependency graph on
// purpose (rule 1); the order in main is the documentation.
type Orchestrator struct {
	log     *slog.Logger
	mu      sync.Mutex
	comps   []Component
	names   map[string]bool
	started []Component
}

func NewOrchestrator(log *slog.Logger) *Orchestrator {
	return &Orchestrator{log: log, names: map[string]bool{}}
}

// Register adds a component. A duplicate name is refused because
// names key the readiness snapshot and the operational state tree.
func (o *Orchestrator) Register(c Component) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.names[c.Name()] {
		return fmt.Errorf("component %q registered twice", c.Name())
	}
	o.names[c.Name()] = true
	o.comps = append(o.comps, c)
	return nil
}

// Start starts every component in order. A failure stops the ones
// already started, in reverse, and returns the failure joined with
// any stop errors, so a half-started CP never serves.
func (o *Orchestrator) Start(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range o.comps {
		if err := c.Start(ctx); err != nil {
			err = fmt.Errorf("start %s: %w", c.Name(), err)
			return errors.Join(err, o.stopLocked(ctx))
		}
		o.started = append(o.started, c)
		o.log.Info("component started", "component", c.Name())
	}
	return nil
}

// WaitReady blocks until every started ReadyNotifier has signalled, in
// order, or ctx ends.
func (o *Orchestrator) WaitReady(ctx context.Context) error {
	o.mu.Lock()
	started := append([]Component(nil), o.started...)
	o.mu.Unlock()
	for _, c := range started {
		rn, ok := c.(ReadyNotifier)
		if !ok {
			continue
		}
		select {
		case <-rn.Ready():
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s to be ready: %w", c.Name(), ctx.Err())
		}
	}
	return nil
}

// Stop stops started components in reverse order. Every component is
// asked to stop even when an earlier one fails; the errors are joined.
func (o *Orchestrator) Stop(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stopLocked(ctx)
}

func (o *Orchestrator) stopLocked(ctx context.Context) error {
	var errs []error
	for i := len(o.started) - 1; i >= 0; i-- {
		c := o.started[i]
		if err := c.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop %s: %w", c.Name(), err))
		} else {
			o.log.Info("component stopped", "component", c.Name())
		}
	}
	o.started = nil
	return errors.Join(errs...)
}
