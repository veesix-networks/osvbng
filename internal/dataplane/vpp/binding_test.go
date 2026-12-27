// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// fakeSys is a sysfs under a temporary root with the PCI network
// devices and kernel interfaces named, and the binding's hooks pointed
// at it for the test.
func fakeSys(t *testing.T, pci map[string]string, ifaces ...string) string {
	t.Helper()
	root := t.TempDir()
	for addr, driver := range pci {
		dir := filepath.Join(root, "sys/bus/pci/devices", addr)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "class"), []byte("0x020000\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "numa_node"), []byte("1\n"), 0o644)
		os.Symlink(filepath.Join(root, "sys/bus/pci/drivers", driver), filepath.Join(dir, "driver"))
	}
	for _, ifname := range ifaces {
		dir := filepath.Join(root, "sys/class/net", ifname)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "address"), []byte("52:54:00:00:00:01\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "carrier"), []byte("1\n"), 0o644)
	}
	oldRoot, oldPath, oldRun, oldDrv, oldPrep := sysRoot, bindDPDKPath, runBindDPDK, pciKernelDriver, prepareHostIf
	sysRoot = root
	bindDPDKPath = filepath.Join(root, "absent")
	pciKernelDriver = func(addr string) string { return pci[addr] }
	prepareHostIf = func(string) error { return nil }
	t.Cleanup(func() {
		sysRoot, bindDPDKPath, runBindDPDK, pciKernelDriver, prepareHostIf = oldRoot, oldPath, oldRun, oldDrv, oldPrep
	})
	return root
}

