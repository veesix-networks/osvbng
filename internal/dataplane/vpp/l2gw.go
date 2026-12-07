// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"time"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The layer 2 wholesale gateway on bng_l2gw (ADR 0091 point 5;
// context/design/l2gw.md "The UP").
//
// An L2GW circuit is no sub-interface: it is its parent (a port or a
// terminator) and its S-VLANs, armed in the plugin when its lines are
// made by frames. A line is one plugin add keyed by its access tuple,
// whose re-add is its new shape (rule 12). The parent's sw_if_index,
// the plugin's line index and the tuple are this VPP's and never leave
// the driver (rule 5): a trigger's punt is named by the circuit whose
// parent and S-VLAN range it arrived on, and dropped when none is.

// l2gwCircuit is one L2GW circuit as the driver programmed it.
type l2gwCircuit struct {
	ACID                  string
	Parent                string
	SwIfIndex             uint32
	OuterFirst, OuterLast uint16
	OuterTpid             uint16
	TwoTags               bool
	// Mode is the plugin's arming mode, 0 for a static circuit, which
	// arms nothing and is its one transparent line.
	Mode uint8
	// Arming is the circuit's as last applied, the static map in it.
	Arming *upv1.L2GwArming
}

// l2gwLine is one line as the driver programmed it: the plugin's key
// for its delete, and the circuit it rides for its counters' key.
type l2gwLine struct {
	ID          string
	ACID        string
	SwIfIndex   uint32
	Outer       uint16
	Inner       uint16
	Transparent bool
}

func (r *circuitRegistry) l2gwCircuitByAC(acID string) (*l2gwCircuit, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.l2gwCircuits[acID]
	return c, ok
}

// l2gwCircuitAt is the armed L2GW circuit whose parent and S-VLAN range
// hold a trigger's arrival, "" for none.
func (r *circuitRegistry) l2gwCircuitAt(parent string, outer uint16) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, c := range r.l2gwCircuits {
		if c.Parent == parent && c.Mode != 0 && outer >= c.OuterFirst && outer <= c.OuterLast {
			return id, true
		}
	}
	return "", false
}

