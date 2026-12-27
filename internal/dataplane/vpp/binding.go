// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vishvananda/netlink"
)

// nodeBinding is the binding of roles to devices the node gave the
// agent (ADR 0052 point 1): host-ports, dpdk-ports and dpdk-vdevs as
// written, kept so each launch can override a role with the devices
// the configuration names (ADR 0127 point 3).
type nodeBinding struct {
	Host, DPDK, Vdevs string
}

// binding is what one dataplane life binds: the kernel interfaces under
// af_packet, the DPDK devices, the aggregates among them, and the roles
// that could not be bound, with why.
type binding struct {
	HostPorts  map[string]string
	Aggregates []aggregate
	DPDK       []dpdkPort
	Unbound    map[string]string
}

// bind is the node's binding with every role configured names taken
// from there instead (ADR 0127 point 3): a role configured with
// devices is the configuration's whatever the node says, and a role
// with none stays the node's. A role in refused is the
// configuration's too, and left unbound with the reason (a device
// this node does not have). A configured device is a PCI address,
// run under DPDK, or a kernel interface, run under af_packet; a role
// that names both kinds cannot be one port and is left unbound with
// the reason, which its DataplanePort is refused with. The merged
// binding is read by the same parsers as the node's, so it is held to
// the same rules: one binding a role, one role a device.
func (n nodeBinding) bind(configured map[string][]string, refused map[string]string) (binding, error) {
	host, dpdk, vdevs := n.Host, n.DPDK, n.Vdevs
	mixed := map[string]string{}
	for role, why := range refused {
		mixed[role] = why
	}
	if len(configured) > 0 || len(refused) > 0 {
		var hostAdd, dpdkAdd []string
		roles := make([]string, 0, len(configured)+len(refused))
		for role := range configured {
			roles = append(roles, role)
		}
		for role := range refused {
			if _, ok := configured[role]; !ok {
				roles = append(roles, role)
			}
		}
		sort.Strings(roles)
		for _, role := range roles {
			host = dropRole(host, role, false)
			dpdk = dropRole(dpdk, role, true)
			vdevs = dropRole(vdevs, role, false)
			devs := configured[role]
			if len(devs) == 0 || refused[role] != "" {
				continue
			}
			pcis := 0
			for _, d := range devs {
				if pciAddress.MatchString(d) {
					pcis++
				}
			}
			switch pcis {
			case len(devs):
				dpdkAdd = append(dpdkAdd, role+":"+strings.Join(devs, "+"))
			case 0:
				hostAdd = append(hostAdd, strings.Join(devs, "+")+":"+role)
			default:
				mixed[role] = "its devices are PCI addresses and kernel interfaces both: a port is carried by devices of one kind"
			}
		}
		host = joinSpec(host, hostAdd)
		dpdk = joinSpec(dpdk, dpdkAdd)
	}
	b, err := parseBinding(host, dpdk, vdevs)
	if err != nil {
		return b, err
	}
	for role, why := range mixed {
		b.Unbound[role] = why
	}
	return b, nil
}

// dropRole removes a role's pairs from a binding written as pairs
// separated by ";": "device:role" for host-ports and dpdk-vdevs,
// "role:device" for dpdk-ports (roleFirst).
func dropRole(spec, role string, roleFirst bool) string {
	var kept []string
	for _, pair := range strings.Split(spec, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		var r string
		if roleFirst {
			r, _, _ = strings.Cut(pair, ":")
		} else if i := strings.LastIndex(pair, ":"); i >= 0 {
			r = pair[i+1:]
		}
		if r != role {
			kept = append(kept, pair)
		}
	}
	return strings.Join(kept, ";")
}

func joinSpec(spec string, add []string) string {
	parts := add
	if spec != "" {
		parts = append([]string{spec}, add...)
	}
	return strings.Join(parts, ";")
}

