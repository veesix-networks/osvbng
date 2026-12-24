// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// A port carried by several devices (ADR 0111, design/port-aggregation.md,
// ledger AGG). The node's binding names more than one device for a
// role (`access0:dev+dev`, `if+if:access0`); the driver makes a VPP
// bond of them, names the bond by the role and registers the bond's
// interface as the port. From there the role is a port like any other:
// bond-input gives every frame the bond's index, so circuits, uplinks,
// punts and counters need nothing of their own (AGG-2).
//
// What is the driver's alone:
//   - the members, named `<role>-m<n>` by their position in the binding
//     and never spoken of outside this package by anything but that
//     position (AGG-1, AGG-3);
//   - the bond's MAC, the first member's, the same in every life (AGG-4);
//   - the aggregation as a launch setting: VPP fixes a bond's mode and
//     hash and a member's LACP flags when they are made, so the
//     DataplanePort's are held for the next dataplane start and
//     compared with what this life started with (AGG-6, launch.go);
//   - the port's link, which is not VPP's flag on the bond (up with one
//     member) but the count of members in the aggregate against
//     min-links (AGG-7).

// The settings' values, as the YANG leaves and the launch record spell
// them.
const (
	lagLACP      = "LACP"
	lagStatic    = "STATIC"
	hashL2       = "L2"
	hashL23      = "L23"
	hashL34      = "L34"
	intervalFast = "FAST"
	intervalSlow = "SLOW"
	modeActive   = "ACTIVE"
	modePassive  = "PASSIVE"
)

// aggSettings is what VPP fixes when a bond and its members are made.
type aggSettings struct {
	LagType, Hash, Interval, Mode string
}

// defaultAgg is a role bound to several devices with no aggregation
// held: the defaults of the tree's leaves (ADR 0111 point 4).
var defaultAgg = aggSettings{LagType: lagLACP, Hash: hashL34, Interval: intervalFast, Mode: modeActive}

func (s aggSettings) String() string {
	return s.LagType + "/" + s.Hash + "/" + s.Interval + "/" + s.Mode
}

// aggSettingsOf reads the entity's aggregation with every unset field
// at its default; nil is all defaults.
func aggSettingsOf(a *upv1.PortAggregation) aggSettings {
	s := defaultAgg
	if a.GetLagType() == upv1.PortAggregation_LAG_TYPE_STATIC {
		s.LagType = lagStatic
	}
	switch a.GetHash() {
	case upv1.PortAggregation_HASH_L2:
		s.Hash = hashL2
	case upv1.PortAggregation_HASH_L23:
		s.Hash = hashL23
	}
	if a.GetLacpInterval() == upv1.PortAggregation_LACP_INTERVAL_SLOW {
		s.Interval = intervalSlow
	}
	if a.GetLacpMode() == upv1.PortAggregation_LACP_MODE_PASSIVE {
		s.Mode = modePassive
	}
	return s
}

// aggMember is one device of an aggregated role.
type aggMember struct {
	// Name is the member's interface name in VPP, `<role>-m<n>`.
	Name string
	// HostIf is the kernel interface under an af_packet member, whose
	// carrier is the member's link (links.go); empty for a DPDK
	// member, whose link is VPP's.
	HostIf string
}

// aggregate is a role the node binds to several devices, in the
// binding's order.
type aggregate struct {
	Role    string
	Members []aggMember
	// DPDK: the members are DPDK devices (PCI or the lab's vdev),
	// rendered into startup.conf; otherwise af_packet interfaces the
	// driver creates.
	DPDK bool
}

// isAggMember reports whether a dataplane interface name is a member
// of one of this node's aggregated roles. A member carries no tag of
// ours and is no port, so adoption's sweep would otherwise count it
// as someone else's and warn of it at every epoch, which the hardware
// leg's log showed.
func (d *Driver) isAggMember(name string) bool {
	for _, a := range d.cfg.Aggregates {
		for _, m := range a.Members {
			if m.Name == name {
				return true
			}
		}
	}
	return false
}