// applyL2gwCircuit arms the circuit (or records a static one). A circuit
// whose parent or range moved is disarmed where it was, then armed
// where it is: the plugin keys an arming by its parent and first S-VLAN.
func (d *Driver) applyL2gwCircuit(id string, ac *upv1.AttachmentCircuit) error {
	if d.caps.L2gw == nil {
		return fmt.Errorf("attachment_circuit %s: an L2GW circuit and this UP has no bng_l2gw", id)
	}
	h := ac.GetHandover()
	if h == nil {
		return fmt.Errorf("attachment_circuit %s: an L2GW circuit needs a handover", id)
	}
	parent := h.GetPort()
	if t := h.GetVxlanTerminator(); t != "" {
		parent = t
	}
	stack := h.GetStack()
	if len(stack) == 0 || len(stack) > 2 || stack[0].GetVid() == 0 || stack[0].GetAny() ||
		(len(stack) == 2 && !stack[1].GetAny()) {
		return fmt.Errorf("attachment_circuit %s: an L2GW circuit is one S-VLAN, or an S-VLAN and any C-VLAN", id)
	}
	last := stack[0].GetVidLast()
	if last == 0 {
		last = stack[0].GetVid()
	}
	if last < stack[0].GetVid() || last > 4094 {
		return fmt.Errorf("attachment_circuit %s: S-VLAN range %d to %d", id, stack[0].GetVid(), last)
	}
	sw, ok := d.circuits.PortIndex(parent)
	if !ok {
		return fmt.Errorf("attachment_circuit %s: unknown parent %q", id, parent)
	}
	c := &l2gwCircuit{ACID: id, Parent: parent, SwIfIndex: sw, OuterFirst: uint16(stack[0].GetVid()),
		OuterLast: uint16(last), OuterTpid: outerTpid(stack), TwoTags: len(stack) == 2}
	switch ac.GetL2Gw().GetMode() {
	case upv1.L2GwMode_L2GW_MODE_DHCP:
		c.Mode = l2gwModeDHCP
	case upv1.L2GwMode_L2GW_MODE_PACKET:
		c.Mode = l2gwModePacket
	case upv1.L2GwMode_L2GW_MODE_STATIC:
	default:
		return fmt.Errorf("attachment_circuit %s: l2gw mode %v", id, ac.GetL2Gw().GetMode())
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	old, held := d.circuits.l2gwCircuitByAC(id)
	if held && old.same(c) && proto.Equal(old.Arming, ac.GetL2Gw()) {
		return nil // an unchanged re-assert makes no call (rule 12)
	}
	c.Arming = proto.Clone(ac.GetL2Gw()).(*upv1.L2GwArming)
	if held && old.Mode != 0 && (old.SwIfIndex != c.SwIfIndex || old.OuterFirst != c.OuterFirst || c.Mode == 0) {
		if err := api.L2gwArm(ctx, old.armArgs(), false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
	}
	if c.Mode != 0 {
		if err := api.L2gwArm(ctx, c.armArgs(), true); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
		// A circuit that was static has its map taken away.
		if err := d.deleteL2gwLine(staticLineID(id)); err != nil {
			return err
		}
	} else {
		// A static circuit's map is its one transparent line, programmed
		// with it (L2gwArming.handoff: configuration, not a session).
		a := c.Arming
		if a.GetHandoff() == nil {
			return fmt.Errorf("attachment_circuit %s: a static L2GW circuit needs its handoff", id)
		}
		if len(a.GetHandoff().GetStack()) > 1 || (len(a.GetHandoff().GetStack()) == 1 && c.OuterFirst != c.OuterLast) {
			return fmt.Errorf("attachment_circuit %s: a static map keeps each S-VLAN or translates a one-S circuit's", id)
		}
		if err := d.programLine(ctx, api, staticLineID(id), c, a.GetHandoff(), c.OuterFirst, 0, true, a.GetSrgId(), ""); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
	}
	d.circuits.mu.Lock()
	d.circuits.l2gwCircuits[id] = c
	d.circuits.mu.Unlock()
	return nil
}

// staticLineID is the driver's own key for a static circuit's line.
func staticLineID(acID string) string { return "static/" + acID }

// same reports whether two programmings of a circuit arm the same.
func (c *l2gwCircuit) same(o *l2gwCircuit) bool {
	return c.ACID == o.ACID && c.Parent == o.Parent && c.SwIfIndex == o.SwIfIndex && c.OuterFirst == o.OuterFirst &&
		c.OuterLast == o.OuterLast && c.OuterTpid == o.OuterTpid && c.TwoTags == o.TwoTags && c.Mode == o.Mode
}

// outerTpid is the circuit's outer TPID as it arrives: the tag's, else
// 802.1ad for the outer of two tags and 802.1Q otherwise (TR-459 R-139).
func outerTpid(stack []*upv1.Tag) uint16 {
	switch stack[0].GetTpid() {
	case upv1.Tpid_TPID_DOT1Q:
		return tpidDot1q
	case upv1.Tpid_TPID_DOT1AD:
		return tpidDot1ad
	}
	if len(stack) == 2 {
		return tpidDot1ad
	}
	return tpidDot1q
}

func (c *l2gwCircuit) armArgs() l2gwArmArgs {
	return l2gwArmArgs{SwIfIndex: c.SwIfIndex, OuterFirst: c.OuterFirst, OuterLast: c.OuterLast, TwoTags: c.TwoTags, Mode: c.Mode}
}

// deleteL2gwCircuit disarms an L2GW circuit, or takes a static one's
// map away; false when the id is no L2GW circuit here. A dynamic
// circuit's lines are sessions, deleted before it by the agent's order.
func (d *Driver) deleteL2gwCircuit(id string) (bool, error) {
	c, ok := d.circuits.l2gwCircuitByAC(id)
	if !ok {
		return false, nil
	}
	if err := d.deleteL2gwLine(staticLineID(id)); err != nil {
		return true, fmt.Errorf("attachment_circuit %s: %w", id, err)
	}
	if c.Mode != 0 {
		api, err := d.api()
		if err != nil {
			return true, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
		defer cancel()
		if err := api.L2gwArm(ctx, c.armArgs(), false); err != nil {
			return true, fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
	}
	d.circuits.mu.Lock()
	delete(d.circuits.l2gwCircuits, id)
	d.circuits.mu.Unlock()
	return true, nil
}

// applyL2gwLine programs one line. Its circuit is applied before it
// (the agent's order), and a line whose access tuple moved is deleted
// where it was, since the plugin keys a line by that tuple.
func (d *Driver) applyL2gwLine(id string, l *upv1.L2GwCircuit) error {
	if l == nil {
		return fmt.Errorf("l2gw_circuit %s: empty entity", id)
	}
	if d.caps.L2gw == nil {
		return fmt.Errorf("l2gw_circuit %s: this UP has no bng_l2gw", id)
	}
	c, ok := d.circuits.l2gwCircuitByAC(l.GetAccessAcId())
	if !ok || c.Mode == 0 {
		return fmt.Errorf("l2gw_circuit %s: circuit %q is no dhcp or packet L2GW circuit here", id, l.GetAccessAcId())
	}
	stack := l.GetHandoff().GetStack()
	if len(stack) == 0 || len(stack) > 2 {
		return fmt.Errorf("l2gw_circuit %s: a line leaves with one or two tags", id)
	}
	outer := uint16(l.GetAccessOuterVlan())
	if outer < c.OuterFirst || outer > c.OuterLast {
		return fmt.Errorf("l2gw_circuit %s: S-VLAN %d is not of circuit %s", id, outer, c.ACID)
	}
	if (l.GetAccessInnerVlan() != 0) != c.TwoTags {
		return fmt.Errorf("l2gw_circuit %s: its tags are not circuit %s's shape", id, c.ACID)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := d.programLine(ctx, api, id, c, l.GetHandoff(), outer, uint16(l.GetAccessInnerVlan()), false, l.GetSrgId(), l.GetClientMac()); err != nil {
		return fmt.Errorf("l2gw_circuit %s: %w", id, err)
	}
	return nil
}

// programLine adds a line, its tuple's earlier line deleted first when
// the tuple moved (the plugin keys a line by it): a dynamic line (outer
// and inner the tuple) or a static circuit's transparent one (every
// S-VLAN of the circuit).
func (d *Driver) programLine(ctx context.Context, api apiClient, id string, c *l2gwCircuit, h *upv1.Handover,
	outer, inner uint16, transparent bool, group, clientMAC string) error {
	parent := h.GetPort()
	if t := h.GetVxlanTerminator(); t != "" {
		parent = t
	}
	hsw, ok := d.circuits.PortIndex(parent)
	if !ok {
		return fmt.Errorf("unknown handoff parent %q", parent)
	}
	stack := h.GetStack()
	a := l2gwLineArgs{SwIfIndex: c.SwIfIndex, OuterFirst: outer, OuterLast: outer, Inner: inner, OuterTpid: c.OuterTpid,
		Transparent: transparent, HandoffSwIfIndex: hsw, HandoffNTags: uint8(len(stack)), Group: group}
	if transparent {
		a.OuterFirst, a.OuterLast = c.OuterFirst, c.OuterLast
	}
	if len(stack) > 0 {
		a.HandoffOuter = uint16(stack[0].GetVid())
		a.HandoffOuterTpid = tpidDot1ad
		if stack[0].GetTpid() == upv1.Tpid_TPID_DOT1Q {
			a.HandoffOuterTpid = tpidDot1q
		}
	}
	if len(stack) == 2 {
		a.HandoffInner = uint16(stack[1].GetVid())
	}
	// The announce is for a port: a terminator's VTEP moves both sides
	// by routing (design/l2gw.md, decision 2).
	if h.GetPort() != "" && clientMAC != "" {
		mac, err := net.ParseMAC(clientMAC)
		if err != nil {
			return fmt.Errorf("client_mac: %w", err)
		}
		a.ClientMAC = mac
	}
	key := l2gwLine{ID: id, ACID: c.ACID, SwIfIndex: a.SwIfIndex, Outer: a.OuterFirst, Inner: a.Inner, Transparent: a.Transparent}
	d.circuits.mu.RLock()
	old, held := d.circuits.l2gwLines[id]
	d.circuits.mu.RUnlock()
	if held && *old != key {
		if err := api.L2gwLineDel(ctx, old.SwIfIndex, old.Outer, old.Inner, old.Transparent); err != nil {
			return err
		}
	}
	if err := api.L2gwLineAdd(ctx, a); err != nil {
		return err
	}
	d.circuits.mu.Lock()
	d.circuits.l2gwLines[id] = &key
	d.circuits.mu.Unlock()
	return nil
}

func (d *Driver) deleteL2gwLine(id string) error {
	d.circuits.mu.RLock()
	l, ok := d.circuits.l2gwLines[id]
	d.circuits.mu.RUnlock()
	if !ok {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.L2gwLineDel(ctx, l.SwIfIndex, l.Outer, l.Inner, l.Transparent); err != nil {
		return fmt.Errorf("l2gw_circuit %s: %w", id, err)
	}
	d.circuits.mu.Lock()
	delete(d.circuits.l2gwLines, id)
	d.circuits.mu.Unlock()
	return nil
}

// l2gwGroupState gives bng_l2gw a group's state as bng_srg was given
// it: the line gate reads its own copy, and an activation announces the
// group's lines (design/l2gw.md, decision 2). Nothing to do without the
// plugin.
func (d *Driver) l2gwGroupState(ctx context.Context, api apiClient, name string, active bool) error {
	if d.caps.L2gw == nil {
		return nil
	}
	return api.L2gwGroupSet(ctx, name, active)
}

// l2gwLineCounters is one line's counters from bng_l2gw's dump: up is
// what crossed from the access side (rx from the subscriber), down what
// crossed to it.
func (d *Driver) l2gwLineCounters(id string) (*upv1.SessionCounters, bool) {
	d.circuits.mu.RLock()
	l, ok := d.circuits.l2gwLines[id]
	d.circuits.mu.RUnlock()
	if !ok {
		return nil, false
	}
	snap, err := d.l2gwStatsMap()
	if err != nil {
		d.log.Warn("l2gw counters unavailable", "err", err)
		return nil, false
	}
	c, ok := snap[l2gwKey{l.SwIfIndex, l.Outer, l.Inner, l.Transparent}]
	if !ok {
		return nil, false
	}
	return &upv1.SessionCounters{L2RxPackets: c.UpPackets, L2RxBytes: c.UpBytes,
		L2TxPackets: c.DownPackets, L2TxBytes: c.DownBytes}, true
}

type l2gwKey struct {
	SwIfIndex    uint32
	Outer, Inner uint16
	Transparent  bool
}

type l2gwStatsSnapshot struct {
	at       time.Time
	counters map[l2gwKey]l2gwCounters
}

// l2gwStatsMap is bng_l2gw's counters for every line, dumped at most
// once per statsCache (stats.go), so a report over many lines costs one
// dump a second.
func (d *Driver) l2gwStatsMap() (map[l2gwKey]l2gwCounters, error) {
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	if d.l2gwStats != nil && time.Since(d.l2gwStats.at) < statsCache {
		return d.l2gwStats.counters, nil
	}
	api, err := d.api()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	all, err := api.L2gwLineCounters(ctx)
	if err != nil {
		return nil, err
	}
	snap := &l2gwStatsSnapshot{at: time.Now(), counters: make(map[l2gwKey]l2gwCounters, len(all))}
	for _, c := range all {
		snap.counters[l2gwKey{c.SwIfIndex, c.Outer, c.Inner, c.Transparent}] = c
	}
	d.l2gwStats = snap
	return snap.counters, nil
}
