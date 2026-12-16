// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/veesix-networks/osvbng/internal/hostupdate"
)

// NIC is a network interface of the host as the questions show it.
type NIC struct {
	Name   string
	Driver string
	// PCI is the device's PCI address, empty for a device that is not
	// a PCI function (a virtio interface): it can be a kernel port
	// only.
	PCI   string
	State string
	// Management is the interface the default route leaves by. It is
	// never offered as a port: a port is the user plane's alone, and
	// giving it this one cuts the operator off.
	Management bool
}

// Host is what the questions need to know of the machine.
type Host struct {
	Hostname string
	CPUs     int
	NICs     []NIC
}

// ReadHost collects the facts from sysfs under root and the routing
// table.
func ReadHost(ctx context.Context, root string, sys hostupdate.System) Host {
	h := Host{}
	if name, err := os.Hostname(); err == nil {
		h.Hostname = name
	}
	if cpus, err := filepath.Glob(filepath.Join(root, "/sys/devices/system/cpu/cpu[0-9]*")); err == nil {
		h.CPUs = len(cpus)
	}
	out, _ := sys.Run(ctx, cmdLimit, "ip", "-o", "route", "show", "default")
	mgmt := ""
	if f := strings.Fields(string(out)); len(f) > 0 {
		for i, w := range f[:len(f)-1] {
			if w == "dev" {
				mgmt = f[i+1]
				break
			}
		}
	}
	devs, _ := filepath.Glob(filepath.Join(root, "/sys/class/net/*/device"))
	sort.Strings(devs)
	for _, dev := range devs {
		n := NIC{Name: filepath.Base(filepath.Dir(dev))}
		if d, err := os.Readlink(filepath.Join(dev, "driver")); err == nil {
			n.Driver = filepath.Base(d)
		}
		if d, err := os.Readlink(dev); err == nil && pciRE.MatchString(filepath.Base(d)) {
			n.PCI = filepath.Base(d)
		}
		if s, err := os.ReadFile(filepath.Join(filepath.Dir(dev), "operstate")); err == nil {
			n.State = strings.TrimSpace(string(s))
		}
		n.Management = n.Name == mgmt
		h.NICs = append(h.NICs, n)
	}
	return h
}

// Ask fills the answers not yet given, one question a line. Answers
// kept from an earlier run are not asked again (INS-4).
func Ask(p *Prompter, a *Answers, h Host) error {
	var err error
	ask := func(dst *string, question, def string, check func(string) error) {
		if err == nil && *dst == "" {
			*dst, err = p.Ask(question, def, check)
		}
	}
	notEmpty := func(s string) error {
		if s == "" {
			return fmt.Errorf("an address is needed")
		}
		return nil
	}
	ask(&a.Role, "What does this host run: box (control plane and user plane), cp, or up", RoleBox, checkRole)
	if err != nil {
		return err
	}
	switch a.Role {
	case RoleCP:
		ask(&a.CP, "Address this control plane listens on for its user planes (no TLS yet: a network only they are on)", "", notEmpty)
	case RoleUP:
		ask(&a.CP, "Address of this user plane's control plane", "", notEmpty)
	}
	if err != nil || !a.hasUP() {
		return err
	}
	ask(&a.NodeID, "Name of this node", h.Hostname, checkName)
	ask(&a.LogicalUP, "Name of the user plane, as the configuration names it under /user-planes", "up-1", checkName)
	if err != nil {
		return err
	}
	if len(a.Ports) == 0 {
		fmt.Fprintln(p.Out, "The ports. Give each interface the user plane takes a role the configuration names")
		fmt.Fprintln(p.Out, "(access0, core0), or press Enter to leave it to the host. The same role on two")
		fmt.Fprintln(p.Out, "interfaces makes them one port, a link aggregate.")
		for _, n := range h.NICs {
			if n.Management {
				fmt.Fprintf(p.Out, "  %s (%s, %s): the host's default route uses it, not offered\n", n.Name, n.Driver, n.State)
				continue
			}
			role, aerr := p.Ask(fmt.Sprintf("  %s (%s, %s) role", n.Name, n.Driver, n.State), "", func(s string) error {
				if s == "" {
					return nil
				}
				return checkName(s)
			})
			if aerr != nil {
				return aerr
			}
			if role == "" {
				continue
			}
			port := Port{Role: role, Device: n.Name, Kind: KindKernel}
			// A ConnectX port runs under DPDK beside its kernel
			// driver; the Intel families run on vfio-pci, which the
			// user plane's unit binds at its start.
			if dpdkDrivers[n.Driver] && n.PCI != "" {
				kind, aerr := p.Ask("    as a DPDK port or a kernel interface (dpdk, kernel)", KindDPDK, func(s string) error {
					if s != KindDPDK && s != KindKernel {
						return fmt.Errorf("%q is not dpdk or kernel", s)
					}
					return nil
				})
				if aerr != nil {
					return aerr
				}
				if kind == KindDPDK {
					port.Kind, port.Device = KindDPDK, n.PCI
				}
			}
			a.Ports = append(a.Ports, port)
		}
	}
	def := ""
	if h.CPUs > 2 {
		def = fmt.Sprintf("1-%d", h.CPUs-1)
	}
	ask(&a.CPUs, fmt.Sprintf("CPUs for VPP of this host's %d, the first for its main thread (a list like 2-5)", h.CPUs), def, checkCPUs)
	if err != nil {
		return err
	}
	for _, port := range a.Ports {
		if port.Kind != KindDPDK || a.Hugepages > 0 {
			continue
		}
		ask(&a.HugepageSize, "Hugepage size for the DPDK ports (2M, 1G)", "2M", func(s string) error {
			if s != "2M" && s != "1G" {
				return fmt.Errorf("%q is not 2M or 1G", s)
			}
			return nil
		})
		count := ""
		ask(&count, "How many hugepages to reserve at boot", map[string]string{"2M": "1024", "1G": "4"}[a.HugepageSize], func(s string) error {
			var n int
			if _, serr := fmt.Sscanf(s, "%d", &n); serr != nil || n < 1 || fmt.Sprint(n) != s {
				return fmt.Errorf("%q is not a count", s)
			}
			return nil
		})
		if err != nil {
			return err
		}
		fmt.Sscanf(count, "%d", &a.Hugepages)
	}
	return err
}
