// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The operator's actions the core serves (ADR 0044 point 8; design/
// operational-state.md "The operator's actions (#230)"): the
// subscriber's clear and the circuit's clear-sessions, both the one
// terminate routine with cause Admin Reset (rfc2866 5.10 value 6,
// RS-12, OS-32), and the accounting clear that gives a pending Start
// or Stop up (OS-32). Each answers what the records say afterwards,
// never the intent (v0 defect 9: `terminated: N` reported before
// anything ended).

// adminReset is the cause of every operator ending (rfc2866 5.10
// value 6: "Administrator reset the port or session").
const adminReset = journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET

// CircuitClearer is the optional half of a frontend that holds relay
// or proxy bindings for a circuit with no session (the ipoe
// frontend's transaction records): ClearCircuit releases the ones the
// circuit holds and reports how many (rfc8987 4.4 O-2, "all bindings
// on a port"). A frontend with no such bindings implements nothing
// (rule 9: the pppoe frontend is untouched).
type CircuitClearer interface {
	ClearCircuit(ctx context.Context, acID string) (released int, err error)
}

// Clear ends the entry the id names through the routine with Admin
// Reset and answers what the records say: TERMINATING for an accounted
// session whose Stop is now pending, DELETED when nothing of it is on
// record any more. An entry that is already TERMINATING has nothing to
// end and answers TERMINATING; an id with no entry is ErrNoEntry.
func (p *Pipeline) Clear(id string) (outcome string, err error) {
	r, ok := p.ref(id)
	if !ok {
		return "", ErrNoEntry
	}
	if r.acctID != "" {
		// An ending already: the routine ran, the Stop waits.
		return "TERMINATING", nil
	}
	if err := p.Terminate(r.key, adminReset); err != nil {
		return "", err
	}
	p.log.Info("session cleared by the operator", "id", id, "key", r.key, "cause", adminReset)
	if r, ok := p.ref(id); ok && r.acctID != "" {
		return "TERMINATING", nil
	}
	return "DELETED", nil
}

// ErrNoEntry: the subscribers tree has no entry under the id.
var ErrNoEntry = errors.New("no such session")

