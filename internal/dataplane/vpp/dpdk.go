// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// DPDK ports (ADR 0052 points 2, 6 to 10; research/dataplane-port.md).
// The node binds a role to a device: the SR-IOV device plugin hands the
// pod one PF or VF per role's resource, pre-bound to vfio-pci, and puts
// its PCI address in PCIDEVICE_<RESOURCE> (DPP-7, DPP-8, DPP-10). VPP's
// dpdk plugin attaches devices only at its start (DPP-4), so a DPDK
// port is rendered into startup.conf named by its role (`dev <pci> {
// name <role> }`, DPP-5) and found by that name in every VPP life,
// launched or adopted. From there it is a port like an af_packet one:
// down until its DataplanePort applies, its MTU from the entity, its
// link in the table links.go keeps, from VPP's interface events
// instead of the kernel carrier (DPP-18).
//
// The lab runs the same path over DPDK's net_af_packet virtual device
// on a veth (ADR 0052 point 11). A vdev takes no `dev { name }`; VPP
// names it af_packet<port id>, and the driver renames it to its role
// after the launch, finding it by the MAC the PMD copies from its
// kernel interface (Brandon, 2026-11-07, issue #342): an observed fact,
// not DPDK's probe order. Once renamed it is found by role like a PCI
// port.

// dpdkPort is one role the node binds to a DPDK device: a PCI address
// from the device plugin, or for the lab a kernel interface under a
// net_af_packet vdev.
type dpdkPort struct {
	// Of is the aggregated role this device is a member of, and Role
	// then the member's own name, `<role>-m<n>` (ADR 0111, aggregate.go);
	// empty for a role bound to this one device.
	Of    string
	Role  string
	PCI   string // "dddd:bb:dd.f"; empty for a vdev
	Iface string // the vdev's kernel interface; empty for a PCI port
	// Kernel is the kernel driver the device is bound to when the
	// agent starts ("vfio-pci", "mlx5_core"), empty when sysfs does
	// not say. Read on this node and used here only: it never leaves
	// the driver (rule 5).
	Kernel string
}

func (p dpdkPort) vdev() bool { return p.PCI == "" }

// mlx5RxDesc is the receive descriptors of one queue of an mlx5 port
// (ADR 0052 point 7 as amended 2026-12-03). VPP configures a port for
// its 9000 octet default MTU with scatter over 2048 octet buffers, and
// the mlx5 PMD then reserves a power of two of descriptors for every
// packet whatever its length: 8 here (mlx5_rxq.c, "Determine the
// number of SGEs needed for a full packet and round it to the next
// power of two"; a queue holds elts_n / sges_n packets). VPP's default
// of 1024 descriptors is therefore a ring of 128 packets, measured on
// hw-mlx5 with VPP stopped across a burst, and what it drops is in no
// counter before ConnectX-7 (nic-mlx5.md, "out_of_buffer statistics
// are not available"). 8192 is the 1024 packets a vfio port's default
// ring holds.
const (
	mlx5KernelDriver = "mlx5_core"
	mlx5RxDesc       = 8192
)

func (p dpdkPort) mlx5() bool { return p.Kernel == mlx5KernelDriver }

// pciKernelDriver names the kernel driver a PCI device is bound to,
// from the driver link sysfs keeps for it; empty when there is none to
// read. A variable so a test names a driver without a device.
var pciKernelDriver = func(addr string) string {
	link, err := os.Readlink("/sys/bus/pci/devices/" + addr + "/driver")
	if err != nil {
		return ""
	}
	return filepath.Base(link)
}

// pciNetdev names the kernel interface of a PCI device, which a
// ConnectX port keeps while DPDK holds it; empty when the device has
// none (an Intel port on vfio-pci). A variable so a test names one
// without a device.
var pciNetdev = func(addr string) string {
	entries, err := os.ReadDir("/sys/bus/pci/devices/" + addr + "/net")
	if err != nil || len(entries) == 0 {
		return ""
	}
	return entries[0].Name()
}