// parseBinding reads the three settings into one binding and refuses a
// role bound twice or a device bound to two roles (DPP-26): a role is
// one device, or the several of one binding (ADR 0111 point 1).
func parseBinding(host, dpdkSpec, vdevSpec string) (binding, error) {
	hostPorts, aggregates, err := parseHostPorts(host)
	if err != nil {
		return binding{}, err
	}
	dpdk, unbound, err := parseDPDKPorts(dpdkSpec)
	if err != nil {
		return binding{}, fmt.Errorf("setting \"dpdk-ports\": %w", err)
	}
	vdevs, err := parseDPDKVdevs(vdevSpec)
	if err != nil {
		return binding{}, fmt.Errorf("setting \"dpdk-vdevs\": %w", err)
	}
	dpdk = append(dpdk, vdevs...)
	seen := map[string]bool{}
	for _, role := range hostPorts {
		seen[role] = true
	}
	for _, a := range aggregates {
		if seen[a.Role] {
			return binding{}, fmt.Errorf("port %q is bound twice: a role is one binding of one kind", a.Role)
		}
		seen[a.Role] = true
	}
	dpdkAggs := dpdkAggregates(dpdk)
	for _, a := range dpdkAggs {
		if seen[a.Role] {
			return binding{}, fmt.Errorf("port %q is bound twice: a role is one binding of one kind", a.Role)
		}
		seen[a.Role] = true
	}
	aggregates = append(aggregates, dpdkAggs...)
	pci := map[string]bool{}
	for _, p := range dpdk {
		if p.PCI != "" {
			if pci[p.PCI] {
				return binding{}, fmt.Errorf("device %s is bound twice", p.PCI)
			}
			pci[p.PCI] = true
		}
		if p.Of != "" {
			continue // counted under its role above
		}
		if seen[p.Role] {
			return binding{}, fmt.Errorf("port %q is bound twice: a role is one device of one kind", p.Role)
		}
		seen[p.Role] = true
	}
	for role := range unbound {
		if seen[role] {
			return binding{}, fmt.Errorf("port %q is bound twice: a role is one device of one kind", role)
		}
		seen[role] = true
	}
	return binding{HostPorts: hostPorts, Aggregates: aggregates, DPDK: dpdk, Unbound: unbound}, nil
}

// portsRecord is the file beside startup.conf that holds the devices
// the configuration named when this VPP life was launched, read back
// by an agent that adopts it, which then binds as that life did.
const portsRecord = "ports.json"

// The node's paths and the script that binds an Intel device to
// vfio-pci with the host's checks (deploy/deb/bind-dpdk-ports.sh);
// variables so a test runs against a temporary tree.
var (
	sysRoot      = "/"
	bindDPDKPath = "/usr/lib/osvbng/bind-dpdk-ports"
	runBindDPDK  = func(spec string) ([]byte, error) {
		cmd := exec.Command(bindDPDKPath)
		cmd.Env = append(os.Environ(), "OSVBNG_DPDK_PORTS="+spec)
		return cmd.CombinedOutput()
	}
	// prepareHostIf brings a kernel interface a port is bound to up and
	// promiscuous, as the user plane's supervisor does for the node's
	// own (docker/up-entrypoint.sh): VPP reads it through a packet
	// socket, which sees only what the NIC lets through, and a real or
	// virtio NIC filters out the subscribers' tagged frames and a
	// resilience group's virtual MAC (found by tests/56, #852).
	prepareHostIf = func(ifname string) error {
		link, err := netlink.LinkByName(ifname)
		if err != nil {
			return err
		}
		if err := netlink.LinkSetUp(link); err != nil {
			return err
		}
		return netlink.SetPromiscOn(link) // covskip: the kernel takes the step before it from root alone, and no test runs as root; tests/56-host-packages proves it on an installed host
	}
)

// deviceMissing says why this node cannot carry a configured device,
// empty when it has it: a PCI address with no device, or a kernel
// interface that does not exist.
func deviceMissing(dev string) string {
	if pciAddress.MatchString(dev) {
		if _, err := os.Stat(filepath.Join(sysRoot, "sys/bus/pci/devices", strings.ToLower(dev))); err != nil {
			return "this node has no PCI device " + dev
		}
		return ""
	}
	if _, err := os.Stat(filepath.Join(sysRoot, "sys/class/net", dev)); err != nil {
		return "this node has no interface " + dev
	}
	return ""
}

