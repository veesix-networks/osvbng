// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func treeEntity(p *upv1.PortScheduler) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_PortScheduler{PortScheduler: p}}
}

func threeTierTree() *upv1.PortScheduler {
	return &upv1.PortScheduler{Id: "access0", RateBps: 8000000, BurstBytes: 16000, Groups: []*upv1.SvlanGroup{
		{Name: "olt-100", Svids: []*upv1.VlanRange{{Low: 100, High: 100}}, RateBps: 6000000, BurstBytes: 16000, Weight: 2},
		{Name: "olt-200", Svids: []*upv1.VlanRange{{Low: 200, High: 200}, {Low: 210, High: 219}}, RateBps: 3000000, BurstBytes: 16000, Weight: 1},
		{Name: "olt-300", Svids: []*upv1.VlanRange{{Low: 300, High: 300}}, Weight: 1}}}
}

func withHierarchy(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.QosScheduler, d.caps.Ipoe.QosHierarchy = true, true
	d.caps.Qos = &QosCapabilities{APIVersion: 1<<16 | 2, Policer: true, Scheduler: true, Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 16}
	d.mu.Unlock()
	return d, api
}

// QOS-24, QOS-41, QOS-42 (ADR 0060 points 5 and 8): a PortScheduler is
// one bng_qos_port_set on the port's handle, in kbps and bytes; the
// same entity again sends nothing; a changed rate is one more set; the
// deletion is one del and a second deletion nothing; a tree on a port
// the node has no device for is refused by name.
func TestPortSchedulerIsOneUpsert(t *testing.T) {
	d, api := withHierarchy(t)
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(threeTierTree())); err != nil {
		t.Fatal(err)
	}
	const set = "qos port set if=1 rate=8000/16000 groups=[6000/16000/2:100-100 3000/16000/1:200-200,210-219 0/0/1:300-300]"
	assertCalls(t, api.calls, []string{set})
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(threeTierTree())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{set})
	changed := threeTierTree()
	changed.Groups[1].RateBps = 2000000
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(changed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{set, "qos port set if=1 rate=8000/16000 groups=[6000/16000/2:100-100 2000/16000/1:200-200,210-219 0/0/1:300-300]"})
	api.calls = nil
	if err := d.DeleteEntity("port_scheduler", "access0"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("port_scheduler", "access0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"qos port del if=1"})
	other := threeTierTree()
	other.Id = "core9"
	if err := d.ApplyEntity("port_scheduler", "core9", treeEntity(other)); err == nil || !strings.Contains(err.Error(), `no device is bound to "core9"`) {
		t.Fatalf("unbound port: %v", err)
	}
	named := threeTierTree()
	named.Id = "other"
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(named)); err == nil || !strings.Contains(err.Error(), "names itself") {
		t.Fatalf("mismatched id: %v", err)
	}
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(nil)); err == nil {
		t.Fatal("an empty entity applied")
	}
}

