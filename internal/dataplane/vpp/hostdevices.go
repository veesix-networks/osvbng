// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// HostDevices is what this node could carry a port on (ADR 0127 point
// 4), so the operator binds roles from the control plane without
// logging in: every PCI network device, those on vfio-pci included,
// and every kernel interface not on PCI that a port is bound to (a
// veth of a lab), each with the role this life bound it to. Read from
// sysfs at each report, which is a few dozen small files. A driver
// that does not launch VPP binds nothing and reports nothing.
func (d *Driver) HostDevices() []*upv1.HostDevice {
	if !d.cfg.LaunchVPP {
		return nil
	}
	bound := map[string]string{}
	for ifname, role := range d.cfg.HostPorts {
		bound[ifname] = role
	}
	for _, a := range d.cfg.Aggregates {
		for _, m := range a.Members {
			if m.HostIf != "" {
				bound[m.HostIf] = a.Role
			}
		}
	}
	for _, p := range d.cfg.Launch.DPDK {
		role := p.Role
		if p.Of != "" {
			role = p.Of
		}
		if p.PCI != "" {
			bound[p.PCI] = role
		}
	}

	var out []*upv1.HostDevice
	seen := map[string]bool{}
	pciDir := filepath.Join(sysRoot, "sys/bus/pci/devices")
	entries, _ := os.ReadDir(pciDir)
	for _, e := range entries {
		addr := e.Name()
		dir := filepath.Join(pciDir, addr)
		// PCI class 0x02 is a network controller.
		if class := readSys(filepath.Join(dir, "class")); !strings.HasPrefix(class, "0x02") {
			continue
		}
		dev := &upv1.HostDevice{PciAddress: addr, NumaNode: -1, Port: bound[addr]}
		if link, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			dev.Driver = filepath.Base(link)
		}
		if n, err := strconv.Atoi(readSys(filepath.Join(dir, "numa_node"))); err == nil {
			dev.NumaNode = int32(n)
		}
		// A NIC's interface is under net/; a virtio NIC's under the
		// virtio device its PCI function carries (virtio0/net/).
		nets, _ := filepath.Glob(filepath.Join(dir, "net", "*"))
		if len(nets) == 0 {
			nets, _ = filepath.Glob(filepath.Join(dir, "virtio*", "net", "*"))
		}
		if len(nets) > 0 {
			dev.KernelName = filepath.Base(nets[0])
			kernelLink(dev)
			seen[dev.KernelName] = true
			if dev.Port == "" {
				dev.Port = bound[dev.KernelName]
			}
		}
		out = append(out, dev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PciAddress < out[j].PciAddress })
	var others []string
	for ifname := range bound {
		if !pciAddress.MatchString(ifname) && !seen[ifname] {
			others = append(others, ifname)
		}
	}
	sort.Strings(others)
	for _, ifname := range others {
		dev := &upv1.HostDevice{KernelName: ifname, NumaNode: -1, Port: bound[ifname]}
		if link, err := os.Readlink(filepath.Join(sysRoot, "sys/class/net", ifname, "device", "driver")); err == nil {
			dev.Driver = filepath.Base(link)
		}
		kernelLink(dev)
		out = append(out, dev)
	}
	return out
}

// kernelLink fills a device's MAC and link from its kernel interface.
func kernelLink(dev *upv1.HostDevice) {
	dir := filepath.Join(sysRoot, "sys/class/net", dev.KernelName)
	dev.Mac = readSys(filepath.Join(dir, "address"))
	dev.LinkUp = readSys(filepath.Join(dir, "carrier")) == "1"
}

func readSys(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
