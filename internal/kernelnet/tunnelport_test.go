// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// fakeLinks stands in for the kernel's link table.
func fakeLinks(t *testing.T, have map[string]netlink.Link, addErr, upErr error) (added *[]netlink.Link, up *[]string) {
	t.Helper()
	added, up = &[]netlink.Link{}, &[]string{}
	byName, add, setUp := linkByName, linkAdd, linkSetUp
	t.Cleanup(func() { linkByName, linkAdd, linkSetUp = byName, add, setUp })
	linkByName = func(name string) (netlink.Link, error) {
		if l, ok := have[name]; ok {
			return l, nil
		}
		return nil, netlink.LinkNotFoundError{}
	}
	linkAdd = func(l netlink.Link) error {
		if addErr != nil {
			return addErr
		}
		*added = append(*added, l)
		return nil
	}
	linkSetUp = func(l netlink.Link) error {
		*up = append(*up, l.Attrs().Name)
		return upErr
	}
	return added, up
}

// L2TP-SPREAD-5: the kernel is given UDP port 1701 for the cards by a
// vxlan device of that destination port, brought up.
func TestRegisterL2TPPortMakesAVxlanDeviceOnPort1701AndBringsItUp(t *testing.T) {
	added, up := fakeLinks(t, map[string]netlink.Link{}, nil, nil)
	if err := RegisterL2TPPort(); err != nil {
		t.Fatal(err)
	}
	if len(*added) != 1 {
		t.Fatalf("%d devices made, want one", len(*added))
	}
	v, ok := (*added)[0].(*netlink.Vxlan)
	if !ok || v.Name != L2TPPortDevice || v.Port != 1701 || !v.FlowBased {
		t.Errorf("made %+v, want a flow based vxlan device %s on port 1701", (*added)[0], L2TPPortDevice)
	}
	if len(*up) != 1 || (*up)[0] != L2TPPortDevice {
		t.Errorf("brought up %v, want the device", *up)
	}
}

// A device already there, from an earlier life of the user plane, is
// brought up and no second one is made.
func TestRegisterL2TPPortKeepsADeviceAlreadyThere(t *testing.T) {
	there := &netlink.Vxlan{LinkAttrs: netlink.LinkAttrs{Name: L2TPPortDevice}}
	added, up := fakeLinks(t, map[string]netlink.Link{L2TPPortDevice: there}, nil, nil)
	if err := RegisterL2TPPort(); err != nil {
		t.Fatal(err)
	}
	if len(*added) != 0 || len(*up) != 1 {
		t.Errorf("made %d and brought up %d, want none made and the one brought up", len(*added), len(*up))
	}
}

// A kernel that refuses the device, or the port (something else has
// UDP 1701), is an error the caller reports and goes on without.
func TestRegisterL2TPPortSaysWhatRefused(t *testing.T) {
	fakeLinks(t, map[string]netlink.Link{}, unix.EPERM, nil)
	if err := RegisterL2TPPort(); !errors.Is(err, unix.EPERM) {
		t.Errorf("a refused device gave %v, want the kernel's error", err)
	}
	fakeLinks(t, map[string]netlink.Link{}, nil, unix.EADDRINUSE)
	if err := RegisterL2TPPort(); !errors.Is(err, unix.EADDRINUSE) {
		t.Errorf("a port in use gave %v, want the kernel's error", err)
	}
}