// memberName is the VPP name of a role's nth member.
func memberName(role string, n int) string { return fmt.Sprintf("%s-m%d", role, n) }

// splitMembers reads `a+b` as its parts; a binding with no `+` is one.
func splitMembers(spec string) []string {
	var out []string
	for _, m := range strings.Split(spec, "+") {
		out = append(out, strings.TrimSpace(m))
	}
	return out
}

// aggState is one aggregated role in this dataplane life.
type aggState struct {
	agg      aggregate
	idx      []uint32 // each member's interface index
	link     []bool   // each member's link
	lacp     []lacpMember
	lacpSeen []bool // the member is in the last LACP dump
	static   bool   // made STATIC: a member is in the aggregate by its link alone
	minLinks uint32
}

// inAggregate reports whether member i carries traffic: its link is up
// and, with LACP, its actor collects and distributes (ADR 0111 point 5).
func (s *aggState) inAggregate(i int) bool {
	if !s.link[i] {
		return false
	}
	if s.static {
		return true
	}
	const both = lacpCollecting | lacpDistributing
	return s.lacpSeen[i] && s.lacp[i].ActorState&both == both
}

// up is the port's link: at least min-links members in the aggregate.
func (s *aggState) up() bool {
	n := uint32(0)
	for i := range s.agg.Members {
		if s.inAggregate(i) {
			n++
		}
	}
	return n >= s.minLinks
}

func (d *Driver) aggOf(role string) *aggState {
	d.aggMu.Lock()
	defer d.aggMu.Unlock()
	return d.aggs[role]
}