// ClearCircuit ends every session and every attempt in flight on the
// circuit through the routine with Admin Reset, in key order, each
// under its key's lock, then has every frontend that holds bindings
// for a circuit release those with no session. The counts are what
// ended and what was released; an ending the lock refuses is an error
// after the rest ran (the timer retries nothing here: the operator
// repeats the action).
func (p *Pipeline) ClearCircuit(ctx context.Context, acID string) (ended, released int, err error) {
	p.mu.Lock()
	var keys []string
	for _, s := range p.sessions {
		if s.circuit == acID {
			keys = append(keys, s.key)
		}
	}
	for key, a := range p.admissions {
		if a.circuit == acID {
			if _, live := p.sessions[SessionID(key)]; !live {
				keys = append(keys, key)
			}
		}
	}
	p.mu.Unlock()
	sort.Strings(keys)
	var errs []error
	for _, key := range keys {
		if err := p.Terminate(key, adminReset); err != nil {
			errs = append(errs, err)
			continue
		}
		ended++
	}
	for _, fe := range p.frontends() {
		cc, ok := fe.(CircuitClearer)
		if !ok {
			continue
		}
		n, err := cc.ClearCircuit(ctx, acID)
		released += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	p.log.Info("circuit cleared by the operator", "circuit", acID, "sessions_ended", ended, "bindings_released", released)
	return ended, released, errors.Join(errs...)
}

// OnCommitted is the bus handler for a configuration generation
// becoming running: a circuit the generation no longer has takes its
// sessions and its attempts in flight with it, ended as its
// clear-sessions action ends them, with Admin Reset (Brandon,
// 2026-12-14, osvbng #659). Left alone they stayed established and
// were placed on no user plane: forwarded nowhere, accounted as
// online, and a session with no lease (ADR 0105) held its prefix until
// the circuit came back. Any access protocol's, since the core keeps
// the circuit of every session. A record with no circuit (an attempt
// restored from the journal) is nobody's to judge here.
//
// A circuit whose inner tag went from exact to any, or back, stays and
// its subscribers are named another way (line.go): the sessions under
// the old name end too (ADR 0129 point 7).
func (p *Pipeline) OnCommitted(bus.Event) {
	v := p.view()
	have := v.byCircuit
	gone := map[string]bool{}
	p.mu.Lock()
	for _, s := range p.sessions {
		if _, ok := have[s.circuit]; !ok && s.circuit != "" {
			gone[s.circuit] = true
		}
	}
	for _, a := range p.admissions {
		if _, ok := have[a.circuit]; !ok && a.circuit != "" {
			gone[a.circuit] = true
		}
	}
	p.mu.Unlock()
	circuits := make([]string, 0, len(gone))
	for c := range gone {
		circuits = append(circuits, c)
	}
	sort.Strings(circuits)
	for _, c := range circuits {
		p.log.Info("circuit removed with sessions on it", "circuit", c)
		// An ending the lock or the store refused leaves its session
		// on the index: the next commit finds it again, and the
		// operator's clear-subscriber ends it meanwhile.
		if _, _, err := p.ClearCircuit(context.Background(), c); err != nil {
			p.sample.Error("ending the sessions of a removed circuit failed", "circuit", c, "err", err)
		}
	}
	p.mu.Lock()
	moved := p.movedKeys(v)
	p.mu.Unlock()
	if len(moved) > 0 {
		p.log.Info("circuits changed between an exact inner tag and any, their sessions end", "sessions", len(moved))
	}
	for _, key := range moved {
		if err := p.Terminate(key, adminReset); err != nil {
			p.sample.Error("ending a session of a circuit whose inner tag changed failed", "key", key, "err", err)
		}
	}
}

// frontends is every registered frontend in a stable order.
func (p *Pipeline) frontends() []Frontend {
	names := make([]string, 0, len(p.byAccess))
	for name := range p.byAccess {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Frontend, 0, len(names))
	for _, name := range names {
		out = append(out, p.byAccess[name])
	}
	return out
}

// ClearAccounting gives a pending Start or Stop up (ADR 0033 points 4
// and 5): the provider drops every queued record of the Acct-Session-Id
// (a send in flight finishes and its acknowledgement is stale), a
// STOP_PENDING context is deleted as its acknowledgement would delete
// it and the TERMINATING entry goes, a START_PENDING session stays up
// with its accounting state NONE from here, unaccounted. Answers which
// was dropped; a session with nothing pending is ErrNothingPending, an
// id with no entry ErrNoEntry.
func (p *Pipeline) ClearAccounting(id string) (dropped string, err error) {
	r, ok := p.ref(id)
	if !ok {
		return "", ErrNoEntry
	}
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	if st, ending := p.stopping[r.acctID]; r.acctID != "" && ending {
		p.dropStop(r.acctID)
		w.withdraw(r.acctID)
		p.mu.Unlock()
		p.write(&w)
		p.jmu.Unlock()
		if p.acct != nil {
			p.acct.Drop(r.acctID)
		}
		p.count("accounting-given-up")
		p.log.Info("accounting given up", "id", id, "key", r.key, "acct_session_id", r.acctID, "dropped", "STOP", "cause", st.sc.GetTerminateCause())
		p.changed(id)
		return "STOP", nil
	}
	s := p.sessions[id]
	if s == nil || s.sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING {
		p.mu.Unlock()
		p.jmu.Unlock()
		return "", ErrNothingPending
	}
	acctID := s.sc.GetAccountingSessionId()
	// NONE from here: no interim runs (the timer reads STARTED) and
	// the ending sends no Stop (beginStop reads UNSPECIFIED); the
	// record says so across a restart.
	s.sc.AccountingState = journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED
	w.rewrite(s)
	p.mu.Unlock()
	p.write(&w)
	p.jmu.Unlock()
	if p.acct != nil {
		p.acct.Drop(acctID)
	}
	p.count("accounting-given-up")
	p.log.Info("accounting given up", "id", id, "key", r.key, "acct_session_id", acctID, "dropped", "START")
	p.changed(id)
	return "START", nil
}

// ErrNothingPending: the session has no Start or Stop pending.
var ErrNothingPending = errors.New("no pending Start or Stop")

// ClearAction serves subscribers/subscriber[id]/clear.
func (p *Pipeline) ClearAction() config.ActionHandler { return clearAction{p} }

type clearAction struct{ p *Pipeline }

func (clearAction) Action() config.Path {
	return append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "subscriber"}, config.Elem{Name: "clear"})
}

func (a clearAction) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	outcome, err := a.p.Clear(call.Path[2].Keys["id"])
	if err != nil {
		return nil, actionStatus(err)
	}
	return map[string]any{"outcome": outcome}, nil
}

// ClearCircuitAction serves access/circuits/circuit[id]/clear-sessions
// (the access module's node, the core's behaviour: ADR 0044 point 8).
func (p *Pipeline) ClearCircuitAction() config.ActionHandler { return clearCircuitAction{p} }

type clearCircuitAction struct{ p *Pipeline }

func (clearCircuitAction) Action() config.Path {
	return config.MustParsePath("/access/circuits/circuit/clear-sessions")
}

func (a clearCircuitAction) Invoke(ctx context.Context, call config.ActionCall) (map[string]any, error) {
	ended, released, err := a.p.ClearCircuit(ctx, call.Path[2].Keys["id"])
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "circuit %s: %d ended, %d released, then: %v", call.Path[2].Keys["id"], ended, released, err)
	}
	return map[string]any{"sessions-ended": uint32(ended), "bindings-released": uint32(released)}, nil
}

// actionStatus maps the core's answers onto the RPC's codes: no entry
// is NotFound (the node existed a moment ago and is gone, rfc8342
// 6.2), nothing pending is FailedPrecondition, the rest Unavailable
// (the lock, the journal, the store: the operator repeats the action).
func actionStatus(err error) error {
	switch {
	case errors.Is(err, ErrNoEntry):
		return status.Errorf(codes.NotFound, "%v", err)
	case errors.Is(err, ErrNothingPending):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	return status.Errorf(codes.Unavailable, "%v", err)
}

// ActionStatus is actionStatus for the modules that wrap the core's
// verbs in their own handlers (the radius module's accounting clear).
func ActionStatus(err error) error { return actionStatus(err) }
