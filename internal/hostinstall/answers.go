// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The roles a host can take (ADR 0086, ADR 0098 point 9).
const (
	RoleBox = "box" // the control plane and a user plane
	RoleCP  = "cp"  // the control plane alone
	RoleUP  = "up"  // a user plane alone, its control plane elsewhere
)

// Answers is everything `osvbng install` asks: the node's own
// settings, what deploy/box/env.example holds and no more. The
// subscribers' configuration is the datastore's and is never asked
// here. `--answers <file>` supplies it as JSON and nothing is asked.
type Answers struct {
	Role      string `json:"role"`
	NodeID    string `json:"node_id,omitempty"`
	LogicalUP string `json:"logical_up,omitempty"`
	// CP is the control plane's address when it is not on this host's
	// loopback: for a user plane alone, where it reaches its control
	// plane; for a control plane alone, the address it listens on for
	// its user planes. The SCi and CPRi ports are the defaults.
	CP string `json:"cp,omitempty"`
	// Ports bind roles to devices on the node, in up.env. Optional and
	// never asked since ADR 0127: a port's devices are its
	// configuration's, which win over these for a role it names.
	Ports []Port `json:"ports,omitempty"`
	// CPUs VPP runs on, as a list ("2-5", "2,3,8-11"); the first is
	// the main thread's.
	CPUs string `json:"cpus,omitempty"`
	// HugepageSize is "2M" or "1G" and Hugepages their count, both
	// empty for a user plane with kernel interfaces only.
	HugepageSize string `json:"hugepage_size,omitempty"`
	Hugepages    int    `json:"hugepages,omitempty"`
}

// Port binds a role to a device: a DPDK port by PCI address, a kernel
// interface by name.
type Port struct {
	Role   string `json:"role"`
	Device string `json:"device"`
	Kind   string `json:"kind"`
}

// The two kinds of port.
const (
	KindDPDK   = "dpdk"
	KindKernel = "kernel"
)

// mlx5 is the one kernel driver a DPDK port stays on (the ConnectX
// family, through its verbs modules).
const mlx5 = "mlx5_core"

// dpdkDrivers are the kernel drivers of the NICs osvbng runs under
// DPDK: the ConnectX family, and the Intel families the Helm charts
// support with their VFs (docs/deploy/kubernetes.md), which are bound
// to vfio-pci.
var dpdkDrivers = map[string]bool{
	mlx5:    true,
	"ixgbe": true, "ixgbevf": true,
	"i40e": true, "iavf": true,
	"ice": true,
}

func (a *Answers) hasCP() bool { return a.Role == RoleBox || a.Role == RoleCP }
func (a *Answers) hasUP() bool { return a.Role == RoleBox || a.Role == RoleUP }

var (
	nameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	pciRE  = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	cpusRE = regexp.MustCompile(`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`)
)

func checkRole(s string) error {
	if s != RoleBox && s != RoleCP && s != RoleUP {
		return fmt.Errorf("%q is not one of box, cp, up", s)
	}
	return nil
}

func checkName(s string) error {
	if !nameRE.MatchString(s) {
		return fmt.Errorf("%q is not a name: letters, digits, dot, dash and underscore, at most 63", s)
	}
	return nil
}

// cpuCount is how many CPUs a list names; an error for a list that
// is not one.
func cpuCount(list string) (int, error) {
	if !cpusRE.MatchString(list) {
		return 0, fmt.Errorf("%q is not a CPU list like 2-5 or 2,3,8-11", list)
	}
	n := 0
	for _, part := range strings.Split(list, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, _ := strconv.Atoi(lo)
		b := a
		if isRange {
			b, _ = strconv.Atoi(hi)
		}
		if b < a {
			return 0, fmt.Errorf("%q runs backwards", part)
		}
		n += b - a + 1
	}
	return n, nil
}

func checkCPUs(s string) error {
	n, err := cpuCount(s)
	if err != nil {
		return err
	}
	// One CPU leaves VPP no worker (deploy/box README).
	if n < 2 {
		return fmt.Errorf("%q is one CPU: VPP needs its main thread's and at least one worker's", s)
	}
	return nil
}

// Validate refuses a set of answers the steps could not act on, each
// refusal naming the field: an answers file is checked whole before
// the first step.
func (a *Answers) Validate() error {
	if err := checkRole(a.Role); err != nil {
		return fmt.Errorf("role: %w", err)
	}
	if a.Role != RoleBox && a.CP == "" {
		return fmt.Errorf("cp: the control plane's address is needed: where it listens for its user planes, or where this user plane reaches it")
	}
	if !a.hasUP() {
		return nil
	}
	if err := checkName(a.NodeID); err != nil {
		return fmt.Errorf("node_id: %w", err)
	}
	if err := checkName(a.LogicalUP); err != nil {
		return fmt.Errorf("logical_up: %w", err)
	}
	if err := checkCPUs(a.CPUs); err != nil {
		return fmt.Errorf("cpus: %w", err)
	}
	// Ports are optional (ADR 0127 point 6): the configuration binds
	// them. An answers file that names some binds them on the node, in
	// up.env, as an install before 1.1.0 did; the configuration's
	// devices win over them for a role it names.
	dpdk := false
	// A device carries one role. A role given to several devices of
	// one kind is one port the user plane aggregates (ADR 0111 point
	// 1), its members in the order given.
	seen := map[string]bool{}
	kindOf := map[string]string{}
	for _, p := range a.Ports {
		if err := checkName(p.Role); err != nil {
			return fmt.Errorf("ports: role: %w", err)
		}
		if seen[p.Device] {
			return fmt.Errorf("ports: %s on %s names a device twice", p.Role, p.Device)
		}
		seen[p.Device] = true
		if k, ok := kindOf[p.Role]; ok && k != p.Kind {
			return fmt.Errorf("ports: %s is given both dpdk and kernel devices: the devices of one port are of one kind", p.Role)
		}
		kindOf[p.Role] = p.Kind
		switch p.Kind {
		case KindDPDK:
			dpdk = true
			if !pciRE.MatchString(p.Device) {
				return fmt.Errorf("ports: %s: a DPDK port is a PCI address like 0000:01:00.0, not %q", p.Role, p.Device)
			}
		case KindKernel:
			if err := checkName(p.Device); err != nil {
				return fmt.Errorf("ports: %s: %w", p.Role, err)
			}
		default:
			return fmt.Errorf("ports: %s: kind %q is not dpdk or kernel", p.Role, p.Kind)
		}
	}
	switch {
	case a.HugepageSize == "" && a.Hugepages == 0:
		if dpdk {
			return fmt.Errorf("hugepages: a DPDK port needs hugepages reserved")
		}
	case a.HugepageSize != "2M" && a.HugepageSize != "1G":
		return fmt.Errorf("hugepage_size: %q is not 2M or 1G", a.HugepageSize)
	case a.Hugepages < 1:
		return fmt.Errorf("hugepages: a count goes with the size")
	}
	return nil
}
