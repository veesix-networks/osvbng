// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The operator's dataplane restart (ADR 0049;
// research/up-dataplane-restart.md DPR-1 to DPR-6): the step that
// realizes a staged launch setting (ADR 0048 point 8, ADR 0022 point
// 3). The refusal reads the UP's own last report and what is placed on
// it, never the configured active member, which may not hold a group
// yet across a switchover (rule 10): a UP forwards when it reports a
// group ACTIVE or holds a circuit outside every group placed on it,
// the two cases forwarding-member names.

// Restarter is the association server's half: what the state reads,
// what is placed on the UP, and the Action on its stream.
type Restarter interface {
	Source
	PlacedEntities(logicalUP string) []*upv1.Entity
	RestartDataplane(logicalUP string) error
}

// RestartAction serves user-planes/user-plane[name]/restart-dataplane.
func RestartAction(r Restarter) config.ActionHandler { return restartAction{r: r} }

type restartAction struct{ r Restarter }

func (restartAction) Action() config.Path {
	return append(append(config.Path(nil), listPath...), config.Elem{Name: "restart-dataplane"})
}

// restartPoll is how often the handler reads the UP's last report for
// the new dataplane life; a variable so a test need not wait.
var restartPoll = 100 * time.Millisecond

func (h restartAction) Invoke(ctx context.Context, call config.ActionCall) (map[string]any, error) {
	name := call.Path[1].Keys["name"]
	if !h.r.Associated(name) {
		return nil, status.Errorf(codes.Unavailable, "%s is not associated", name)
	}
	// DPR-3: the Action is never acknowledged, so a UP that cannot
	// restart its dataplane is refused here, by its Hello.
	if caps, _ := h.r.Capabilities(name); !caps.GetDataplaneRestart() {
		return nil, status.Errorf(codes.FailedPrecondition, "%s does not restart its dataplane (its agent does not launch it)", name)
	}
	report := h.r.UpStatus(name)
	if call.Input["acknowledge-disruption"] != "true" {
		if what := forwards(report, h.r.PlacedEntities(name)); what != "" {
			return nil, status.Errorf(codes.FailedPrecondition,
				"%s forwards (%s): switch its groups to another member first, or acknowledge the disruption", name, what)
		}
	}
	before := report.GetDataplaneEpoch()
	if err := h.r.RestartDataplane(name); err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	// DPR-6: the outcome is the UP's report of a newer life.
	tick := time.NewTicker(restartPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, status.Errorf(codes.DeadlineExceeded, "%s reported no new dataplane life after epoch %d: its log says what it refused, or what the new dataplane failed at", name, before)
		case <-tick.C:
		}
		if st := h.r.UpStatus(name); st.GetDataplaneEpoch() > before {
			return map[string]any{"dataplane-epoch": st.GetDataplaneEpoch(),
				"pending-dataplane-restart": st.GetDataplaneRestartPending()}, nil
		}
	}
}

// forwards names what a UP carries that a restart would stop (DPR-2):
// the groups its report holds ACTIVE and the circuits whose parent no
// group placed on it lists; empty when it carries nothing.
func forwards(report *upv1.StatusReport, placed []*upv1.Entity) string {
	var active []string
	for _, s := range report.GetSrgs() {
		if s.GetOperationalState() == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			active = append(active, s.GetSrgId())
		}
	}
	grouped := map[string]bool{}
	for _, e := range placed {
		for _, p := range e.GetSrg().GetLogicalPorts() {
			grouped[p] = true
		}
	}
	var ungrouped []string
	for _, e := range placed {
		if ac := e.GetAttachmentCircuit(); ac != nil && !grouped[contract.CircuitParent(ac)] {
			ungrouped = append(ungrouped, ac.GetId())
		}
	}
	sort.Strings(active)
	sort.Strings(ungrouped)
	var parts []string
	if len(active) > 0 {
		parts = append(parts, "resilience groups active: "+strings.Join(active, ", "))
	}
	if len(ungrouped) > 0 {
		parts = append(parts, "circuits in no group: "+strings.Join(ungrouped, ", "))
	}
	return strings.Join(parts, "; ")
}
