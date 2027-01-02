// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"errors"
	"slices"
	"strings"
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

// A VRF whose id Linux cannot hold as a device name is FRR's under its
// device's name, which is made from the device's table on this node
// (kernelnet.VrfDevice, osvbng #1097): the file, the shows and the
// removal all name it so, and the driver reports it by its id. Its
// name is never guessed: with no device listed it is left out.
func TestAVrfOfALongNameIsNamedToFRRByItsDevice(t *testing.T) {
	const long = "CUSTOMER-MPLS-MGMT-A"
	d, f, _ := testDriver(t)
	instance := &upv1.RoutingInstance{Id: long, VrfId: long, RouterId: "10.254.3.1", Bgp: &upv1.Bgp{Asn: 65000}}
	mustApply(t, d.st, "routing_instance", long, instance)
	mustApply(t, d.st, "ospf_instance", long, &upv1.OspfInstance{Id: long, VrfId: long, RouterId: "10.254.3.1"})

	// No namespace to ask: the device's name is not known.
	d.dirty = true
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if c := conf(t, d); strings.Contains(c, "vrf ") {
		t.Fatalf("a vrf was rendered with no device to name it by:\n%s", c)
	}
	if _, err := d.Show(context.Background(), &upv1.RoutingShowQuery{InstanceId: long, Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY}); err == nil || !strings.Contains(err.Error(), "is not present") {
		t.Fatalf("a show of a vrf with no device: %v", err)
	}
	if reason, ok := d.vrfConvergence(long, waits{ospf: true}); !ok || reason != "its vrf device is not present" {
		t.Fatalf("convergence of a vrf with no device: %q %v", reason, ok)
	}

	devices := map[string]uint32{long: 1001}
	d.kn = vrfList{vrfs: devices}
	d.dirty = true
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("the instance: %v, dirty %t", err, d.Dirty())
	}
	c := conf(t, d)
	if !strings.Contains(c, "router bgp 65000 vrf _vrf1001\n") || !strings.Contains(c, "router ospf vrf _vrf1001\n") || strings.Contains(c, long) {
		t.Fatalf("the vrf is not named by its device:\n%s", c)
	}
	f.runs = nil
	if _, err := d.Show(context.Background(), &upv1.RoutingShowQuery{InstanceId: long, Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.commands(), "vtysh -c show bgp vrf _vrf1001 summary json") {
		t.Fatalf("the show did not name the device: %v", f.commands())
	}
	if t1001 := d.tables()[long]; t1001 != 1001 {
		t.Fatalf("the vrf's table is not reported by its id: %v", d.tables())
	}

	// It leaves: FRR's node is the device's name, and goes with it.
	if err := d.DeleteEntity("routing_instance", long); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("ospf_instance", long); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err != nil || !d.Dirty() {
		t.Fatalf("left with its device present: %v, dirty %t", err, d.Dirty())
	}
	delete(devices, long)
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("the removal: %v, dirty %t", err, d.Dirty())
	}
	if !slices.Contains(f.commands(), "vtysh -c configure terminal -c no vrf _vrf1001") {
		t.Fatalf("the removal did not name the device: %v", f.commands())
	}
}

// A policy that matches the instance a route leaked from names it as
// FRR does, and keeps its match when that instance has no device yet.
func TestASourceInstanceOfALongNameIsMatchedByItsDevice(t *testing.T) {
	const long = "CUSTOMER-MPLS-MGMT-A"
	s := newState()
	mustApply(t, s, "route_policy", "leak", &upv1.RoutePolicy{Id: "leak", Name: "leak", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, Action: upv1.PolicyAction_POLICY_ACTION_DENY, MatchSourceNetworkInstance: long}}})
	if c := render(s, nil).conf; !strings.Contains(c, " match source-vrf _vrf0\n") {
		t.Fatalf("the match was not kept for an instance with no device:\n%s", c)
	}
	s.tables = map[string]uint32{long: 1001}
	if c := render(s, nil).conf; !strings.Contains(c, " match source-vrf _vrf1001\n") {
		t.Fatalf("the source instance is not matched by its device:\n%s", c)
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
