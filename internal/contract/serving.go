// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"errors"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Refusal is one entity placed on a user plane that it does not hold: the
// latest reason it gave, and since when it has refused it.
type Refusal struct {
	Type, ID string
	Reason   string
	Since    time.Time
}

// What a dataplane says of an entity it did not take, beyond "not now"
// (ADR 0147). A driver marks the error of an apply with one of them
// and the agent turns it into the entity's ApplyResult; an error that
// carries neither waits for something (a circuit, a table, the
// dataplane itself) and is APPLY_RESULT_ERROR for as long as it lasts.
var (
	// ErrRejected: the dataplane will not take the entity as it stands,
	// whatever else changes on the user plane. APPLY_RESULT_REJECTED,
	// "permanent until the CP changes it".
	ErrRejected = errors.New("rejected")
	// ErrNoRoom: the dataplane has no room for the entity or holds
	// another that conflicts with it. A deletion may lift it, and a
	// batch applies its deletions after its upserts, so it is an error
	// when first met and a rejection when it stands at a retry.
	ErrNoRoom = errors.New("no room")
)

// Rejected and NoRoom mark err with its verdict and leave its text as
// it was: the text is what the operator reads under the user plane's
// refusals.
func Rejected(err error) error { return verdict{ErrRejected, err} }
func NoRoom(err error) error   { return verdict{ErrNoRoom, err} }

type verdict struct{ kind, err error }

func (v verdict) Error() string   { return v.err.Error() }
func (v verdict) Unwrap() []error { return []error{v.kind, v.err} }

// Orders is the CP's own orders: one placed entity by key (cp.Server).
// A member's Srg entity carries the state the CP last requested of it.
type Orders interface {
	PlacedEntity(logicalUP, typeName, id string) (*upv1.Entity, bool)
}

// Serving is the member that serves a group: the one definition every
// reader on the CP takes (ADR 0067 point 7; research/
// switchover-readiness.md SWR-18, SWR-19; context/design/
// access-handover-and-srg.md "Readiness"). The access reconciler's
// hold, the Promoter's triggers and the pipeline core's replies, punt
// drop, load and accounting member all ask here, so a group's control
// traffic leaves through the member that holds the active role and
// never through one the configuration names and the CP has not
// activated (TR-459 4.5.47.2: the new member is activated first and
// the old one demoted after it confirms; between the two the old one
// serves). It lives here, over the contract's entities, because the
// access component and the pipeline core both read it and neither
// imports the other.
//
// It is the configured active member when the CP has requested it
// ACTIVE, else the member the CP has requested ACTIVE and not yet
// BACKUP, in the members' order. The two differ while a switchover
// onto a member that is not ready is held (the reconciler requested
// nothing), and for the moment between a commit and its reconcile.
// With no member requested ACTIVE the configured one stands: a group
// not placed yet, and track-logical-port, where every member is asked
// to track and the leaf is all the CP has.
//
// The answer is the CP's own word, never a member's report: the
// orders are journaled with the rest of the placed state, so a CP that
// restarts or takes over serves each group through the same member as
// its predecessor before any member has reported (rule 10), and no
// ordering between a member's punts on the CPRi and its reports on the
// SCi can change it. Nil orders, a reader of a candidate tree, takes
// the configured member.
func Serving(orders Orders, group, configured string, members []string, tracking bool) string {
	if orders == nil || tracking {
		return configured
	}
	if requestedActive(orders, configured, group) {
		return configured
	}
	for _, up := range members {
		if up != configured && requestedActive(orders, up, group) {
			return up
		}
	}
	return configured
}

func requestedActive(orders Orders, up, group string) bool {
	if up == "" {
		return false
	}
	e, ok := orders.PlacedEntity(up, "srg", group)
	return ok && e.GetSrg().GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
}
