// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"slices"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The PortScheduler entity (ADR 0060 points 5 and 8; context/design/
// qos.md, "The capability gate and the driver" of the port tree
// section): a logical port's tree, projected to this UP by the CP's qos
// reconciler under the port's role name and programmed on the port's
// hardware interface with one bng_qos_port_set, which bng_qos takes as
// its new shape in place (rule 12). Nothing per session changes: the
// plugin attaches every shaped session on the port from its circuit.
// The mirror holds the converted tree per port, so an unchanged
// re-assert compares equal and sends nothing (QOS-41), and adoption
// reads the trees VPP holds so a restarted agent neither re-sends nor
// loses one.

// vlanRange is one S-VID range of a group, in the plugin's units.
type vlanRange struct{ Low, High uint16 }

// svlanGroupArgs is one group as bng_qos_svlan_group takes it: kbps and
// bytes (kbpsOf's conversion), a weight, the ranges in order.
type svlanGroupArgs struct {
	RateKbps, BurstBytes, Weight uint32
	Ranges                       []vlanRange
}

// portTreeArgs is a port's tree as bng_qos_port_set takes it.
type portTreeArgs struct {
	RateKbps, BurstBytes uint32
	Groups               []svlanGroupArgs
}

func (a portTreeArgs) equal(b portTreeArgs) bool {
	if a.RateKbps != b.RateKbps || a.BurstBytes != b.BurstBytes || len(a.Groups) != len(b.Groups) {
		return false
	}
	for i := range a.Groups {
		x, y := a.Groups[i], b.Groups[i]
		if x.RateKbps != y.RateKbps || x.BurstBytes != y.BurstBytes || x.Weight != y.Weight || !slices.Equal(x.Ranges, y.Ranges) {
			return false
		}
	}
	return true
}

// portTreeOfEntity is the entity's tree in the plugin's units, the one
// conversion from bits per second (kbpsOf), refused by name for what
// the plugin cannot take: a tree on a dataplane without the hierarchy
// (the CP gates on Capabilities.qos_hierarchy; this is the last line),
// more groups or ranges than bng_qos advertised, a group with no
// range, a range outside 1 to 4094 or out of order, a weight of zero,
// or a group burst without a rate or a rate without one. The CP's
// verifier refuses most of these before the commit; the driver does
// not trust the wire.
func portTreeOfEntity(p *upv1.PortScheduler, caps Capabilities) (portTreeArgs, error) {
	var a portTreeArgs
	q := caps.Qos
	if q == nil || !q.Hierarchy || (caps.Ipoe != nil && !caps.Ipoe.QosHierarchy) || (caps.Pppoe != nil && !caps.Pppoe.QosHierarchy) {
		return a, fmt.Errorf("a port tree on a dataplane that does not advertise the hierarchy")
	}
	if n := len(p.GetGroups()); uint32(n) > q.MaxSvlanGroups {
		return a, fmt.Errorf("%d groups, the plugin holds %d per port", n, q.MaxSvlanGroups)
	}
	var err error
	if a.RateKbps, err = kbpsOf(p.GetRateBps()); err != nil {
		return a, fmt.Errorf("port rate: %w", err)
	}
	if p.GetBurstBytes() == 0 {
		return a, fmt.Errorf("port burst must be above zero")
	}
	a.BurstBytes = p.GetBurstBytes()
	for _, g := range p.GetGroups() {
		sg := svlanGroupArgs{Weight: g.GetWeight(), BurstBytes: g.GetBurstBytes()}
		if sg.Weight == 0 {
			return a, fmt.Errorf("group %s: weight must be above zero", g.GetName())
		}
		if (g.GetRateBps() == 0) != (g.GetBurstBytes() == 0) {
			return a, fmt.Errorf("group %s: rate and burst go together", g.GetName())
		}
		if g.GetRateBps() != 0 {
			if sg.RateKbps, err = kbpsOf(g.GetRateBps()); err != nil {
				return a, fmt.Errorf("group %s rate: %w", g.GetName(), err)
			}
		}
		if len(g.GetSvids()) == 0 {
			return a, fmt.Errorf("group %s: no svid", g.GetName())
		}
		if n := len(g.GetSvids()); uint32(n) > q.MaxSvlanRanges {
			return a, fmt.Errorf("group %s: %d ranges, the plugin holds %d per group", g.GetName(), n, q.MaxSvlanRanges)
		}
		for _, r := range g.GetSvids() {
			if r.GetLow() < 1 || r.GetHigh() > 4094 || r.GetLow() > r.GetHigh() {
				return a, fmt.Errorf("group %s: svids %d-%d is not a range within 1 to 4094 in order", g.GetName(), r.GetLow(), r.GetHigh())
			}
			sg.Ranges = append(sg.Ranges, vlanRange{Low: uint16(r.GetLow()), High: uint16(r.GetHigh())})
		}
		a.Groups = append(a.Groups, sg)
	}
	return a, nil
}

