// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// fakeEnv stands in for the pod's environment for the test.
func fakeEnv(t *testing.T, env map[string]string) {
	t.Helper()
	saved := lookupEnv
	t.Cleanup(func() { lookupEnv = saved })
	lookupEnv = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

// fakeKernelDrivers stands in for sysfs's driver links for the test:
// PCI address to kernel driver, anything else unbound.
func fakeKernelDrivers(t *testing.T, drivers map[string]string) {
	t.Helper()
	saved := pciKernelDriver
	t.Cleanup(func() { pciKernelDriver = saved })
	pciKernelDriver = func(addr string) string { return drivers[addr] }
}

// MLX-15, ADR 0052 point 7 as amended: an mlx5 port, known by the
// kernel driver sysfs names for its address, is rendered with the
// receive ring that holds 1024 packets under the PMD's eight
// descriptors a packet; a vfio port beside it keeps VPP's default. The
// rings' buffers must fit the pool, a queue per worker, and a pool they
// do not fit is refused with the numbers, hugepage budget or none.
func TestMlx5PortGetsItsReceiveRing(t *testing.T) {
	fakeEnv(t, map[string]string{
		"PCIDEVICE_VEESIX_NET_ACCESS0": "0000:01:00.0",
		"PCIDEVICE_VEESIX_NET_CORE0":   "0000:3b:02.7",
	})
	fakeKernelDrivers(t, map[string]string{"0000:01:00.0": "mlx5_core", "0000:3b:02.7": "vfio-pci"})
	ports, _, err := parseDPDKPorts("access0:veesix.net/access0;core0:veesix.net/core0")
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 2 || !ports[0].mlx5() || ports[1].mlx5() {
		t.Fatalf("ports = %+v", ports)
	}

	lc := defaultLaunchConfig()
	lc.HugepageSize = 2 << 20
	lc.FilePrefix = "osvbng-up1"
	lc.DPDK = ports
	conf := renderStartupConf(lc, launchSettings{PacketBuffers: 16384, HeapSizeMB: 512}, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{
		"  dev 0000:01:00.0 { name access0 num-rx-queues 1 num-rx-desc 8192 }\n",
		"  dev 0000:3b:02.7 { name core0 num-rx-queues 1 }\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q:\n%s", want, conf)
		}
	}

	// The mlx5 port's ring of 8192 a queue and the vfio port's of
	// VPP's 1024 (osvbng #719).
	if got := rxRingBuffers(ports, launchSettings{}); got != 8192+1024 {
		t.Errorf("no workers: the rings hold %d buffers, want 9216", got)
	}
	if got := rxRingBuffers(ports, launchSettings{Workers: 4}); got != 4*(8192+1024) {
		t.Errorf("four workers: the rings hold %d buffers, want 36864", got)
	}
	if err := lc.checkLaunch(launchSettings{PacketBuffers: 16384, HeapSizeMB: 512}); err != nil {
		t.Errorf("one queue in the default pool: %v", err)
	}
	// Asked with no workers, so the CPU check before it has nothing to
	// refuse on a small host: a pool of exactly the ring leaves VPP
	// no buffer.
	err = lc.checkLaunch(launchSettings{PacketBuffers: 9216, HeapSizeMB: 512})
	if err == nil || !strings.Contains(err.Error(), "the receive rings of the ports hold 9216 packet buffers (a queue a worker; unless rx-descriptors says otherwise, 8192 descriptors a queue on a ConnectX port and 1024 on any other), packet-buffers is 9216") {
		t.Errorf("a pool the rings fill: %v", err)
	}
	// A vfio port alone: its receive ring and its transmit ring are
	// 2048 buffers, refused in a pool of that and taken in one more.
	lc.DPDK = ports[1:]
	if err := lc.checkLaunch(launchSettings{PacketBuffers: 2048, HeapSizeMB: 512}); !errors.Is(err, errRingsFill) {
		t.Errorf("a pool a vfio port's two rings fill: %v, want the rings' refusal", err)
	}
	if err := lc.checkLaunch(launchSettings{PacketBuffers: 2049, HeapSizeMB: 512}); err != nil {
		t.Errorf("a pool one buffer past a vfio port's rings: %v", err)
	}
}

