// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// No test of this package reaches a kernel interface of the machine it
// runs on: a port's apply would otherwise set the flow control of
// whatever NIC sits at the PCI address or under the name a test made
// up. The tests of flow control put their own in. sysfsNetdev is the
// read of the machine's sysfs itself, which changes nothing, for the
// one test that holds it to a card of the machine.
var sysfsNetdev func(string) string

func init() {
	sysfsNetdev = pciNetdev
	setPause = func(string, bool) error { return nil }
	keepReceiveBuffer = func(string) (uint32, error) { return 0, kernelnet.ErrNoPortBuffer }
	setAllMulticast = func(string) (bool, error) { return false, nil }
	pciNetdev = func(string) string { return "" }
}

// PFC-6 (ADR 0115's amendment, osvbng #842): every kernel interface
// whose flow control the port's apply turned off, or found off, is
// given the whole of its receive buffer, and none whose flow control
// is on or could not be turned off. A buffer that cannot be set, and
// an interface without one, do not refuse the port.
func TestAPortWithFlowControlOffKeepsItsWholeReceiveBuffer(t *testing.T) {
	d := &Driver{log: slog.Default(), cfg: Config{
		HostPorts: map[string]string{"eno7": "core0", "veth0": "core1", "eno8": "core2"},
		Launch: launchConfig{DPDK: []dpdkPort{
			{Role: "access0-m0", Of: "access0", PCI: "0000:12:00.0"},
			{Role: "access0-m1", Of: "access0", PCI: "0000:12:00.1"},
		}},
	}}
	pauseRecorder(t, map[string]string{"0000:12:00.0": "ens1f0np0", "0000:12:00.1": "ens1f1np1"}, func(ifname string, on bool) error {
		switch ifname {
		case "veth0":
			return kernelnet.ErrNoPause
		case "eno8":
			return errors.New("interface eno8: setting its flow control: operation not permitted")
		}
		return nil
	})
	saved := keepReceiveBuffer
	defer func() { keepReceiveBuffer = saved }()
	var kept []string
	keepReceiveBuffer = func(ifname string) (uint32, error) {
		kept = append(kept, ifname)
		switch ifname {
		case "ens1f0np0":
			return 20352, nil
		case "ens1f1np1":
			return 0, errors.New("interface ens1f1np1: setting its receive buffer: operation not permitted")
		}
		return 0, kernelnet.ErrNoPortBuffer
	}
	for _, port := range []string{"access0", "core0", "core1", "core2"} {
		if err := d.applyFlowControl(port, port, false); err != nil {
			t.Fatalf("%s: %v", port, err)
		}
	}
	if err := d.applyFlowControl("core0", "core0", true); err != nil {
		t.Fatal(err)
	}
	if want := []string{"ens1f0np0", "ens1f1np1", "eno7"}; !slices.Equal(kept, want) {
		t.Fatalf("receive buffer kept on %v, want %v", kept, want)
	}
}

// pauseRecorder puts a recorder in for the kernel's side: the netdev
// of each PCI address, and what answers a set.
func pauseRecorder(t *testing.T, netdevs map[string]string, answer func(ifname string, on bool) error) *[]string {
	t.Helper()
	savedSet, savedDev := setPause, pciNetdev
	t.Cleanup(func() { setPause, pciNetdev = savedSet, savedDev })
	var calls []string
	pciNetdev = func(addr string) string { return netdevs[addr] }
	setPause = func(ifname string, on bool) error {
		calls = append(calls, fmt.Sprintf("%s %v", ifname, on))
		if answer != nil {
			return answer(ifname, on)
		}
		return nil
	}
	return &calls
}

// PFC-1, PFC-2 (ADR 0115): taking a port turns flow control off on its
// kernel interfaces, every ConnectX device of the role's and an
// af_packet port's, and the port's setting turns it on.
func TestAPortsFlowControlIsSetOnItsKernelInterfaces(t *testing.T) {
	d := &Driver{cfg: Config{
		HostPorts: map[string]string{"eno7": "core0"},
		Launch: launchConfig{DPDK: []dpdkPort{
			{Role: "access0-m0", Of: "access0", PCI: "0000:12:00.0"},
			{Role: "access0-m1", Of: "access0", PCI: "0000:12:00.1"},
		}},
	}}
	calls := pauseRecorder(t, map[string]string{"0000:12:00.0": "ens1f0np0", "0000:12:00.1": "ens1f1np1"}, nil)
	if err := d.applyFlowControl("access0", "access0", false); err != nil {
		t.Fatal(err)
	}
	if err := d.applyFlowControl("core0", "core0", true); err != nil {
		t.Fatal(err)
	}
	if want := []string{"ens1f0np0 false", "ens1f1np1 false", "eno7 true"}; !slices.Equal(*calls, want) {
		t.Fatalf("set %v, want %v", *calls, want)
	}
}

// PFC-3, PFC-4: a port with no kernel interface, and a kernel
// interface with no pause parameters, are left alone when flow control
// is off and refused by name when it is asked for on. A kernel that
// will not turn it off does not refuse the port.
func TestFlowControlThatCannotBeSet(t *testing.T) {
	d := &Driver{log: slog.Default(), cfg: Config{
		HostPorts: map[string]string{"veth0": "core0", "eno7": "core1"},
		Launch:    launchConfig{DPDK: []dpdkPort{{Role: "access0", PCI: "0000:37:00.0"}}},
	}}
	calls := pauseRecorder(t, nil, func(ifname string, on bool) error {
		if ifname == "veth0" {
			return kernelnet.ErrNoPause
		}
		return errors.New("interface eno7: setting its flow control: operation not permitted")
	})
	// An Intel port on vfio-pci: nothing to call, off is the driver's.
	if err := d.applyFlowControl("access0", "access0", false); err != nil || len(*calls) != 0 {
		t.Fatalf("off on a port with no kernel interface: %v %v", err, *calls)
	}
	if err := d.applyFlowControl("access0", "access0", true); err == nil || !strings.Contains(err.Error(), "its DPDK driver's alone") {
		t.Fatalf("on, on a port with no kernel interface: %v", err)
	}
	// A veth.
	if err := d.applyFlowControl("core0", "core0", false); err != nil {
		t.Fatalf("off on an interface with no pause parameters: %v", err)
	}
	if err := d.applyFlowControl("core0", "core0", true); err == nil || !strings.Contains(err.Error(), "interface veth0 has none") {
		t.Fatalf("on, on an interface with no pause parameters: %v", err)
	}
	// A kernel that refuses.
	if err := d.applyFlowControl("core1", "core1", false); err != nil {
		t.Fatalf("a refused off refused the port: %v", err)
	}
	if err := d.applyFlowControl("core1", "core1", true); err == nil || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("a refused on: %v", err)
	}
}

// The setting is the entity's, read at every apply of the port.
func TestThePortEntityCarriesFlowControl(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "access0", MTU: 1500}})
	if _, err := d.adopt(t.Context(), api); err != nil {
		t.Fatal(err)
	}
	pci := d.cfg.Launch.DPDK[0].PCI
	calls := pauseRecorder(t, map[string]string{pci: "ens1f0np0"}, nil)
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	on := portEntity("access0", 1500)
	on.GetDataplanePort().FlowControl = true
	mustApply(t, d, "dataplane_port", "access0", on)
	if want := []string{"ens1f0np0 false", "ens1f0np0 true"}; !slices.Equal(*calls, want) {
		t.Fatalf("set %v, want %v", *calls, want)
	}
}
