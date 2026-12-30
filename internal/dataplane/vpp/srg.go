// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// srgState is one programmed resilience group (TR-459 4.4, ADR 0028):
// what bng_srg holds for it and what this UP reports about it.
type srgState struct {
	id       string
	vmac     net.HardwareAddr
	ports    []string // logical ports, parent names
	members  []uint32 // circuits on those ports, the plugin's view
	gateways []string
	// locals is the addresses the group owns here (ADR 0069 point 2),
	// sorted, held whatever the group's state: no transition touches
	// them.
	locals []srgLocal
	// requested is what the CP asked (4.4.10); active is what this
	// member holds in the dataplane, the two differing where the port's
	// link decides (4.4.7, decide). UNSPECIFIED on an adopted group
	// until the mirror re-applies it, and a link event leaves such a
	// group alone.
	requested upv1.Srg_RequestedState
	active    bool
	// condition and detail are what SrgStatus carries (R-33, R-119).
	condition upv1.SrgStatus_Condition
	detail    string
}

// decide is the one place the group's operational state comes from
// (TR-459 4.4.7, 4.4.10, 6.7.6 Table 49 rules; ADR 0038 point 9):
// under TRACK_LOGICAL_PORT the member is active while its tracked
// port's link is up and backup otherwise, reported as Up-active or
// Up-backup (6.9.18 values 3 and 4, a successful operation either
// way); a member requested ACTIVE whose tagged port lost its link
// cannot serve the group and holds it backup on its own, reported as
// Down (6.9.18 value 1) with the port named, until the link returns
// or the CP asks otherwise; a member requested BACKUP is backup. A
// port without a link source never counts as down.
func (d *Driver) decide(requested upv1.Srg_RequestedState, ports []string) (active bool, condition upv1.SrgStatus_Condition, detail string) {
	down := d.portsDown(ports)
	switch requested {
	case upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT:
		return len(down) == 0, upv1.SrgStatus_CONDITION_UP, ""
	case upv1.Srg_REQUESTED_STATE_ACTIVE:
		if len(down) > 0 {
			return false, upv1.SrgStatus_CONDITION_DOWN,
				fmt.Sprintf("logical port %s link down, held backup until it returns (TR-459 4.4.7)", strings.Join(down, ","))
		}
		return true, upv1.SrgStatus_CONDITION_UP, ""
	default:
		return false, upv1.SrgStatus_CONDITION_UP, ""
	}
}

