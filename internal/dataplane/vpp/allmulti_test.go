// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// osvbng #992: the kernel interface of every ConnectX device of a port
// is put in all-multicast at the port's apply, a member of an
// aggregated role as a role of one device; a device that is no
// ConnectX, or has no kernel interface, is asked nothing. One that
// cannot be set is said, with what the port may miss, and the next
// device is still set.
func TestAConnectXPortsKernelInterfaceHearsAllMulticast(t *testing.T) {
	var logged bytes.Buffer
	d := &Driver{log: slog.New(slog.NewTextHandler(&logged, nil)), cfg: Config{Launch: launchConfig{DPDK: []dpdkPort{
		{Role: "access0-m0", Of: "access0", PCI: "0000:12:00.0", Kernel: mlx5KernelDriver},
		{Role: "access0-m1", Of: "access0", PCI: "0000:12:00.1", Kernel: mlx5KernelDriver},
		{Role: "core0", PCI: "0000:5e:00.0", Kernel: mlx5KernelDriver},
		{Role: "lan0", PCI: "0000:37:00.0", Kernel: "vfio-pci"},
		{Role: "lan1", PCI: "0000:af:00.0", Kernel: mlx5KernelDriver},
		{Role: "lan2", Iface: "veth9"},
	}}}}
	savedSet, savedDev := setAllMulticast, pciNetdev
	t.Cleanup(func() { setAllMulticast, pciNetdev = savedSet, savedDev })
	pciNetdev = func(addr string) string {
		return map[string]string{"0000:12:00.0": "ens1f0np0", "0000:12:00.1": "ens1f1np1", "0000:5e:00.0": "ens3np0", "0000:37:00.0": "ens2f0"}[addr]
	}
	var asked []string
	setAllMulticast = func(ifname string) (bool, error) {
		asked = append(asked, ifname)
		switch ifname {
		case "ens1f0np0":
			return false, errors.New("interface ens1f0np0: all-multicast: operation not permitted")
		case "ens1f1np1":
			return true, nil
		}
		return false, nil
	}
	for _, port := range []string{"access0", "core0", "lan0", "lan1", "lan2"} {
		d.hearAllMulticast(port)
	}
	if want := []string{"ens1f0np0", "ens1f1np1", "ens3np0"}; !slices.Equal(asked, want) {
		t.Fatalf("asked of %v, want %v", asked, want)
	}
	said := logged.String()
	if !strings.Contains(said, "kernel interface left out of all-multicast") || !strings.Contains(said, "port=access0") ||
		!strings.Contains(said, `msg="kernel interface put in all-multicast" port=access0 interface=ens1f1np1`) ||
		strings.Contains(said, "ens3np0") {
		t.Fatalf("said:\n%s", said)
	}
}