// ADR 0127 point 3: a role the configuration names devices for is the
// configuration's whatever the node says; a role with none stays the
// node's; both kinds of device in one role cannot be one port.
func TestTheConfigurationTakesARoleFromTheNode(t *testing.T) {
	node := nodeBinding{Host: "eth1:access0;eth2+eth3:core0", DPDK: "uplink0:0000:01:00.0"}
	b, err := node.bind(map[string][]string{
		"access0": {"0000:41:00.0"},
		"core0":   {"ens4"},
		"mixed0":  {"0000:41:00.1", "ens5"},
	}, map[string]string{"gone0": "this node has no PCI device 0000:99:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	if b.HostPorts["ens4"] != "core0" || b.HostPorts["eth1"] != "" || len(b.Aggregates) != 0 {
		t.Fatalf("host ports %v aggregates %v", b.HostPorts, b.Aggregates)
	}
	roles := map[string]string{}
	for _, p := range b.DPDK {
		roles[p.Role] = p.PCI
	}
	if roles["access0"] != "0000:41:00.0" || roles["uplink0"] != "0000:01:00.0" {
		t.Fatalf("dpdk %v", roles)
	}
	if !strings.Contains(b.Unbound["mixed0"], "devices of one kind") || !strings.Contains(b.Unbound["gone0"], "no PCI device") {
		t.Fatalf("unbound %v", b.Unbound)
	}
	// Several devices of one kind make the role an aggregate.
	b, err = node.bind(map[string][]string{"core0": {"0000:41:00.0", "0000:41:00.1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Aggregates) != 1 || b.Aggregates[0].Role != "core0" || len(b.Aggregates[0].Members) != 2 {
		t.Fatalf("aggregates %+v", b.Aggregates)
	}
	// A device the configuration gives a role and the node another is
	// one device on two roles, refused as the node's own would be.
	if _, err := (nodeBinding{DPDK: "uplink0:0000:41:00.0"}).bind(map[string][]string{"access0": {"0000:41:00.0"}}, nil); err == nil {
		t.Fatal("one device bound to two roles")
	}
}

// The life's binding: a configured device this node does not have
// leaves its role unbound and the rest bound; a DPDK role needs the
// hugepages; an Intel device goes through the node's vfio script, once
// a role, and a role it refuses is unbound with what it said.
func TestALaunchBindsTheConfiguredDevicesItCan(t *testing.T) {
	root := fakeSys(t, map[string]string{"0000:41:00.0": "ixgbevf", "0000:41:00.1": "mlx5_core"}, "ens4")
	os.WriteFile(filepath.Join(root, "bind"), nil, 0o755)
	bindDPDKPath = filepath.Join(root, "bind")
	var specs []string
	runBindDPDK = func(spec string) ([]byte, error) {
		specs = append(specs, spec)
		if strings.HasPrefix(spec, "core0:") {
			return []byte("bind-dpdk-ports: 0000:41:00.1 shares its IOMMU group with 0000:41:00.2\n"), errors.New("exit status 1")
		}
		return nil, nil
	}
	var prepared []string
	prepareHostIf = func(ifname string) error {
		prepared = append(prepared, ifname)
		return nil
	}
	lc := defaultLaunchConfig()
	lc.Hugepages = 1 << 30
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil)
	err := d.bindLife(map[string][]string{
		"access0": {"0000:41:00.0"},
		"core0":   {"0000:41:00.1"},
		"lan0":    {"ens4"},
		"gone0":   {"ens9"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(specs, ";") != "access0:0000:41:00.0;core0:0000:41:00.1" {
		t.Fatalf("the script was run for %v", specs)
	}
	if len(d.cfg.Launch.DPDK) != 1 || d.cfg.Launch.DPDK[0].Role != "access0" || d.cfg.Launch.FilePrefix == "" {
		t.Fatalf("dpdk %+v prefix %q", d.cfg.Launch.DPDK, d.cfg.Launch.FilePrefix)
	}
	if d.cfg.HostPorts["ens4"] != "lan0" {
		t.Fatalf("host ports %v", d.cfg.HostPorts)
	}
	// The kernel interface the configuration binds is brought up
	// promiscuous; the one it does not have, and the PCI devices, are
	// not touched.
	if strings.Join(prepared, ",") != "ens4" {
		t.Fatalf("prepared %v", prepared)
	}
	if !strings.Contains(d.cfg.UnboundPorts["core0"], "IOMMU group") || !strings.Contains(d.cfg.UnboundPorts["gone0"], "no interface ens9") {
		t.Fatalf("unbound %v", d.cfg.UnboundPorts)
	}
	// An adopted life is bound as it was launched, with nothing run.
	specs = nil
	if err := d.bindLife(map[string][]string{"access0": {"0000:41:00.0"}}, false); err != nil || specs != nil {
		t.Fatalf("adopt: %v, ran %v", err, specs)
	}
	// No hugepages: a DPDK role cannot be bound, a kernel one can.
	d = New(slog.Default(), Config{LaunchVPP: true, Launch: defaultLaunchConfig()}, nil)
	if err := d.bindLife(map[string][]string{"access0": {"0000:41:00.0"}, "lan0": {"ens4"}}, true); err != nil {
		t.Fatal(err)
	}
	if len(d.cfg.Launch.DPDK) != 0 || !strings.Contains(d.cfg.UnboundPorts["access0"], "hugepages") || d.cfg.HostPorts["ens4"] != "lan0" {
		t.Fatalf("dpdk %v unbound %v host %v", d.cfg.Launch.DPDK, d.cfg.UnboundPorts, d.cfg.HostPorts)
	}
}

// ADR 0127 point 5: devices held for the next launch that differ from
// the ones the running life was launched with are a restart pending;
// the same ones, or none on both sides, are not.
func TestChangedDevicesAreARestartPending(t *testing.T) {
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: defaultLaunchConfig()}, nil)
	d.launched = &launchSettings{}
	*d.launched = d.desiredSettings()
	if d.RestartPending() {
		t.Fatal("nothing held, nothing launched: not pending")
	}
	d.holdDevices("access0", []string{"0000:41:00.0"})
	if !d.RestartPending() {
		t.Fatal("a device held the life does not have: pending")
	}
	d.launchedPorts = map[string][]string{"access0": {"0000:41:00.0"}}
	if d.RestartPending() {
		t.Fatal("the life has the held devices: not pending")
	}
	d.HoldPorts(map[string][]string{"access0": {"0000:41:00.0", "0000:41:00.1"}})
	if !d.RestartPending() {
		t.Fatal("a member added: pending")
	}
	d.holdDevices("access0", nil)
	if !d.RestartPending() {
		t.Fatal("the role back to the node's: pending")
	}
}

// ADR 0127 point 4: every PCI network device, its driver, NUMA node,
// kernel name, MAC and link, ordered by address, with the role this
// life bound it to; a bound kernel interface off PCI too.
func TestTheUserPlaneReportsTheDevicesItHas(t *testing.T) {
	root := fakeSys(t, map[string]string{"0000:41:00.1": "vfio-pci", "0000:41:00.0": "mlx5_core", "0000:00:03.0": "virtio-pci"},
		"ens4", "veth1", "ens3")
	os.MkdirAll(filepath.Join(root, "sys/bus/pci/devices/0000:41:00.0/net/ens4"), 0o755)
	// A virtio NIC's interface is under its virtio device.
	os.MkdirAll(filepath.Join(root, "sys/bus/pci/devices/0000:00:03.0/virtio0/net/ens3"), 0o755)
	// A PCI device that is not a network controller is left out.
	other := filepath.Join(root, "sys/bus/pci/devices/0000:00:1f.0")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "class"), []byte("0x060100\n"), 0o644)

	lc := defaultLaunchConfig()
	lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:41:00.1"}}
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, HostPorts: map[string]string{"ens4": "core0", "veth1": "lan0"}}, nil)
	got := d.HostDevices()
	want := []*upv1.HostDevice{
		{PciAddress: "0000:00:03.0", KernelName: "ens3", Driver: "virtio-pci", Mac: "52:54:00:00:00:01", LinkUp: true, NumaNode: 1},
		{PciAddress: "0000:41:00.0", KernelName: "ens4", Driver: "mlx5_core", Mac: "52:54:00:00:00:01", LinkUp: true, NumaNode: 1, Port: "core0"},
		{PciAddress: "0000:41:00.1", Driver: "vfio-pci", NumaNode: 1, Port: "access0"},
		{KernelName: "veth1", Mac: "52:54:00:00:00:01", LinkUp: true, NumaNode: -1, Port: "lan0"},
	}
	if len(got) != len(want) {
		t.Fatalf("devices %v", got)
	}
	for i := range want {
		if got[i].String() != want[i].String() {
			t.Fatalf("device %d: %v, want %v", i, got[i], want[i])
		}
	}
	if (&Driver{}).HostDevices() != nil {
		t.Fatal("a driver that launches nothing reports devices")
	}
}