// A box with two mlx5 ports must start: the rings of two such ports
// fill the default pool by themselves, and the launch settings that
// size the pool reach the agent only once it has associated, so the
// defaults are not held against the rings when the agent opens
// (osvbng #689). The launch is where a pool the rings fill is refused.
func TestTwoMlx5PortsOpenWithTheDefaultPool(t *testing.T) {
	saved, savedCPU, savedAffinity, savedKernel := bufferNodes, cpuNodes, agentAffinity, hostKernel
	t.Cleanup(func() { bufferNodes, cpuNodes, agentAffinity, hostKernel = saved, savedCPU, savedAffinity, savedKernel })
	bufferNodes = func() int { return 1 }
	cpuNodes = func() int { return 1 }
	// The machine is the test's own, CPUs and cards. Workers are placed
	// beside the cards from the host's sysfs and the process's CPU set,
	// and on a lab node 0000:12:00.0 is a real ConnectX on NUMA node 0
	// while the runner is held to the other node's CPUs: four workers
	// asked for were none placed, and the pool was the one with no
	// workers (36864 for 92160). The gate did not show it, having
	// served this package's result from Go's test cache since the
	// runner's CPU set changed (osvbng #970 ended that).
	agentAffinity = func() ([]int, error) { return []int{0, 1, 2, 3, 4, 5, 6, 7}, nil }
	hostKernel = hostprep.Host{Root: t.TempDir()}
	fakeKernelDrivers(t, map[string]string{"0000:12:00.0": "mlx5_core", "0000:12:00.1": "mlx5_core"})
	d, err := open(t, "launch=true,dpdk-ports=access0:0000:12:00.0;core0:0000:12:00.1,hugepage-size=2M,hugepages=1G")
	if err != nil {
		t.Fatalf("two mlx5 ports with the default pool: %v", err)
	}
	lc := d.cfg.Launch
	if got := rxRingBuffers(lc.DPDK, launchSettings{}); got != defaultPacketBuffers {
		t.Fatalf("the rings hold %d buffers, the case needs them to fill the default pool of %d", got, defaultPacketBuffers)
	}
	// Unset, the pool is the default beside the rings, whatever the
	// workers (ADR 0052 amendment of 2026-12-15): two ports with no
	// workers, then with four.
	// The transmit rings are counted with them (osvbng #713): a queue
	// a thread on each port, the main thread's and each worker's.
	if got, want := lc.settings(nil).PacketBuffers, uint32(2*defaultPacketBuffers+2*txDesc); got != want {
		t.Errorf("the default pool on two mlx5 ports = %d, want %d", got, want)
	}
	four := &upv1.DataplaneLaunch{Workers: 4}
	if got, want := lc.settings(four).PacketBuffers, uint32(defaultPacketBuffers+2*4*mlx5RxDesc+2*5*txDesc); got != want {
		t.Errorf("the default pool with four workers = %d, want %d", got, want)
	}
	if err := lc.checkRings(lc.settings(four)); err != nil {
		t.Errorf("the default pool with four workers: %v", err)
	}
	// A set pool that holds the receive rings and not the transmit
	// rings beside them starts and then runs dry: refused by name.
	tight := launchSettings{Workers: 4, PacketBuffers: 2*4*mlx5RxDesc + 2*5*txDesc}
	if err := lc.checkRings(tight); !errors.Is(err, errRingsFill) || !strings.Contains(err.Error(), "their transmit rings can hold 10240 more") {
		t.Errorf("a pool the two sets of rings fill: %v, want the rings' refusal", err)
	}
	tight.PacketBuffers++
	if err := lc.checkRings(tight); err != nil {
		t.Errorf("a pool one buffer past the rings: %v", err)
	}
	// A value the operator set is never grown, and one the rings fill
	// is refused by name, when it arrives and at a launch.
	set := &upv1.DataplaneLaunch{PacketBuffers: 16384}
	if got := lc.settings(set).PacketBuffers; got != 16384 {
		t.Errorf("a set pool = %d, want it as set", got)
	}
	if err := d.applyLaunch(set); !errors.Is(err, errRingsFill) {
		t.Errorf("a set pool the rings fill: %v, want the rings' refusal", err)
	}
	if err := lc.checkRings(launchSettings{PacketBuffers: 16384}); !errors.Is(err, errRingsFill) {
		t.Errorf("a pool the rings fill at a launch: %v, want the rings' refusal", err)
	}
}

// The kernel driver is the base name of the device's driver link, and
// a device sysfs does not hold has none.
func TestPCIKernelDriver(t *testing.T) {
	if got := pciKernelDriver("ffff:ff:1f.7"); got != "" {
		t.Errorf("an absent device is bound to %q", got)
	}
	links, _ := filepath.Glob("/sys/bus/pci/devices/*/driver")
	if len(links) == 0 {
		t.Skip("no bound pci device on this host")
	}
	target, err := os.Readlink(links[0])
	if err != nil {
		t.Fatal(err)
	}
	addr := filepath.Base(filepath.Dir(links[0]))
	if got := pciKernelDriver(addr); got == "" || got != filepath.Base(target) {
		t.Errorf("%s is bound to %q, sysfs says %q", addr, got, filepath.Base(target))
	}
}