// ADR 0060 points 5 and 8: the conversion refuses what the plugin
// cannot take, by name, and converts the rest once.
func TestPortTreeOfEntityConverts(t *testing.T) {
	caps := Capabilities{Qos: &QosCapabilities{Hierarchy: true, MaxSvlanGroups: 2, MaxSvlanRanges: 2},
		Ipoe: &IpoeCapabilities{QosHierarchy: true}}
	got, err := portTreeOfEntity(threeTierTree(), Capabilities{Qos: &QosCapabilities{Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 16}})
	if err != nil || got.RateKbps != 8000 || got.BurstBytes != 16000 || len(got.Groups) != 3 || got.Groups[1].Ranges[1] != (vlanRange{Low: 210, High: 219}) || got.Groups[2].RateKbps != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	cases := []struct {
		name string
		caps Capabilities
		edit func(p *upv1.PortScheduler)
		want string
	}{
		{"no hierarchy", Capabilities{Qos: &QosCapabilities{Hierarchy: false}}, func(*upv1.PortScheduler) {}, "does not advertise the hierarchy"},
		{"a session plugin without it", Capabilities{Qos: &QosCapabilities{Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 16}, Pppoe: &PppoeCapabilities{}}, func(*upv1.PortScheduler) {}, "does not advertise the hierarchy"},
		{"too many groups", caps, func(*upv1.PortScheduler) {}, "3 groups, the plugin holds 2 per port"},
		{"too many ranges", Capabilities{Qos: &QosCapabilities{Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 1}, Ipoe: &IpoeCapabilities{QosHierarchy: true}}, func(*upv1.PortScheduler) {}, "2 ranges, the plugin holds 1 per group"},
		{"no burst", caps, func(p *upv1.PortScheduler) { p.BurstBytes = 0; p.Groups = nil }, "port burst must be above zero"},
		{"zero weight", caps, func(p *upv1.PortScheduler) { p.Groups = p.Groups[:1]; p.Groups[0].Weight = 0 }, "weight must be above zero"},
		{"rate without burst", caps, func(p *upv1.PortScheduler) { p.Groups = p.Groups[:1]; p.Groups[0].BurstBytes = 0 }, "rate and burst go together"},
		{"no svid", caps, func(p *upv1.PortScheduler) { p.Groups = p.Groups[:1]; p.Groups[0].Svids = nil }, "no svid"},
		{"a range out of order", caps, func(p *upv1.PortScheduler) {
			p.Groups = p.Groups[:1]
			p.Groups[0].Svids = []*upv1.VlanRange{{Low: 200, High: 100}}
		}, "svids 200-100 is not a range"},
		{"a vid above 4094", caps, func(p *upv1.PortScheduler) {
			p.Groups = p.Groups[:1]
			p.Groups[0].Svids = []*upv1.VlanRange{{Low: 1, High: 4095}}
		}, "svids 1-4095"},
	}
	for _, c := range cases {
		p := threeTierTree()
		c.edit(p)
		if _, err := portTreeOfEntity(p, c.caps); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// UPS-12 (ADR 0022): a tree a live bng_qos holds is read into the
// mirror by the port's name, so the entity's re-assert sends nothing
// and its deletion is one del; a tree on an interface that is no port
// of ours is counted and left alone.
func TestPortTreesAreAdopted(t *testing.T) {
	api := stagedDataplane(t)
	api.portTrees = []portTreeDetail{
		{SwIfIndex: 1, Tree: portTreeArgs{RateKbps: 8000, BurstBytes: 16000, Groups: []svlanGroupArgs{
			{RateKbps: 6000, BurstBytes: 16000, Weight: 2, Ranges: []vlanRange{{100, 100}}},
			{RateKbps: 3000, BurstBytes: 16000, Weight: 1, Ranges: []vlanRange{{200, 200}, {210, 219}}},
			{Weight: 1, Ranges: []vlanRange{{300, 300}}}}}},
		{SwIfIndex: 9, Tree: portTreeArgs{RateKbps: 1, BurstBytes: 1}},
	}
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Ipoe.QosScheduler, d.caps.Ipoe.QosHierarchy = true, true
	d.caps.Qos = &QosCapabilities{APIVersion: 1<<16 | 2, Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 16}
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Unknown != 2 {
		t.Fatalf("report %+v", rep)
	}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	api.calls = nil
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(threeTierTree())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.DeleteEntity("port_scheduler", "access0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"qos port del if=1"})
}

// The refusals and failures around a tree: a changed port rate is one
// more set; a rate the plugin's kbps cannot hold, a port the node
// binds with a fault, an entity the conversion refuses, a dataplane
// that is not attached, and VPP refusing the set, the del or the dump
// each name what failed.
func TestPortSchedulerRefusalsAndFailures(t *testing.T) {
	d, api := withHierarchy(t)
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(threeTierTree())); err != nil {
		t.Fatal(err)
	}
	faster := threeTierTree()
	faster.RateBps = 10000000
	api.calls = nil
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(faster)); err != nil || len(api.calls) != 1 {
		t.Fatalf("rate change: %v %v", err, api.calls)
	}
	huge := threeTierTree()
	huge.RateBps = 1 << 63
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(huge)); err == nil || !strings.Contains(err.Error(), "port rate: rate") {
		t.Fatalf("a port rate past the plugin: %v", err)
	}
	huge = threeTierTree()
	huge.Groups[0].RateBps = 1 << 63
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(huge)); err == nil || !strings.Contains(err.Error(), "group olt-100 rate: rate") {
		t.Fatalf("a group rate past the plugin: %v", err)
	}
	zero := threeTierTree()
	zero.Groups[1].Weight = 0
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(zero)); err == nil || !strings.Contains(err.Error(), "port_scheduler access0: group olt-200: weight must be above zero") {
		t.Fatalf("a refused conversion: %v", err)
	}
	d.circuits.setPortFault("broken", "the device gave no address")
	broken := threeTierTree()
	broken.Id = "broken"
	if err := d.ApplyEntity("port_scheduler", "broken", treeEntity(broken)); err == nil || !strings.Contains(err.Error(), "port_scheduler broken: the device gave no address") {
		t.Fatalf("a faulted port: %v", err)
	}
	api.failNext = "qos port set"
	slower := threeTierTree()
	slower.RateBps = 4000000
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(slower)); err == nil || !strings.Contains(err.Error(), "port_scheduler access0: injected failure at qos port set") {
		t.Fatalf("vpp refusing the set: %v", err)
	}
	// The mirror kept the shape VPP holds, so the same entity is one
	// more set rather than nothing.
	api.calls = nil
	if err := d.ApplyEntity("port_scheduler", "access0", treeEntity(slower)); err != nil || len(api.calls) != 1 {
		t.Fatalf("after the refusal: %v %v", err, api.calls)
	}
	api.failNext = "qos port del"
	if err := d.DeleteEntity("port_scheduler", "access0"); err == nil || !strings.Contains(err.Error(), "port_scheduler access0: injected failure at qos port del") {
		t.Fatalf("vpp refusing the del: %v", err)
	}
	if _, had := d.circuits.portTree("access0"); !had {
		t.Fatal("the mirror forgot a tree VPP still holds")
	}

	// Not attached: the apply and the delete are refused before any
	// conversion of the mirror.
	off := New(slog.Default(), Config{}, map[uint32]string{1: "access0"})
	if err := off.establishPorts(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	off.mu.Lock()
	off.caps.Qos = d.caps.Qos
	off.caps.Ipoe = d.caps.Ipoe
	off.mu.Unlock()
	if err := off.ApplyEntity("port_scheduler", "access0", treeEntity(threeTierTree())); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("apply while detached: %v", err)
	}
	off.circuits.putPortTree("access0", portTreeArgs{RateKbps: 1, BurstBytes: 1})
	if err := off.DeleteEntity("port_scheduler", "access0"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("delete while detached: %v", err)
	}

	// The dump failing fails the adoption by name.
	failing := stagedDataplane(t)
	failing.failDump = "qos_ports"
	ad := adoptingDriver(map[string]string{"eth1": "access0"})
	ad.caps.Qos = &QosCapabilities{APIVersion: 1<<16 | 2, Hierarchy: true}
	if _, err := ad.adopt(context.Background(), failing); err == nil || !strings.Contains(err.Error(), "adopt: injected failure at qos_ports") {
		t.Fatalf("adopt with the dump failing: %v", err)
	}
}

// A tree the mirror holds for a port the node no longer binds (the
// port's device went between epochs) is forgotten with the port: the
// deletion sends nothing and succeeds.
func TestPortSchedulerOnAnUnboundPortIsForgotten(t *testing.T) {
	d, api := withHierarchy(t)
	d.circuits.putPortTree("ghost", portTreeArgs{RateKbps: 1, BurstBytes: 1})
	api.calls = nil
	if err := d.DeleteEntity("port_scheduler", "ghost"); err != nil {
		t.Fatal(err)
	}
	if _, had := d.circuits.portTree("ghost"); had || len(api.calls) != 0 {
		t.Fatalf("kept %v, calls %v", had, api.calls)
	}
}
