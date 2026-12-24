// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// adoptReport is what one attach found in the dataplane.
type adoptReport struct {
	PortsAdopted, PortsCreated int
	Circuits, CoreIfs, Vrfs    int
	Sessions, Unknown          int
	Groups, Pppoe              int
	Mirrors                    int
	NatPools, NatMappings      int
	// L2tp is bng_l2tp's tunnels, sessions and circuits read.
	L2tp int
	// Terminators is the VXLAN tunnels claimed by their tag.
	Terminators int
}

// adopt rebuilds the registry from the live dataplane instead of
// recreating it (ADR 0022, UPS-11, UPS-12): ports are matched by host
// interface name, circuits and core interfaces by the tag carrying
// their contract id, VRF tables by name, and sessions by the neighbor
// and host route on an adopted circuit. Everything else is left alone
// and counted: the driver does not own VPP, so an operator's object or
// a kubelet-managed interface is not drift to repair. Against a new
// VPP the dumps are empty and this creates the ports, which is the
// whole of what the old reset-and-recreate path did.
//
// After adoption the agent re-applies its mirror; an entity that
// matches what was adopted programs nothing (observed state in the
// registry), one that is absent is created, one that differs is
// reconciled by the entity's own rules.
func (d *Driver) adopt(ctx context.Context, api apiClient) (adoptReport, error) {
	var rep adoptReport
	// A role the node names a resource for that gave no single address
	// is refused when its entity comes, every epoch (dpdk.go).
	for role, why := range d.cfg.UnboundPorts {
		d.circuits.setPortFault(role, why)
	}
	if api == nil || (len(d.cfg.HostPorts) == 0 && len(d.cfg.Launch.DPDK) == 0 && len(d.cfg.Aggregates) == 0) {
		// The static Parents stand-in and tests without an API: no
		// dataplane to read, ports come from configuration.
		return rep, d.establishPorts(ctx, api)
	}

	ifs, err := api.DumpInterfaces(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	byName := make(map[string]ifDetail, len(ifs))
	for _, det := range ifs {
		byName[det.Name] = det
	}

	// Ports: af_packet names its interface host-<kernel name>. An
	// existing one is the same port this driver created in an earlier
	// life; creating it again would fail, and recreating it would be
	// the dataplane restart ADR 0022 forbids. Its admin state and MTU
	// are kept as found (the observed state below) until the mirror
	// re-applies its DataplanePort, which then programs only a
	// difference: an agent restart never flaps a forwarding port. A
	// port found up was named in an earlier life and counts as named,
	// so an untagged rider re-applied before the port's entity does
	// not take it down (ports.go syncPortAdmin).
	for ifname, role := range d.cfg.HostPorts {
		if det, ok := byName["host-"+ifname]; ok {
			if err := d.seedLink(ifname, role); err != nil {
				return rep, err
			}
			// The kernel's stack stays off the interface whatever made
			// the port (createHostPort). A port made by an agent older
			// than vbng #608 keeps its random MAC for this VPP life:
			// changing it under a forwarding port would be the flap an
			// adoption exists to avoid, and the next life creates it
			// with the kernel interface's.
			mac, err := takeHostInterface(ifname)
			if err != nil {
				return rep, fmt.Errorf("host port %s (%s): %w", ifname, role, err)
			}
			if !bytes.Equal(mac, det.MAC) {
				d.log.Warn("dataplane port keeps the mac of an earlier agent until vpp restarts",
					"port", role, "host_if", ifname, "mac", det.MAC.String(), "kernel_mac", mac.String())
			}
			d.circuits.addParent(det.Index, role, det.MAC)
			d.circuits.setPortMTU(role, det.MTU)
			d.circuits.setNamed(role, det.AdminUp)
			rep.PortsAdopted++
			d.log.Info("dataplane port adopted", "port", role, "host_if", ifname,
				"sw_if_index", det.Index, "mac", det.MAC.String())
			continue
		}
		if err := d.createHostPort(ctx, api, ifname, role); err != nil {
			return rep, err
		}
		rep.PortsCreated++
	}
	// DPDK ports exist from VPP's start, named by role (dpdk.go); a
	// vdev's rename only changes its name, so ifs still holds it.
	if err := d.establishDPDK(ctx, api, ifs, &rep); err != nil {
		return rep, err
	}
	// And the roles bound to several devices, each a bond of members
	// the two steps above left alone (aggregate.go, ADR 0111).
	if err := d.establishAggregates(ctx, api, &rep); err != nil {
		return rep, err
	}

	// VRF tables by name. Allocation continues above every table seen,
	// named or not, so a new VRF never takes a table someone else owns.
	tables, err := api.DumpTables(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	var maxTable uint32
	for _, t := range tables {
		if t.ID > maxTable {
			maxTable = t.ID
		}
		if id, ok := vrfIDFromTableName(t.Name); ok && !t.IP6 {
			d.circuits.adoptVrf(id, t.ID)
			rep.Vrfs++
		}
	}
	d.circuits.reserveTables(maxTable)

	// The kernel mirror outlives a VPP life: its VRF devices keep the
	// tables they were made with, and the pairs of a live VPP are
	// claimed rather than recreated (ADR 0038 points 7 and 10).
	mirrors := map[uint32]string{}
	taps := map[uint32]bool{}
	if d.cfg.Netns != "" {
		k, err := d.kernelNet()
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		devices, err := k.Vrfs()
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		d.circuits.preferTables(devices)
		pairs, err := api.LcpPairDump(ctx)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		for _, p := range pairs {
			taps[p.host] = true
			// A pair on a port's own interface under the port's role name
			// is the parent the driver held for the port's vlan uplinks
			// (mirror.go): held again with no call, so their re-assert
			// makes none either and the last one's removal takes it. It is
			// no untagged uplink's observed mirror; one whose id is the
			// role name takes it over (applyCoreInterface).
			if role, ok := d.circuits.PortName(p.phy); ok && p.name == role {
				d.circuits.holdParent(role, true)
				continue
			}
			mirrors[p.phy] = p.name
		}
		rep.Mirrors = len(pairs)
	}
	// MPLS is a table once and a flag per interface in VPP (ADR 0057
	// point 5), both read so a re-asserted mpls_enabled makes no call.
	mplsTables, err := api.MplsTableDump(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	d.mplsTableSet = slices.Contains(mplsTables, 0)
	mplsIfs, err := api.MplsInterfaceDump(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	mpls := map[uint32]bool{}
	for _, idx := range mplsIfs {
		mpls[idx] = true
	}

	// Observed state per handle: what an apply compares against.
	unnumbered, err := api.DumpUnnumbered(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	lender := make(map[uint32]uint32, len(unnumbered))
	for _, pair := range unnumbered {
		lender[pair[0]] = pair[1]
	}
	// The circuits bng_ipoe's filter runs on, so a re-assert enables it
	// nowhere it already runs; an absent plugin lists none.
	filtered := map[uint32]bool{}
	if d.PuntCapabilities().Ipoe != nil {
		ifs, err := api.IpoeInterfaceDump(ctx)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		for _, i := range ifs {
			filtered[i] = true
		}
	}
	// The circuits bng_srg's ND node runs on, with their RA parameters,
	// so a re-assert programs only the delta (ADR 0041); an absent
	// plugin lists none.
	nd := map[uint32]ndDetail{}
	if d.PuntCapabilities().Srg != nil {
		dets, err := api.SrgNdDump(ctx)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		for _, n := range dets {
			nd[n.swIfIndex] = n
		}
	}
	for _, det := range ifs {
		if det.Index == 0 {
			continue // local0
		}
		n, ndEnabled := nd[det.Index]
		obs := &observedIf{AdminUp: det.AdminUp, MTU: det.MTU,
			Punts: map[uint8]bool{}, Addrs: map[string]bool{}, Lender: lender[det.Index],
			IpoeFilter: filtered[det.Index], NdEnabled: ndEnabled, RA: n.ra, Mirror: mirrors[det.Index],
			Mpls: mpls[det.Index]}
		addrs, err := api.DumpAddresses(ctx, det.Index)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		for _, a := range addrs {
			obs.Addrs[a] = true
		}
		if obs.Table, err = api.InterfaceTable(ctx, det.Index); err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		punts, err := api.DumpPuntRegistrations(ctx, det.Index)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		for _, p := range punts {
			obs.Punts[p] = true
		}
		d.circuits.putObserved(det.Index, obs)
	}

	// The terminators' tunnels are parents, registered before the
	// circuits on them and the groups whose members those circuits are
	// resolve their parent's name (vxlan.go).
	if err := d.adoptTerminators(ctx, api, ifs, &rep); err != nil {
		return rep, err
	}

	// Tagged objects: core interfaces first so circuits can resolve
	// the loopback they borrow from.
	var circuits []ifDetail
	for _, det := range ifs {
		if det.Index == 0 {
			continue
		}
		if _, isPort := d.circuits.PortName(det.Index); isPort {
			continue
		}
		if taps[det.Index] {
			continue // linux-cp's own side of a pair
		}
		if d.isAggMember(det.Name) {
			continue // a member of an aggregated port: the bond is the port
		}
		typeName, id, ok := parseTag(det.Tag)
		if !ok {
			rep.Unknown++
			d.log.Warn("dataplane interface not ours, left alone", "name", det.Name,
				"sw_if_index", det.Index, "tag", det.Tag)
			continue
		}
		obs := d.circuits.observe(det.Index)
		switch typeName {
		case "core_interface":
			port, _ := d.circuits.PortName(det.Sup)
			c := &coreIf{
				ID: id, SwIfIndex: det.Index, OwnsIf: true,
				IsLoopback: strings.HasPrefix(det.Name, "loop"),
				Port:       port, Vlan: uint32(det.Outer),
				VrfID: d.circuits.vrfByTable(obs.Table),
				MTU:   obs.MTU, Addrs: obs.Addrs, AdminUp: obs.AdminUp, Enabled: obs.AdminUp,
				Mirror: obs.Mirror, Punts: obs.Punts, Mpls: obs.Mpls,
			}
			if c.IsLoopback {
				c.Port, c.Vlan = "", 0
			}
			d.circuits.putCoreIf(c)
			rep.CoreIfs++
		case "attachment_circuit":
			circuits = append(circuits, det)
		case "vxlan_terminator":
			// Claimed above when the vxlan dump lists it; one it does not
			// list is no tunnel, or one this VPP cannot say it holds.
			rep.Unknown++
			d.log.Warn("vxlan terminator's tag on an interface that is not a vxlan tunnel here, left alone",
				"name", det.Name, "sw_if_index", det.Index, "tag", det.Tag)
		default:
			rep.Unknown++
			d.log.Warn("dataplane interface tagged with an unknown type, left alone",
				"name", det.Name, "sw_if_index", det.Index, "tag", det.Tag)
		}
	}
	for _, det := range circuits {
		_, id, _ := parseTag(det.Tag)
		obs := d.circuits.observe(det.Index)
		port, ok := d.circuits.PortName(det.Sup)
		if !ok {
			rep.Unknown++
			d.log.Warn("circuit on an interface that is not a port, left alone",
				"ac", id, "sw_if_index", det.Index, "parent", det.Sup)
			continue
		}
		c := &circuit{
			ACID: id, PortName: port, SwIfIndex: det.Index, OwnsSubif: true,
			SubifFlags: det.SubFlags, SubID: det.SubID,
			Punts: obs.Punts, AdminUp: obs.AdminUp, Enabled: obs.AdminUp, IpoeFilter: obs.IpoeFilter,
			NdEnabled: obs.NdEnabled, RA: obs.RA, Table: obs.Table,
		}
		if obs.Lender != 0 {
			if ci, ok := d.circuits.coreIfByIndex(obs.Lender); ok {
				c.Unnumbered = ci.ID
			}
		}
		d.circuits.put(c)
		rep.Circuits++
	}

	// Sessions: what bng_ipoe holds on an adopted circuit (ADR 0036
	// point 5). The contract id is the mirror's to supply; the
	// registry keeps these as orphans until an apply claims them. One
	// on a circuit this driver did not adopt is left where it is and
	// counted.
	if d.PuntCapabilities().Ipoe != nil {
		sessions, err := api.IpoeSessionDump(ctx)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		// And the gate of their BFD sessions as the plugin holds it
		// (bfd.go): BFD runs through an agent restart because nothing
		// here recreates a session or moves a gate that stands.
		if d.ipoeBfd() {
			if err := d.adoptIpoeGates(ctx, api); err != nil {
				return rep, err
			}
		}
		for _, s := range sessions {
			acID, ok := d.circuits.ACID(s.EncapSwIfIndex)
			if !ok {
				rep.Unknown++
				d.sample.Warn("ipoe session on an interface that is not a circuit, left alone",
					"sw_if_index", s.EncapSwIfIndex, "address", s.IPv4)
				continue
			}
			d.circuits.putOrphan(&ipoeSess{ACID: acID, Index: s.Index, SwIfIndex: s.EncapSwIfIndex,
				TableID: s.TableID, IPv4: s.IPv4, IPv6: s.IPv6, DelegatedPrefix: s.DelegatedPrefix,
				LinkLocal: s.LinkLocal, MAC: strings.ToLower(s.ClientMAC),
				LocalMAC: strings.ToLower(s.LocalMAC), Outer: s.Outer, Inner: s.Inner, TPID: s.TPID,
				MSS4: s.MSS4, MSS6: s.MSS6, FramedRoutes: s.FramedRoutes,
				UpPolicer: s.UpPolicer, DownPolicer: s.DownPolicer, DownScheduler: s.DownScheduler,
				// The group and the BFD session as the plugin holds them
				// (bng_ipoe 1.10): compared with the mirror's, so a
				// session adopted under another group's gate or with
				// other timers is re-added and one that matches is not.
				Srg: s.Group, Bfd: s.Bfd})
			rep.Sessions++
		}
	}
	// Resilience groups: adopted exactly (members, gateways, state and
	// virtual MAC) so the mirror's re-apply programs nothing and the
	// virtual MAC never leaves the port across an agent restart (ADR
	// 0022 applied to the Srg entity). A group's logical ports are the
	// parents of its members as this driver knows them.
	groups, err := api.SrgDump(ctx)
	if err != nil {
		return rep, fmt.Errorf("adopt: %w", err)
	}
	for _, g := range groups {
		members, err := api.SrgMembers(ctx, g.name)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		gateways, err := api.SrgGateways(ctx, g.name)
		if err != nil {
			return rep, fmt.Errorf("adopt: %w", err)
		}
		// The addresses the group owns, by table as the plugin holds
		// them: the mirror's re-apply resolves the same tables and
		// sends nothing. A plugin without them has none to dump.
		var locals []srgLocal
		if caps := d.PuntCapabilities().Srg; caps != nil && caps.LocalAddress {
			if locals, err = api.SrgLocalAddresses(ctx, g.name); err != nil {
				return rep, fmt.Errorf("adopt: %w", err)
			}
			sortLocals(locals)
		}
		slices.Sort(members)
		slices.Sort(gateways)
		var ports []string
		for _, m := range members {
			if port, ok := d.circuits.PortName(m); ok && !slices.Contains(ports, port) {
				ports = append(ports, port)
			}
		}
		d.putSrg(&srgState{
			id: g.name, vmac: g.vmac, ports: ports, members: members, gateways: gateways, locals: locals,
			active: g.active, condition: upv1.SrgStatus_CONDITION_UP,
		})
		rep.Groups++
	}
	// What bng_l2tp holds, before the PPPoE sessions: a bridged
	// session's tunnel half is claimed through its PppoeSession.
	if err := d.adoptL2tp(ctx, api, &rep); err != nil {
		return rep, err
	}
	// PPPoE sessions as bng_pppoe holds them, when it is loaded: the
	// echo offload keeps running through an agent restart because
	// nothing here recreates them (ADR 0022).
	if d.PuntCapabilities().Pppoe != nil {
		if err := d.adoptPppoeSessions(ctx, api, &rep); err != nil {
			return rep, err
		}
		if err := d.adoptGates(ctx, api); err != nil {
			return rep, err
		}
	}
	// The port trees bng_qos holds (ADR 0060 point 5), by the port's
	// role name, so the mirror's re-assert of each PortScheduler sends
	// nothing and a tree the CP no longer wants is deleted.
	if err := d.adoptPortTrees(ctx, api, &rep); err != nil {
		return rep, err
	}
	// The pools and mappings cgnat holds (ADR 0062), as orphans the
	// mirror's re-apply claims without a call.
	if err := d.adoptNat(ctx, api, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}

// hostRxQueues is a kernel interface's receive queues: one a worker, as a
// DPDK port has, or every frame of the port is one worker's to receive
// (osvbng #882). The dataplane counts them in an octet.
func (d *Driver) hostRxQueues() uint16 {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	if d.launched == nil {
		return 1
	}
	return uint16(min(max(d.launched.Workers, 1), 255))
}

// createHostPort is one epoch's port creation, shared by adoption and
// the no-dump path.
func (d *Driver) createHostPort(ctx context.Context, api apiClient, ifname, role string) error {
	// The port carries its kernel interface's own MAC, as a DPDK port
	// carries its NIC's (Brandon, 2026-12-06, vbng #608, ADR 0052's
	// amendment): the same in every VPP life, so a neighbour that
	// resolved the box once (a static entry, port security, a tester)
	// still reaches it after a VPP restart. The address is read here
	// and goes no further than this driver (rule 5).
	mac, err := takeHostInterface(ifname)
	if err != nil {
		return fmt.Errorf("host port %s (%s): %w", ifname, role, err)
	}
	idx, err := api.CreateHostInterface(ctx, ifname, mac, d.hostRxQueues())
	if err != nil {
		return fmt.Errorf("host port %s (%s): %w", ifname, role, err)
	}
	// The port stays as VPP creates it, admin down, until its
	// DataplanePort applies, which also sets its MTU (ports.go, ADR
	// 0052 point 5): VPP gives an af_packet interface 9000 whatever the
	// kernel interface carries (the FRR core lab's mirror tap inherited
	// it and OSPF sat in ExStart, 2026-10-23), and nothing forwards on
	// a port the CP has not named. The port's link is the kernel
	// interface's (links.go), read here so a group applied before the
	// watch's first listing already knows it.
	if err := d.seedLink(ifname, role); err != nil {
		return err
	}
	// The port's MAC is the local identity injected frames are
	// sourced from; without it the port cannot answer, so failing to
	// learn it fails the epoch. It is read back from VPP, which is
	// what the port answers with.
	mac, err = api.InterfaceMAC(ctx, idx)
	if err != nil {
		return fmt.Errorf("host port %s (%s): %w", ifname, role, err)
	}
	d.circuits.addParent(idx, role, mac)
	d.circuits.putObserved(idx, &observedIf{Punts: map[uint8]bool{}, Addrs: map[string]bool{}})
	d.log.Info("dataplane port bound, down until named", "port", role, "host_if", ifname,
		"sw_if_index", idx, "mac", mac.String())
	return nil
}

// takeHostInterface reads a kernel interface's MAC and takes the
// interface from the kernel's own stack (kernelnet.TakeFromStack), in
// the agent's own namespace where the port opens it: a port with the
// interface's MAC must be the only one answering for it. Repeating it
// changes nothing, so every epoch and every agent life asserts it. A
// variable so a test establishes a port without the interface.
var takeHostInterface = func(ifname string) (net.HardwareAddr, error) {
	mac, err := hostInterfaceMAC(ifname)
	if err != nil {
		return nil, err
	}
	k, err := kernelnet.Open("")
	if err != nil { // covskip: the caller's own namespace always opens
		return nil, err
	}
	defer k.Close()
	return mac, k.TakeFromStack(ifname)
}

// setHostInterfaceMTU sizes the kernel interface under an af_packet
// port, in the agent's own namespace where af_packet opened it; a
// variable so a test applies a DataplanePort without the interface.
var setHostInterfaceMTU = func(ifname string, mtu uint32) error {
	k, err := kernelnet.Open("")
	if err != nil { // covskip: the caller's own namespace always opens
		return err
	}
	defer k.Close()
	return k.SetMTU(ifname, int(mtu))
}