// applySrg realizes the group on this member. Requested ACTIVE,
// BACKUP and TRACK_LOGICAL_PORT resolve to bng_srg's state through
// decide; the PARTIAL backup strategy is refused with the reason,
// because this UP does not implement it and claiming otherwise would
// hide it from the CP (capability gating is the first line, this the
// last). A change of virtual MAC or logical ports is a delete then
// create in the plugin (6.7.6.1: only state and flags modify in place);
// circuits coming or going on the group's ports are the one upsert
// (ADR 0047); a state change alone is a flag flip with nothing
// reinstalled.
func (d *Driver) applySrg(id string, srg *upv1.Srg) error {
	if srg == nil {
		return fmt.Errorf("srg %s: empty entity", id)
	}
	vmac, err := net.ParseMAC(srg.GetVirtualMac())
	if err != nil || len(vmac) != 6 {
		return fmt.Errorf("srg %s: virtual mac %q: a resilient group needs one (TR-459 4.4.6)", id, srg.GetVirtualMac())
	}
	switch srg.GetRequestedState() {
	case upv1.Srg_REQUESTED_STATE_ACTIVE, upv1.Srg_REQUESTED_STATE_BACKUP, upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT:
	default:
		return fmt.Errorf("srg %s: no requested state", id)
	}
	if srg.GetBackupStrategy() == upv1.Srg_BACKUP_STRATEGY_PARTIAL {
		return fmt.Errorf("srg %s: partial state is not supported by this UP (4.4.10.1)", id)
	}
	locals, err := d.srgLocals(id, srg.GetLocalAddresses())
	if err != nil {
		return err
	}
	// A group with no logical port is one that holds only LNS tunnel
	// groups (ADR 0069 point 8): it spans no circuit here, bng_srg holds
	// it with none (bng_srg_add_del, sw_if_count 0), and it moves by the
	// CP's request alone, so there is no port for it to track.
	if len(srg.GetLogicalPorts()) == 0 && srg.GetRequestedState() == upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT {
		return fmt.Errorf("srg %s: track logical port on a group with no logical port (ADR 0069 point 8)", id)
	}
	for _, p := range srg.GetLogicalPorts() {
		if _, ok := d.circuits.PortIndex(p); !ok {
			return fmt.Errorf("srg %s: unknown logical port %q", id, p)
		}
	}
	// Tracking a port whose link this UP cannot see would be a state
	// nobody decides (rule 8a): refused until the port has a source.
	if srg.GetRequestedState() == upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT && !d.linkKnown(srg.GetLogicalPorts()) {
		return fmt.Errorf("srg %s: track logical port needs a port with a link source on this UP (a host port); %v has none", id, srg.GetLogicalPorts())
	}
	active, condition, detail := d.decide(srg.GetRequestedState(), srg.GetLogicalPorts())
	// Both families in one sorted list: the plugin takes either address
	// kind on the same call and its NA responder answers for the IPv6
	// ones (ADR 0041 point 5); the group's link-local is derived, never
	// listed.
	gateways := append([]string(nil), srg.GetGatewayIpv4Addresses()...)
	gateways = append(gateways, srg.GetGatewayIpv6Addresses()...)
	slices.Sort(gateways)
	if len(srg.GetGatewayIpv6Addresses()) > 0 && (d.PuntCapabilities().Srg == nil || !d.PuntCapabilities().Srg.NaResponder) {
		return fmt.Errorf("srg %s: ipv6 gateways need bng_srg's NA responder, which this dataplane lacks", id)
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	want := &srgState{
		id: id, vmac: vmac, ports: append([]string(nil), srg.GetLogicalPorts()...),
		members: d.circuits.circuitsOnPorts(srg.GetLogicalPorts()), gateways: gateways, locals: locals,
		requested: srg.GetRequestedState(), active: active, condition: condition, detail: detail,
	}

	// One writer of group state at a time: the agent's apply and a
	// port's link event both transition groups.
	changed := false
	d.groupMu.Lock()
	defer d.afterGroups(&changed)

	d.srgMu.Lock()
	existing := d.srgs[id]
	d.srgMu.Unlock()

	// A port in two groups (TR-459 4.4.8, ADR 0065 point 2) needs
	// bng_srg to hold a circuit in several (api 1.5, multi_group);
	// without it the second group is refused by name rather than
	// programmed into a plugin that would refuse its circuits.
	if caps := d.PuntCapabilities().Srg; caps == nil || !caps.MultiGroup {
		for _, p := range want.ports {
			if other := d.otherGroupOnPort(id, p); other != nil {
				return fmt.Errorf("srg %s: port %s is in group %s and bng_srg cannot hold a circuit in two groups (no multi_group capability)", id, p, other.id)
			}
		}
	}

	if existing != nil {
		// TR-459 6.7.6.1: the virtual MAC and the logical ports are not
		// modifiable, so a change of either is the delete and re-create
		// the clause prescribes (Brandon, 2026-10-31, ADR 0047). An
		// adopted group knows only the ports its members sit on, so its
		// port list is taken from the first apply rather than compared.
		recreate := existing.vmac.String() != want.vmac.String() ||
			(existing.requested != upv1.Srg_REQUESTED_STATE_UNSPECIFIED && !sameSet(existing.ports, want.ports))
		if !recreate {
			// Circuits that came or went on the group's ports are no
			// SGRP field: they change in place, one call.
			if !slices.Equal(existing.members, want.members) {
				if err := d.replaceMembers(ctx, api, existing, want.members); err != nil {
					return err
				}
			}
			reported, err := d.reconcileSrgInPlace(ctx, api, existing, want)
			changed = reported
			return err
		}
		if err := d.teardownSrg(ctx, api, existing); err != nil {
			return err
		}
	}

	if err := api.SrgAddDel(ctx, id, vmac, want.members, true); err != nil {
		return fmt.Errorf("srg %s: %w", id, err)
	}
	for _, gw := range gateways {
		if err := api.SrgGatewayAddDel(ctx, id, gw, true); err != nil {
			_ = api.SrgAddDel(ctx, id, vmac, want.members, false)
			return fmt.Errorf("srg %s: %w", id, err)
		}
	}
	// The addresses before the state: a member is never active for a
	// group whose address it does not hold. The group's delete takes
	// them with it in the plugin, which is what the rollback relies on.
	for _, la := range locals {
		if err := api.SrgLocalAddressAddDel(ctx, id, la, true); err != nil {
			_ = api.SrgAddDel(ctx, id, vmac, want.members, false)
			return fmt.Errorf("srg %s: %w", id, err)
		}
	}
	if active {
		if err := api.SrgSetState(ctx, id, true); err != nil {
			_ = api.SrgAddDel(ctx, id, vmac, want.members, false)
			return srgError(want, err)
		}
		d.announceSrg(ctx, api, want)
	}
	// The echo rule's gate follows the group's state (ADR 0032 point
	// 8): a backup member generates and answers nothing for the group's
	// sessions.
	if err := d.gateGroup(ctx, api, id, !active); err != nil {
		_ = api.SrgAddDel(ctx, id, vmac, want.members, false)
		return fmt.Errorf("srg %s: %w", id, err)
	}
	// bng_l2gw's line gate reads its own copy of the state (design/
	// l2gw.md "The UP"), backup included, so a line added after the
	// group finds it whatever it is.
	if err := d.l2gwGroupState(ctx, api, id, active); err != nil {
		_ = api.SrgAddDel(ctx, id, vmac, want.members, false)
		return fmt.Errorf("srg %s: %w", id, err)
	}
	d.putSrg(want)
	changed = true
	return nil
}

// srgLocals resolves a group's local addresses (contract v0.15, ADR
// 0069 point 2) to what bng_srg takes: the canonical address and this
// node's table for its network instance, sorted. A group that owns an
// address needs a member that holds it (point 9): without bng_srg's
// local_address capability the group is refused whole by name, never
// applied without the address its tunnels would source from. An
// instance this UP has no table for is refused the same way; the
// agent's retry places the group once the Vrf is here.
func (d *Driver) srgLocals(id string, addrs []*upv1.SrgLocalAddress) ([]srgLocal, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	if caps := d.PuntCapabilities().Srg; caps == nil || !caps.LocalAddress {
		return nil, fmt.Errorf("srg %s: local addresses are not held by this UP (%d given, the first %s)", id, len(addrs), addrs[0].GetAddress())
	}
	out := make([]srgLocal, 0, len(addrs))
	for _, la := range addrs {
		addr, err := netip.ParseAddr(la.GetAddress())
		if err != nil {
			return nil, fmt.Errorf("srg %s: local address %q: %w", id, la.GetAddress(), err)
		}
		table := uint32(0)
		if vrf := la.GetNetworkInstance(); vrf != "" {
			t, ok := d.circuits.vrfTable(vrf)
			if !ok {
				return nil, fmt.Errorf("srg %s: local address %s: network instance %q is not on this UP", id, addr, vrf)
			}
			table = t
		}
		out = append(out, srgLocal{table: table, address: addr.String()})
	}
	sortLocals(out)
	return out, nil
}

func sortLocals(l []srgLocal) {
	slices.SortFunc(l, func(a, b srgLocal) int {
		if c := cmp.Compare(a.table, b.table); c != 0 {
			return c
		}
		return strings.Compare(a.address, b.address)
	})
}

// otherGroupOnPort is a group other than id whose logical ports include
// the port, nil when none.
func (d *Driver) otherGroupOnPort(id, port string) *srgState {
	for _, s := range d.groupsOnPort(port) {
		if s.id != id {
			return s
		}
	}
	return nil
}

// announceSrg is the announce a member sends on becoming active
// (TR-459 4.5.47.2, ADR 0028 decision 5 as ADR 0037 amends it): an
// rfc5227 ARP Announcement of each gateway from the virtual MAC, once
// per encapsulation the group's sessions use, so the access network's
// forwarding tables move the MAC to this port. One call; the plugin
// paces the list at one frame per second (ADR 0037 point 4), so the
// call returns before the last entry is on the wire. Best effort: the
// state is already active, and SrgAnnounce stays available for an
// operator re-announce.
func (d *Driver) announceSrg(ctx context.Context, api apiClient, s *srgState) {
	entries := d.circuits.announceEntries(s.id, s.gateways, s.vmac)
	if len(entries) == 0 {
		return
	}
	if err := api.SrgAnnounce(ctx, s.id, entries); err != nil {
		d.log.Error("srg announce", "srg", s.id, "err", err)
		return
	}
	d.log.Info("srg announced", "srg", s.id, "entries", len(entries))
}

// reconcileSrgInPlace applies what 6.7.6.1 allows in place: the
// state and the gateway set. Reports whether the group's reported
// state moved, for the caller to tell the agent once groupMu is
// released.
func (d *Driver) reconcileSrgInPlace(ctx context.Context, api apiClient, cur, want *srgState) (bool, error) {
	for _, gw := range cur.gateways {
		if !slices.Contains(want.gateways, gw) {
			if err := api.SrgGatewayAddDel(ctx, cur.id, gw, false); err != nil {
				return false, fmt.Errorf("srg %s: %w", cur.id, err)
			}
		}
	}
	for _, gw := range want.gateways {
		if !slices.Contains(cur.gateways, gw) {
			if err := api.SrgGatewayAddDel(ctx, cur.id, gw, true); err != nil {
				return false, fmt.Errorf("srg %s: %w", cur.id, err)
			}
		}
	}
	// A local address is no SGRP field of 6.7.6.1 either: the set
	// changes in place, the new ones first so a group that moves its
	// address holds one at every instant, one call per address that
	// came or went and none for an unchanged re-assert (rule 12).
	for _, la := range want.locals {
		if !slices.Contains(cur.locals, la) {
			if err := api.SrgLocalAddressAddDel(ctx, cur.id, la, true); err != nil {
				return false, fmt.Errorf("srg %s: %w", cur.id, err)
			}
		}
	}
	for _, la := range cur.locals {
		if !slices.Contains(want.locals, la) {
			if err := api.SrgLocalAddressAddDel(ctx, cur.id, la, false); err != nil {
				return false, fmt.Errorf("srg %s: %w", cur.id, err)
			}
		}
	}
	if cur.active != want.active {
		if err := d.setActive(ctx, api, want); err != nil {
			return false, err
		}
	}
	reported := cur.active != want.active || cur.condition != want.condition || cur.detail != want.detail
	d.putSrg(want)
	return reported, nil
}

// setActive moves a group's dataplane state to s.active: the plugin's
// flag (the virtual MAC and the responder), the announce on an
// activation (ADR 0037), and the echo rule's gate on the group (ADR
// 0032 point 8, ADR 0035: the PPPoE announce fires when the gate
// opens). The same three steps whoever decided the state, the CP or
// the port's link.
func (d *Driver) setActive(ctx context.Context, api apiClient, s *srgState) error {
	if err := api.SrgSetState(ctx, s.id, s.active); err != nil {
		return srgError(s, err)
	}
	if s.active {
		d.announceSrg(ctx, api, s)
	}
	if err := d.gateGroup(ctx, api, s.id, !s.active); err != nil {
		return fmt.Errorf("srg %s: %w", s.id, err)
	}
	// The group's L2GW lines follow, and an activation announces them
	// out their port handoffs (design/l2gw.md, decision 2).
	if err := d.l2gwGroupState(ctx, api, s.id, s.active); err != nil {
		return fmt.Errorf("srg %s: %w", s.id, err)
	}
	return nil
}

// followPort brings every group on a port to the state its link now
// dictates (TR-459 4.4.7 for an active member whose tagged port
// failed, 4.5.47.4 steps 1 to 4 and the Table 49 rules under tracking;
// ADR 0038 point 9), with no CP round trip: the flag, the announce and
// the gate flip here, the routing stack re-advertises on the agent's
// group callback, and the CP learns the state from the report that
// callback asks for. A transition the dataplane refused leaves the
// group where it was and is reported as an error until the mirror's
// next apply converges it.
func (d *Driver) followPort(port string) {
	reported := false
	d.groupMu.Lock()
	defer d.afterGroups(&reported)
	d.srgMu.RLock()
	var affected []*srgState
	for _, s := range d.srgs {
		if s.requested != upv1.Srg_REQUESTED_STATE_UNSPECIFIED && slices.Contains(s.ports, port) {
			affected = append(affected, s)
		}
	}
	d.srgMu.RUnlock()
	if len(affected) == 0 {
		return
	}
	api, err := d.api()
	if err != nil {
		d.log.Error("srg cannot follow its logical port", "port", port, "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	for _, s := range affected {
		next := *s
		next.active, next.condition, next.detail = d.decide(s.requested, s.ports)
		if next.active == s.active && next.condition == s.condition && next.detail == s.detail {
			continue
		}
		if next.active != s.active {
			if err := d.setActive(ctx, api, &next); err != nil {
				d.log.Error("srg cannot follow its logical port", "srg", s.id, "port", port, "err", err)
				next.active = s.active
				next.condition, next.detail = upv1.SrgStatus_CONDITION_ERROR, err.Error()
			} else {
				d.log.Info("srg follows its logical port", "srg", s.id, "port", port,
					"active", next.active, "requested", s.requested.String())
			}
		}
		d.putSrg(&next)
		reported = true
	}
}

func (d *Driver) teardownSrg(ctx context.Context, api apiClient, s *srgState) error {
	if err := api.SrgAddDel(ctx, s.id, s.vmac, s.members, false); err != nil {
		return fmt.Errorf("srg %s: %w", s.id, err)
	}
	// A group that is gone holds nothing back: its name is cleared in
	// the plugin so a group of that name created later starts active.
	if err := d.gateGroup(ctx, api, s.id, false); err != nil {
		return fmt.Errorf("srg %s: %w", s.id, err)
	}
	d.srgMu.Lock()
	delete(d.srgs, s.id)
	d.srgMu.Unlock()
	return nil
}

func (d *Driver) deleteSrg(id string) error {
	d.srgMu.RLock()
	s := d.srgs[id]
	d.srgMu.RUnlock()
	if s == nil {
		return nil // idempotent, same as circuits
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	changed := false
	d.groupMu.Lock()
	defer d.afterGroups(&changed)
	if err := d.teardownSrg(ctx, api, s); err != nil {
		return err
	}
	changed = true
	return nil
}

// AnnounceSrg implements agent.Dataplane: the operator's re-announce
// (ADR 0044 point 8) is the activation's announce again, under the
// group writers' lock so it never crosses a transition; a group this
// member does not hold or holds backup is refused by name (the plugin
// refuses a backup group too, ADR 0037 point 4).
func (d *Driver) AnnounceSrg(ctx context.Context, srgID string) error {
	api, err := d.api()
	if err != nil {
		return err
	}
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	d.srgMu.RLock()
	s := d.srgs[srgID]
	d.srgMu.RUnlock()
	if s == nil {
		return fmt.Errorf("srg %s: not held by this dataplane", srgID)
	}
	if !s.active {
		return fmt.Errorf("srg %s: held backup, nothing to announce", srgID)
	}
	// The PPPoE sessions of the group, each with its Echo-Request (ADR
	// 0035, ADR 0083): a PPPoE session has no gateway address to
	// announce, so bng_srg's list below holds nothing for it. A plugin
	// from before 2.1 has no such call and its sessions are announced
	// by their next echo, as before.
	pppoe := false
	if p := d.PuntCapabilities().Pppoe; p != nil && p.APIVersion >= pppoeGroupAnnounceVersion {
		if err := api.PppoeGroupAnnounce(ctx, s.id); err != nil {
			return fmt.Errorf("srg %s: %w", srgID, err)
		}
		pppoe = true
	}
	entries := d.circuits.announceEntries(s.id, s.gateways, s.vmac)
	if len(entries) == 0 {
		if pppoe {
			d.log.Info("srg announced", "srg", s.id, "entries", 0, "pppoe", true)
			return nil
		}
		return fmt.Errorf("srg %s: no session to announce for", srgID)
	}
	if err := api.SrgAnnounce(ctx, s.id, entries); err != nil {
		return fmt.Errorf("srg %s: %w", srgID, err)
	}
	// The caller logs who asked: the operator's action, the CP's last
	// step of a switchover (ADR 0083) or the agent's restore (RSV-14).
	d.log.Info("srg announced", "srg", s.id, "entries", len(entries), "pppoe", pppoe)
	return nil
}

// pppoeGroupAnnounceVersion is the bng_pppoe API that added
// bng_pppoe_group_announce: 2.1.
const pppoeGroupAnnounceVersion = 2<<16 | 1

func (d *Driver) putSrg(s *srgState) {
	d.srgMu.Lock()
	if d.srgs == nil {
		d.srgs = map[string]*srgState{}
	}
	d.srgs[s.id] = s
	d.srgMu.Unlock()
}

// afterGroups ends a group writer's section: groupMu is released, then
// the agent is told if the section changed a group. The agent answers
// by committing its routing stack (seconds of vtysh) and reading the
// driver back, so the callback never runs under groupMu: a link
// event's local switchover (followPort) would queue behind another
// writer's FRR commit (design/cp-performance-and-logging.md rule 2;
// the FRR driver's Commit deadlock of vbng #281 was this shape).
func (d *Driver) afterGroups(changed *bool) {
	d.groupMu.Unlock()
	if *changed && d.cfg.OnSrgChange != nil {
		d.cfg.OnSrgChange()
	}
}

// refreshSrgMembers brings a group's member set in the plugin to the
// circuits now on its logical ports, when a circuit came or went on
// one: a circuit that joins a port in a group must carry the group's
// MAC and responder from the moment it exists. Called by the circuit
// paths after they commit.
func (d *Driver) refreshSrgMembers(ctx context.Context, api apiClient, ports ...string) error {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	d.srgMu.RLock()
	var affected []*srgState
	for _, s := range d.srgs {
		if slices.ContainsFunc(ports, func(p string) bool { return slices.Contains(s.ports, p) }) {
			affected = append(affected, s)
		}
	}
	d.srgMu.RUnlock()
	for _, s := range affected {
		members := d.circuits.circuitsOnPorts(s.ports)
		if slices.Equal(members, s.members) {
			continue
		}
		if err := d.replaceMembers(ctx, api, s, members); err != nil {
			return err
		}
		next := *s
		next.members = members
		d.putSrg(&next)
	}
	return nil
}

// forgetSrgMember drops a deleted sub-interface from what the driver
// holds as the plugin's member sets, because the plugin dropped it
// when VPP deleted the interface (bng_srg_sw_interface_add_del). VPP
// gives the next sub-interface the freed index, so a circuit retuned
// on a grouped port comes back with the index it had: a member set
// still holding it compares equal in refreshSrgMembers, nothing is
// sent, and the new circuit is in no group, with no virtual MAC and
// no answer to ARP (osvbng #1060). Called where a circuit's own
// sub-interface is deleted, never for a circuit on the bare port,
// whose interface stays and stays in the plugin's set.
func (d *Driver) forgetSrgMember(swIfIndex uint32) {
	d.groupMu.Lock()
	defer d.groupMu.Unlock()
	d.srgMu.RLock()
	var holders []*srgState
	for _, s := range d.srgs {
		if slices.Contains(s.members, swIfIndex) {
			holders = append(holders, s)
		}
	}
	d.srgMu.RUnlock()
	for _, s := range holders {
		next := *s
		next.members = slices.DeleteFunc(slices.Clone(s.members), func(m uint32) bool { return m == swIfIndex })
		d.putSrg(&next)
	}
}

// replaceMembers is a membership change as bng_srg 1.3 takes it, the
// one add over the existing group (ADR 0047): the circuits that stay
// keep the virtual MAC, the responder and the group's pending
// announce, so an active group loses nothing where it stays, and the
// gateways and state the plugin holds are not re-sent. The delete and
// re-create it replaced dropped the MAC from every port of an active
// group for a round trip and cancelled its announce. A plugin without
// replace has the change refused by name.
func (d *Driver) replaceMembers(ctx context.Context, api apiClient, s *srgState, members []uint32) error {
	if srg := d.PuntCapabilities().Srg; srg == nil || !srg.Replace {
		return fmt.Errorf("srg %s: bng_srg cannot change a group's circuits in place (no replace capability)", s.id)
	}
	if err := api.SrgAddDel(ctx, s.id, s.vmac, members, true); err != nil {
		return srgError(s, err)
	}
	return nil
}

// srgError names the group, and the ports when one of them refused
// the virtual MAC (DPP-20): the refusal is the group's EntityStatus,
// and the port is what the operator acts on.
func srgError(s *srgState, err error) error {
	if errors.Is(err, errVmacRefused) {
		return fmt.Errorf("srg %s on ports %s: %w", s.id, strings.Join(s.ports, ","), err)
	}
	return fmt.Errorf("srg %s: %w", s.id, err)
}

// sameSet reports whether two port lists name the same ports.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, p := range a {
		if !slices.Contains(b, p) {
			return false
		}
	}
	return true
}

// groupsOnPort is every group this member holds whose logical ports
// include the port, in id order: the candidates a session on the port
// may belong to (TR-459 4.4.8: the sessions of one logical port may be
// in different groups).
func (d *Driver) groupsOnPort(port string) []*srgState {
	d.srgMu.RLock()
	defer d.srgMu.RUnlock()
	var out []*srgState
	for _, s := range d.srgs {
		if slices.Contains(s.ports, port) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b *srgState) int { return strings.Compare(a.id, b.id) })
	return out
}

