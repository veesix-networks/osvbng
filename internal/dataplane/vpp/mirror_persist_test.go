// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"net"
	"slices"
	"strings"
	"testing"
)

// ADR 0120 point 2: a mirrored interface with a tap of its own has one
// queue of it held, once, and a re-assert takes no second. A vlan
// uplink's device is a VLAN on its port's tap: the port's is held and
// the vlan's is not.
func TestAMirrorTapsCarrierIsHeld(t *testing.T) {
	d, _, k := mirrorDriver(t)
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if !slices.Equal(k.holding, []string{"ci-lo0"}) {
		t.Fatalf("held %v, want the loopback's tap once", k.holding)
	}
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10, "192.0.2.1/30"))
	if !slices.Equal(k.holding, []string{"ci-lo0", "access0"}) {
		t.Fatalf("held %v, want the vlan's port tap and never the vlan device", k.holding)
	}
}

// A carrier that cannot be held costs a link flap at the next restart,
// not the interface: the apply succeeds and the next reconcile tries
// again.
func TestAMirrorIsKeptWhenItsCarrierCannotBeHeld(t *testing.T) {
	d, _, k := mirrorDriver(t)
	k.failHold = true
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if len(k.holding) != 0 {
		t.Fatalf("held %v through a refusal", k.holding)
	}
	k.failHold = false
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if !slices.Equal(k.holding, []string{"ci-lo0"}) {
		t.Fatalf("held %v after the refusal passed", k.holding)
	}
}

// ADR 0120 point 11 and its amendment: a device follows its entity.
// The mirror turned off, or the interface deleted, closes the queue and
// removes the device linux-cp's pair delete leaves; a vlan uplink's
// goes first and its port's tap after the last one.
func TestADeviceIsRemovedWithItsMirror(t *testing.T) {
	d, _, k := mirrorDriver(t)
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	lo.GetCoreInterface().GetLoopback().KernelMirror = false
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if len(k.holding) != 0 || !slices.Equal(k.deleted, []string{"ci-lo0"}) {
		t.Fatalf("holding %v, deleted %v after the mirror was turned off", k.holding, k.deleted)
	}

	k.deleted = nil
	mustApply(t, d, "core_interface", "ci-core-1", mirroredVlan("ci-core-1", "access0", 10, "192.0.2.1/30"))
	if err := d.DeleteEntity("core_interface", "ci-core-1"); err != nil {
		t.Fatal(err)
	}
	if len(k.holding) != 0 || !slices.Equal(k.deleted, []string{"ci-core-1", "access0"}) {
		t.Fatalf("holding %v, deleted %v after the vlan uplink went", k.holding, k.deleted)
	}

	// A device the kernel will not remove is logged and the entity
	// still goes: the sweep of the next life removes it.
	k.failDelete = true
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if err := d.DeleteEntity("core_interface", "ci-lo0"); err != nil {
		t.Fatalf("a device that would not go kept its entity: %v", err)
	}
}

// The sweep after a restore removes the devices no interface of this
// life could own, and keeps a core interface's by its id, a port's by
// its role name, and everything when the namespace cannot be listed.
func TestSweepRemovesTheDevicesOfNoInterface(t *testing.T) {
	d, _, k := mirrorDriver(t)
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	k.devices = []string{"ci-lo0", "access0", "ci-gone", "ci-gone-2"}
	k.failDevices = true
	d.SweepMirrorDevices()
	if len(k.deleted) != 0 {
		t.Fatalf("swept %v from a namespace that could not be listed", k.deleted)
	}
	k.failDevices = false
	d.SweepMirrorDevices()
	if !slices.Equal(k.deleted, []string{"ci-gone", "ci-gone-2"}) {
		t.Fatalf("swept %v, want the two devices of no interface", k.deleted)
	}
	if !slices.Equal(k.devices, []string{"ci-lo0", "access0"}) {
		t.Fatalf("left %v", k.devices)
	}
	// A driver with no namespace sweeps nothing.
	bare, _ := newEntityDriver(t)
	bare.SweepMirrorDevices()
}

// A device that outlived the dataplane is brought back to the
// addresses its interface is configured with now: one removed from the
// configuration while VPP was away is taken off it, one still
// configured stays however the configuration spells it, and the
// device is read once a life, not on every re-assert.
func TestASurvivingDeviceLosesTheAddressesNoLongerConfigured(t *testing.T) {
	d, _, k := mirrorDriver(t)
	k.left = map[string][]string{"ci-lo0": {"10.255.0.1/32", "10.255.0.9/32", "2001:db8::1/128"}}
	lo := loopbackCI("", "10.255.0.1/32", "2001:DB8:0::1/128")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if !slices.Equal(k.addrsGone, []string{"ci-lo0 10.255.0.9/32"}) {
		t.Fatalf("removed %v, want the one address no longer configured", k.addrsGone)
	}
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if len(k.addrsGone) != 1 {
		t.Fatalf("a re-assert removed again: %v", k.addrsGone)
	}

	// A removal the kernel refuses refuses the interface by name.
	d2, _, k2 := mirrorDriver(t)
	k2.left = map[string][]string{"ci-lo0": {"10.255.0.9/32"}}
	k2.failAddrDel = true
	if err := d2.ApplyEntity("core_interface", "ci-lo0", lo); err == nil || !strings.Contains(err.Error(), "ci-lo0") {
		t.Fatalf("a stale address that would not go: %v", err)
	}
}

// ADR 0120 point 10: a loopback whose device outlived the last
// dataplane is made with the device's address, since VPP would number
// it by the order of creation and linux-cp would write that onto the
// device. With no device, or no mirror, VPP chooses.
func TestALoopbackTakesItsSurvivingDevicesAddress(t *testing.T) {
	d, api, k := mirrorDriver(t)
	k.macs = map[string]net.HardwareAddr{"ci-lo0": {0xde, 0xad, 0, 0, 0, 7}}
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo0", lo)
	if api.calls[0] != "create_loopback mac=de:ad:00:00:00:07 -> 101" {
		t.Fatalf("first call %q", api.calls[0])
	}
	api.calls = nil
	fresh := loopbackCI("", "10.255.0.2/32")
	fresh.GetCoreInterface().GetLoopback().KernelMirror = true
	mustApply(t, d, "core_interface", "ci-lo1", fresh)
	if api.calls[0] != "create_loopback -> 102" {
		t.Fatalf("a loopback with no device: %q", api.calls[0])
	}
	api.calls = nil
	k.macs["ci-lo2"] = net.HardwareAddr{0xde, 0xad, 0, 0, 0, 9}
	mustApply(t, d, "core_interface", "ci-lo2", loopbackCI("", "10.255.0.3/32"))
	if api.calls[0] != "create_loopback -> 103" {
		t.Fatalf("a loopback with no mirror: %q", api.calls[0])
	}
}
