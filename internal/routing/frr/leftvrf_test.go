// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"errors"
	"slices"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// osvbng #1075: FRR makes a `vrf` node for a VRF a process runs in and
// keeps it when the process leaves, and it refuses `no vrf` while the
// VRF's device exists. The reload that drops the instance comes before
// the Vrf entity's deletion removes the device, so the node stayed:
// `show vrf` read "inactive (configured)" until a user plane restart.
// The driver stays dirty for a VRF that left, and the commit after its
// device has gone removes the node; a VRF configured again first is
// left alone, and a refusal or a namespace that cannot be listed keeps
// the driver waiting.
func TestAVrfThatLeftIsRemovedFromFRROnceItsDeviceIsGone(t *testing.T) {
	d, f, _ := testDriver(t)
	devices := map[string]uint32{"biz": 3}
	d.kn = vrfList{vrfs: devices}
	instance := &upv1.RoutingInstance{Id: "biz", VrfId: "biz", RouterId: "10.254.3.1", Bgp: &upv1.Bgp{Asn: 65000}}
	drops := func() int {
		n := 0
		for _, c := range f.commands() {
			if c == "vtysh -c configure terminal -c no vrf biz" {
				n++
			}
		}
		return n
	}
	mustApply(t, d.st, "routing_instance", "biz", instance)
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("the instance: %v, dirty %t", err, d.Dirty())
	}

	// The instance leaves with its device still there: FRR is not asked
	// yet, and the driver waits.
	if err := d.DeleteEntity("routing_instance", "biz"); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err != nil || !d.Dirty() || drops() != 0 {
		t.Fatalf("left with its device present: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}
	// A commit that changes nothing still asks nothing while it is there.
	if err := d.Commit(); err != nil || !d.Dirty() || drops() != 0 {
		t.Fatalf("an unchanged commit: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}

	// The namespace cannot be listed: still waiting.
	d.kn = vrfList{err: errors.New("netlink away")}
	if err := d.Commit(); err != nil || !d.Dirty() || drops() != 0 {
		t.Fatalf("an unlisted namespace: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}

	// The device is gone and FRR refuses once: asked, still waiting.
	delete(devices, "biz")
	d.kn = vrfList{vrfs: devices}
	f.fail["vtysh configure terminal"] = true
	if err := d.Commit(); err != nil || !d.Dirty() || drops() != 1 {
		t.Fatalf("a refused removal: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}
	// vtysh may say a refusal on its output and still exit zero.
	f.fail["vtysh configure terminal"] = false
	f.answers["vtysh configure terminal"] = "% Only inactive VRFs can be deleted"
	if err := d.Commit(); err != nil || !d.Dirty() || drops() != 2 {
		t.Fatalf("a removal refused on the output: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}
	f.answers["vtysh configure terminal"] = ""
	if err := d.Commit(); err != nil || d.Dirty() || drops() != 3 {
		t.Fatalf("the removal: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}
	// And once only.
	if err := d.Commit(); err != nil || d.Dirty() || drops() != 3 {
		t.Fatalf("after the removal: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}

	// A VRF that leaves and is configured again before its device goes
	// keeps its node: it is the new instance's.
	devices["biz"] = 3
	mustApply(t, d.st, "routing_instance", "biz", instance)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("routing_instance", "biz"); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err != nil || !d.Dirty() {
		t.Fatalf("left again: %v, dirty %t", err, d.Dirty())
	}
	mustApply(t, d.st, "routing_instance", "biz", instance)
	if err := d.Commit(); err != nil || d.Dirty() || drops() != 3 {
		t.Fatalf("configured again: %v, dirty %t, drops %d", err, d.Dirty(), drops())
	}
	if !slices.Contains(f.commands(), "vtysh -c configure terminal -c no vrf biz") {
		t.Fatal("the removal was never sent")
	}
}

// One batch deletes a VRF's device before the commit that drops its
// instance, so frr-reload's own `no vrf` already removed the node and
// FRR answers the driver's that nothing changed. That is the removal
// done, not a refusal: 1.3.1 read it as one and asked every tick for
// good, the driver never clean again.
func TestAVrfFRRAlreadyDroppedIsNotAskedForAgain(t *testing.T) {
	d, f, _ := testDriver(t)
	devices := map[string]uint32{"biz": 3}
	d.kn = vrfList{vrfs: devices}
	mustApply(t, d.st, "routing_instance", "biz", &upv1.RoutingInstance{Id: "biz", VrfId: "biz", RouterId: "10.254.3.1", Bgp: &upv1.Bgp{Asn: 65000}})
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("the instance: %v, dirty %t", err, d.Dirty())
	}
	delete(devices, "biz")
	if err := d.DeleteEntity("routing_instance", "biz"); err != nil {
		t.Fatal(err)
	}
	f.answers["vtysh configure terminal"] = "% Configuration applied with notes:\nNo changes found to be committed!"
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("a node FRR no longer holds: %v, dirty %t", err, d.Dirty())
	}
	f.runs = nil
	if err := d.Commit(); err != nil || len(f.runs) != 0 {
		t.Fatalf("asked again: %v, %v", err, f.commands())
	}
}
