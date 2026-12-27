// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
)

const absent = "osvbng-test-absent"

// plainUser skips a case that asks the kernel for a change it grants
// root: on the test's own namespace that would be the host's devices
// and routes.
func plainUser(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("as root the kernel would make the change on the host")
	}
}

// The mirror's reads of the test's own namespace need no privilege: a
// device's hardware address and whether it exists, the addresses
// someone configured on it, and the devices of the kinds linux-cp
// makes. An absent device is an answer where the caller asks whether
// it exists and an error naming it where it must.
func TestTheMirrorsReadsOnOwnNamespace(t *testing.T) {
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if _, there, err := k.LinkMAC("lo"); err != nil || !there {
		t.Fatalf("lo is there: %v %v", there, err)
	}
	if _, there, err := k.LinkMAC(absent); err != nil || there {
		t.Fatalf("an absent device: %v %v", there, err)
	}
	// 127.0.0.1/8 is permanent and listed; fe80:: addresses and what a
	// router advertisement gave are not.
	have, err := k.ConfiguredAddresses("lo")
	if err != nil || !slices.Contains(have, "127.0.0.1/8") {
		t.Fatalf("lo's configured addresses: %v %v", have, err)
	}
	for _, a := range have {
		if p, err := netip.ParsePrefix(a); err != nil || p.Addr().IsLinkLocalUnicast() {
			t.Errorf("listed %q", a)
		}
	}
	if _, err := k.ConfiguredAddresses(absent); err == nil || !strings.Contains(err.Error(), absent) {
		t.Fatalf("the configured addresses of an absent interface: %v", err)
	}
	if devices, err := k.MirrorDevices(); err != nil || slices.Contains(devices, "lo") {
		t.Fatalf("the mirror's devices: %v %v", devices, err)
	}
	if routes, err := k.SubscriberRoutes(); err != nil {
		t.Fatalf("the subscriber routes: %v %v", routes, err)
	}
	if err := k.DeleteLink(absent); err != nil {
		t.Fatalf("deleting an absent device: %v", err)
	}
	if err := k.DeleteAddress(absent, "192.0.2.9/32"); err == nil || !strings.Contains(err.Error(), absent) {
		t.Fatalf("an address off an absent interface: %v", err)
	}
	if err := k.DeleteAddress("lo", "not an address"); err == nil || !strings.Contains(err.Error(), "not an address") {
		t.Fatalf("a bad address: %v", err)
	}
}

// What the mirror changes is refused to a plain user by the kernel,
// and each refusal is reported with the device, the address or the
// route it was for, never hidden.
func TestTheMirrorsChangesAreRefusedByName(t *testing.T) {
	plainUser(t)
	k, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	// A host with no tun device refuses one step earlier.
	if _, err := k.HoldTap(absent); err == nil || !strings.Contains(err.Error(), "tap "+absent+": attach a queue") && !strings.Contains(err.Error(), "/dev/net/tun") {
		t.Fatalf("holding a tap: %v", err)
	}
	if err := k.DeleteLink("lo"); err == nil || !strings.Contains(err.Error(), "delete link lo") {
		t.Fatalf("deleting lo: %v", err)
	}
	if err := k.DeleteAddress("lo", "127.0.0.1/8"); err == nil || !strings.Contains(err.Error(), "interface lo: remove address 127.0.0.1/8") {
		t.Fatalf("an address off lo: %v", err)
	}
	route := SubscriberRoute{Table: MainTable, Prefix: netip.MustParsePrefix("198.51.100.7/32"), Tag: 7}
	if err := k.SetSubscriberRoute(route); err == nil || !strings.Contains(err.Error(), "subscriber route 198.51.100.7/32 table") {
		t.Fatalf("a subscriber route: %v", err)
	}
	if err := k.DeleteSubscriberRoute(route); err == nil || !strings.Contains(err.Error(), "subscriber route 198.51.100.7/32 table") {
		t.Fatalf("a subscriber route's removal: %v", err)
	}
}

// osvbng #939: what GiveUpRoCE asks the kernel, on a host with no
// such card. The kernel that does not have the device says so to each
// question, and what the host has on an interface is read from the
// interface itself: lo has an address, and an interface that is not
// there is an error.
func TestRoCEAsksTheKernel(t *testing.T) {
	const pci = "0000:ff:1f.7"
	if on, err := KeepsRoCE(pci); err == nil {
		t.Fatalf("a device that is not there keeps RoCE: %v", on)
	}
	if use, err := netdevUse("lo"); err != nil || !strings.Contains(use, "the interface lo has the address 127.0.0.1") {
		t.Fatalf("what the host has on lo: %q %v", use, err)
	}
	if _, err := netdevUse(absent); err == nil {
		t.Fatal("an absent interface is in no use and no error")
	}
	if err := netdevUp(absent); err == nil {
		t.Fatal("an absent interface was brought up")
	}
	plainUser(t)
	if err := roceSet(pci, false); err == nil {
		t.Fatal("a device that is not there took the setting")
	}
	if err := devlinkReload(pci); err == nil {
		t.Fatal("a device that is not there was reloaded")
	}
	// lo is up already: the kernel refuses a plain user the change all
	// the same.
	if err := netdevUp("lo"); err == nil {
		t.Fatal("a plain user brought lo up")
	}
}

// osvbng #992: an interface that is not there is an error naming it,
// and the kernel refuses a plain user the change, by the interface's
// name, where the interface is not in all-multicast already.
func TestAllMulticastAsksTheKernel(t *testing.T) {
	if _, err := SetAllMulticast(absent); err == nil || !strings.Contains(err.Error(), "interface "+absent) {
		t.Fatalf("an absent interface: %v", err)
	}
	plainUser(t)
	did, err := SetAllMulticast("lo")
	if did || (err != nil && !strings.Contains(err.Error(), "interface lo: all-multicast")) {
		t.Fatalf("lo: did %v, %v", did, err)
	}
}
