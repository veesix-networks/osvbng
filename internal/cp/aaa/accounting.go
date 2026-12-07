// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"slices"
	"sort"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The accounting dispatcher (ADR 0054 point 4): the pipeline holds one
// Accounting provider and the Service is it, routing every call to the
// sender whose selection the policy names. The lifecycle stays the
// core's (ADR 0033 point 3); the senders only send and acknowledge.

// AccountingProvider is one sender: the RADIUS provider for a policy
// that names an accounting group, the HTTP provider for one that names
// an accounting endpoint. Accounts is the dispatcher's question for the
// per-session calls; Plan answers enabled for the same policies.
type AccountingProvider interface {
	pipeline.Accounting
	Accounts(policy string) bool
}

// RegisterAccounting adds a sender, in the order Plan consults them.
func (s *Service) RegisterAccounting(p AccountingProvider) {
	s.accounting = append(s.accounting, p)
}

// Plan takes the first sender's enabled plan. A policy names at most
// one accounting selection across the modules (the http module's
// verifier), so the order never decides between two.
func (s *Service) Plan(sc *journalv1.SessionContext, acceptInterval uint32) pipeline.AccountingPlan {
	for _, p := range s.accounting {
		if plan := p.Plan(sc, acceptInterval); plan.Enabled {
			return plan
		}
	}
	return pipeline.AccountingPlan{}
}

// sender is the provider that accounts the record's policy; nil when
// none does, which a record whose state left NONE never is, since Plan
// found one at Commit and the policy's selections are captured there.
func (s *Service) sender(sc *journalv1.SessionContext) pipeline.Accounting {
	for _, p := range s.accounting {
		if p.Accounts(sc.GetAaaPolicy()) {
			return p
		}
	}
	return nil
}

func (s *Service) Start(sc *journalv1.SessionContext) {
	if p := s.sender(sc); p != nil {
		p.Start(sc)
	}
}

func (s *Service) Interim(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	if p := s.sender(sc); p != nil {
		p.Interim(sc, total)
	}
}

func (s *Service) Stop(sc *journalv1.SessionContext, total *upv1.SessionCounters) {
	if p := s.sender(sc); p != nil {
		p.Stop(sc, total)
	}
}

// On goes to every sender that lists the group (the RADIUS provider;
// the HTTP provider lists none, ADR 0054 point 1).
func (s *Service) On(group string) {
	for _, p := range s.accounting {
		if slices.Contains(p.Groups(), group) {
			p.On(group)
		}
	}
}

// Groups is the union, sorted, for the On of ADR 0033 point 8.
func (s *Service) Groups() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range s.accounting {
		for _, g := range p.Groups() {
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Drop reaches every sender: the operator's clear (ADR 0044 point 8)
// names the session, not the sender, and a sender without the record
// drops nothing.
func (s *Service) Drop(acctSessionID string) {
	for _, p := range s.accounting {
		p.Drop(acctSessionID)
	}
}
