// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"log/slog"
	"slices"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

// What a session names (its NAT mapping) is ordered around the
// sessions outside a batch as inside one (applyRank,
// TestBatchAppliesItsMappingsTogetherBeforeItsSessions): a new
// dataplane life is given every mapping before the first session, and
// a sync's sweep ends the sessions, then their mappings, then what the
// mappings name.
func TestARestoreAndASweepOrderWhatSessionsName(t *testing.T) {
	// Two mappings are expected before any session: a session applied
	// ahead of them is kept as early.
	dp := newMappingDataplane(0, 2)
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	for _, e := range []*upv1.Entity{ipoeEntity("s-1", ""), mappingEntity("s-2", "100.64.0.2"), vrfEntity("vrf-1"),
		ipoeEntity("s-2", ""), mappingEntity("s-1", "100.64.0.1")} {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 2, 1); err != nil {
			t.Fatal(err)
		}
	}
	if applied, failed := a.restore(); applied != 5 || failed != 0 {
		t.Fatalf("restored %d, failed %d", applied, failed)
	}
	dp.mu.Lock()
	early, mapped := slices.Clone(dp.early), dp.applied
	dp.mu.Unlock()
	if len(early) != 0 || mapped != 2 || dp.Count() != 5 {
		t.Fatalf("sessions %v applied ahead of the mappings, %d mappings, %d entities held", early, mapped, dp.Count())
	}

	// A sync that re-asserted nothing sweeps all five.
	a.sweep(map[[2]string]bool{})
	if len(dp.deleted) != 5 || dp.deleted[4] != "vrf/vrf-1" {
		t.Fatalf("swept %v, want the sessions, the mappings and then the vrf", dp.deleted)
	}
	sessions, mappings := slices.Sorted(slices.Values(dp.deleted[:2])), slices.Sorted(slices.Values(dp.deleted[2:4]))
	if !slices.Equal(sessions, []string{"ipoe_session/s-1", "ipoe_session/s-2"}) || !slices.Equal(mappings, []string{"nat_mapping/s-1", "nat_mapping/s-2"}) {
		t.Fatalf("swept %v", dp.deleted)
	}
}

// osvbng #852: the devices the next launch binds are the latest the
// control plane sent for each port, a port held pending over its
// mirrored record: one that names other devices replaces them, one
// that names none takes the port's away, and a pending entity that is
// no port says nothing of any.
func TestAPendingPortsDevicesAreTheNextLaunchs(t *testing.T) {
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), m)
	port := func(name string, devices ...string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: &upv1.DataplanePort{Id: name, Name: name, Devices: devices}}}
	}
	for _, e := range []*upv1.Entity{port("access0", "ens4"), port("core0", "ens5"), port("lan0", "ens6")} {
		if err := m.Put("dataplane_port", e.GetDataplanePort().GetId(), e, 2, 1); err != nil {
			t.Fatal(err)
		}
	}
	a.mu.Lock()
	a.pending[[2]string{"dataplane_port", "access0"}] = &pendingEntity{entity: port("access0", "ens7", "ens8")}
	a.pending[[2]string{"dataplane_port", "core0"}] = &pendingEntity{entity: port("core0")}
	a.pending[[2]string{"vrf", "vrf-1"}] = &pendingEntity{entity: vrfEntity("vrf-1")}
	a.mu.Unlock()
	got := a.mirroredPortDevices()
	if len(got) != 2 || !slices.Equal(got["access0"], []string{"ens7", "ens8"}) || !slices.Equal(got["lan0"], []string{"ens6"}) {
		t.Fatalf("the next launch's devices: %v", got)
	}
}

// ADR 0134: a show of the load is answered by the dataplane itself,
// as its reply's own member and no JSON.
func TestTheLoadShowIsTheDataplanesAnswer(t *testing.T) {
	dp := NewMock()
	dp.Loaded = &upv1.DataplaneLoad{Workers: []*upv1.WorkerLoad{{Index: 0, Cpu: 3, PacketsPerPoll: 7}}}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.answerShow(&upv1.RoutingShowQuery{Id: "q-9", Kind: upv1.RoutingShowQuery_KIND_LOAD})
	reply := <-a.shows
	if reply.GetId() != "q-9" || reply.GetError() != "" || reply.GetJson() != "" || len(reply.GetLoad().GetWorkers()) != 1 || reply.GetLoad().GetWorkers()[0].GetCpu() != 3 {
		t.Fatalf("the reply: %v", reply)
	}
}