// desiredAggregations is the launch settings' aggregation string: every
// aggregated role with what its DataplanePort last held, or the
// defaults, roles sorted, so two lives compare by one string. Called
// with launchMu held.
func (d *Driver) desiredAggregations() string {
	var parts []string
	for _, a := range d.cfg.Aggregates {
		s, ok := d.desiredAgg[a.Role]
		if !ok {
			s = defaultAgg
		}
		parts = append(parts, a.Role+"="+s.String())
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

// launchedAgg is what this dataplane life started the role with, from
// the launch record; a life with no record (adopted from an agent that
// kept none) is read as the defaults, which is what such a life made.
func (d *Driver) launchedAgg(role string) aggSettings {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	if d.launched == nil {
		return defaultAgg
	}
	for _, part := range strings.Split(d.launched.Aggregations, ";") {
		name, val, ok := strings.Cut(part, "=")
		if !ok || name != role {
			continue
		}
		if f := strings.Split(val, "/"); len(f) == 4 {
			return aggSettings{LagType: f[0], Hash: f[1], Interval: f[2], Mode: f[3]}
		}
	}
	return defaultAgg
}

// establishAggregates makes, or adopts, the bond of every aggregated
// role, after the single-device ports are established. A bond VPP
// already holds under the role's name is this driver's from an earlier
// agent life: it and its members are taken as they are, so an agent
// restart flaps nothing and LACP, which VPP runs, never notices
// (AGG-18). Otherwise the members are brought up and bonded with what
// this life was launched with. A member VPP does not hold, or a bond
// whose members are not the binding's, is a fault of the port, told to
// the CP when its DataplanePort comes (ADR 0052 point 2).
func (d *Driver) establishAggregates(ctx context.Context, api apiClient, rep *adoptReport) error {
	d.aggMu.Lock()
	d.aggs = map[string]*aggState{}
	d.aggMu.Unlock()
	if len(d.cfg.Aggregates) == 0 {
		return nil
	}
	// Read again: a vdev member was renamed and nothing else in this
	// epoch's first dump carries the members' names yet.
	ifs, err := api.DumpInterfaces(ctx)
	if err != nil {
		return fmt.Errorf("aggregates: %w", err)
	}
	byName := make(map[string]ifDetail, len(ifs))
	for _, det := range ifs {
		byName[det.Name] = det
	}
	for _, agg := range d.cfg.Aggregates {
		n := len(agg.Members)
		st := &aggState{agg: agg, idx: make([]uint32, n), link: make([]bool, n),
			lacp: make([]lacpMember, n), lacpSeen: make([]bool, n), minLinks: 1}
		settings := d.launchedAgg(agg.Role)
		st.static = settings.LagType == lagStatic
		var first net.HardwareAddr
		fault := ""
		for i, m := range agg.Members {
			det, ok := byName[m.Name]
			if m.HostIf != "" {
				// The kernel's stack stays off the interface in every
				// life, as off a host port's (adopt.go).
				mac, err := takeHostInterface(m.HostIf)
				if err != nil {
					return fmt.Errorf("port %s member %d (%s): %w", agg.Role, i, m.HostIf, err)
				}
				if !ok {
					idx, err := api.CreateHostInterface(ctx, m.HostIf, mac, d.hostRxQueues())
					if err != nil {
						return fmt.Errorf("port %s member %d (%s): %w", agg.Role, i, m.HostIf, err)
					}
					if err := api.SetInterfaceName(ctx, idx, m.Name); err != nil {
						return fmt.Errorf("port %s member %d (%s): %w", agg.Role, i, m.HostIf, err)
					}
					det, ok = ifDetail{Index: idx, Name: m.Name, MAC: mac}, true
				}
				if st.link[i], err = hostInterfaceLink(m.HostIf); err != nil {
					return fmt.Errorf("port %s member %d (%s): %w", agg.Role, i, m.HostIf, err)
				}
			} else if ok {
				st.link[i] = det.LinkUp
			}
			if !ok {
				fault = fmt.Sprintf("member %d of the port is not in vpp: its device failed at launch, vpp's log has the reason", i)
				break
			}
			st.idx[i] = det.Index
			if i == 0 {
				first = det.MAC
			}
		}
		if fault != "" {
			d.circuits.setPortFault(agg.Role, fault)
			d.log.Error("aggregated port missing", "port", agg.Role, "reason", fault)
			continue
		}

		bond, adopted := byName[agg.Role]
		if adopted {
			held, err := api.DumpBondMembers(ctx, bond.Index)
			if err != nil {
				return fmt.Errorf("port %s: %w", agg.Role, err)
			}
			same := bond.DevType == bondDevType && len(held) == n
			for i, m := range agg.Members {
				if idx, ok := held[m.Name]; !ok || idx != st.idx[i] {
					same = false
				}
			}
			if !same {
				fault = fmt.Sprintf("vpp holds %q with other members than this node binds to it: it takes them at the next dataplane start", agg.Role)
				d.circuits.setPortFault(agg.Role, fault)
				d.log.Error("aggregated port does not match its binding", "port", agg.Role, "reason", fault)
				continue
			}
			d.circuits.setPortMTU(agg.Role, bond.MTU)
			rep.PortsAdopted++
		} else {
			idx, err := api.CreateBond(ctx, settings, first)
			if err != nil {
				return fmt.Errorf("port %s: %w", agg.Role, err)
			}
			if err := api.SetInterfaceName(ctx, idx, agg.Role); err != nil {
				return fmt.Errorf("port %s: %w", agg.Role, err)
			}
			for i := range agg.Members {
				// A member is up for the life of the bond; the port's
				// admin state is the bond's (ports.go).
				if err := api.SetInterfaceUp(ctx, st.idx[i], true); err != nil {
					return fmt.Errorf("port %s member %d: %w", agg.Role, i, err)
				}
				if err := api.AddBondMember(ctx, idx, st.idx[i], settings.Mode == modePassive, settings.Interval == intervalSlow); err != nil {
					return fmt.Errorf("port %s member %d: %w", agg.Role, i, err)
				}
			}
			bond = ifDetail{Index: idx, MAC: first}
			d.circuits.putObserved(idx, &observedIf{Punts: map[uint8]bool{}, Addrs: map[string]bool{}})
			rep.PortsCreated++
		}
		d.circuits.addParent(bond.Index, agg.Role, bond.MAC)
		d.circuits.setNamed(agg.Role, bond.AdminUp)
		d.aggMu.Lock()
		d.aggs[agg.Role] = st
		up := st.up()
		d.aggMu.Unlock()
		d.linkMu.Lock()
		d.links[agg.Role] = up
		d.linkMu.Unlock()
		d.log.Info("aggregated port", "port", agg.Role, "members", n, "adopted", adopted,
			"lag_type", settings.LagType, "hash", settings.Hash, "sw_if_index", bond.Index, "mac", bond.MAC.String())
	}
	return nil
}

// bondDevType is the device class VPP's interface dump names a bond by
// (vnet/bonding/device.c, bond_dev_class).
const bondDevType = "bond"

// applyAggregation takes a DataplanePort's aggregation on an
// aggregated role: what VPP fixed at the bond's creation is held for
// the next dataplane start, min-links applies now. Refused by name
// (design/port-aggregation.md "Launch settings"): STATIC over kernel
// interfaces, whose link VPP cannot see, so a dead member would still
// be hashed onto (ADR 0111 point 8); and more links required than the
// node binds.
func (d *Driver) applyAggregation(id string, st *aggState, a *upv1.PortAggregation) error {
	s := aggSettingsOf(a)
	minLinks := max(a.GetMinLinks(), 1)
	if s.LagType == lagStatic && !st.agg.DPDK {
		return fmt.Errorf("dataplane_port %s: lag-type STATIC on kernel interfaces is refused: the dataplane cannot see their link and would send onto a dead member, use LACP", id)
	}
	if n := uint32(len(st.agg.Members)); minLinks > n {
		return fmt.Errorf("dataplane_port %s: min-links %d and this node binds %d devices to the port", id, minLinks, n)
	}
	d.launchMu.Lock()
	if d.desiredAgg == nil {
		d.desiredAgg = map[string]aggSettings{}
	}
	d.desiredAgg[st.agg.Role] = s
	d.launchMu.Unlock()
	d.aggMu.Lock()
	st.minLinks = minLinks
	up := st.up()
	d.aggMu.Unlock()
	d.portLinkChanged(st.agg.Role, up)
	return nil
}

// sizeAggMembers sizes every member's device for the port's MTU
// (AGG-9): VPP's bonding has no frame size handler, so the bond's own
// hardware MTU sizes nothing under it. A kernel interface member takes
// the room for two tags a host port's does (ports.go).
func (d *Driver) sizeAggMembers(ctx context.Context, api apiClient, id string, st *aggState, mtu uint32) error {
	for i, m := range st.agg.Members {
		if m.HostIf != "" {
			if err := setHostInterfaceMTU(m.HostIf, mtu+kernelTagRoom); err != nil {
				return fmt.Errorf("dataplane_port %s: member %d's kernel interface refuses mtu %d (the port's %d and two tags): %w", id, i, mtu+kernelTagRoom, mtu, err)
			}
			continue
		}
		if err := api.SetHwMTU(ctx, st.idx[i], mtu); err != nil {
			return fmt.Errorf("dataplane_port %s: member %d's device refuses mtu %d: %w", id, i, mtu, err)
		}
	}
	return nil
}

// aggMemberLink records a member's link by its interface index (a DPDK
// member, from VPP's events) and reports whether the index was a
// member's at all.
func (d *Driver) aggMemberLink(swIfIndex uint32, up bool) bool {
	return d.aggSetLink(func(st *aggState, i int) bool { return st.agg.Members[i].HostIf == "" && st.idx[i] == swIfIndex }, up)
}

// aggHostLink is the same for a kernel interface member, from the
// kernel's carrier.
func (d *Driver) aggHostLink(ifname string, up bool) bool {
	return d.aggSetLink(func(st *aggState, i int) bool { return st.agg.Members[i].HostIf == ifname }, up)
}

func (d *Driver) aggSetLink(is func(*aggState, int) bool, up bool) bool {
	d.aggMu.Lock()
	for role, st := range d.aggs {
		for i := range st.agg.Members {
			if !is(st, i) {
				continue
			}
			moved := st.link[i] != up
			st.link[i] = up
			portUp := st.up()
			d.aggMu.Unlock()
			d.aggReport(role, portUp, moved)
			return true
		}
	}
	d.aggMu.Unlock()
	return false
}

// aggReport tells what a member's change came to. A change of the
// port's link takes the path a single port's does (portLinkChanged:
// the CP is told, the groups follow). A member that moved under a port
// whose link stayed where it was is still news to the CP, whose state
// names each member (AGG-11): the status report is sent for it alone.
// The suite caught the gap: a member lost with the port still up read
// as in the aggregate for as long as nothing else was reported.
func (d *Driver) aggReport(role string, up, membersMoved bool) {
	d.linkMu.RLock()
	prev, known := d.links[role]
	d.linkMu.RUnlock()
	if known && prev == up {
		if membersMoved && d.cfg.OnPortChange != nil {
			d.cfg.OnPortChange()
		}
		return
	}
	d.portLinkChanged(role, up)
}

// lacpTickInterval is how often the members' LACP state is read. A
// member's link going down is acted on at once from its event; the
// tick is for what only LACP sees, a partner that stops answering on a
// link that stays up, which LACP itself takes three seconds to declare
// at the fast rate.
var lacpTickInterval = time.Second

// watchAggregates follows the LACP state of every aggregated role's
// members for the life of the attachment.
func (d *Driver) watchAggregates(ctx context.Context, api apiClient) {
	if len(d.cfg.Aggregates) == 0 || api == nil {
		return
	}
	go func() {
		t := time.NewTicker(lacpTickInterval)
		defer t.Stop()
		for {
			d.readLACP(ctx, api)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// readLACP is one tick: every member's actor state and partner, and
// the port's link from them.
func (d *Driver) readLACP(ctx context.Context, api apiClient) {
	members, err := api.DumpLACP(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("lacp state not read, the aggregated ports keep their last link", "err", err)
		}
		return
	}
	byIdx := make(map[uint32]lacpMember, len(members))
	for _, m := range members {
		byIdx[m.SwIfIndex] = m
	}
	type result struct{ up, moved bool }
	results := map[string]result{}
	d.aggMu.Lock()
	for role, st := range d.aggs {
		moved := false
		for i := range st.agg.Members {
			was, wasPartner, wasKey := st.inAggregate(i), st.lacp[i].PartnerSystem, st.lacp[i].PartnerKey
			st.lacp[i], st.lacpSeen[i] = byIdx[st.idx[i]]
			if st.inAggregate(i) != was || !slices.Equal(st.lacp[i].PartnerSystem, wasPartner) || st.lacp[i].PartnerKey != wasKey {
				moved = true
			}
		}
		results[role] = result{st.up(), moved}
	}
	d.aggMu.Unlock()
	for role, r := range results {
		d.aggReport(role, r.up, r.moved)
	}
}

// aggMembers is an aggregated role's members for the status report
// (AGG-11), each by its position; nil for a role that is not
// aggregated.
func (d *Driver) aggMembers(role string) []*upv1.PortMemberStatus {
	d.aggMu.Lock()
	defer d.aggMu.Unlock()
	st := d.aggs[role]
	if st == nil {
		return nil
	}
	out := make([]*upv1.PortMemberStatus, 0, len(st.agg.Members))
	for i := range st.agg.Members {
		m := &upv1.PortMemberStatus{Index: uint32(i), LinkUp: st.link[i], InAggregate: st.inAggregate(i)}
		// An all-zero system is a partner that has not spoken.
		if p := st.lacp[i]; st.lacpSeen[i] && !slices.Equal(p.PartnerSystem, make(net.HardwareAddr, 6)) {
			m.PartnerSystemId = p.PartnerSystem.String()
			m.PartnerKey = uint32(p.PartnerKey)
		}
		out = append(out, m)
	}
	return out
}
