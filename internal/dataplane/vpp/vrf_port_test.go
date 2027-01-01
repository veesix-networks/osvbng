// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// osvbng #1080: an untagged uplink is its port's own interface. Moved
// out of an instance that is then deleted, the port went on bound to
// that instance's table: the uplink's teardown left the binding, the
// instance's deletion forgot the table's number, and a number no
// instance has read as the default instance's, so the port's next
// uplink there saw no move to make. The uplink's teardown now hands
// the port back in the default table, and the uplink that follows in
// the default instance binds nothing.
func TestAnUntaggedUplinkLeavingAnInstanceReturnsItsPortToTheDefaultTable(t *testing.T) {
	d, api := newEntityDriver(t)
	vrf := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "op-a", Name: "op-a"}}}
	if err := d.ApplyEntity("vrf", "op-a", vrf); err != nil {
		t.Fatal(err)
	}
	uplink := func(id, vrfID string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
			Id: id, VrfId: vrfID,
			Kind:          &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: "access0"}},
			Ipv4Addresses: []string{"10.106.0.1/30"},
			Enabled:       true,
		}}}
	}
	api.calls = nil
	if err := d.ApplyEntity("core_interface", "up-vrf", uplink("up-vrf", "op-a")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"set_table 1 ip6=false table=1",
		"set_table 1 ip6=true table=1",
		"addr 1 10.106.0.1/30 add=true",
		"set_flags 1 up=true",
	})

	api.calls = nil
	if err := d.DeleteEntity("core_interface", "up-vrf"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"addr 1 del_all",
		"set_table 1 ip6=false table=0",
		"set_table 1 ip6=true table=0",
	})
	if err := d.DeleteEntity("vrf", "op-a"); err != nil {
		t.Fatalf("the instance is still held by its port: %v", err)
	}

	api.calls = nil
	if err := d.ApplyEntity("core_interface", "up-default", uplink("up-default", "")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"addr 1 10.106.0.1/30 add=true"})

	// A port VPP will not move back is said, and the uplink is still
	// the driver's to tear down again.
	if err := d.ApplyEntity("vrf", "op-b", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "op-b", Name: "op-b"}}}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("core_interface", "up-default"); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("core_interface", "up-b", uplink("up-b", "op-b")); err != nil {
		t.Fatal(err)
	}
	api.failNext = "set_table 1 ip6=false table=0"
	if err := d.DeleteEntity("core_interface", "up-b"); err == nil || !strings.Contains(err.Error(), "core_interface up-b") {
		t.Fatalf("a refused move back to the default table: %v", err)
	}
	if err := d.DeleteEntity("core_interface", "up-b"); err != nil {
		t.Fatalf("the teardown again: %v", err)
	}
	if err := d.ApplyEntity("core_interface", "up-default", uplink("up-default", "")); err != nil {
		t.Fatal(err)
	}

	// An uplink of the default instance leaving binds nothing either.
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "up-default"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"addr 1 del_all"})
}
