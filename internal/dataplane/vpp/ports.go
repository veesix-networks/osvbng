// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// Dataplane ports (ADR 0052 points 4 and 5, DPP-1, DPP-16, DPP-26).
// The node binds roles to devices (host-ports for af_packet); the
// driver attaches every bound port when an epoch starts and holds it
// admin down until the CP names it with a DataplanePort, whose MTU the
// port then carries. A DataplanePort for a role the node binds nothing
// to is refused by name: that refusal is how the CP learns this member
// cannot serve the role. A port adopted from a running dataplane keeps
// the state it has until its entity is re-applied, so an agent restart
// never flaps a forwarding port.
//
// Three entities write the port's own interface: the DataplanePort,
// and an untagged circuit or uplink, which ride the port itself. The
// port's admin state is up only while the port is named and every
// untagged rider is enabled (syncPortAdmin), so a circuit applied
// before the port (apply order is not a contract) cannot bring up a
// port the CP has not named; an uplink is refused until its port is
// named, for its mirror pair's sake (applyCoreInterface). The port's
// MTU is taken by every interface riding it that sets none of its own
// (propagatePortMTU).

// defaultPortMTU is the MTU of a DataplanePort that carries none (ADR
// 0052 point 4: unset is 1500 on every port kind). The CP renders the
// default itself; this covers a zero on the wire.
const defaultPortMTU = 1500

// singleSegmentMTU is the largest L3 MTU of a DPDK port on a dataplane
// started with no-multi-seg (ADR 0114 point 4). One buffer holds 2,048
// octets of frame (VPP's default data size, which the dpdk plugin
// makes the port's largest frame when multi-segment is off); 2,000
// leaves the Ethernet header, three tags and the FCS their room. The
// CP holds the same number to decide what a user plane with no
// jumbo-frames leaf is sent (internal/cp/userplanes).
const singleSegmentMTU = 2000

// startedSingleSegment is whether the running dataplane's launch is
// known and was without jumbo frames.
func (d *Driver) startedSingleSegment() bool {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	return d.launched != nil && !d.launched.Jumbo
}

// kernelTagRoom is what an af_packet port's kernel interface carries
// above the port's MTU: two 802.1Q or 802.1ad tags, the most a
// circuit's handover stacks.
const kernelTagRoom = 8

