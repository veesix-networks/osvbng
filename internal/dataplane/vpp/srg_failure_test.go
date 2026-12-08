// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// bng_srg can refuse any of the group's programming calls; a refusal
// at creation leaves no group behind, one in place or in a refresh
// surfaces as the entity error (ADR 0028 at the driver edge).
func TestSrgProgrammingFailures(t *testing.T) {
	fresh := func(t *testing.T) (*Driver, *fakeAPI) {
		d, api := newEntityDriver(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
		api.calls = nil
		return d, api
	}

	t.Run("create refusals roll back", func(t *testing.T) {
		d, api := fresh(t)
		api.failNext = "vmac"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")), "vmac")
		for _, fail := range []string{"gateway", "active=true"} {
			api.calls, api.failNext = nil, fail
			mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")), fail)
			if last := api.calls[len(api.calls)-1]; last != "srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=false" {
				t.Fatalf("after %s the last call was %q, want the group removed", fail, last)
			}
			if len(d.SrgStatuses()) != 0 {
				t.Fatal("failed group reported in status")
			}
		}
	})

	t.Run("in place refusals", func(t *testing.T) {
		d, api := fresh(t)
		mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1", "10.1.2.1"))
		// A gateway leaving the set is removed in place.
		api.calls = nil
		mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1"))
		assertCalls(t, api.calls, []string{"srg srg-1 gateway 10.1.2.1 add=false"})

		api.failNext = "gateway 10.1.1.1 add=false"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)), "gateway")
		api.failNext = "gateway 10.1.3.1 add=true"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1", "10.1.3.1")), "gateway")
		api.failNext = "active=true"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")), "active")
		if d.SrgStatuses()[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_BACKUP {
			t.Fatal("a refused activation changed the reported state")
		}
	})

	t.Run("delete refusal keeps the group", func(t *testing.T) {
		d, api := fresh(t)
		mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
		api.failNext = "add=false"
		mustFail(t, d.DeleteEntity("srg", "srg-1"), "srg srg-1")
		if len(d.SrgStatuses()) != 1 {
			t.Fatal("group forgotten although VPP still holds it")
		}
	})

	t.Run("membership refresh refusals", func(t *testing.T) {
		d, api := fresh(t)
		mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1"))
		second := qinqAC()
		second.GetAttachmentCircuit().Id = "ac-2"
		second.GetAttachmentCircuit().GetVlan().InnerVlan = 201
		for _, fail := range []string{"members=[101 102] add=true"} {
			api.failNext = fail
			mustFail(t, d.ApplyEntity("attachment_circuit", "ac-2", second), "srg srg-1")
			// The circuit itself is committed; only the group refresh
			// failed, and the next apply retries it from the start.
			if _, ok := d.circuits.circuitByAC("ac-2"); !ok {
				t.Fatal("circuit lost with the group refresh")
			}
		}
		api.calls = nil
		mustApply(t, d, "attachment_circuit", "ac-2", second)
		// One call, the plugin's upsert: the gateways and state it
		// holds are not re-sent (ADR 0047).
		assertCalls(t, api.calls, []string{"srg srg-1 vmac=02:00:5e:00:01:01 members=[101 102] add=true"})
	})

	// bng_l2gw's copy of the state (design/l2gw.md "The UP") is part of
	// the group's programming: refused at creation the group is removed,
	// refused on a state change the change is the entity's error.
	t.Run("l2gw group state refusals", func(t *testing.T) {
		d, api := withL2gw(t)
		mustApply(t, d, "attachment_circuit", "ac-1", qinqAC())
		api.calls, api.failNext = nil, "l2gw group srg-1 active=false"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)), "srg srg-1: injected failure")
		if last := api.calls[len(api.calls)-1]; last != "srg srg-1 vmac=02:00:5e:00:01:01 members=[101] add=false" {
			t.Fatalf("the last call was %q, want the group removed", last)
		}
		if len(d.SrgStatuses()) != 0 {
			t.Fatal("failed group reported in status")
		}
		mustApply(t, d, "srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP))
		if last := api.calls[len(api.calls)-1]; last != "l2gw group srg-1 active=false" {
			t.Fatalf("the group's state did not reach bng_l2gw: %q", last)
		}
		api.failNext = "l2gw group srg-1 active=true"
		mustFail(t, d.ApplyEntity("srg", "srg-1", srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE)), "srg srg-1: injected failure")
	})
}

// StatusReport carries the groups sorted by id whatever order they
// were applied in (R-33).
func TestSrgStatusesAreSortedById(t *testing.T) {
	d, _ := newEntityDriver(t)
	d.circuits.addParent(2, "access1", nil)
	for _, id := range []string{"srg-b", "srg-a", "srg-c"} {
		e := srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP)
		e.GetSrg().Id = id
		e.GetSrg().LogicalPorts = []string{"access1"}
		mustApply(t, d, "srg", id, e)
	}
	st := d.SrgStatuses()
	if len(st) != 3 || st[0].GetSrgId() != "srg-a" || st[1].GetSrgId() != "srg-b" || st[2].GetSrgId() != "srg-c" {
		t.Fatalf("statuses %v", st)
	}
}