// DPP-10, ADR 0052 point 2: the address comes from the device plugin's
// variable for the role's resource, exactly one per role; none, two or
// something that is not a PCI address leaves the role unbound with the
// reason, and a malformed setting fails.
func TestParseDPDKPorts(t *testing.T) {
	if got := resourceEnv("veesix.net/access0"); got != "PCIDEVICE_VEESIX_NET_ACCESS0" {
		t.Fatalf("resource env = %s", got)
	}
	fakeEnv(t, map[string]string{
		"PCIDEVICE_VEESIX_NET_ACCESS0": "0000:3B:02.6",
		"PCIDEVICE_VEESIX_NET_ACCESS1": "0000:3b:02.6,0000:3b:02.7",
		"PCIDEVICE_VEESIX_NET_CORE1":   "eth4",
	})
	fakeKernelDrivers(t, nil)
	ports, unbound, err := parseDPDKPorts("access0:veesix.net/access0;access1:veesix.net/access1;core0:veesix.net/core0;core1:veesix.net/core1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 1 || ports[0] != (dpdkPort{Role: "access0", PCI: "0000:3b:02.6"}) {
		t.Fatalf("ports = %+v", ports)
	}
	for role, want := range map[string]string{
		"access1": "gave this pod 2 devices in PCIDEVICE_VEESIX_NET_ACCESS1, the role takes exactly one",
		"core0":   "gave this pod 0 devices in PCIDEVICE_VEESIX_NET_CORE0",
		"core1":   `PCIDEVICE_VEESIX_NET_CORE1 holds "eth4", not a pci address`,
	} {
		if !strings.Contains(unbound[role], want) {
			t.Errorf("%s: %q, want %q", role, unbound[role], want)
		}
	}
	if _, _, err := parseDPDKPorts("access0"); err == nil {
		t.Fatal("a pair without a resource is taken")
	}
	// ADR 0088 point 4: with no device plugin the pair names the
	// device, and no PCIDEVICE_ variable is read for it.
	ports, unbound, err = parseDPDKPorts("access0:0000:3B:00.0;core0:veesix.net/core0")
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 1 || ports[0] != (dpdkPort{Role: "access0", PCI: "0000:3b:00.0"}) {
		t.Fatalf("ports by address = %+v", ports)
	}
	if _, ok := unbound["access0"]; ok || len(unbound) != 1 {
		t.Fatalf("unbound by address = %v", unbound)
	}
}

// ADR 0052 points 7 and 8, DPP-26: a DPDK role needs a launched VPP and
// the hugepages, and a role is bound once; a good setting renders.
// The vdevs come out in interface order whatever order the setting
// names them in, so the render numbers them the same on every launch.
func TestParseDPDKVdevsOrdered(t *testing.T) {
	for i := 0; i < 20; i++ {
		ports, err := parseDPDKVdevs("eth3:core1;eth1:access0;eth2:core0")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range ports {
			got = append(got, p.Iface+":"+p.Role)
		}
		if strings.Join(got, ";") != "eth1:access0;eth2:core0;eth3:core1" {
			t.Fatalf("vdevs out of order: %v", got)
		}
	}
}

func TestOpenDPDK(t *testing.T) {
	saved, savedCPU := bufferNodes, cpuNodes
	t.Cleanup(func() { bufferNodes, cpuNodes = saved, savedCPU })
	bufferNodes = func() int { return 1 }
	cpuNodes = func() int { return 1 }
	fakeEnv(t, map[string]string{"PCIDEVICE_VEESIX_NET_ACCESS0": "0000:3b:02.6"})
	const huge = ",hugepage-size=2M,hugepages=256M"
	for kv, want := range map[string]string{
		"dpdk-ports=access0:veesix.net/access0" + huge:                                     "need launch=true",
		"launch=true,dpdk-ports=access0:veesix.net/access0":                                `need "hugepage-size" and "hugepages"`,
		"launch=true,dpdk-ports=core9:veesix.net/core9":                                    `need "hugepage-size" and "hugepages"`,
		"launch=true,host-ports=eth1:access0,dpdk-vdevs=eth2:access0" + huge:               `port "access0" is bound twice`,
		"launch=true,dpdk-ports=access0:veesix.net/access0,dpdk-vdevs=eth2:access0" + huge: `port "access0" is bound twice`,
		"launch=true,dpdk-vdevs=eth2" + huge:                                               `"dpdk-vdevs"`,
		"launch=true,host-ports=eth1:core9,dpdk-ports=core9:veesix.net/core9" + huge:       `port "core9" is bound twice`,
		"launch=true,dpdk-ports=x" + huge:                                                  `"dpdk-ports"`,
		// The budget with the dpdk stride and the EAL: 20 pages of
		// buffers and 8 of the EAL's 16 MiB.
		"launch=true,dpdk-vdevs=eth2:access0,hugepage-size=2M,hugepages=55M": "41943040 bytes of 2M hugepages with dpdk and its eal 16777216 more",
	} {
		if _, err := open(t, kv); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", kv, err, want)
		}
	}
	// 60 MiB: the default pool with the one port's receive and transmit
	// rings beside it is 18432 buffers, 22 pages, and the EAL's 8.
	d, err := open(t, "launch=true,dpdk-ports=access0:veesix.net/access0;core9:veesix.net/core9,hugepage-size=2M,hugepages=60M")
	if err != nil {
		t.Fatal(err)
	}
	if lc := d.cfg.Launch; len(lc.DPDK) != 1 || lc.DPDK[0].PCI != "0000:3b:02.6" || !strings.HasPrefix(lc.FilePrefix, "osvbng-") {
		t.Fatalf("launch = %+v", lc)
	}
	if !strings.Contains(d.cfg.UnboundPorts["core9"], "PCIDEVICE_VEESIX_NET_CORE9") {
		t.Fatalf("unbound = %v", d.cfg.UnboundPorts)
	}
}

