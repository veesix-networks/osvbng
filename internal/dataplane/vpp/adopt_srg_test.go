// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"net"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0022 applied to the Srg entity: a group VPP already holds is
// adopted with its members, gateways and state, so the mirror's
// re-apply programs nothing and the virtual MAC never leaves the port
// across an agent restart (the agent-kill case of tests/02-recovery).
func TestAdoptionRebuildsGroupsAndReapplyIsFree(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	vmac, _ := net.ParseMAC("02:00:5e:00:01:01")
	api.srgs = []srgDetail{{name: "srg-1", vmac: vmac, active: true}}
	api.srgMembers = map[string][]uint32{"srg-1": {5}}
	api.srgGateways = map[string][]string{"srg-1": {"10.1.1.1"}}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Groups != 1 || len(api.calls) != 0 {
		t.Fatalf("report %+v, calls %v", rep, api.calls)
	}
	if mac, err := d.injectSourceMAC("access0", ""); err != nil || mac.String() != "02:00:5e:00:01:01" {
		t.Fatalf("adopted group not active on its port: %v %v", mac, err)
	}
	st := d.SrgStatuses()
	if len(st) != 1 || st[0].GetSrgId() != "srg-1" || st[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("status %v", st)
	}

	// The mirror re-applies the group as the CP asserted it: nothing
	// to program.
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("re-apply after adoption programmed: %v", api.calls)
	}

	// A switchover request after adoption is the one flag flip.
	if err := d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"srg srg-1 active=false"})
	if mac, err := d.injectSourceMAC("access0", ""); err != nil || mac.String() != "02:fe:00:00:00:01" {
		t.Fatalf("backup group still lends its MAC: %v %v", mac, err)
	}
}