// sessionGroup is the group a session on the port belongs to (ADR 0065
// point 4; TR-459 4.4.3: a session is tagged with its SGRP at
// establishment). The named group must be held here and span the port
// (6.7.6: a session on a logical port the SGRP does not associate is
// rejected); an empty name is the port's one group, nil on an ungrouped
// port (the session speaks from the port MAC and is never gated), and
// refused on a port in several groups, where the CP must say which.
// The identity is the group's whatever its state here: the virtual MAC
// is the same on every member, so a switchover changes nothing in the
// session (4.4.6).
func (d *Driver) sessionGroup(port, srgID string) (*srgState, error) {
	groups := d.groupsOnPort(port)
	if srgID == "" {
		switch len(groups) {
		case 0:
			return nil, nil
		case 1:
			return groups[0], nil
		}
		names := make([]string, len(groups))
		for i, s := range groups {
			names[i] = s.id
		}
		return nil, fmt.Errorf("port %q is in groups %s and the session names none (ADR 0065 point 4)", port, strings.Join(names, ","))
	}
	for _, s := range groups {
		if s.id == srgID {
			return s, nil
		}
	}
	d.srgMu.RLock()
	_, held := d.srgs[srgID]
	d.srgMu.RUnlock()
	if !held {
		return nil, fmt.Errorf("srg %q is not held by this dataplane", srgID)
	}
	return nil, fmt.Errorf("srg %q does not span port %q (TR-459 6.7.6)", srgID, port)
}

