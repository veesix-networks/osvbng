// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// The kernel mirror (ADR 0038 point 7, research/routing.md options 8 and
// 14): a CoreInterface that asks for it gets a linux-cp pair, a TAP in
// the dataplane namespace named for its contract id, so the routing
// stack peers over it; a Vrf gets a Linux VRF device with the table id
// this driver numbered the VPP table with, so linux-cp mirrors the
// kernel's routes into the same VPP table (lcp_router_table_k2f maps
// kernel table N to VPP table N). The id never leaves the UP (rule 5).
// Linux owns the neighbour tables and the routes on the mirrored
// interfaces; VPP stays the forwarder (lcp.rst).

// kernel is the slice of the kernel the mirror touches; the real one
// is kernelnet in the dataplane namespace, tests fake it.
type kernel interface {
	EnsureVrf(id string, table uint32) error
	DeleteVrf(id string, table uint32) error
	SetMaster(ifname, vrf string) error
	Addresses(ifname string) (map[string]bool, error)
	AddAddress(ifname, cidr string) error
	Vrfs() (map[string]uint32, error)
	// The kernel's MPLS label table (ADR 0057 points 4 and 7): the size
	// written at the first mpls_enabled interface, and whether the
	// namespace can take the write at all, which is the capability.
	SetMplsPlatformLabels(n uint32) error
	MplsWritable() bool
	// The devices that outlive a dataplane (kernelnet/taps.go, ADR
	// 0120): a queue held on a tap for its carrier, the devices of the
	// kinds a pair makes, and the removal of one.
	HoldTap(name string) (io.Closer, error)
	LinkMAC(name string) (net.HardwareAddr, bool, error)
	ConfiguredAddresses(ifname string) ([]string, error)
	DeleteAddress(ifname, cidr string) error
	MirrorDevices() ([]string, error)
	DeleteLink(name string) error
}

// mplsPlatformLabels is the kernel's maximum (mpls-sysctl.md: possible
// values 0 to 1048575), so every label zebra's manager hands out is one
// the kernel recognises; the table is an array of that many pointers.
// Not an operator knob: there is nothing to choose below the maximum.
const mplsPlatformLabels = 1048575

// reconcileMpls brings the interface's MPLS flag to the intent with one
// call per change (rule 12). The first enable in a dataplane life does
// two things once: it writes the namespace's platform_labels, which
// every new namespace starts at 0 (at 0 the kernel refuses every label
// route zebra installs, so none reaches linux-cp and the member is a PE
// with no labels, ADR 0057 point 4), and it creates VPP's default MPLS
// table, which VPP never creates on demand and without which the enable
// is refused ("No such FIB"; tests/25 found it on the member where no
// kernel label route had made linux-cp create the table first). A
// failed write refuses the interface by name; a read-only /proc/sys is
// then the CP's to see, never a silent nothing.
func (d *Driver) reconcileMpls(ctx context.Context, api apiClient, c *coreIf, want bool) error {
	if c.Mpls == want {
		return nil
	}
	if want {
		k, err := d.kernelNet()
		if err != nil {
			return fmt.Errorf("core_interface %s: mpls: %w", c.ID, err)
		}
		if !d.mplsLabelsSet {
			if err := k.SetMplsPlatformLabels(mplsPlatformLabels); err != nil {
				return fmt.Errorf("core_interface %s: mpls: %w", c.ID, err)
			}
			d.mplsLabelsSet = true
		}
		if !d.mplsTableSet {
			if err := api.MplsTableAdd(ctx); err != nil {
				return fmt.Errorf("core_interface %s: %w", c.ID, err)
			}
			d.mplsTableSet = true
		}
	}
	if err := api.SetMplsEnable(ctx, c.SwIfIndex, want); err != nil {
		return fmt.Errorf("core_interface %s: %w", c.ID, err)
	}
	c.Mpls = want
	return nil
}

// mplsAvailable is the Capabilities.mpls answer (ADR 0057 point 7): the
// dataplane namespace holds a writable platform_labels, which needs the
// node's mpls_router module and a writable /proc/sys in the container.
// VPP's mpls nodes and linux-cp's sync are always built, so nothing of
// VPP is asked.
func (d *Driver) mplsAvailable() bool {
	if d.cfg.Netns == "" {
		return false
	}
	k, err := d.kernelNet()
	if err != nil {
		return false
	}
	return k.MplsWritable()
}

// errNoMirror is the refusal for a mirror on a driver configured
// without the namespace: linux-cp is then not loaded at all.
var errNoMirror = errors.New("kernel_mirror needs the driver's netns setting (linux-cp is not loaded without it)")