// ADR 0052 point 7 (DPP-5, DPP-15, DPP-19, DPP-23, DPP-24, DPP-25,
// DPP-12): with a DPDK port the plugin loads, the pool is pinned to the
// hugepage size, and each device is named by role with a queue per
// worker; nothing turns strip, RSS or descriptors on. Without one
// neither the plugin nor the block appears.
func TestRenderDPDK(t *testing.T) {
	lc := defaultLaunchConfig()
	lc.HugepageSize = 2 << 20
	plain := renderStartupConf(lc, launchSettings{Workers: 2, PacketBuffers: 16384, HeapSizeMB: 512}, "/dev/shm/x", "/run/vpp/x.evt")
	if strings.Contains(plain, "dpdk") || strings.Contains(plain, "16384 page-size") {
		t.Fatalf("no dpdk port, yet:\n%s", plain)
	}

	lc.FilePrefix = "osvbng-up1"
	lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:3b:02.6"}, {Role: "core0", PCI: "0000:3b:02.7"}}
	conf := renderStartupConf(lc, launchSettings{Workers: 2, PacketBuffers: 16384, HeapSizeMB: 512}, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{
		"plugin dpdk_plugin.so { enable }",
		"buffers { buffers-per-numa 16384 page-size 2M }",
		"dpdk {\n  uio-driver vfio-pci\n  file-prefix osvbng-up1\n  no-multi-seg\n  link-state-poll-interval 0.1\n",
		"  dev 0000:3b:02.6 { name access0 num-rx-queues 2 }\n",
		"  dev 0000:3b:02.7 { name core0 num-rx-queues 2 }\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q:\n%s", want, conf)
		}
	}
	for _, never := range []string{"no-pci", "vdev", "strip", "rss", "num-rx-desc", "dev default"} {
		if strings.Contains(conf, never) {
			t.Errorf("rendered %q:\n%s", never, conf)
		}
	}

	// The lab: vdevs only, so no PCI device may be probed, and a
	// dataplane with no workers still has one queue.
	lc.DPDK = []dpdkPort{{Role: "access0", Iface: "eth1"}, {Role: "core0", Iface: "eth2"}}
	conf = renderStartupConf(lc, launchSettings{PacketBuffers: 16384, HeapSizeMB: 512}, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{
		"dpdk {\n  no-pci\n",
		"  dev default { num-rx-queues 1 }\n",
		"  vdev net_af_packet0,iface=eth1,qpairs=1\n",
		"  vdev net_af_packet1,iface=eth2,qpairs=1\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("vdev: missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "uio-driver") {
		t.Errorf("vdev only renders a uio driver:\n%s", conf)
	}
}

// DPP-13: the EAL takes at least 16 MiB of whole pages per node with
// CPUs.
func TestEALBytes(t *testing.T) {
	for _, c := range []struct {
		page  uint64
		nodes int
		want  uint64
	}{
		{2 << 20, 1, 16 << 20},
		{2 << 20, 2, 32 << 20},
		{1 << 30, 1, 1 << 30},
		{1 << 30, 2, 2 << 30},
	} {
		if got := ealBytes(c.page, c.nodes); got != c.want {
			t.Errorf("%d byte pages, %d nodes: %d, want %d", c.page, c.nodes, got, c.want)
		}
	}
	if cpuNodes() < 1 {
		t.Fatal("no cpu nodes")
	}
}