// The steps of a launch's binding that the node itself may refuse: a
// PCI address with no device there, a kernel interface that cannot be
// brought up, a script that fails without a word, and devices the
// binding's own rules do not take. Each leaves its role unbound with
// the reason, or is the launch's error where no binding can be made.
func TestALaunchSaysWhatTheNodeRefused(t *testing.T) {
	root := fakeSys(t, map[string]string{"0000:41:00.0": "ixgbevf", "0000:41:00.1": "ixgbevf"}, "ens4", "ens5")
	os.WriteFile(filepath.Join(root, "bind"), nil, 0o755)
	bindDPDKPath = filepath.Join(root, "bind")
	runBindDPDK = func(spec string) ([]byte, error) {
		if strings.HasPrefix(spec, "core0:") {
			return nil, errors.New("exit status 127")
		}
		return []byte("0000:41:00.0 bound to vfio-pci\n"), nil
	}
	prepareHostIf = func(ifname string) error {
		if ifname == "ens5" {
			return errors.New("operation not permitted")
		}
		return nil
	}
	lc := defaultLaunchConfig()
	lc.Hugepages = 1 << 30
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil)
	if err := d.bindLife(map[string][]string{
		"access0": {"0000:41:00.0"},
		"core0":   {"0000:41:00.1"},
		"gone0":   {"0000:99:00.0"},
		"lan0":    {"ens4"},
		"lan1":    {"ens5"},
	}, true); err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]string{
		"core0": "exit status 127",
		"gone0": "this node has no PCI device 0000:99:00.0",
		"lan1":  "interface ens5 could not be brought up promiscuous: operation not permitted",
	} {
		if d.cfg.UnboundPorts[role] != want {
			t.Errorf("%s unbound with %q, want %q", role, d.cfg.UnboundPorts[role], want)
		}
	}
	if len(d.cfg.Launch.DPDK) != 1 || d.cfg.Launch.DPDK[0].Role != "access0" || d.cfg.HostPorts["ens4"] != "lan0" {
		t.Fatalf("bound: dpdk %+v host %v", d.cfg.Launch.DPDK, d.cfg.HostPorts)
	}
	// One device cannot carry two roles: no binding, the launch's error.
	if err := d.bindLife(map[string][]string{"lan0": {"ens4"}, "lan2": {"ens4"}}, false); err == nil {
		t.Fatal("one interface bound to two roles")
	}
	// An aggregated role without hugepages is unbound by its own name,
	// never by a member's.
	d = New(slog.Default(), Config{LaunchVPP: true, Launch: defaultLaunchConfig()}, nil)
	if err := d.bindLife(map[string][]string{"access0": {"0000:41:00.0", "0000:41:00.1"}}, false); err != nil {
		t.Fatal(err)
	}
	if len(d.cfg.UnboundPorts) != 1 || !strings.Contains(d.cfg.UnboundPorts["access0"], "hugepages") {
		t.Fatalf("an aggregated role with no hugepages: %v", d.cfg.UnboundPorts)
	}
}

// The node's own side of a launch, as the kernel and the script answer
// it: the script is run with the role's devices in its environment and
// its words come back, and a kernel interface that is not there, or
// that a plain user may not change, is an error.
func TestTheNodesHooksAskTheNode(t *testing.T) {
	script := filepath.Join(t.TempDir(), "bind")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"asked for $OSVBNG_DPDK_PORTS\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := bindDPDKPath
	bindDPDKPath = script
	t.Cleanup(func() { bindDPDKPath = old })
	if out, err := runBindDPDK("access0:0000:41:00.0"); err != nil || strings.TrimSpace(string(out)) != "asked for access0:0000:41:00.0" {
		t.Fatalf("the script: %q %v", out, err)
	}
	if err := prepareHostIf("osvbng-test-absent"); err == nil {
		t.Fatal("an absent interface was prepared")
	}
	if os.Geteuid() != 0 { // as root the kernel would make lo promiscuous
		if err := prepareHostIf("lo"); err == nil {
			t.Fatal("a plain user brought lo up promiscuous")
		}
	}
}