// kernelNet opens the namespace on first use: the entrypoint creates it
// before the agent starts, so a failure here is a broken image, and it
// is reported per entity until fixed.
func (d *Driver) kernelNet() (kernel, error) {
	if d.cfg.Netns == "" {
		return nil, errNoMirror
	}
	d.kernelMu.Lock()
	defer d.kernelMu.Unlock()
	if d.kernel != nil {
		return d.kernel, nil
	}
	k, err := openKernel(d.cfg.Netns)
	if err != nil {
		return nil, err
	}
	d.kernel = k
	return k, nil
}

// openKernel binds to the namespace; a variable so a test reaches the
// opened path without a namespace of its own.
var openKernel = func(netns string) (kernel, error) { return kernelnet.Open(netns) }

// mirrorWanted is the contract's intent for one core interface.
func mirrorWanted(ci *upv1.CoreInterface) bool {
	return ci.GetUplink().GetKernelMirror() || ci.GetLoopback().GetKernelMirror()
}

// ensureKernelVrf makes the VRF device for a Vrf entity when the mirror
// is configured; without it there is no namespace to make it in and
// nothing needs it.
func (d *Driver) ensureKernelVrf(id string, table uint32) error {
	if d.cfg.Netns == "" {
		return nil
	}
	k, err := d.kernelNet()
	if err != nil {
		return fmt.Errorf("vrf %s: %w", id, err)
	}
	// applyVrf refused an id whose device cannot be named before VPP
	// held anything, so the name is valid here.
	if err := k.EnsureVrf(id, table); err != nil {
		return fmt.Errorf("vrf %s: %w", id, err)
	}
	return nil
}

func (d *Driver) deleteKernelVrf(id string, table uint32) error {
	if d.cfg.Netns == "" {
		return nil
	}
	k, err := d.kernelNet()
	if err != nil {
		return fmt.Errorf("vrf %s: %w", id, err)
	}
	if err := k.DeleteVrf(id, table); err != nil {
		return fmt.Errorf("vrf %s: %w", id, err)
	}
	return nil
}

// ResyncKernelRoutes has linux-cp read the kernel again
// (agent.Dataplane): the agent asks once a new VPP holds its pairs and
// tables. linux-cp mirrors the kernel from change notifications alone,
// and a route through a VRF device (an L3VPN's per-VRF label, a route
// leaked between VRFs; osvbng-vpp patch 0005) outlives VPP in the
// kernel, so nothing announces it to the new one. Never asked while
// pairs are being made: a pair added during linux-cp's
// synchronization can lose its link state (VyOS T9481).
func (d *Driver) ResyncKernelRoutes(ctx context.Context) error {
	api, err := d.api()
	if err != nil {
		return err
	}
	return api.LcpKernelResync(ctx)
}

// The mirror taps are persistent (linux-cp's persistent-taps,
// osvbng-vpp patch 0016; ADR 0120 points 1, 2 and 11): the kernel
// keeps a pair's device when VPP ends, with its addresses and the
// routes through it, and the next VPP's pair opens it by name. Two
// things the kernel then no longer does for the driver. A tap with no
// queue attached has no carrier, which the routing stack reads as the
// link going down, so the driver holds a detached queue of each tap
// for as long as its pair is wanted. And nothing removes a device when
// its pair goes, so the driver does: with the pair, and after a
// restore for every device nothing was restored over.

// configuredAddrs is a core interface's addresses as the kernel prints
// a prefix, so the two are compared as values and never as spellings:
// an address written in another form in the configuration is the same
// address, and must not be taken off its device for it.
func configuredAddrs(ci *upv1.CoreInterface) map[string]bool {
	out := map[string]bool{}
	for _, list := range [][]string{ci.GetIpv4Addresses(), ci.GetIpv6Addresses()} {
		for _, s := range list {
			if p, err := netip.ParsePrefix(s); err == nil {
				out[p.String()] = true
			}
		}
	}
	return out
}

// deviceMAC is the address the kernel device of a mirrored interface
// already has, nil when there is no device yet or no mirror is asked
// for. VPP numbers a loopback's address by the order it was made in,
// which a restore does not repeat, and linux-cp writes the interface's
// address onto the tap: without this a device that outlived the last
// dataplane changed its address under the routing stack (ADR 0120
// point 10; tests/52 saw two loopbacks exchange theirs).
func (d *Driver) deviceMAC(id string, mirrored bool) net.HardwareAddr {
	if !mirrored {
		return nil
	}
	name, err := kernelnet.DeviceName(id)
	if err != nil {
		return nil
	}
	k, err := d.kernelNet()
	if err != nil {
		return nil
	}
	mac, ok, err := k.LinkMAC(name)
	if err != nil || !ok {
		return nil
	}
	return mac
}