// newDPDKDriver is a driver whose node binds access0 to a PCI device,
// core0 to a vdev on eth2 and nothing it could resolve to access1.
func newDPDKDriver(t *testing.T, ifs []ifDetail) (*Driver, *fakeAPI) {
	t.Helper()
	saved := hostInterfaceMAC
	t.Cleanup(func() { hostInterfaceMAC = saved })
	hostInterfaceMAC = func(ifname string) (net.HardwareAddr, error) {
		if ifname != "eth2" {
			return nil, fmt.Errorf("no %s", ifname)
		}
		return net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}, nil
	}
	cfg := Config{UnboundPorts: map[string]string{"access1": "resource veesix.net/access1 gave this pod 0 devices"}}
	cfg.Launch.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:3b:02.6"}, {Role: "core0", Iface: "eth2"}}
	d := New(slog.Default(), cfg, nil)
	api := &fakeAPI{ifs: ifs}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	return d, api
}

// DPP-5, DPP-6, DPP-18, DPP-26, ADR 0052 points 5 and 7: a DPDK port is
// found by its role name and held down until named, its link read from
// VPP; the vdev is renamed to its role by its kernel interface's MAC;
// a role VPP did not attach and one the device plugin left unbound are
// each refused by name at their entity.
func TestEstablishDPDK(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{
		{Index: 0, Sup: 0, Name: "local0"},
		{Index: 1, Sup: 1, Name: "access0", MAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, MTU: 9000, LinkUp: true},
		{Index: 2, Sup: 2, Name: "af_packet1", DevType: "dpdk", MAC: net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}, MTU: 9000},
		// The same MAC on something that is not a DPDK device (a tap
		// copying it) is never a candidate.
		{Index: 3, Sup: 3, Name: "tap0", DevType: "virtio", MAC: net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}},
	})
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PortsAdopted != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if !strings.Contains(strings.Join(api.calls, ";"), "rename 2 core0") {
		t.Fatalf("calls = %q", api.calls)
	}
	for role, want := range map[string]uint32{"access0": 1, "core0": 2} {
		if idx, ok := d.circuits.PortIndex(role); !ok || idx != want {
			t.Errorf("%s = %d %v", role, idx, ok)
		}
		if d.circuits.isNamed(role) {
			t.Errorf("%s named before its entity", role)
		}
	}
	if !d.linkKnown([]string{"access0", "core0"}) || len(d.portsDown([]string{"access0"})) != 0 || len(d.portsDown([]string{"core0"})) != 1 {
		t.Fatalf("links = %v", d.links)
	}

	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, portCalls(api), []string{"mtu 1 1500", "set_flags 1 up=true"})
	mustFail(t, d.ApplyEntity("dataplane_port", "access1", portEntity("access1", 1500)), "dataplane_port access1: resource veesix.net/access1 gave this pod 0 devices")

	// A new VPP life where the PCI device failed its setup: refused by
	// name, the vdev already carrying its role.
	d2, api2 := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "core0", MAC: net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}, AdminUp: true}})
	d2.circuits.reset()
	if _, err := d2.adopt(context.Background(), api2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(api2.calls, ";"), "rename") {
		t.Fatalf("renamed an adopted port: %q", api2.calls)
	}
	if !d2.circuits.isNamed("core0") {
		t.Fatal("a port found up was named in an earlier life")
	}
	mustFail(t, d2.ApplyEntity("dataplane_port", "access0", portEntity("access0", 1500)),
		"dpdk device 0000:3b:02.6 is not in vpp: its setup failed at launch or its name collided")
}

// A vdev claim never guesses: two interfaces with its MAC fail the
// epoch, and a rename VPP refuses fails it too.
func TestClaimVdevRefusals(t *testing.T) {
	mac := net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}
	d, api := newDPDKDriver(t, []ifDetail{{Index: 2, Sup: 2, Name: "af_packet0", DevType: "dpdk", MAC: mac}, {Index: 3, Sup: 3, Name: "Ethernet1", DevType: "dpdk", MAC: mac}})
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "2 interfaces carry its mac") {
		t.Fatalf("err = %v", err)
	}
	d, api = newDPDKDriver(t, []ifDetail{{Index: 2, Sup: 2, Name: "af_packet0", DevType: "dpdk", MAC: mac}})
	api.failNext = "rename"
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "dpdk vdev eth2 (core0)") {
		t.Fatalf("err = %v", err)
	}
	d, api = newDPDKDriver(t, nil)
	d.cfg.Launch.DPDK[1].Iface = "eth9"
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "no eth9") {
		t.Fatalf("err = %v", err)
	}
}

