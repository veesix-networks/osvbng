// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The accounting clear (ADR 0044 point 8; design/operational-state.md
// "The operator's actions (#230)"): the action node is this module's
// (the accounting block it augments onto the subscriber's state), the
// record's transition is the core's (Pipeline.ClearAccounting) and the
// queue the record leaves is the provider's (Drop).

// AccountingClearer is the core's half: the record's transition.
type AccountingClearer interface {
	ClearAccounting(id string) (dropped string, err error)
}

// ClearAccountingAction serves
// subscribers/subscriber[id]/state/accounting/clear.
func ClearAccountingAction(core AccountingClearer) config.ActionHandler { return clearAccounting{core} }

type clearAccounting struct{ core AccountingClearer }

func (clearAccounting) Action() config.Path {
	return append(append(config.Path(nil), pipeline.SubscribersPath...),
		config.Elem{Name: "subscriber"}, config.Elem{Name: "state"}, config.Elem{Name: "accounting"}, config.Elem{Name: "clear"})
}

func (a clearAccounting) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	dropped, err := a.core.ClearAccounting(call.Path[2].Keys["id"])
	if err != nil {
		return nil, pipeline.ActionStatus(err)
	}
	return map[string]any{"dropped": dropped}, nil
}

// Drop implements pipeline.Accounting: every queued record of the
// session goes; one in flight finishes on its own goroutine and its
// acknowledgement is stale to the core (the record is gone or no
// longer START_PENDING), counted there.
func (pr *Provider) Drop(acctSessionID string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	n := 0
	for _, kind := range []pipeline.AckKind{pipeline.AckStart, pipeline.AckInterim, pipeline.AckStop} {
		if _, ok := pr.queue[queueKey(kind, acctSessionID)]; ok {
			delete(pr.queue, queueKey(kind, acctSessionID))
			n++
		}
	}
	pr.log.Info("radius accounting records dropped", "acct_session_id", acctSessionID, "records", n)
}
