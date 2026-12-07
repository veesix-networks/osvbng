// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"errors"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// NewStateProvider fills the pppoe block of the subscribers tree
// (osvbng-pppoe's augment) from the evidence arm the frontend put on the
// session context: what discovery and the PPP phases said, the same
// on every member of the group (rule 5: the SESSION_ID and the
// Interface-Identifiers are the record's, not a dataplane's). Absent
// for a session of another protocol (design/operational-state.md "The
// subscribers tree").
func NewStateProvider(core pipeline.Records) config.StateProvider { return evidenceProvider{core} }

type evidenceProvider struct{ core pipeline.Records }

func (evidenceProvider) Prefix() config.Path { return pipeline.SubscribersPath }

func (ep evidenceProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	return pipeline.Blocks(ep.core, prefix, v, func(r pipeline.Record) map[string]any {
		e := r.Context.GetPppoe()
		if e == nil {
			return nil
		}
		obj := map[string]any{
			"session-id":    e.GetSessionId(),
			"local-mru":     e.GetLocalMru(),
			"peer-mru":      e.GetPeerMru(),
			"local-magic":   e.GetLocalMagic(),
			"peer-magic":    e.GetPeerMagic(),
			"ipcp-opened":   e.GetIpcpOpened(),
			"ipv6cp-opened": e.GetIpv6CpOpened(),
		}
		for name, val := range map[string]string{
			"profile":                 e.GetProfile(),
			"service-name":            e.GetServiceName(),
			"host-uniq":               e.GetHostUniq(),
			"agent-circuit-id":        e.GetAgentCircuitId(),
			"agent-remote-id":         e.GetAgentRemoteId(),
			"authentication-protocol": e.GetAuthenticationProtocol(),
			"authentication-outcome":  e.GetAuthenticationOutcome(),
			"local-interface-id":      e.GetLocalInterfaceId(),
			"peer-interface-id":       e.GetPeerInterfaceId(),
		} {
			// An empty value is not in use and stays absent; the
			// interface ids and the enumerations would refuse it (OS-20).
			if val != "" {
				obj[name] = val
			}
		}
		return map[string]any{"pppoe": obj}
	})
}

// The frontend's own state (ADR 0044 point 7, OS-38): pppoe/statistics/
// state/counters from the closed set the frontend counts by leaf name,
// pppoe/drops from the open-ended reasons.
var pppoeRoot = config.MustParsePath("/subscriber-management/pppoe")

// StateProvider serves the frontend's own subtree.
func (f *Frontend) StateProvider() config.StateProvider { return statisticsProvider{f} }

type statisticsProvider struct{ f *Frontend }

func (statisticsProvider) Prefix() config.Path { return pppoeRoot }

func (sp statisticsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	counts, drops := sp.f.snapshot()
	return errors.Join(
		v.Merge(pipeline.StatisticsPath(pppoeRoot), map[string]any{"counters": pipeline.Counters(counts)}),
		pipeline.MergeDrops(v, pppoeRoot, drops),
	)
}