// allGroupsBackupOnPort is the punt path's gate (R-108; ADR 0065 point
// 3): a port punts unless every group of the port is backup on this
// member, because a subscriber's first frame on a port with two groups
// of opposite states here may belong to the active one, and the CP's
// Place stage, not this edge, knows which. A port in no group is not
// gated.
func (d *Driver) allGroupsBackupOnPort(port string) bool {
	groups := d.groupsOnPort(port)
	if len(groups) == 0 {
		return false
	}
	for _, s := range groups {
		if s.active {
			return false
		}
	}
	return true
}

// injectSourceMAC is the MAC an injected frame carries (TR-459 4.4.6:
// the MAC the subscriber talks to must not change across a switchover;
// CpFrame.srg_id). A frame that names its group is sourced from that
// group's virtual MAC and refused when the group is backup here, since
// the reply leaves from the group's active member only (ADR 0065 point
// 3). One that names none takes the port's one active group, the
// port's own MAC when none is active (an ungrouped port, or a CP at an
// older contract on a backup member), and is refused when several are
// active here, where only the CP knows which group the reply is for.
func (d *Driver) injectSourceMAC(port, srgID string) (net.HardwareAddr, error) {
	if srgID != "" {
		s, err := d.sessionGroup(port, srgID)
		if err != nil {
			return nil, err
		}
		if !s.active {
			return nil, fmt.Errorf("srg %q is backup on this member, the reply leaves from its active (ADR 0065 point 3)", srgID)
		}
		return s.vmac, nil
	}
	var active []*srgState
	for _, s := range d.groupsOnPort(port) {
		if s.active {
			active = append(active, s)
		}
	}
	switch len(active) {
	case 0:
		mac, ok := d.circuits.PortMAC(port)
		if !ok {
			return nil, fmt.Errorf("no local MAC for port %q", port)
		}
		return mac, nil
	case 1:
		return active[0].vmac, nil
	}
	return nil, fmt.Errorf("port %q has %d groups active on this member and the frame names none (ADR 0065 point 3)", port, len(active))
}

