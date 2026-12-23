// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostvm

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// Device is a network device of the host as `osvbng vm devices` lists
// it: what an operator, or the host's setup script (deploy/host, osvbng
// #890), chooses the VM's devices from without reading /sys.
type Device struct {
	Address string
	// Net is its kernel interface; empty when its driver makes none
	// (vfio-pci, or no driver).
	Net    string
	Driver string
	// Node is its NUMA node, -1 where the host names none.
	Node int
	// Link is the interface's operstate, empty without an interface.
	Link string
	// VFs of MaxVFs virtual functions are made on it; MaxVFs is 0 on a
	// device that offers none.
	VFs, MaxVFs int
	// Parent is the physical function a virtual function is of.
	Parent string
	// InUse is an interface with an address of its own: the host uses
	// it, and `osvbng vm check` refuses it.
	InUse bool
}

// Devices lists the host's network devices (PCI class 02), in address
// order.
func (e Env) Devices(ctx context.Context) []Device {
	entries, _ := os.ReadDir(e.path("/sys/bus/pci/devices"))
	var out []Device
	for _, entry := range entries {
		dir := "/sys/bus/pci/devices/" + entry.Name()
		if !strings.HasPrefix(e.read(dir+"/class"), "0x02") {
			continue
		}
		d := Device{Address: entry.Name(), Node: -1}
		if n, err := strconv.Atoi(e.read(dir + "/numa_node")); err == nil {
			d.Node = n
		}
		if target, err := os.Readlink(e.path(dir + "/driver")); err == nil {
			d.Driver = filepath.Base(target)
		}
		if target, err := os.Readlink(e.path(dir + "/physfn")); err == nil {
			d.Parent = filepath.Base(target)
		}
		d.VFs, _ = strconv.Atoi(e.read(dir + "/sriov_numvfs"))
		d.MaxVFs, _ = strconv.Atoi(e.read(dir + "/sriov_totalvfs"))
		if nets, _ := os.ReadDir(e.path(dir + "/net")); len(nets) > 0 {
			d.Net = nets[0].Name()
			d.Link = e.read("/sys/class/net/" + d.Net + "/operstate")
			addrs, _ := e.Sys.Run(ctx, 10*time.Second, "ip", "-o", "addr", "show", "dev", d.Net, "scope", "global")
			d.InUse = strings.TrimSpace(string(addrs)) != ""
		}
		out = append(out, d)
	}
	return out
}

// printDevices writes the list a line a device, every cell present so
// that a script reads it by column.
func printDevices(w io.Writer, devices []Device) {
	cell := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "address\tinterface\tdriver\tnuma-node\tlink\tvfs\tfunction-of\thost-uses-it")
	for _, d := range devices {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%d/%d\t%s\t%t\n",
			d.Address, cell(d.Net), cell(d.Driver), d.Node, cell(d.Link), d.VFs, d.MaxVFs, cell(d.Parent), d.InUse)
	}
	tw.Flush()
}

// Propose is the CPUs a VM with those devices is pinned to when the
// operator names none: the CPUs of the devices' NUMA node, lowest
// first, without CPU 0 and the threads of its core, which stay the
// host's (hostprep keeps CPU 0 out of every plan), and cut to count
// when one is asked for. Devices on no node, or none, take node 0's
// CPUs. It is a proposal: `osvbng vm check` holds whatever is chosen.
func (e Env) Propose(devices []string, count int) (node int, cpus []int, err error) {
	node = -1
	for _, d := range devices {
		if !pciAddress.MatchString(d) {
			return 0, nil, fmt.Errorf("device %q is not a PCI address like 0000:41:00.0", d)
		}
		n, convErr := strconv.Atoi(e.read("/sys/bus/pci/devices/" + d + "/numa_node"))
		if convErr != nil || n < 0 {
			continue
		}
		if node >= 0 && n != node {
			return 0, nil, fmt.Errorf("device %s is on NUMA node %d and another on node %d: give the VM devices of one node", d, n, node)
		}
		node = n
	}
	if node < 0 {
		node = 0
	}
	present, err := hostprep.ParseCPUs(e.read("/sys/devices/system/cpu/present"))
	if err != nil {
		return 0, nil, fmt.Errorf("the host's CPUs: %v", err)
	}
	hosts := map[int]bool{0: true}
	if siblings, sibErr := hostprep.ParseCPUs(e.read("/sys/devices/system/cpu/cpu0/topology/thread_siblings_list")); sibErr == nil {
		for _, c := range siblings {
			hosts[c] = true
		}
	}
	for _, c := range present {
		// A host with no NUMA nodes names none for a CPU: all are node 0's.
		if n := e.nodeOf(c); hosts[c] || (n >= 0 && n != node) {
			continue
		}
		cpus = append(cpus, c)
	}
	if count > 0 {
		if count > len(cpus) {
			return 0, nil, fmt.Errorf("NUMA node %d has %d CPUs for a VM, %d were asked for", node, len(cpus), count)
		}
		cpus = cpus[:count]
	}
	if len(cpus) == 0 {
		return 0, nil, fmt.Errorf("NUMA node %d has no CPU for a VM beside the host's own", node)
	}
	return node, cpus, nil
}