// holdTap takes the queue that keeps the named tap's carrier, once an
// agent life. A VLAN device has no queue of its own and follows its
// parent's tap; it is not held.
func (d *Driver) holdTap(name string) {
	k, err := d.kernelNet()
	if err != nil {
		return
	}
	d.kernelMu.Lock()
	defer d.kernelMu.Unlock()
	if d.taps[name] != nil {
		return
	}
	q, err := k.HoldTap(name)
	if err != nil {
		// The device still outlives VPP; its carrier will not, and the
		// routing stack sees a link flap at the next restart.
		d.log.Warn("mirror tap's carrier is not held across a dataplane restart", "device", name, "err", err)
		return
	}
	if d.taps == nil {
		d.taps = map[string]io.Closer{}
	}
	d.taps[name] = q
}

// carrierLost lets every held queue go, so each mirror tap loses its
// carrier while no VPP is attached to it. A restart is ridden out with
// the carrier held, the routing stack told nothing; a relaunch that
// failed is the opposite case (ADR 0120 point 7 and its amendment): no
// dataplane is there to forward what the member's routes attract. With
// the carrier gone the stack sees its links go down and does what it
// does for any dead link, every protocol by its own rules: it
// withdraws, its neighbours reconverge, and a group whose member lost
// its core is promoted elsewhere by the means it already has (ADR
// 0046). The devices and their addresses stay; the next VPP that
// attaches brings the carrier back and its pairs are held again.
func (d *Driver) carrierLost(why string) {
	d.kernelMu.Lock()
	defer d.kernelMu.Unlock()
	if len(d.taps) == 0 {
		return
	}
	d.log.Warn("mirror taps' carrier released: "+why, "taps", len(d.taps))
	for name, q := range d.taps {
		_ = q.Close()
		delete(d.taps, name)
	}
}

// dropDevice lets a device go for good: the queue held on it and the
// device itself, which linux-cp's pair delete leaves in the kernel.
func (d *Driver) dropDevice(name string) {
	k, err := d.kernelNet()
	if err != nil {
		return
	}
	d.kernelMu.Lock()
	if q := d.taps[name]; q != nil {
		_ = q.Close()
		delete(d.taps, name)
	}
	d.kernelMu.Unlock()
	if err := k.DeleteLink(name); err != nil {
		d.log.Warn("mirror device not removed", "device", name, "err", err)
	}
}

// SweepMirrorDevices removes the devices of pairs this dataplane life
// has no interface for (agent.Dataplane): a mirror the CP removed
// while the dataplane was away, whose device the last life left. The
// agent asks after a restore that put every entity back, never after
// one that left something pending: an interface that failed to apply
// is not in the registry, and its device carries addresses and the
// routing stack's sessions on them.
func (d *Driver) SweepMirrorDevices() {
	k, err := d.kernelNet()
	if err != nil {
		return
	}
	have, err := k.MirrorDevices()
	if err != nil {
		d.log.Warn("mirror devices not listed, none swept", "err", err)
		return
	}
	wanted := d.circuits.mirrorNames()
	for _, name := range have {
		if wanted[name] {
			continue
		}
		d.log.Info("mirror device of no interface removed", "device", name)
		d.dropDevice(name)
	}
}