// SrgStatuses is this member's operational view of every group it
// holds (R-33, R-119), carried in StatusReport.
//
// Between a VPP's death and the next attachment the groups here are
// the last life's memory. They are reported NOT_READY with the reason
// (TR-459 6.9.18 value 2: the CP waits), whatever their link said: a
// dataplane that is restarting is a member starting again (ADR 0067
// amendment point 1). Without it the report built in that window
// carried the group ACTIVE and UP, the agent saw the core's routes
// leave with the dead VPP's taps and reported a lost core, and the CP
// moved the group on promote-on-isolation for a restart of a few
// seconds (found by tests/20's VPP kill on the active member). The
// liveness watch notices a death within its interval only, so the API
// socket is asked here as well.
func (d *Driver) SrgStatuses() []*upv1.SrgStatus {
	detached := d.detachedNow(apiAlive)
	d.srgMu.RLock()
	defer d.srgMu.RUnlock()
	out := make([]*upv1.SrgStatus, 0, len(d.srgs))
	for _, s := range d.srgs {
		st := upv1.SrgStatus_OPERATIONAL_STATE_BACKUP
		if s.active {
			st = upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE
		}
		condition, detail := s.condition, s.detail
		if detached {
			condition, detail = upv1.SrgStatus_CONDITION_NOT_READY, "the dataplane is not attached"
		}
		out = append(out, &upv1.SrgStatus{SrgId: s.id, OperationalState: st, Condition: condition, Detail: detail})
	}
	slices.SortFunc(out, func(a, b *upv1.SrgStatus) int { return strings.Compare(a.SrgId, b.SrgId) })
	return out
}

// detachedNow reports whether the groups in memory belong to a VPP
// that is gone: the attachment has ended and the next has not adopted
// yet, or the attachment still stands and its API socket no longer
// answers (a VPP that died inside the liveness interval). A driver
// that never attached, and one with no API socket, is not detached.
func (d *Driver) detachedNow(alive func(string) bool) bool {
	d.mu.Lock()
	detached, attached := d.detached, d.att != nil
	d.mu.Unlock()
	if detached {
		return true
	}
	return attached && d.cfg.APISocket != "" && !alive(d.cfg.APISocket)
}