// bindLife fixes the ports of the dataplane life about to start, or of
// the one just adopted, from the node's binding and the devices the
// configuration named (ADR 0127 point 3). A configured device this node
// does not have leaves its role unbound with the reason, which its
// DataplanePort is refused with, and never stops the other ports.
// prepare is a launch: the Intel devices among them are bound to
// vfio-pci first, where the node has the script that does so with the
// host's checks (an installed host; a container's node binds its
// own), and a role the script refuses is left unbound with what it
// said. An adopted life is not touched: its devices are VPP's already.
func (d *Driver) bindLife(configured map[string][]string, prepare bool) error {
	refused := map[string]string{}
	for role, devs := range configured {
		for _, dev := range devs {
			if why := deviceMissing(dev); why != "" {
				refused[role] = why
				break
			}
		}
	}
	if prepare {
		for role, devs := range configured {
			if refused[role] != "" || len(devs) == 0 || pciAddress.MatchString(devs[0]) {
				continue
			}
			for _, ifname := range devs {
				if err := prepareHostIf(ifname); err != nil {
					refused[role] = fmt.Sprintf("interface %s could not be brought up promiscuous: %v", ifname, err)
					break
				}
			}
		}
		if _, err := os.Stat(bindDPDKPath); err == nil {
			roles := make([]string, 0, len(configured))
			for role := range configured {
				roles = append(roles, role)
			}
			sort.Strings(roles)
			for _, role := range roles {
				devs := configured[role]
				if refused[role] != "" || len(devs) == 0 || !pciAddress.MatchString(devs[0]) {
					continue
				}
				out, err := runBindDPDK(role + ":" + strings.Join(devs, "+"))
				said := strings.TrimSpace(string(out))
				if err != nil {
					if said == "" {
						said = err.Error()
					}
					refused[role] = said
					continue
				}
				if said != "" {
					d.log.Info("dpdk devices ready", "port", role, "binding", said)
				}
			}
		}
	}
	b, err := d.cfg.Node.bind(configured, refused)
	if err != nil {
		return err
	}
	if len(b.DPDK) > 0 && d.cfg.Launch.Hugepages == 0 {
		// DPDK runs from the hugepages sized for it (ADR 0052 point 8):
		// a node prepared for kernel ports alone has none.
		for _, p := range b.DPDK {
			role := p.Role
			if p.Of != "" {
				role = p.Of
			}
			b.Unbound[role] = "a DPDK device needs hugepages, and this node has none sized for its user plane"
		}
		b, err = d.cfg.Node.bind(configured, b.Unbound)
		if err != nil { // covskip: the same binding with fewer roles parses as it did
			return err
		}
	}
	d.cfg.HostPorts, d.cfg.Aggregates, d.cfg.UnboundPorts = b.HostPorts, b.Aggregates, b.Unbound
	d.cfg.Launch.DPDK = b.DPDK
	if len(b.DPDK) > 0 && d.cfg.Launch.FilePrefix == "" {
		d.cfg.Launch.FilePrefix = dpdkFilePrefix()
	}
	return nil
}

// holdDevices keeps the devices a DataplanePort names for the next
// launch; none returns the role to the node's binding.
func (d *Driver) holdDevices(role string, devices []string) {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	if d.heldPorts == nil {
		d.heldPorts = map[string][]string{}
	}
	if len(devices) == 0 {
		delete(d.heldPorts, role)
		return
	}
	d.heldPorts[role] = append([]string(nil), devices...)
}

// HoldPorts replaces the devices held for the next launch with every
// port's from the agent's mirror, before a dataplane life starts: a
// user plane that starts with the control plane away, or for the first
// time after its first sync, binds the ports its configuration names.
func (d *Driver) HoldPorts(devices map[string][]string) {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	d.heldPorts = map[string][]string{}
	for role, devs := range devices {
		if len(devs) > 0 {
			d.heldPorts[role] = append([]string(nil), devs...)
		}
	}
}

func samePorts(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for role, devs := range a {
		if strings.Join(devs, "+") != strings.Join(b[role], "+") {
			return false
		}
	}
	return true
}