// reconcileMirror brings an interface's pair, its VRF membership and
// its device's addresses to the intent. The pair is made after the
// interface carries its table and admin state, which linux-cp copies
// to the device as it pairs; the device then joins the VRF device of
// the interface's VRF (none for the default instance), and Linux moves
// its connected routes into that table. configured is the addresses
// the interface is to hold, in canonical form (configuredAddrs): what
// a device that outlived the dataplane is brought back to.
func (d *Driver) reconcileMirror(ctx context.Context, api apiClient, c *coreIf, want bool, configured map[string]bool) error {
	if !want {
		if c.Mirror != "" {
			if err := d.refuseParentRemoval(c); err != nil {
				return err
			}
			if err := api.LcpPairDel(ctx, c.SwIfIndex); err != nil {
				return fmt.Errorf("core_interface %s: %w", c.ID, err)
			}
			// The pair is gone and its device is the kernel's to keep
			// unless it is removed here.
			d.dropDevice(c.Mirror)
			c.Mirror, c.MirrorEnslaved, c.MirrorSynced = "", false, false
		}
		return d.releaseParentPair(ctx, api, c)
	}
	k, err := d.kernelNet()
	if err != nil {
		return fmt.Errorf("core_interface %s: %w", c.ID, err)
	}
	if c.Mirror == "" {
		name, err := kernelnet.DeviceName(c.ID)
		if err != nil {
			return fmt.Errorf("core_interface %s: kernel_mirror: %w", c.ID, err)
		}
		if err := d.ensureParentPair(ctx, api, c); err != nil {
			return err
		}
		if err := api.LcpPairAdd(ctx, c.SwIfIndex, name); err != nil {
			return fmt.Errorf("core_interface %s: %w", c.ID, err)
		}
		c.Mirror, c.MirrorEnslaved = name, false
	}
	if !c.OwnsIf || c.IsLoopback {
		// A tap of its own (a vlan uplink's device is a VLAN on its
		// port's): held here on every reconcile, so a pair this agent
		// life adopted from a running VPP is held too.
		d.holdTap(c.Mirror)
	} else if d.circuits.parentHeld(c.Port) {
		if parent, err := kernelnet.DeviceName(c.Port); err == nil {
			d.holdTap(parent)
		}
	}
	if !c.MirrorEnslaved || c.MirrorVrf != c.VrfID {
		// The VRF's device (kernelnet.VrfDevice), which applyVrf made
		// before a core interface could name the VRF; "" frees the tap
		// into the default instance.
		master := ""
		if table, ok := d.circuits.vrfTable(c.VrfID); ok {
			master = kernelnet.VrfDevice(c.VrfID, table)
		}
		if err := k.SetMaster(c.Mirror, master); err != nil {
			return fmt.Errorf("core_interface %s: %w", c.ID, err)
		}
		c.MirrorVrf, c.MirrorEnslaved = c.VrfID, true
	}
	if !c.MirrorSynced {
		// A pair made on an interface that already holds addresses
		// (the mirror turned on for a live uplink, or adopted): lcp-sync
		// copies an address only when it changes, so the tap is given
		// them here, in the kernel, after it joined its VRF, and VPP
		// keeps them throughout (Brandon, 2026-10-31, ADR 0047: it was
		// a remove and re-add of each in VPP, a forwarding gap on the
		// uplink). Only an address the tap lacks is written: a replace
		// of one it holds is a netlink add linux-nl applies to the VPP
		// interface again, and the punted path to that address stopped
		// for five seconds on the lab, so an agent restart that
		// re-asserted an adopted loopback's address expired the core
		// iBGP session's hold timer and withdrew the group's default
		// (2026-11-24, vbng #473; kernelnet.AddAddress). An adopted
		// pair's tap holds every address its earlier life gave it.
		//
		// And an address the interface is no longer configured with is
		// taken off the device. A device used to be made new with every
		// dataplane life; it outlives the dataplane now (ADR 0120), so
		// an address removed from the configuration while VPP was away
		// was still on it, the routing stack still advertised its
		// connected route, and linux-cp's read of the kernel after the
		// restore put it back on the VPP interface. Before the
		// addresses are added below, so none is added to be removed.
		stale, err := k.ConfiguredAddresses(c.Mirror)
		if err != nil {
			return fmt.Errorf("core_interface %s: %w", c.ID, err)
		}
		for _, addr := range stale {
			if configured[addr] {
				continue
			}
			if err := k.DeleteAddress(c.Mirror, addr); err != nil {
				return fmt.Errorf("core_interface %s: %w", c.ID, err)
			}
			d.log.Info("address of an earlier configuration removed from the mirror device", "device", c.Mirror, "address", addr)
		}
		have, err := k.Addresses(c.Mirror)
		if err != nil {
			return fmt.Errorf("core_interface %s: %w", c.ID, err)
		}
		for addr := range c.Addrs {
			if have[addr] {
				continue
			}
			if err := k.AddAddress(c.Mirror, addr); err != nil {
				return fmt.Errorf("core_interface %s: %w", c.ID, err)
			}
		}
		c.MirrorSynced = true
	}
	return nil
}

// The parent pair (Brandon, 2026-12-07, vbng #637). linux-cp pairs a
// sub-interface only under a paired parent: a vlan's pair is a VLAN
// device on the parent's tap, and without one the add is refused
// ("sub-interface without an LCP on the parent", INVALID_SW_IF_INDEX;
// VPP 26.06 src/plugins/linux-cp/lcp_interface.c, lcp_itf_pair_create).
// A port with an untagged uplink is paired by that uplink under its id,
// and the vlan uplinks' mirrors sit under that pair; the agent applies
// untagged uplinks first so a port with both keeps that naming
// (internal/agent applyRank). A port whose mirrored uplinks are all
// vlans is paired by the driver under the port's role name, held while
// one of them keeps a mirror and removed after the last one's. The tap
// passes the vlans' traffic while the port is up with nothing asked of
// it: linux-cp sets the tap's link to the port's admin state when it
// pairs it (lcp_itf_pair_create) and again on every change of the port
// (lcp-sync, lcp_interface_sync.c lcp_itf_admin_state_change), and the
// port is up while the CP names it (ports.go), which a vlan uplink
// waits for (applyCoreInterface).