// sizeDPDKKernel gives the kernel interface of each of the port's
// DPDK devices that keeps one the port's MTU and room for two tags,
// as an af_packet port's has (kernelTagRoom). A ConnectX port's frame
// limit is its kernel interface's MTU even under DPDK, and VPP sizes
// the device by the room for tags its PMD reports, which for mlx5 is
// one: a full-size packet behind two tags, 1526 octets, was refused at
// transmit and on receive, counted by the card (`tx_errors_phy`) and
// by nothing of VPP's (osvbng #712). VPP's own hardware MTU cannot
// carry the room: linux-cp ties it to the packet MTU of the port's
// interface, which must stay the port's. Called after everything that
// sets an MTU through VPP, each of which writes the device's again.
func (d *Driver) sizeDPDKKernel(id, name string, mtu uint32) error {
	for _, p := range d.cfg.Launch.DPDK {
		if (p.Role != name && p.Of != name) || p.PCI == "" {
			continue
		}
		ifname := pciNetdev(p.PCI)
		if ifname == "" {
			continue
		}
		if err := setHostInterfaceMTU(ifname, mtu+kernelTagRoom); err != nil {
			return fmt.Errorf("dataplane_port %s: the kernel interface %s of its device refuses mtu %d (the port's %d and two tags): %w", id, ifname, mtu+kernelTagRoom, mtu, err)
		}
	}
	return nil
}

// rxRingBuffers is the packet buffers the receive rings of the PCI
// ports hold at all times: every descriptor of every queue owns one,
// 8192 a queue on an mlx5 port and VPP's default of 1024 on any other.
// The others were once left to the default pool, which carried them
// while a box had a worker or two: two X520 ports and four workers
// are 8192 buffers of receive ring and 10240 of transmit in a pool of
// 16384, and the load rig's box on the X520 had none free and dropped
// every DHCPDISCOVER (`rx-no-buf`; osvbng #719). A vdev's ring is its
// kernel interface's and holds none of the pool.
func rxRingBuffers(ports []dpdkPort, ls launchSettings) uint32 {
	var n uint32
	for _, p := range ports {
		if !p.vdev() {
			rx, _ := ls.ring(p)
			n += max(ls.Workers, 1) * rx
		}
	}
	return n
}

// rxDesc and txDesc are the descriptors of one receive and one
// transmit queue of a DPDK port, VPP's defaults, which a port keeps
// unless the operator sized its rings (ADR 0148) or it is an mlx5
// port, whose receive ring is mlx5RxDesc.
const (
	rxDesc = 1024
	txDesc = 1024
)

// txRingBuffers is the packet buffers the transmit rings of the PCI
// ports can hold: VPP gives a port a transmit queue a thread, the main
// thread and each worker, and a PMD frees a sent buffer only when that
// queue next transmits, so a ring that filled keeps its buffers for as
// long as its thread sends nothing. A pool without room for them ran
// dry on the load rig (osvbng #713): full-size frames at 50 Gb/s each
// way backed the rings up, the receive queues of five workers of
// eight could no longer be refilled, those workers then sent nothing,
// and their rings never gave the buffers back.
func txRingBuffers(ports []dpdkPort, ls launchSettings) uint32 {
	var n uint32
	for _, p := range ports {
		if !p.vdev() {
			_, tx := ls.ring(p)
			n += (ls.Workers + 1) * tx
		}
	}
	return n
}

// lookupEnv is the pod's environment; a variable so a test resolves a
// resource without setting the process's.
var lookupEnv = os.LookupEnv

