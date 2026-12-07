// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// SRG-13 (R-33, R-119, R-117): the member's group states ride every
// StatusReport, and a change in the dataplane is reported at once.
func TestSrgStatusesReachTheCp(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	dp := NewMock()
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1",
		OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_UP}})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "status with the group", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && len(st.GetSrgs()) == 1 &&
			st.GetSrgs()[0].GetOperationalState() == upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
	})

	// The dataplane flips the group: the driver's hook asks for a
	// report, and the CP sees ACTIVE without waiting for a sync.
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1",
		OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, Condition: upv1.SrgStatus_CONDITION_UP}})
	a.RequestStatus()
	waitFor(t, "status after the flip", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && len(st.GetSrgs()) == 1 &&
			st.GetSrgs()[0].GetOperationalState() == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE
	})
}

// ADR 0062 (design/cgnat.md "The counters and the operational state"):
// the NAT pools' counters ride every StatusReport under the pool's
// contract id.
func TestNatPoolStatusesReachTheCp(t *testing.T) {
	h := newHarness(t)
	dp := NewMock()
	dp.SetNatPoolStatuses([]*upv1.NatPoolStatus{{PoolId: "pool-1", Sessions: 42, MaxSessions: 1000000, Mappings: 3}})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "status with the pool", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && len(st.GetNatPools()) == 1 && st.GetNatPools()[0].GetPoolId() == "pool-1" &&
			st.GetNatPools()[0].GetSessions() == 42 && st.GetNatPools()[0].GetMappings() == 3
	})
}

// SRG-14 (R-35, R-117): the ports' links ride every StatusReport, and
// a link change is reported at once through the port callback.
func TestPortStatusesReachTheCp(t *testing.T) {
	h := newHarness(t)
	dp := NewMock()
	dp.SetPortStatuses([]*upv1.PortStatus{{Port: "access0", LinkUp: true}})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "status with the port up", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && len(st.GetPorts()) == 1 && st.GetPorts()[0].GetLinkUp()
	})
	dp.SetPortStatuses([]*upv1.PortStatus{{Port: "access0", LinkUp: false}})
	a.PortsChanged()
	waitFor(t, "status with the port down", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && len(st.GetPorts()) == 1 && !st.GetPorts()[0].GetLinkUp()
	})
}