// portParent is what a mirrored vlan uplink on port needs of the port's
// own interface: "" when it is paired already, by the untagged uplink
// riding it or by this driver, else the name of the pair to make. An
// untagged uplink on the port that holds no mirror is refused by name:
// a pair on the port would mirror that uplink after all, under another
// name, and nothing decided that (rule 8a).
func (d *Driver) portParent(id, port string) (string, error) {
	if d.circuits.parentHeld(port) {
		return "", nil
	}
	_, cores := d.circuits.onPort(port)
	for _, o := range cores {
		if o.OwnsIf {
			continue
		}
		if o.Mirror != "" {
			return "", nil
		}
		return "", fmt.Errorf("core_interface %s: the untagged uplink %s on port %q holds no kernel mirror, and linux-cp pairs a vlan only under a paired port", id, o.ID, port)
	}
	name, err := kernelnet.DeviceName(port)
	if err != nil {
		return "", fmt.Errorf("core_interface %s: kernel_mirror: port %q is paired under its role name as the vlan's parent: %w", id, port, err)
	}
	return name, nil
}

// ensureParentPair pairs a vlan uplink's port before the uplink's own
// pair, when nothing pairs it yet.
func (d *Driver) ensureParentPair(ctx context.Context, api apiClient, c *coreIf) error {
	if !c.OwnsIf || c.IsLoopback {
		return nil
	}
	name, err := d.portParent(c.ID, c.Port)
	if err != nil || name == "" {
		return err
	}
	idx, _ := d.circuits.PortIndex(c.Port) // the uplink resolved its port this epoch
	if err := api.LcpPairAdd(ctx, idx, name); err != nil {
		return fmt.Errorf("core_interface %s: port %q's pair: %w", c.ID, c.Port, err)
	}
	d.circuits.holdParent(c.Port, true)
	return nil
}

// releaseParentPair removes the pair the driver holds on a vlan uplink's
// port once no vlan uplink on it keeps a mirror; the caller removed the
// uplink's own first, since linux-cp deletes the parent's tap with its
// pair and the kernel every vlan device on it. It is asked whenever an
// uplink's mirror is to be absent, not only when one goes, so a removal
// VPP refused is tried again by the uplink's next delete, its
// sub-interface kept until then (teardownCoreIf).
func (d *Driver) releaseParentPair(ctx context.Context, api apiClient, c *coreIf) error {
	if !c.OwnsIf || c.IsLoopback || !d.circuits.parentHeld(c.Port) {
		return nil
	}
	_, cores := d.circuits.onPort(c.Port)
	for _, o := range cores {
		if o.OwnsIf && o.Mirror != "" {
			return nil
		}
	}
	idx, _ := d.circuits.PortIndex(c.Port) // held only for a port this epoch resolved
	if err := api.LcpPairDel(ctx, idx); err != nil {
		return fmt.Errorf("core_interface %s: port %q's pair: %w", c.ID, c.Port, err)
	}
	d.circuits.holdParent(c.Port, false)
	if parent, err := kernelnet.DeviceName(c.Port); err == nil {
		d.dropDevice(parent)
	}
	return nil
}

// refuseParentRemoval refuses to remove an untagged uplink's pair while
// vlan uplinks on its port keep theirs under it: linux-cp would delete
// the tap their vlan devices sit on and leave their pairs naming it.
// Handing the port to a pair under its role name would recreate every
// vlan's mirror, a flap of each, and nothing decided that (rule 8a);
// the vlan uplinks go first, which is the order the agent deletes in
// (internal/agent applyRank).
func (d *Driver) refuseParentRemoval(c *coreIf) error {
	if c.OwnsIf || c.IsLoopback || c.Mirror == "" {
		return nil
	}
	_, cores := d.circuits.onPort(c.Port)
	var vlans []string
	for _, o := range cores {
		if o.OwnsIf && o.Mirror != "" {
			vlans = append(vlans, o.ID)
		}
	}
	if len(vlans) == 0 {
		return nil
	}
	slices.Sort(vlans)
	return fmt.Errorf("core_interface %s: its kernel mirror is the parent of the mirrors of the vlan uplinks on port %q (%s)",
		c.ID, c.Port, strings.Join(vlans, ", "))
}