// pciAddress is the form the device plugin writes and VPP's
// unformat_vlib_pci_addr reads: domain, bus, device, function.
var pciAddress = regexp.MustCompile(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$`)

// resourceEnv names the variable the device plugin sets for a
// resource: PCIDEVICE_ and the resource name capitalised with "." and
// "/" as "_" (sriov-network-device-plugin.md, "Pod device
// information").
func resourceEnv(resource string) string {
	r := strings.NewReplacer(".", "_", "/", "_").Replace(resource)
	return "PCIDEVICE_" + strings.ToUpper(r)
}

// parseDPDKPorts reads "access0:veesix.net/access0;core0:veesix.net/
// core0", role to device plugin resource, and resolves each resource's
// address; "access0:0000:3b:00.0" names the device itself, for a node
// with no device plugin. A role whose variable holds no address, more than one, or
// something that is not a PCI address is not rendered: it is refused,
// with the reason, when its DataplanePort arrives (ADR 0052 point 2),
// which is how the CP learns this member cannot serve it. A malformed
// setting fails the agent.
func parseDPDKPorts(spec string) ([]dpdkPort, map[string]string, error) {
	var ports []dpdkPort
	unbound := map[string]string{}
	if strings.TrimSpace(spec) == "" {
		return ports, unbound, nil
	}
	for _, pair := range strings.Split(spec, ";") {
		role, resource, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok || role == "" || resource == "" {
			return nil, nil, fmt.Errorf("want port-name:resource or port-name:pci-address, got %q", pair)
		}
		// "role:dev+dev" binds the role to several devices (ADR 0111
		// point 1), each named as a single one is. They are the members
		// of the role's aggregate, rendered under their own names; one
		// that cannot be resolved leaves the whole role unbound, never
		// an aggregate of the rest.
		devs := splitMembers(resource)
		var members []dpdkPort
		why := ""
		for n, dev := range devs {
			if dev == "" {
				return nil, nil, fmt.Errorf("want port-name:device+device, got %q", pair)
			}
			addr, reason := resolveDPDKDevice(dev)
			if reason != "" {
				why = reason
				break
			}
			p := dpdkPort{Role: role, PCI: addr, Kernel: pciKernelDriver(addr)}
			if len(devs) > 1 {
				p.Role, p.Of = memberName(role, n), role
			}
			members = append(members, p)
		}
		if why != "" {
			unbound[role] = why
			continue
		}
		ports = append(ports, members...)
	}
	return ports, unbound, nil
}

// resolveDPDKDevice is the PCI address one device of a binding names,
// or why it names none. A node with no device plugin (one box under
// compose, ADR 0088 point 4) names the device itself: the operator who
// prepared it knows its address, and a resource name can never have
// this shape (a resource holds no ":"). Otherwise it is a device plugin
// resource, which must have given the pod exactly one address.
func resolveDPDKDevice(resource string) (addr, why string) {
	if pciAddress.MatchString(resource) {
		return strings.ToLower(resource), ""
	}
	env := resourceEnv(resource)
	val, _ := lookupEnv(env)
	var addrs []string
	for _, a := range strings.Split(val, ",") {
		if a = strings.TrimSpace(a); a != "" {
			addrs = append(addrs, a)
		}
	}
	switch {
	case len(addrs) != 1:
		return "", fmt.Sprintf("resource %s gave this pod %d devices in %s, the role takes exactly one",
			resource, len(addrs), env)
	case !pciAddress.MatchString(addrs[0]):
		return "", fmt.Sprintf("%s holds %q, not a pci address", env, addrs[0])
	}
	return strings.ToLower(addrs[0]), ""
}

// dpdkAggregates is the aggregates among the DPDK ports: the roles
// bound to several devices, their members in the binding's order.
func dpdkAggregates(ports []dpdkPort) []aggregate {
	var aggs []aggregate
	at := map[string]int{}
	for _, p := range ports {
		if p.Of == "" {
			continue
		}
		i, ok := at[p.Of]
		if !ok {
			i = len(aggs)
			at[p.Of] = i
			aggs = append(aggs, aggregate{Role: p.Of, DPDK: true})
		}
		aggs[i].Members = append(aggs[i].Members, aggMember{Name: p.Role})
	}
	return aggs
}

// parseDPDKVdevs reads "eth1:access0;eth2:core0" as host-ports does:
// kernel interface to role, each a net_af_packet vdev (the lab). Sorted
// by interface so a render numbers the vdevs the same every time; the
// map's order made tests/22's render case pass by chance (#344).
//
// An aggregate of vdevs ("eth1+eth2:access0") is refused. A vdev is
// found in VPP by its kernel interface's MAC (claimVdev), and the
// members of a bond all carry the bond's, so a second dataplane life
// could not tell them apart. The lab aggregates kernel interfaces
// through host-ports, and real devices by PCI address.
func parseDPDKVdevs(spec string) ([]dpdkPort, error) {
	m, aggs, err := parseHostPorts(spec)
	if err != nil {
		return nil, err
	}
	if len(aggs) > 0 {
		return nil, fmt.Errorf("port %q: several vdevs for one port are not supported, bind kernel interfaces with host-ports or devices by pci address", aggs[0].Role)
	}
	var ports []dpdkPort
	for ifname, role := range m {
		ports = append(ports, dpdkPort{Role: role, Iface: ifname})
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Iface < ports[j].Iface })
	return ports, nil
}

// dpdkFilePrefix is the EAL's --file-prefix for this UP: VPP's default
// is the fixed "vpp", which a second VPP on the node shares (DPP-24).
// The hostname is the pod's name, unique on the node.
func dpdkFilePrefix() string {
	h, _ := os.Hostname()
	h = regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(h, "-")
	if h == "" { // covskip: every host has a name
		h = "up"
	}
	return "osvbng-" + h
}

// renderDPDK writes the dpdk block for the ports (ADR 0052 point 7).
// uio-driver vfio-pci keeps VPP's bind pass off a device the node
// already bound (DPP-8); with no PCI port at all, no-pci, since VPP
// with no device listed probes and binds every Intel Ethernet device
// on the host (init.c dpdk_bind_devices_to_uio: the allowlist is the
// listed devices, none listed means all; found reading it for the vdev
// lab). One receive queue per worker, at least one (DPP-15); a vdev
// takes the queues from dev default and its own qpairs, which bound
// what the PMD offers. A 100 ms link poll for R-117 (DPP-19). No RSS
// or strip option (DPP-23, DPP-28). A port's descriptor options are
// its rings where they are not VPP's own size: an mlx5 port's receive
// ring always (mlx5RxDesc, MLX-15) and what the operator sized (ADR
// 0148).
//
// no-multi-seg unless the user plane carries jumbo frames (ADR 0114):
// VPP otherwise asks every port for scattered receive, and a port
// asked for that cannot take its driver's vectorized receive (the
// mlx5 PMD's rx_burst_vec has no scatter). Measured on a ConnectX-5,
// eight workers stopped at 36 Gb/s of IMIX each way with their vectors
// nearly empty, and held 45 without it. The option is the section's,
// every port's at once, and it bounds a port's frame at one buffer
// (singleSegmentMTU).
func renderDPDK(b *strings.Builder, ports []dpdkPort, ls launchSettings, prefix string, on []int) {
	queues := max(ls.Workers, 1)
	pci := false
	for _, p := range ports {
		if !p.vdev() {
			pci = true
		}
	}
	b.WriteString("dpdk {\n")
	if pci {
		b.WriteString("  uio-driver vfio-pci\n")
	} else {
		b.WriteString("  no-pci\n")
	}
	fmt.Fprintf(b, "  file-prefix %s\n", prefix)
	if !ls.Jumbo {
		b.WriteString("  no-multi-seg\n")
	}
	b.WriteString("  link-state-poll-interval 0.1\n")
	vdevs := 0
	for _, p := range ports {
		if p.vdev() {
			vdevs++
			continue
		}
		// A queue for each worker, or for each of the port's own socket
		// when others are on another (ADR 0136): VPP gives queues to the
		// workers in turn, whichever socket either is on.
		n, own := queues, ""
		if mine := portWorkers(hostKernel, on, p.PCI); len(mine) > 0 {
			n, own = uint32(len(mine)), " workers "+hostprep.FormatCPUs(mine)
		}
		// A ring left at VPP's own size is not written, so a user
		// plane that sizes none starts with the configuration it had
		// before the setting (RestartPending compares the two).
		rx, tx := ls.ring(p)
		desc := ""
		if p.mlx5() || rx != rxDesc {
			desc += fmt.Sprintf(" num-rx-desc %d", rx)
		}
		if tx != txDesc {
			desc += fmt.Sprintf(" num-tx-desc %d", tx)
		}
		fmt.Fprintf(b, "  dev %s { name %s num-rx-queues %d%s%s }\n", p.PCI, p.Role, n, desc, own)
	}
	if vdevs > 0 {
		fmt.Fprintf(b, "  dev default { num-rx-queues %d }\n", queues)
		n := 0
		for _, p := range ports {
			if p.vdev() {
				fmt.Fprintf(b, "  vdev net_af_packet%d,iface=%s,qpairs=%d\n", n, p.Iface, queues)
				n++
			}
		}
	}
	b.WriteString("}\n")
}

// hostInterfaceMAC is a kernel interface's address, in the agent's own
// namespace where the vdev's PMD opened it; a variable so a test claims
// a vdev without the interface.
var hostInterfaceMAC = func(ifname string) (net.HardwareAddr, error) {
	ifi, err := net.InterfaceByName(ifname)
	if err != nil {
		return nil, err
	}
	return ifi.HardwareAddr, nil
}

// establishDPDK registers this epoch's DPDK ports from the interfaces
// VPP holds (byName, refreshed by a rename). A port VPP does not hold
// failed its setup or lost a name collision at launch, which VPP
// survives with the port missing (DPP-6): its DataplanePort is refused
// with that, and the other ports carry on. A port found admin up was
// named in an earlier agent life and counts as named, as an adopted
// af_packet port does. Nothing here touches a port's state.
func (d *Driver) establishDPDK(ctx context.Context, api apiClient, ifs []ifDetail, rep *adoptReport) error {
	byName := make(map[string]ifDetail, len(ifs))
	for _, det := range ifs {
		byName[det.Name] = det
	}
	for _, p := range d.cfg.Launch.DPDK {
		// A member of an aggregated role is no port of its own: VPP
		// holds it under its member name from the start, and the bond
		// made of it, or the member's absence, is establishAggregates'.
		if p.Of != "" {
			continue
		}
		det, ok := byName[p.Role]
		if !ok && p.vdev() {
			var err error
			if det, ok, err = d.claimVdev(ctx, api, ifs, p); err != nil {
				return err
			}
		}
		if !ok {
			why := fmt.Sprintf("dpdk device %s is not in vpp: its setup failed at launch or its name collided, vpp's log has the reason", p.PCI)
			if p.vdev() {
				why = fmt.Sprintf("the net_af_packet device on %s is not in vpp: its setup failed at launch, vpp's log has the reason", p.Iface)
			}
			d.circuits.setPortFault(p.Role, why)
			d.log.Error("dataplane port missing", "port", p.Role, "reason", why)
			continue
		}
		if p.vdev() {
			// A vdev carries its kernel interface's MAC by the PMD's
			// own choice, so the kernel's stack leaves that interface
			// as it leaves an af_packet port's (adopt.go
			// createHostPort, vbng #608).
			if _, err := takeHostInterface(p.Iface); err != nil {
				return fmt.Errorf("dpdk vdev %s (%s): %w", p.Iface, p.Role, err)
			}
		}
		d.circuits.addParent(det.Index, p.Role, det.MAC)
		d.circuits.setPortMTU(p.Role, det.MTU)
		d.circuits.setNamed(p.Role, det.AdminUp)
		d.linkMu.Lock()
		d.links[p.Role] = det.LinkUp
		d.linkMu.Unlock()
		rep.PortsAdopted++
		d.log.Info("dpdk port", "port", p.Role, "pci", p.PCI, "vdev_if", p.Iface,
			"sw_if_index", det.Index, "mac", det.MAC.String(), "admin_up", det.AdminUp, "link_up", det.LinkUp)
	}
	return nil
}

// claimVdev finds the vdev on a kernel interface by that interface's
// MAC and renames it to the role. Only a dpdk hardware interface is a
// candidate, so nothing the node or another plugin made is ever
// renamed; its VPP name is not relied on (dpdk driver.c maps "AF_PACKET
// PMD" to an af_packet prefix, but DPDK 26.03 reports net_af_packet, so
// the pinned VPP names it Ethernet<port id>, found by suite 22). More
// than one candidate is refused rather than guessed.
func (d *Driver) claimVdev(ctx context.Context, api apiClient, ifs []ifDetail, p dpdkPort) (ifDetail, bool, error) {
	mac, err := hostInterfaceMAC(p.Iface)
	if err != nil {
		return ifDetail{}, false, fmt.Errorf("dpdk vdev %s (%s): %w", p.Iface, p.Role, err)
	}
	var found []ifDetail
	for _, det := range ifs {
		if det.Index == det.Sup && det.DevType == "dpdk" &&
			det.MAC.String() == mac.String() {
			found = append(found, det)
		}
	}
	switch len(found) {
	case 0:
		return ifDetail{}, false, nil
	case 1:
	default:
		return ifDetail{}, false, fmt.Errorf("dpdk vdev %s (%s): %d interfaces carry its mac %s", p.Iface, p.Role, len(found), mac)
	}
	det := found[0]
	if err := api.SetInterfaceName(ctx, det.Index, p.Role); err != nil {
		return ifDetail{}, false, fmt.Errorf("dpdk vdev %s (%s): %w", p.Iface, p.Role, err)
	}
	d.log.Info("dpdk vdev named by role", "port", p.Role, "was", det.Name, "vdev_if", p.Iface)
	det.Name = p.Role
	return det, true, nil
}

// isDPDK reports whether the node binds the role to a DPDK device.
func (d *Driver) isDPDK(role string) bool {
	for _, p := range d.cfg.Launch.DPDK {
		if p.Role == role || p.Of == role {
			return true
		}
	}
	return false
}

// watchDPDKLinks follows the DPDK ports' links from VPP's interface
// events for the life of the attachment (DPP-18, ADR 0038 point 9):
// VPP polls each port every 100 ms (renderDPDK) and raises an event
// when the hardware link flag moves. An event for anything but a DPDK
// port's own interface is ignored; the dump after registering re-reads
// every port, so a change between the epoch's seed and the
// registration is not missed.
func (d *Driver) watchDPDKLinks(ctx context.Context, api apiClient) {
	if len(d.cfg.Launch.DPDK) == 0 || api == nil {
		return
	}
	events, err := api.WatchInterfaceEvents(ctx)
	if err != nil {
		d.log.Error("dpdk port links cannot be followed, port status and tracking are off", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.dpdkLinkEvent(ev.SwIfIndex, ev.LinkUp)
		}
	}()
	ifs, err := api.DumpInterfaces(ctx)
	if err != nil {
		d.log.Error("dpdk port links not re-read after the watch began", "err", err)
		return
	}
	for _, det := range ifs {
		d.dpdkLinkEvent(det.Index, det.LinkUp)
	}
}

func (d *Driver) dpdkLinkEvent(swIfIndex uint32, up bool) {
	// A member of an aggregated role: its link feeds the port's, which
	// is the count of members in the aggregate (aggregate.go).
	if d.aggMemberLink(swIfIndex, up) {
		return
	}
	role, ok := d.circuits.PortName(swIfIndex)
	if !ok || !d.isDPDK(role) {
		return
	}
	// VPP's own flag on a bond is up with one member in it, which is
	// not the port's link when min-links asks for more.
	if d.aggOf(role) != nil {
		return
	}
	if idx, ok := d.circuits.PortIndex(role); !ok || idx != swIfIndex {
		return
	}
	d.portLinkChanged(role, up)
}