// DPP-16, ADR 0052 point 4: a DPDK port's device is sized with its MTU,
// before VPP's interfaces when it grows and after when it shrinks, and
// a device that refuses the MTU refuses the port.
func TestDPDKPortMTU(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "access0", MTU: 1500}})
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	sized := func() []string {
		var out []string
		for _, c := range api.calls {
			if strings.HasPrefix(c, "hw_mtu ") || strings.HasPrefix(c, "mtu ") {
				out = append(out, c)
			}
		}
		api.calls = nil
		return out
	}
	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	assertCalls(t, sized(), []string{"hw_mtu 1 9000", "mtu 1 9000"})
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	assertCalls(t, sized(), []string{"mtu 1 1500", "hw_mtu 1 1500"})
	api.failNext = "hw_mtu"
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 9216)), "the device refuses mtu 9216")
}

// osvbng #712: a DPDK device that keeps a kernel interface (a ConnectX
// port) has it sized for the port's MTU and two tags, after everything
// set through VPP and on an apply that changes nothing too, since VPP
// launched the device at its own limit. A device with no kernel
// interface is VPP's alone, and a kernel that refuses refuses the
// port.
func TestDPDKPortKernelInterfaceCarriesTwoTags(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "access0", MTU: 1500}})
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	savedDev, savedMTU := pciNetdev, setHostInterfaceMTU
	t.Cleanup(func() { pciNetdev, setHostInterfaceMTU = savedDev, savedMTU })
	netdev := "ens1f0np0"
	pciNetdev = func(addr string) string {
		if addr != "0000:3b:02.6" {
			t.Errorf("the kernel interface of %s was asked for", addr)
		}
		return netdev
	}
	var sized []string
	setHostInterfaceMTU = func(ifname string, mtu uint32) error {
		// After VPP's own calls of this apply, never before them.
		sized = append(sized, fmt.Sprintf("%s %d after %d", ifname, mtu, len(api.calls)))
		return nil
	}
	api.calls = nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 1500))
	if len(sized) != 1 || !strings.HasPrefix(sized[0], "ens1f0np0 1508 after ") {
		t.Errorf("an apply that changes no MTU sized the kernel interface %v, want 1508", sized)
	}
	sized, api.calls = nil, nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	if len(sized) != 1 || !strings.HasPrefix(sized[0], "ens1f0np0 9008 after ") || sized[0] == "ens1f0np0 9008 after 0" {
		t.Errorf("a grown port sized its kernel interface %v, want 9008 after VPP's calls", sized)
	}
	netdev, sized = "", nil
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
	if len(sized) != 0 {
		t.Errorf("a device with no kernel interface had one sized: %v", sized)
	}
	netdev = "ens1f0np0"
	setHostInterfaceMTU = func(string, uint32) error { return fmt.Errorf("invalid argument") }
	mustFail(t, d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 9000)), "the kernel interface ens1f0np0 of its device refuses mtu 9008 (the port's 9000 and two tags)")
}

// DPP-18, ADR 0038 point 9: a DPDK port's link follows VPP's interface
// events, the CP told first; an event for a sub-interface or anything
// not a DPDK port moves nothing, and the dump after registering
// re-reads the ports.
func TestDPDKLinkEvents(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "access0", LinkUp: true}})
	changes := make(chan struct{}, 8)
	d.cfg.OnPortChange = func() { changes <- struct{}{} }
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	d.circuits.put(&circuit{ACID: "ac-1", PortName: "access0", SwIfIndex: 101, OwnsSubif: true})
	api.ifEvents = make(chan ifEvent)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api.ifs[0].LinkUp = false
	d.watchDPDKLinks(ctx, api)
	waitChange := func() {
		t.Helper()
		select {
		case <-changes:
		case <-time.After(2 * time.Second):
			t.Fatal("no port change")
		}
	}
	waitChange() // the re-read found it down
	if len(d.portsDown([]string{"access0"})) != 1 {
		t.Fatal("access0 not down after the re-read")
	}
	api.ifEvents <- ifEvent{SwIfIndex: 101, LinkUp: true}
	api.ifEvents <- ifEvent{SwIfIndex: 77, LinkUp: false}
	api.ifEvents <- ifEvent{SwIfIndex: 1, LinkUp: true}
	waitChange()
	if len(d.portsDown([]string{"access0"})) != 0 {
		t.Fatal("access0 still down")
	}
	select {
	case <-changes:
		t.Fatal("the sub-interface's event moved the port")
	default:
	}

	// No DPDK port, or no watch, follows nothing.
	d3 := New(slog.Default(), Config{}, nil)
	d3.watchDPDKLinks(ctx, api)
	api2 := &fakeAPI{failDump: "interface_events"}
	d.watchDPDKLinks(ctx, api2)
	// A re-read that fails leaves the events to carry the links.
	d.watchDPDKLinks(ctx, &fakeAPI{failDump: "interfaces", ifEvents: make(chan ifEvent)})
}