func (d *Driver) applyPort(id string, e *upv1.DataplanePort) error {
	name := e.GetName()
	if name == "" {
		return fmt.Errorf("dataplane_port %s: no name", id)
	}
	// The contract places a port under its role name as id, which is
	// what its deletion carries; one that differs could never be
	// taken down again.
	if name != id {
		return fmt.Errorf("dataplane_port %s: id and name %q differ", id, name)
	}
	// A terminator's name resolves like a port's (design/vxlan.md T4);
	// naming it as a port would size and admin a tunnel the terminator
	// owns.
	if d.circuits.isTerminator(name) {
		return fmt.Errorf("dataplane_port %s: %q is a vxlan terminator on this UP, not a port", id, name)
	}
	// The devices the configuration names for the role are held for the
	// next launch (ADR 0127 point 5), whatever this life holds: a port
	// moved to another device keeps forwarding on the old one until the
	// operator restarts the dataplane, and the UP says a restart is
	// pending meanwhile.
	d.holdDevices(name, e.GetDevices())
	idx, ok := d.circuits.PortIndex(name)
	if !ok {
		if why := d.circuits.portFault(name); why != "" {
			return fmt.Errorf("dataplane_port %s: %s", id, why)
		}
		if len(e.GetDevices()) > 0 {
			return fmt.Errorf("dataplane_port %s: %s is held for the next dataplane start, and this one has no device bound to %q",
				id, strings.Join(e.GetDevices(), "+"), name)
		}
		return fmt.Errorf("dataplane_port %s: no device is bound to %q on this node", id, name)
	}
	mtu := e.GetMtu()
	if mtu == 0 {
		mtu = defaultPortMTU
	}
	if d.isDPDK(name) && mtu > 0xffff { // covskip: the CP's range stops far below; hw_interface_set_mtu carries a u16
		return fmt.Errorf("dataplane_port %s: mtu %d beyond a device mtu", id, mtu)
	}
	// SSR-4 (ADR 0114 point 4): a dataplane started single-segment
	// carries no frame over one buffer on a DPDK port, and says which
	// setting does. Refused here by name, before the dpdk plugin
	// refuses the device's MTU with "invalid MTU". A VPP whose start
	// this agent has no record of is not judged.
	if d.isDPDK(name) && mtu > singleSegmentMTU && d.startedSingleSegment() {
		return fmt.Errorf("dataplane_port %s: mtu %d is over one receive buffer (%d) and this dataplane was started without jumbo frames: set dataplane/config/jumbo-frames on the user plane, or restart its dataplane if it is set", id, mtu, singleSegmentMTU)
	}

	// A role the node binds to several devices (aggregate.go, ADR
	// 0111): its aggregation is held for the next dataplane start and
	// its min-links applied, before anything is programmed, so a
	// refusal leaves the port as it was. One the node binds to a single
	// device has nothing to aggregate, and an entity that asks for it
	// is refused rather than half honoured.
	agg := d.aggOf(name)
	if agg == nil && e.GetAggregation() != nil {
		return fmt.Errorf("dataplane_port %s: an aggregation is set and this node binds one device to %q", id, name)
	}
	if agg != nil {
		if err := d.applyAggregation(id, agg, e.GetAggregation()); err != nil {
			return err
		}
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	if old := d.circuits.portMTUOf(name); old != mtu {
		// An af_packet port forwards through its kernel interface,
		// which drops what exceeds its own MTU, so the driver sizes it,
		// and the kernel's refusal (beyond the device's range) refuses
		// the port. It cannot be left to the node: VPP's linux-cp
		// resizes the kernel interface of a port carrying a mirror pair
		// on its own, reflecting the tap's MTU into the port's hardware
		// MTU, which af_packet writes to the kernel (Brandon,
		// 2026-11-06, amending ADR 0052 point 4 after tests/01's MTU
		// case was refused a return to 1500). A DPDK port has no
		// kernel interface: its device is sized instead, VPP's
		// hardware MTU, which the dpdk plugin applies live with
		// rte_eth_dev_set_mtu (VPP leaves it at 9000 otherwise, DPP-16),
		// and a device that cannot take it refuses the port (ADR 0052
		// point 4). The outer layer grows before VPP's interfaces and
		// shrinks after them, so it never drops what VPP sends.
		var sizeOuter func() error
		if agg != nil {
			// Every member's device, since the bond sizes none of
			// them (AGG-9).
			sizeOuter = func() error { return d.sizeAggMembers(ctx, api, id, agg, mtu) }
		} else if ifname, ok := d.hostIfOf(name); ok {
			// The port's mtu is its circuits' L3 MTU, the tags the UP's
			// to add (osvbng-user-planes.yang), but the kernel counts a
			// frame's tags against its interface's MTU: af_packet's send
			// refuses one longer than the MTU and one tag, so a QinQ
			// circuit's full-size frame was dropped toward the subscriber
			// (pings passed, downloads stalled). The kernel interface
			// takes the port's MTU and room for two tags.
			kernel := mtu + kernelTagRoom
			sizeOuter = func() error {
				if err := setHostInterfaceMTU(ifname, kernel); err != nil {
					return fmt.Errorf("dataplane_port %s: the kernel interface refuses mtu %d (the port's %d and two tags): %w", id, kernel, mtu, err)
				}
				return nil
			}
		} else if d.isDPDK(name) {
			sizeOuter = func() error {
				if err := api.SetHwMTU(ctx, idx, mtu); err != nil {
					return fmt.Errorf("dataplane_port %s: the device refuses mtu %d: %w", id, mtu, err)
				}
				return nil
			}
		}
		grow := mtu > old
		if sizeOuter != nil && grow {
			if err := sizeOuter(); err != nil {
				return err
			}
		}
		if err := d.propagatePortMTU(ctx, api, name, idx, mtu); err != nil {
			return fmt.Errorf("dataplane_port %s: %w", id, err)
		}
		if sizeOuter != nil && !grow {
			if err := sizeOuter(); err != nil {
				return err
			}
		}
	}
	// Last, and on every apply: VPP launched the device at its own
	// frame limit, and each MTU set through VPP above wrote it again.
	if err := d.sizeDPDKKernel(id, name, mtu); err != nil {
		return err
	}
	if err := d.applyFlowControl(id, name, e.GetFlowControl()); err != nil {
		return err
	}
	d.hearAllMulticast(name)
	d.circuits.setNamed(name, true)
	if err := d.syncPortAdmin(ctx, api, name); err != nil {
		return fmt.Errorf("dataplane_port %s: %w", id, err)
	}
	return nil
}

// setPause is the kernel's side of a port's flow control; a variable
// so a test proves the port's apply without a NIC.
var setPause = kernelnet.SetPause

// keepReceiveBuffer is the kernel's side of a port's receive buffer,
// a variable for the same reason.
var keepReceiveBuffer = kernelnet.KeepWholeReceiveBuffer

// applyFlowControl makes the port send and obey pause frames, or
// neither (ADR 0115). It is set on the port's kernel interfaces: an
// af_packet port's, and each ConnectX device's of a DPDK port, whose
// flow control is the kernel interface's even under DPDK (the mlx5
// PMD's own call is the same ioctl). Off is the default and what the
// kernel's mlx5 driver does not leave a port at.
//
// A port with no kernel interface (an Intel port on vfio-pci) has
// flow control off from its DPDK driver and no call in VPP to change
// it: off is already so, and on is refused (PFC-3). An interface
// without pause parameters (a veth) is the same (PFC-4). A kernel
// that refuses to turn it off (a missing capability) does not refuse
// the port: forwarding matters more than the default, and the log
// says what was left on.
func (d *Driver) applyFlowControl(id, name string, on bool) error {
	var ifnames []string
	kernel := true
	if ifname, ok := d.hostIfOf(name); ok {
		ifnames = append(ifnames, ifname)
	}
	for _, p := range d.cfg.Launch.DPDK {
		if p.Role != name && p.Of != name {
			continue
		}
		switch {
		case p.Iface != "":
			// A kernel interface DPDK reads through a vdev.
			ifnames = append(ifnames, p.Iface)
		case p.PCI != "" && pciNetdev(p.PCI) != "":
			ifnames = append(ifnames, pciNetdev(p.PCI))
		default:
			kernel = false
		}
	}
	if on && (!kernel || len(ifnames) == 0) {
		return fmt.Errorf("dataplane_port %s: flow control cannot be turned on: the port's device is its DPDK driver's alone, which keeps it off", id)
	}
	for _, ifname := range ifnames {
		err := setPause(ifname, on)
		switch {
		case err == nil:
			if !on {
				d.keepPortBuffer(name, ifname)
			}
		case errors.Is(err, kernelnet.ErrNoPause):
			if on {
				return fmt.Errorf("dataplane_port %s: flow control cannot be turned on: interface %s has none", id, ifname)
			}
		case on:
			return fmt.Errorf("dataplane_port %s: %w", id, err)
		default:
			d.log.Warn("flow control left on", "port", name, "err", err)
		}
	}
	return nil
}

// setAllMulticast is the kernel's side of a ConnectX port's
// all-multicast, a variable for the same reason.
var setAllMulticast = kernelnet.SetAllMulticast

// hearAllMulticast puts the kernel interface of each ConnectX device of
// the port in all-multicast, which VPP has asked of DPDK already. A
// ConnectX port that has virtual functions delivers multicast by what
// the kernel interface asked for, not by what DPDK did, so without this
// the port can miss every group the kernel did not join: the neighbour
// solicitations for its own addresses and its subscribers' DHCPv6
// (osvbng #992; kernelnet.SetAllMulticast has the measurement). It runs
// at every apply of the port and changes only an interface that is not
// in it. One that cannot be set does not refuse the port, as a receive
// buffer that cannot be kept does not: the log says what it may miss.
func (d *Driver) hearAllMulticast(name string) {
	for _, p := range d.cfg.Launch.DPDK {
		if (p.Role != name && p.Of != name) || !p.mlx5() || p.PCI == "" {
			continue
		}
		ifname := pciNetdev(p.PCI)
		if ifname == "" {
			continue
		}
		did, err := setAllMulticast(ifname)
		switch {
		case err != nil:
			d.log.Warn("kernel interface left out of all-multicast: the port can miss ipv6 neighbour discovery and dhcpv6 when its card has virtual functions", "port", name, "err", err)
		case did:
			d.log.Info("kernel interface put in all-multicast", "port", name, "interface", ifname)
		}
	}
}

// keepPortBuffer gives a port whose flow control is off the whole of
// its receive buffer (PFC-6): a ConnectX card cuts the buffer to a
// thirteenth when pause frames are turned off, and the port then
// discards under load what its queues had room for
// (kernelnet.KeepWholeReceiveBuffer has the measurement). It runs at
// every apply of the port and writes only a buffer that is short. A
// buffer that cannot be set does not refuse the port, as a pause
// setting that cannot be turned off does not: the log says what the
// port was left with.
func (d *Driver) keepPortBuffer(name, ifname string) {
	was, err := keepReceiveBuffer(ifname)
	switch {
	case errors.Is(err, kernelnet.ErrNoPortBuffer):
	case err != nil:
		d.log.Warn("receive buffer left short: the port can discard under load", "port", name, "err", err)
	case was != 0:
		d.log.Info("receive buffer restored to the port's whole buffer", "port", name, "interface", ifname, "was_bytes", was)
	}
}

// deletePort takes the port down: the CP no longer names it. Its MTU
// stays what it was; nothing forwards on it to care. A port the epoch
// does not hold is already gone, and so is a name that is a
// terminator's: the tunnel's admin state is its own entity's.
func (d *Driver) deletePort(id string) error {
	// Its configured devices go with it: the role is the node's again
	// at the next launch.
	d.holdDevices(id, nil)
	if _, ok := d.circuits.PortIndex(id); !ok || d.circuits.isTerminator(id) {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	d.circuits.setNamed(id, false)
	if err := d.syncPortAdmin(ctx, api, id); err != nil {
		return fmt.Errorf("dataplane_port %s: %w", id, err)
	}
	return nil
}

// hostIfOf is the kernel interface the node binds a role to, for an
// af_packet port.
func (d *Driver) hostIfOf(role string) (string, bool) {
	for ifname, r := range d.cfg.HostPorts {
		if r == role {
			return ifname, true
		}
	}
	return "", false
}

// syncPortAdmin brings the port's own interface to the admin state its
// writers add up to (see the top of this file), with one call when it
// differs and none otherwise (rule 12).
func (d *Driver) syncPortAdmin(ctx context.Context, api apiClient, port string) error {
	idx, ok := d.circuits.PortIndex(port)
	if !ok { // covskip: every caller resolved the port this epoch, and an epoch reset drops the riders with the ports
		return nil
	}
	circuits, cores := d.circuits.onPort(port)
	want := d.circuits.isNamed(port)
	for _, c := range circuits {
		if !c.OwnsSubif && !c.Enabled {
			want = false
		}
	}
	for _, c := range cores {
		if !c.OwnsIf && !c.Enabled {
			want = false
		}
	}
	obs := d.circuits.observe(idx)
	if obs == nil {
		obs = &observedIf{Punts: map[uint8]bool{}, Addrs: map[string]bool{}}
		d.circuits.putObserved(idx, obs)
	}
	if obs.AdminUp != want {
		if err := api.SetInterfaceUp(ctx, idx, want); err != nil {
			return err
		}
		d.circuits.setAdminUp(obs, want)
	}
	for _, c := range circuits {
		if !c.OwnsSubif {
			c.AdminUp = want
		}
	}
	for _, c := range cores {
		if !c.OwnsIf {
			c.AdminUp = want
		}
	}
	return nil
}

// propagatePortMTU sets the port's MTU on its own interface and on
// every interface riding it that carries none of its own: the circuits'
// sub-interfaces always, a core interface unless its entity sets an
// mtu. VPP gives a sub-interface no MTU of its own and answers 9000
// for an unset one (vnet_sw_interface_get_mtu), which the RA's MTU
// option and bng_ipoe's fragmentation read, so a sub-interface left at
// the old MTU would advertise and forward what the port cannot carry
// (#203). One call per interface, made only on a change. An untagged
// uplink is the port's own interface, whose mtu the CP refuses unless
// it is the port's, and a tagged one may only stay below it
// (netinst's verifier, Brandon 2026-11-06), so the port's own
// interface always carries the port's MTU.
func (d *Driver) propagatePortMTU(ctx context.Context, api apiClient, port string, idx, mtu uint32) error {
	circuits, cores := d.circuits.onPort(port)
	if err := api.SetMTU(ctx, idx, mtu); err != nil {
		return err
	}
	for _, c := range circuits {
		if c.OwnsSubif {
			if err := api.SetMTU(ctx, c.SwIfIndex, mtu); err != nil {
				return fmt.Errorf("circuit %s: %w", c.ACID, err)
			}
		}
	}
	for _, c := range cores {
		if c.MTUSet {
			continue
		}
		if c.OwnsIf {
			if err := api.SetMTU(ctx, c.SwIfIndex, mtu); err != nil {
				return fmt.Errorf("core_interface %s: %w", c.ID, err)
			}
		}
		c.MTU = mtu
	}
	if obs := d.circuits.observe(idx); obs != nil {
		obs.MTU = mtu
	}
	d.circuits.setPortMTU(port, mtu)
	return nil
}
