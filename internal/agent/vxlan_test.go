// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Contract v0.16 at the mock, as the VPP driver answers (design/
// vxlan.md "The UP"): it advertises TRANSPORT_VXLAN so a CP places
// terminators on the compose rig, holds them and the circuits inside,
// refuses a circuit inside a terminator it does not hold and a
// terminator once the transport is not advertised, and reports each
// terminator under its id beside the staged ports, up when it has a
// remote.
func TestMockHoldsTerminatorsWithTheDriversRefusals(t *testing.T) {
	m := NewMock()
	if !slices.Contains(m.Capabilities().GetTransports(), upv1.Transport_TRANSPORT_VXLAN) {
		t.Fatalf("the mock does not advertise the terminators it holds: %v", m.Capabilities())
	}
	err := m.ApplyEntity("attachment_circuit", "ac-1", vxlanCircuit("ac-1"))
	if err == nil || !strings.Contains(err.Error(), "vxlan_terminator \"vx-1\" not programmed") {
		t.Fatalf("circuit inside an absent terminator: %v", err)
	}
	for _, e := range []struct {
		typeName, id string
		entity       *upv1.Entity
	}{
		{"vxlan_terminator", "vx-1", terminator("vx-1")},
		{"attachment_circuit", "ac-1", vxlanCircuit("ac-1")},
		{"vxlan_terminator", "vx-2", &upv1.Entity{Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: &upv1.VxlanTerminator{Id: "vx-2"}}}},
	} {
		if err := m.ApplyEntity(e.typeName, e.id, e.entity); err != nil {
			t.Fatal(err)
		}
	}
	m.SetPortStatuses([]*upv1.PortStatus{{Port: "access0", LinkUp: true}})
	got := m.PortStatuses()
	if len(got) != 3 || got[0].GetPort() != "access0" || got[1].GetPort() != "vx-1" || !got[1].GetLinkUp() ||
		got[2].GetPort() != "vx-2" || got[2].GetLinkUp() {
		t.Fatalf("port statuses %v, want access0 as staged, vx-1 up, vx-2 with no remote down", got)
	}
	if err := m.DeleteEntity("vxlan_terminator", "vx-2"); err != nil {
		t.Fatal(err)
	}
	if got := m.PortStatuses(); len(got) != 2 {
		t.Fatalf("a deleted terminator is still reported: %v", got)
	}

	m.SetCapabilities(&upv1.Capabilities{Dataplane: "mock"})
	err = m.ApplyEntity("vxlan_terminator", "vx-3", terminator("vx-3"))
	if err == nil || !strings.Contains(err.Error(), "does not advertise TRANSPORT_VXLAN") {
		t.Fatalf("terminator without the transport: %v", err)
	}
}

// Contract v0.18 at the mock, as the VPP driver answers (design/l2gw.md
// "The UP"): a line rides an L2GW circuit applied before it, so one on
// a circuit that is no L2GW circuit is refused by name.
func TestMockRefusesALineOnACircuitThatIsNotL2gw(t *testing.T) {
	m := NewMock()
	if err := m.ApplyEntity("attachment_circuit", "ac-1", circuit("ac-1")); err != nil {
		t.Fatal(err)
	}
	line := &upv1.Entity{Kind: &upv1.Entity_L2GwCircuit{L2GwCircuit: &upv1.L2GwCircuit{Id: "line-1", AccessAcId: "ac-1"}}}
	err := m.ApplyEntity("l2gw_circuit", "line-1", line)
	if err == nil || !strings.Contains(err.Error(), "circuit \"ac-1\" is no L2GW circuit here") {
		t.Fatalf("a line on a circuit that is not L2GW: %v", err)
	}
}