// The kernel interface's MAC is read in the agent's namespace; a
// missing interface is an error, which fails the vdev's claim.
func TestHostInterfaceMAC(t *testing.T) {
	if _, err := hostInterfaceMAC("lo"); err != nil {
		t.Fatal(err)
	}
	if _, err := hostInterfaceMAC("osvbng-no-such-if"); err == nil {
		t.Fatal("a missing interface has a MAC")
	}
}

// ADR 0052 point 10, DPP-20: bng_srg's UNSUPPORTED is a port refusing
// the virtual MAC, and the group's refusal names its ports.
func TestVmacRefusedNamesThePorts(t *testing.T) {
	err := srgError(&srgState{id: "srg-1", ports: []string{"access0", "access1"}},
		fmt.Errorf("bng_srg_set_state: %w", vmacRefused(api.UNSUPPORTED)))
	if !errors.Is(err, errVmacRefused) || !strings.Contains(err.Error(), "srg srg-1 on ports access0,access1: bng_srg_set_state: a port refuses the group's virtual mac") {
		t.Fatalf("err = %v", err)
	}
	other := vmacRefused(api.INVALID_VALUE)
	if errors.Is(other, errVmacRefused) || srgError(&srgState{id: "srg-1"}, other).Error() != "srg srg-1: "+other.Error() {
		t.Fatalf("other = %v", other)
	}
}

// SSR-1, SSR-2 (ADR 0114): the dpdk section says no-multi-seg unless
// the launch carries jumbo frames, whatever else it holds.
func TestStartupConfIsSingleSegmentUnlessJumbo(t *testing.T) {
	lc := defaultLaunchConfig()
	lc.FilePrefix = "p"
	lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:12:00.0"}}
	single := renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/x.evt")
	if !strings.Contains(single, "\n  no-multi-seg\n") {
		t.Fatalf("no launch entity and not single-segment:\n%s", single)
	}
	jumbo := renderStartupConf(lc, settingsOf(&upv1.DataplaneLaunch{Id: "up1", JumboFrames: true}), "/dev/shm/x", "/x.evt")
	if strings.Contains(jumbo, "no-multi-seg") {
		t.Fatalf("jumbo frames asked for and single-segment:\n%s", jumbo)
	}
	// The option is the dpdk section's; a dataplane with no DPDK port
	// has no such section to carry it.
	lc.DPDK = nil
	if strings.Contains(renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/x.evt"), "no-multi-seg") {
		t.Fatal("no dpdk port, yet the option")
	}
}

// SSR-4, SSR-6: on a dataplane started without jumbo frames a DPDK
// port's MTU over one buffer is refused with the setting named and
// nothing is sized; at the limit it is carried, and a dataplane
// started with jumbo frames carries 9000.
func TestAPortOverOneBufferIsRefusedOnASingleSegmentDataplane(t *testing.T) {
	d, api := newDPDKDriver(t, []ifDetail{{Index: 1, Sup: 1, Name: "access0", MTU: 1500}})
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	d.launchMu.Lock()
	d.launched = &launchSettings{}
	d.launchMu.Unlock()
	api.calls = nil
	err := d.ApplyEntity("dataplane_port", "access0", portEntity("access0", 9000))
	if err == nil || !strings.Contains(err.Error(), "mtu 9000 is over one receive buffer (2000)") || !strings.Contains(err.Error(), "dataplane/config/jumbo-frames") {
		t.Fatalf("a port at 9000 on a single-segment dataplane: %v", err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "hw_mtu ") || strings.HasPrefix(c, "mtu ") {
			t.Fatalf("the refused port was sized: %v", api.calls)
		}
	}
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", singleSegmentMTU))

	d.launchMu.Lock()
	d.launched = &launchSettings{Jumbo: true}
	d.launchMu.Unlock()
	mustApply(t, d, "dataplane_port", "access0", portEntity("access0", 9000))
}