func (d *Driver) applyPortScheduler(id string, p *upv1.PortScheduler) error {
	if p == nil {
		return fmt.Errorf("port_scheduler %s: empty entity", id)
	}
	if p.GetId() != id {
		return fmt.Errorf("port_scheduler %s: the entity names itself %q", id, p.GetId())
	}
	// ADR 0091 point 6 (VXL-12): no port tree on a terminator, refused
	// here as at commit, since its name resolves like a port's.
	if d.circuits.isTerminator(id) {
		return fmt.Errorf("port_scheduler %s: %q is a vxlan terminator, and a port tree on one is not supported (ADR 0091 point 6)", id, id)
	}
	idx, ok := d.circuits.PortIndex(id)
	if !ok {
		if why := d.circuits.portFault(id); why != "" {
			return fmt.Errorf("port_scheduler %s: %s", id, why)
		}
		return fmt.Errorf("port_scheduler %s: no device is bound to %q on this node", id, id)
	}
	args, err := portTreeOfEntity(p, d.PuntCapabilities())
	if err != nil {
		return fmt.Errorf("port_scheduler %s: %w", id, err)
	}
	if prev, had := d.circuits.portTree(id); had && prev.equal(args) {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.QosPortSet(ctx, idx, args); err != nil {
		return fmt.Errorf("port_scheduler %s: %w", id, err)
	}
	d.circuits.putPortTree(id, args)
	return nil
}

// deletePortScheduler removes the port's tree; the plugin moves the
// port's sessions back to their own owners. Deleting an absent tree
// succeeds, and a tree on a port the node no longer binds is forgotten
// with the port.
func (d *Driver) deletePortScheduler(id string) error {
	if _, had := d.circuits.portTree(id); !had {
		return nil
	}
	idx, ok := d.circuits.PortIndex(id)
	if !ok {
		d.circuits.deletePortTree(id)
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.QosPortDel(ctx, idx); err != nil {
		return fmt.Errorf("port_scheduler %s: %w", id, err)
	}
	d.circuits.deletePortTree(id)
	return nil
}

// adoptPortTrees reads the trees a live bng_qos holds into the mirror,
// by the port's role name, so a restarted agent's re-assert of each
// PortScheduler sends nothing (rule 12) and a tree the CP no longer
// wants is deleted rather than unknown. A tree on an interface that is
// no port of this driver's is left alone and counted.
func (d *Driver) adoptPortTrees(ctx context.Context, api apiClient, rep *adoptReport) error {
	q := d.PuntCapabilities().Qos
	if q == nil || !q.Hierarchy {
		return nil
	}
	trees, err := api.QosPortDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	for _, t := range trees {
		name, ok := d.circuits.PortName(t.SwIfIndex)
		if !ok {
			rep.Unknown++
			d.log.Warn("bng_qos port tree not on a port of ours, left alone", "sw_if_index", t.SwIfIndex)
			continue
		}
		d.circuits.putPortTree(name, t.Tree)
	}
	return nil
}

// portTreeDetail is one tree as bng_qos_port_dump answers it.
type portTreeDetail struct {
	SwIfIndex uint32
	Tree      portTreeArgs
}

func (r *circuitRegistry) portTree(port string) (portTreeArgs, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.portTrees[port]
	return t, ok
}

func (r *circuitRegistry) putPortTree(port string, t portTreeArgs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.portTrees[port] = t
}

func (r *circuitRegistry) deletePortTree(port string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.portTrees, port)
}
