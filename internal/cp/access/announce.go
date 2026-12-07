// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The group's announce (ADR 0044 point 8; design/operational-state.md
// "The operator's actions (#230)"): the SrgAnnounce Action the SCi
// carries (srg.proto), sent to every member whose last StatusReport
// holds the group ACTIVE; the member re-announces every gateway it
// holds for the group per encapsulation as at its activation (ADR
// 0037). A backup member gets nothing (rule 10: the announce follows
// the members' own reports, never the configured active member, which
// may not hold the group yet across a switchover). Only a member is
// placed the group and reports it, so the placed UPs are the
// candidates and the configuration is not read.

// Announcer is the association server's half: the Action on the
// member's stream.
type Announcer interface {
	Placer
	Announce(logicalUP, srgID string) error
}

// AnnounceAction serves
// access/resilience-groups/resilience-group[name]/announce.
func AnnounceAction(a Announcer) config.ActionHandler { return announceAction{a: a} }

type announceAction struct{ a Announcer }

func (announceAction) Action() config.Path {
	return append(append(config.Path(nil), groupsList...), config.Elem{Name: "announce"})
}

func (h announceAction) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	name := call.Path[2].Keys["name"]
	ups := h.a.PlacedUPs()
	sort.Strings(ups)
	sent := []string{}
	var errs []string
	for _, up := range ups {
		if st, ok := h.a.SrgOperational(up, name); !ok || st != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			continue
		}
		if err := h.a.Announce(up, name); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		sent = append(sent, up)
	}
	if len(sent) == 0 {
		if len(errs) > 0 {
			return nil, status.Errorf(codes.Unavailable, "group %s: %v", name, errs)
		}
		return nil, status.Errorf(codes.FailedPrecondition, "group %s: no member holds the group active", name)
	}
	return map[string]any{"announced-to": sent}, nil
}