// ADR 0148: a ring the operator sized is its port's dev line and its
// share of the buffer pool. The user plane's size is every DPDK
// port's, a port's own wins over it, a member of an aggregate takes
// its role's, and a ring left alone is not written, so a user plane
// that sizes none renders what it rendered before the setting.
func TestRingSizesAreEachPortsDevLineAndItsBuffers(t *testing.T) {
	fakeEnv(t, map[string]string{})
	fakeKernelDrivers(t, map[string]string{"0000:01:00.0": "mlx5_core", "0000:3b:00.0": "vfio-pci", "0000:3b:00.1": "vfio-pci", "0000:3b:00.2": "vfio-pci"})
	ports, _, err := parseDPDKPorts("core1:0000:01:00.0;access0:0000:3b:00.0+0000:3b:00.1;core0:0000:3b:00.2")
	if err != nil {
		t.Fatal(err)
	}
	lc := defaultLaunchConfig()
	lc.DPDK = ports
	e := &upv1.DataplaneLaunch{Id: "up", RxDescriptors: 2048, TxDescriptors: 2048,
		PortDescriptors: []*upv1.PortDescriptors{{Port: "access0", RxDescriptors: 4096}, {Port: "elsewhere", TxDescriptors: 512}}}
	ls := settingsOf(e)
	conf := renderStartupConf(lc, ls, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{
		"  dev 0000:01:00.0 { name core1 num-rx-queues 1 num-rx-desc 2048 num-tx-desc 2048 }\n",
		"  dev 0000:3b:00.0 { name access0-m0 num-rx-queues 1 num-rx-desc 4096 num-tx-desc 2048 }\n",
		"  dev 0000:3b:00.1 { name access0-m1 num-rx-queues 1 num-rx-desc 4096 num-tx-desc 2048 }\n",
		"  dev 0000:3b:00.2 { name core0 num-rx-queues 1 num-rx-desc 2048 num-tx-desc 2048 }\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q:\n%s", want, conf)
		}
	}
	if got := rxRingBuffers(ports, ls); got != 2048+4096+4096+2048 {
		t.Errorf("the receive rings hold %d buffers", got)
	}
	if got := txRingBuffers(ports, ls); got != 4*2048 {
		t.Errorf("the transmit rings hold %d buffers", got)
	}
	// Unset packet-buffers follows the rings.
	if got := lc.settings(e).PacketBuffers; got != defaultPacketBuffers+rxRingBuffers(ports, lc.settings(e))+txRingBuffers(ports, lc.settings(e)) {
		t.Errorf("packet-buffers = %d", got)
	}
	// A transmit ring alone, and a ConnectX port sized back to VPP's
	// 1024, which is written because the driver's own size differs.
	one := settingsOf(&upv1.DataplaneLaunch{Id: "up", PortDescriptors: []*upv1.PortDescriptors{
		{Port: "core0", TxDescriptors: 4096}, {Port: "core1", RxDescriptors: 1024}}})
	conf = renderStartupConf(lc, one, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{
		"  dev 0000:01:00.0 { name core1 num-rx-queues 1 num-rx-desc 1024 }\n",
		"  dev 0000:3b:00.0 { name access0-m0 num-rx-queues 1 }\n",
		"  dev 0000:3b:00.2 { name core0 num-rx-queues 1 num-tx-desc 4096 }\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q:\n%s", want, conf)
		}
	}
}

// ADR 0148: a ring that is not a power of two from 64 to 32768 is
// refused with the leaf and the number. A role this node does not hold
// is not judged.
func TestRingSizesNoDriverTakesAreRefused(t *testing.T) {
	fakeEnv(t, map[string]string{})
	fakeKernelDrivers(t, map[string]string{"0000:3b:00.0": "vfio-pci"})
	ports, _, err := parseDPDKPorts("access0:0000:3b:00.0")
	if err != nil {
		t.Fatal(err)
	}
	lc := defaultLaunchConfig()
	lc.DPDK = ports
	for name, tc := range map[string]struct {
		e    *upv1.DataplaneLaunch
		want string
	}{
		"not a power of two": {&upv1.DataplaneLaunch{RxDescriptors: 3000}, "rx-descriptors is 3000, a ring is a power of two from 64 to 32768"},
		"too small":          {&upv1.DataplaneLaunch{TxDescriptors: 32}, "tx-descriptors is 32"},
		"too large":          {&upv1.DataplaneLaunch{RxDescriptors: 65536}, "rx-descriptors is 65536"},
		"a port's receive":   {&upv1.DataplaneLaunch{PortDescriptors: []*upv1.PortDescriptors{{Port: "access0", RxDescriptors: 100}}}, "port access0 rx-descriptors is 100"},
		"a port's transmit":  {&upv1.DataplaneLaunch{PortDescriptors: []*upv1.PortDescriptors{{Port: "access0", TxDescriptors: 100}}}, "port access0 tx-descriptors is 100"},
	} {
		err := lc.checkLaunch(lc.settings(tc.e))
		if !errors.Is(err, errDescriptors) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := &upv1.DataplaneLaunch{RxDescriptors: 2048, TxDescriptors: 512,
		PortDescriptors: []*upv1.PortDescriptors{{Port: "elsewhere", RxDescriptors: 4096}}}
	if err := lc.checkLaunch(lc.settings(ok)); err != nil {
		t.Errorf("sizes every driver takes, and a role held elsewhere: %v", err)
	}
}
