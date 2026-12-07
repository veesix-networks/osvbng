// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0044 point 8 on the UP: the SrgAnnounce Action reaches the
// dataplane's AnnounceSrg off the stream loop; a group the dataplane
// does not hold active is refused there and logged, an Action of no
// known kind is ignored, and neither ends the association.
func TestSrgAnnounceActionReachesTheDataplane(t *testing.T) {
	dp := NewMock()
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE},
		{SrgId: "srg-2", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	act := func(id, srg string) *upv1.CpMessage {
		return &upv1.CpMessage{Kind: &upv1.CpMessage_Action{Action: &upv1.Action{Id: id,
			Kind: &upv1.Action_SrgAnnounce{SrgAnnounce: &upv1.SrgAnnounce{SrgId: srg}}}}}
	}
	runScript(t, a, 0, []*upv1.CpMessage{welcome(), act("a1", "srg-1"), act("a2", "srg-2"),
		{Kind: &upv1.CpMessage_Action{Action: &upv1.Action{Id: "a3"}}}})
	waitFor(t, "the announce", func() bool { return len(dp.Announced()) == 1 })
	if got := dp.Announced(); got[0] != "srg-1" {
		t.Fatalf("announced %v", got)
	}
}

// restartDP counts the restarts it was asked for, as the VPP driver
// would stop its process.
type restartDP struct {
	*Mock
	mu       sync.Mutex
	restarts int
}

func (d *restartDP) RestartDataplane(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restarts++
	return nil
}

func (d *restartDP) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.restarts
}

// ADR 0049 point 4 on the UP: the DataplaneRestart Action reaches the
// dataplane's RestartDataplane off the stream loop, and the mock's
// refusal is a log line that leaves the association up (DPR-3, DPR-4).
func TestDataplaneRestartActionReachesTheDataplane(t *testing.T) {
	restart := &upv1.CpMessage{Kind: &upv1.CpMessage_Action{Action: &upv1.Action{Id: "r1",
		Kind: &upv1.Action_DataplaneRestart{DataplaneRestart: &upv1.DataplaneRestart{}}}}}
	dp := &restartDP{Mock: NewMock()}
	runScript(t, New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t)), 0, []*upv1.CpMessage{welcome(), restart})
	waitFor(t, "the restart", func() bool { return dp.count() == 1 })

	m := NewMock()
	if err := m.RestartDataplane(context.Background()); !errors.Is(err, ErrNoLaunchSettings) {
		t.Fatalf("mock restart: %v", err)
	}
	runScript(t, New(slog.Default(), "node-1", "up-lab-1", m, testMirror(t)), 0, []*upv1.CpMessage{welcome(), restart})
}
