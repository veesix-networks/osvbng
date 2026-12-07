// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/openconfig/goyang/pkg/yang"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/component"
)

// Registration is what another component hands the config component
// at construction (ADR 0019): its YANG modules, the features it
// enables, the verifiers its osvbng:validate statements name, the impact
// classifiers for its subtree, and the reconcilers that realize it.
// Every component owns all five from its first commit (rule 7, rule
// 10's resilience contract lives in the component's package doc).
type Registration struct {
	Component   string
	Modules     []Module
	Features    []string
	Verifiers   map[string]Verifier
	Classifiers []Classifier
	Reconcilers []Reconciler
	// State serves the component's config false subtrees at read time
	// (ADR 0044 point 1); a component whose state is nothing but the
	// re-exports of its config containers registers none, the config
	// component renders those.
	State []StateProvider
	// Actions serves the component's rfc7950 action nodes (ADR 0044
	// point 8); a handler built after the component registers through
	// AddActions instead.
	Actions []ActionHandler
	// Resync is the periodic drift-repair interval for this
	// component's driver; zero takes the config component's default.
	Resync time.Duration
}

// Component is the config component: it owns the schema, the
// datastore and one reconcile driver per registered component, and
// publishes config.committed on the bus after every generation.
//
// Resilience contract (rule 10): running and its history live in
// Persistence, shared by every CP replica; a replica that takes a
// shard opens the same records and signals its drivers with the same
// generation, so reconcilers converge the same way on both sides of a
// failover. Candidates and the confirmed-commit timer die with the
// process (RFC 6241 8.4.1 says a restart reverts an unconfirmed
// commit, and Open does).
type Component struct {
	*component.Base
	log     *slog.Logger
	bus     bus.Bus
	schema  *Schema
	store   *Datastore
	drivers map[string]*Driver
	resync  time.Duration
	// The state side (ADR 0044): the providers in registration order,
	// the component each module belongs to (the owner of a node's
	// re-exports) and the top-level nodes each component's modules
	// touch (the prefixes its applied generation's move changes).
	providers []StateProvider
	owner     map[string]string
	roots     map[string][]Path
	// actions are the handlers by the action's schema path (action.go).
	actions map[string]ActionHandler

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Options for New.
type ComponentOptions struct {
	Persistence Persistence
	// DefaultResync is the drift-repair interval for drivers that do
	// not set their own; zero means every five minutes.
	DefaultResync time.Duration
}

// New assembles the schema from the base modules and every
// registration, opens the datastore and prepares one driver per
// registration. A schema refusal fails construction, so a bad module
// never reaches a running CP.
func New(log *slog.Logger, b bus.Bus, opts ComponentOptions, regs ...Registration) (*Component, error) {
	mods := BaseModules()
	var features []string
	verifiers := map[string]Verifier{}
	var classifiers []Classifier
	for _, r := range regs {
		mods = append(mods, r.Modules...)
		features = append(features, r.Features...)
		for name, v := range r.Verifiers {
			if _, dup := verifiers[name]; dup {
				return nil, fmt.Errorf("verifier %q registered twice", name)
			}
			verifiers[name] = v
		}
		classifiers = append(classifiers, r.Classifiers...)
	}
	s, err := Load(mods, WithFeatures(features...), WithConventions())
	if err != nil {
		return nil, err
	}
	if err := checkVerifiersDeclared(s, verifiers); err != nil {
		return nil, err
	}
	c := &Component{
		Base:    component.NewBase("config", component.StateNotReady),
		log:     log,
		bus:     b,
		schema:  s,
		drivers: map[string]*Driver{},
		resync:  opts.DefaultResync,
		owner:   map[string]string{},
		roots:   map[string][]Path{},
		actions: map[string]ActionHandler{},
	}
	if c.resync == 0 {
		c.resync = 5 * time.Minute
	}
	for _, r := range regs {
		if r.Component == "" {
			return nil, errors.New("registration without a component name")
		}
		if _, dup := c.drivers[r.Component]; dup {
			return nil, fmt.Errorf("component %q registered twice", r.Component)
		}
		resync := r.Resync
		if resync == 0 {
			resync = c.resync
		}
		d := NewDriver(log, r.Component, r.Reconcilers, resync)
		name := r.Component
		d.onStatus = func(prev, cur Status) { c.statusChanged(name, prev, cur) }
		c.drivers[r.Component] = d
		mods := map[string]bool{}
		for _, m := range r.Modules {
			c.owner[m.Name] = r.Component
			mods[m.Name] = true
		}
		c.roots[r.Component] = s.touchedRoots(mods)
		for _, sp := range r.State {
			if err := c.checkProvider(sp); err != nil {
				return nil, err
			}
			c.providers = append(c.providers, sp)
		}
		if err := c.AddActions(r.Actions...); err != nil {
			return nil, err
		}
	}
	c.store, err = Open(log, s, DatastoreOptions{
		Persistence: opts.Persistence,
		Verifiers:   verifiers,
		Classifiers: classifiers,
		OnCommit:    c.committed,
		OnConfirm:   c.confirmed,
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// checkVerifiersDeclared fails when a module names a verifier through
// osvbng:validate that no component registered: a typo there would
// otherwise silently leave a rule unenforced.
func checkVerifiersDeclared(s *Schema, verifiers map[string]Verifier) error {
	var errs []error
	var visit func(e *yang.Entry)
	visit = func(e *yang.Entry) {
		if name, ok := s.Ext(e, "validate"); ok {
			if _, registered := verifiers[name]; !registered {
				errs = append(errs, fmt.Errorf("%s names verifier %q through osvbng:validate, which no component registered", e.Path(), name))
			}
		}
		for _, c := range s.Children(e) {
			visit(c)
		}
	}
	for _, me := range s.entries {
		for _, top := range s.Children(me) {
			visit(top)
		}
	}
	return errors.Join(errs...)
}

// AddActions registers handlers built after the component (the
// pipeline's, the radius module's and the access module's are built
// over the pipeline or the association server, which come after the
// config component in main). A handler whose path names no action of
// the schema, or an action handled twice, is refused: a module cannot
// advertise an action nothing serves, and nothing serves one twice.
func (c *Component) AddActions(hs ...ActionHandler) error {
	for _, h := range hs {
		p := h.Action()
		if _, _, err := c.schema.Action(p, false); err != nil {
			return fmt.Errorf("action handler %s: %w", p, err)
		}
		key := p.String()
		if _, dup := c.actions[key]; dup {
			return fmt.Errorf("action %s handled twice", p)
		}
		c.actions[key] = h
	}
	return nil
}

// Action resolves a keyed path onto its action and the handler that
// serves it; ErrNoSchemaNode for a path that names no action,
// ErrNoHandler for an action no component serves.
func (c *Component) Action(p Path) (node Path, action *yang.Entry, h ActionHandler, err error) {
	node, action, err = c.schema.Action(p, true)
	if err != nil {
		return nil, nil, nil, err
	}
	keyless := make(Path, 0, len(p))
	for _, el := range p {
		keyless = append(keyless, Elem{Name: simpleName(el.Name)})
	}
	h, ok := c.actions[keyless.String()]
	if !ok {
		return nil, nil, nil, fmt.Errorf("%w: %s", ErrNoHandler, keyless)
	}
	return node, action, h, nil
}

// ErrNoHandler: the schema has the action and no component serves it.
var ErrNoHandler = errors.New("no handler for action")

// Datastore exposes the transaction verbs to frontends.
func (c *Component) Datastore() *Datastore { return c.store }

// Schema returns the assembled schema.
func (c *Component) Schema() *Schema { return c.schema }

// Start runs the drivers and signals them with running, so a restart
// reconciles every component before the CP reports ready.
func (c *Component) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	runCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	for _, d := range c.drivers {
		c.wg.Add(1)
		go func(d *Driver) {
			defer c.wg.Done()
			d.Run(runCtx)
		}(d)
	}
	tree, gen := c.store.Running()
	for _, d := range c.drivers {
		d.Signal(gen, tree)
	}
	c.SetState(component.StateReady)
	c.SignalReady()
	return nil
}

// Stop ends the drivers and waits for them.
func (c *Component) Stop(context.Context) error {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	c.SetState(component.StateDraining)
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	return nil
}

func (c *Component) committed(g *Generation) {
	tree := g.Tree()
	for _, d := range c.drivers {
		d.Signal(g.Number, tree)
	}
	if c.bus != nil {
		c.bus.Publish(bus.Event{
			Topic: bus.TopicConfigCommitted,
			Key:   fmt.Sprint(g.Number),
			Msg: &eventsv1.ConfigCommitted{
				Generation: g.Number,
				Principal:  g.Principal,
				Frontend:   g.Frontend,
				Changes:    uint32(len(g.Changes)),
				Staged:     uint32(len(g.Staged)),
				LockOwner:  g.LockOwner,
			},
		})
	}
}

// confirmed publishes one confirmed-commit step (RFC 6241 8.4) for the
// frontends that notify an EMS of it (rfc6470).
func (c *Component) confirmed(ev ConfirmEvent) {
	if c.bus == nil {
		return
	}
	kinds := map[ConfirmEventKind]eventsv1.ConfirmedCommit_Event{
		ConfirmStart: eventsv1.ConfirmedCommit_EVENT_START, ConfirmExtend: eventsv1.ConfirmedCommit_EVENT_EXTEND,
		ConfirmComplete: eventsv1.ConfirmedCommit_EVENT_COMPLETE, ConfirmCancel: eventsv1.ConfirmedCommit_EVENT_CANCEL,
		ConfirmTimeout: eventsv1.ConfirmedCommit_EVENT_TIMEOUT,
	}
	c.bus.Publish(bus.Event{
		Topic: bus.TopicConfigConfirm,
		Key:   fmt.Sprint(ev.Generation),
		Msg: &eventsv1.ConfirmedCommit{
			Event:          kinds[ev.Kind],
			Generation:     ev.Generation,
			Principal:      ev.Principal,
			Frontend:       ev.Frontend,
			LockOwner:      ev.LockOwner,
			TimeoutSeconds: uint32(ev.Timeout / time.Second),
		},
	})
}

// Reconcile asks one component's reconcilers for a run of the running
// generation now (Driver.Kick); a component that registered none is
// ignored.
func (c *Component) Reconcile(component string) {
	if d, ok := c.drivers[component]; ok {
		d.Kick()
	}
}

// Statuses reports every driver's state, for operational state and
// the convergence assertion (CFG-46).
func (c *Component) Statuses() map[string]Status {
	out := make(map[string]Status, len(c.drivers))
	for name, d := range c.drivers {
		out[name] = d.Status()
	}
	return out
}

// Converged is true when every component has applied the running
// generation with an empty diff.
func (c *Component) Converged() bool {
	gen := c.store.RunningGeneration()
	for _, d := range c.drivers {
		st := d.Status()
		if !st.Converged() || st.Generation != gen {
			return false
		}
	}
	return true
}
