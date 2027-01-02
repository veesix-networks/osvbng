// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Entity reconciliation: SCi desired state becomes VPP programming.
// First slice is the AttachmentCircuit with a VLAN transport, which is
// the R-13 loop closing: punt selection arrives as desired state and
// ends as bng_punt enable calls, never as out-of-band CLI. Everything
// unhandled still fails loudly so the CP sees APPLY_RESULT_ERROR
// instead of state it believes programmed.
package vpp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// Per-call ceiling on programming calls. Reconcile runs on the agent's
// apply path; a wedged VPP must surface as an entity error the CP can
// see, not as a silently stuck sync.
const applyTimeout = 5 * time.Second

// puntFromContract maps the contract's PuntProtocol to bng_punt's dense
// plugin numbering. The third punt numbering in play is the CPRi
// Protocol enum (frame.go); each mapping lives in exactly one place.
// ARP and IPv6 ND exist in neither, by design (up-contract audit 7).
var puntFromContract = map[upv1.PuntProtocol]uint8{
	upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4:          protoDHCPv4,
	upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6:          protoDHCPv6,
	upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_DISCOVERY: protoPPPoEDiscovery,
	upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION:   protoPPPoESession,
	upv1.PuntProtocol_PUNT_PROTOCOL_ANY_TRIGGER:     protoL2GWTrigger,
	upv1.PuntProtocol_PUNT_PROTOCOL_ND_RS:           protoNDRS,
}

// errAdopting refuses an apply or delete while the attachment's
// adoption is rebuilding the registry (Driver.adopting).
var errAdopting = errors.New("vpp driver: adoption in progress, the entity is retried after it")

// sessionVerdict marks what a session plugin answered to an add (ADR
// 0147), read from bng_ipoe's and bng_pppoe's add handlers:
//
//   - INVALID_VALUE, INVALID_VLAN, FEATURE_DISABLED: the plugin will
//     not take the session as it stands (a field it refuses, a line
//     without both tags on a circuit that matches any inner tag, a
//     policer or a scheduler with no QoS plugin loaded). Rejected.
//   - LIMIT_EXCEEDED, ENTRY_ALREADY_EXISTS: the session limit or the
//     group table is full, or a framed route or an identity is another
//     session's. No room.
//
// Every other answer names something not there yet (the circuit's
// interface, a table) and is left as it is, as is an error that is not
// the plugin's answer at all.
func sessionVerdict(err error) error {
	var rv api.VPPApiError
	if !errors.As(err, &rv) {
		return err
	}
	switch rv {
	case api.INVALID_VALUE, api.INVALID_VLAN, api.FEATURE_DISABLED:
		return contract.Rejected(err)
	case api.LIMIT_EXCEEDED, api.ENTRY_ALREADY_EXISTS:
		return contract.NoRoom(err)
	}
	return err
}

func (d *Driver) isAdopting() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.adopting
}

func (d *Driver) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if d.isAdopting() {
		return errAdopting
	}
	switch typeName {
	case "dataplane_port":
		return d.applyPort(id, e.GetDataplanePort())
	case "vrf":
		return d.applyVrf(id, e.GetVrf())
	case "core_interface":
		return d.applyCoreInterface(id, e.GetCoreInterface())
	case "attachment_circuit":
		return d.applyAttachmentCircuit(id, e.GetAttachmentCircuit())
	case "ipoe_session":
		return d.applyIpoeSession(id, e.GetIpoeSession())
	case "pppoe_session":
		return d.applyPppoeSession(id, e.GetPppoeSession())
	case "l2tp_tunnel":
		return d.heldAfter(id, d.applyL2tpTunnel(id, e.GetL2TpTunnel()))
	case "l2tp_session":
		return d.heldAfter(id, d.applyL2tpSession(id, e.GetL2TpSession()))
	case "srg":
		return d.applySrg(id, e.GetSrg())
	case "vxlan_terminator":
		return d.applyVxlanTerminator(id, e.GetVxlanTerminator())
	case "l2gw_circuit":
		return d.applyL2gwLine(id, e.GetL2GwCircuit())
	case "scheduler_profile":
		return d.applySchedulerProfile(id, e.GetSchedulerProfile())
	case "port_scheduler":
		return d.applyPortScheduler(id, e.GetPortScheduler())
	case "nat_pool":
		return d.applyNatPool(id, e.GetNatPool())
	case "nat_mapping":
		return d.applyNatMapping(id, e.GetNatMapping())
	case "nat_bypass":
		return d.applyNatBypass(id, e.GetNatBypass())
	case "dataplane_launch":
		return d.applyLaunch(e.GetDataplaneLaunch())
	case "punt_policer":
		return d.applyPuntPolicer(id, e.GetPuntPolicer())
	default:
		return fmt.Errorf("%w (%s %s)", ErrNotImplemented, typeName, id)
	}
}

func (d *Driver) DeleteEntity(typeName, id string) error {
	if d.isAdopting() {
		return errAdopting
	}
	switch typeName {
	case "dataplane_port":
		return d.deletePort(id)
	case "vrf":
		return d.deleteVrf(id)
	case "core_interface":
		return d.deleteCoreInterface(id)
	case "attachment_circuit":
		return d.deleteAttachmentCircuit(id)
	case "ipoe_session":
		return d.deleteIpoeSession(id)
	case "pppoe_session":
		return d.deletePppoeSession(id)
	case "l2tp_tunnel":
		return d.deleteL2tpTunnel(id)
	case "l2tp_session":
		return d.deleteL2tpSession(id)
	case "srg":
		return d.deleteSrg(id)
	case "vxlan_terminator":
		return d.deleteVxlanTerminator(id)
	case "l2gw_circuit":
		return d.deleteL2gwLine(id)
	case "scheduler_profile":
		return d.deleteSchedulerProfile(id)
	case "port_scheduler":
		return d.deletePortScheduler(id)
	case "nat_pool":
		return d.deleteNatPool(id)
	case "nat_mapping":
		return d.deleteNatMapping(id)
	case "nat_bypass":
		return d.deleteNatBypass(id)
	case "dataplane_launch":
		d.deleteLaunch()
		return nil
	case "punt_policer":
		return d.deletePuntPolicer(id)
	default:
		return fmt.Errorf("%w (%s %s)", ErrNotImplemented, typeName, id)
	}
}

// api returns the client for the current attachment lifetime, or an
// error the agent reports upward; the CP re-syncs once the driver is
// back, so failing here is recoverable by design.
func (d *Driver) api() (apiClient, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil {
		return nil, fmt.Errorf("vpp driver: not connected to the vpp api")
	}
	return d.client, nil
}

// inheritParentMTU gives a new circuit sub-interface its port's L3 MTU.
// VPP creates a sub-interface with no MTU of its own and answers 9000
// for an unset one (vnet_sw_interface_get_mtu), which is what the RA's
// MTU option (bng_srg) and bng_ipoe's fragmentation read, and a circuit
// cannot carry more than its port (found by tests/03's RA case
// advertising 9000 on a 1500 link, #203). The port's MTU is its
// DataplanePort's, or what adoption saw; a port not yet named has
// none, and its DataplanePort sets the sub-interfaces when it applies
// (ports.go propagatePortMTU).
func inheritParentMTU(ctx context.Context, api apiClient, reg *circuitRegistry, port string, sub uint32) error {
	mtu := reg.portMTUOf(port)
	if mtu == 0 {
		return nil
	}
	return api.SetMTU(ctx, sub, mtu)
}

func (d *Driver) applyAttachmentCircuit(id string, ac *upv1.AttachmentCircuit) error {
	if ac == nil {
		return fmt.Errorf("attachment_circuit %s: empty entity", id)
	}
	// An LNS tunnel group's circuit (ADR 0073 point 4) has no port, no
	// sub-interface and no handover: bng_l2tp alone holds it (l2tp.go).
	if tr := ac.GetL2Tp(); tr != nil {
		return d.applyL2tpCircuit(id, tr)
	}
	// An L2GW circuit is no sub-interface: its parent and S-VLANs are
	// armed in bng_l2gw (l2gw.go). A range is its outer tag's alone
	// (contract v0.18), refused on any other circuit.
	if ac.GetL2Gw() != nil {
		return d.applyL2gwCircuit(id, ac)
	}
	for _, t := range ac.GetHandover().GetStack() {
		if t.GetVidLast() != 0 {
			return fmt.Errorf("attachment_circuit %s: a VLAN range is an L2GW circuit's only", id)
		}
	}

	// Every transport kind normalizes to one handover shape here
	// (ADR 0028); nothing below this line knows which member the CP
	// sent.
	h, err := handoverOf(id, ac)
	if err != nil {
		return err
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	parentIdx, ok := d.circuits.PortIndex(h.port)
	if !ok {
		return fmt.Errorf("attachment_circuit %s: unknown port %q", id, h.port)
	}
	// Ports and terminators are one namespace of parents (design/vxlan.md
	// T4), so the name alone resolves either: the entity's kind is
	// checked against what the name is here, since a circuit built on the
	// other kind would arrive under it.
	if isTerm := d.circuits.isTerminator(h.port); isTerm != h.terminator {
		if isTerm {
			return fmt.Errorf("attachment_circuit %s: %q is a vxlan terminator on this UP, not a port", id, h.port)
		}
		return fmt.Errorf("attachment_circuit %s: %q is a port on this UP, not a vxlan terminator", id, h.port)
	}

	wantPunts, err := puntSet(ac.GetPuntProtocols())
	if err != nil {
		return fmt.Errorf("attachment_circuit %s: %w", id, err)
	}

	flags, subID := subifSpec(h)
	tagged := h.tagged()

	// Re-assertion of the same transport reconciles in place; a changed
	// transport (port or VLAN shape) rebuilds the circuit. AC identity
	// IS the S/C tuple (attachment.proto), so a retune is the rare
	// case, but reconciling punts onto a stale subif would misclassify
	// every frame on it.
	if existing, ok := d.circuits.circuitByAC(id); ok {
		same := existing.PortName == h.port &&
			existing.OwnsSubif == tagged &&
			existing.SubifFlags == uint32(flags) &&
			existing.SubID == subID &&
			(existing.STag == h.sTag() || existing.STag == 0)
		if same {
			// 0 on a circuit adopted from a dataplane that ran on: what
			// its port was told is told again, which changes nothing.
			if existing.STag != h.sTag() {
				if err := d.portSTag(ctx, api, id, h, parentIdx); err != nil {
					return err
				}
				existing.STag = h.sTag()
			}
			if err := d.reconcileCircuit(ctx, api, existing, ac, wantPunts); err != nil {
				return err
			}
			// The group refresh is retried on every re-assert: a
			// refresh the plugin refused after the circuit committed
			// would otherwise leave the group's member set stale until
			// some other circuit moved (it compares before it programs,
			// so the common case costs a lookup).
			return d.refreshSrgMembers(ctx, api, h.port)
		}
		// A retune is a new interface, so the old one goes; the group
		// membership both changes touch is refreshed once, after the
		// new circuit exists or failed to (rule 12: one group call, not
		// one for the teardown and another for the rebuild).
		if err := d.teardownCircuit(ctx, api, existing); err != nil {
			return err
		}
		err := d.buildCircuit(ctx, api, id, ac, h, parentIdx, wantPunts)
		if rerr := d.refreshSrgMembers(ctx, api, existing.PortName, h.port); err == nil {
			err = rerr
		}
		return err
	}
	if err := d.buildCircuit(ctx, api, id, ac, h, parentIdx, wantPunts); err != nil {
		return err
	}
	// A new circuit on a grouped port joins its group (ADR 0028).
	return d.refreshSrgMembers(ctx, api, h.port)
}

// portSTag has the circuit's port take the circuit's outer tag type,
// before its sub-interface is made: a port has one beside 0x8100, and
// what the sub-interface sends has the type the port has then (ADR 0133,
// osvbng-vpp patch 0026). A circuit with 0x8100, and one of the type the
// port has already, make no call; one of another type than a circuit
// that is there is refused, naming it.
func (d *Driver) portSTag(ctx context.Context, api apiClient, id string, h handover, parentIdx uint32) error {
	want := h.sTag()
	if want == 0 {
		return nil
	}
	has, by := d.circuits.portSTag(h.port, id)
	if by != "" && has != want {
		return fmt.Errorf("attachment_circuit %s: outer tag type 0x%x on port %s, where circuit %s has 0x%x", id, want, h.port, by, has)
	}
	if has == want {
		return nil
	}
	if err := api.SetInterfaceSTagType(ctx, parentIdx, want); err != nil {
		return fmt.Errorf("attachment_circuit %s: port %s: %w", id, h.port, err)
	}
	d.circuits.setPortSTag(h.port, want)
	return nil
}

// buildCircuit creates and programs a circuit the registry does not
// hold, rolled back out when its programming fails.
func (d *Driver) buildCircuit(ctx context.Context, api apiClient, id string,
	ac *upv1.AttachmentCircuit, h handover, parentIdx uint32, wantPunts map[uint8]bool) error {

	flags, subID := subifSpec(h)
	tagged := h.tagged()
	swIfIndex := parentIdx
	if tagged {
		// Untagged rides the parent itself; anything tagged gets a
		// sub-interface built to match exactly what the transport says,
		// tagged with its contract id so the next agent life adopts it.
		tag, err := tagFor("attachment_circuit", id)
		if err != nil {
			return err
		}
		if err := d.portSTag(ctx, api, id, h, parentIdx); err != nil {
			return err
		}
		swIfIndex, err = api.CreateSubif(ctx, parentIdx, subID, flags,
			uint16(h.outer()), uint16(h.inner()))
		if err != nil {
			// The port's device decides what it carries: the dpdk
			// plugin refuses every sub-interface but one exact-match
			// tag on an Intel VF ("unsupported VLAN setup" in VPP's
			// log, the API's answer a bare UNSPECIFIED), so a QinQ,
			// dot1ad or inner-any circuit there is refused here,
			// naming the port, with no table of drivers in the agent
			// (ADR 0052 point 10, DPP-22).
			return fmt.Errorf("attachment_circuit %s: port %s refuses the circuit's sub-interface: %w", id, h.port, err)
		}
		if err := api.SetInterfaceTag(ctx, swIfIndex, tag); err != nil {
			_ = api.DeleteSubif(ctx, swIfIndex)
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
		if err := inheritParentMTU(ctx, api, d.circuits, h.port, swIfIndex); err != nil {
			_ = api.DeleteSubif(ctx, swIfIndex)
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
	}

	c := &circuit{
		ACID:       id,
		PortName:   h.port,
		SwIfIndex:  swIfIndex,
		OwnsSubif:  tagged,
		SubifFlags: uint32(flags),
		SubID:      subID,
		STag:       h.sTag(),
		Punts:      map[uint8]bool{},
	}
	if obs := d.circuits.observe(swIfIndex); obs != nil && !tagged {
		// The parent port existed before this attach: start from what
		// adoption saw on it rather than from nothing, so a re-assert
		// after an agent restart programs only the difference.
		c.AdminUp = obs.AdminUp
		c.Table = obs.Table
		c.IpoeFilter = obs.IpoeFilter
		c.NdEnabled = obs.NdEnabled
		c.RA = obs.RA
		for p := range obs.Punts {
			c.Punts[p] = true
		}
		if obs.Lender != 0 {
			if ci, ok := d.circuits.coreIfByIndex(obs.Lender); ok {
				c.Unnumbered = ci.ID
			}
		}
	}

	if err := d.reconcileCircuit(ctx, api, c, ac, wantPunts); err != nil {
		// Roll the half-programmed circuit back out; leaving it while
		// reporting failure would desync VPP from the CP's view.
		_ = d.teardownCircuit(ctx, api, c)
		return err
	}
	return nil
}

// reconcileCircuit brings admin state and the punt set to the desired
// state, from whatever is currently programmed. Also the second half of
// creation, with an empty current state.
func (d *Driver) reconcileCircuit(ctx context.Context, api apiClient,
	c *circuit, ac *upv1.AttachmentCircuit, want map[uint8]bool) error {

	c.Enabled = ac.GetEnabled()
	if !c.OwnsSubif {
		// The port's own interface: its admin state is the port's,
		// which also waits for the port to be named (ports.go). The
		// circuit is registered first so the port counts it.
		d.circuits.put(c)
		if err := d.syncPortAdmin(ctx, api, c.PortName); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
	} else if c.AdminUp != c.Enabled {
		if err := api.SetInterfaceUp(ctx, c.SwIfIndex, c.Enabled); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.AdminUp = c.Enabled
	}

	// Unnumbered borrow: IPoE establishment frames need the circuit
	// IP-enabled before any session exists; the loopback that lends
	// its addressing is contract state (attachment.proto). Reconciled
	// as a delta like everything else.
	if want := ac.GetUnnumberedCoreInterfaceId(); want != c.Unnumbered {
		var next *coreIf
		if want != "" {
			lender, ok := d.circuits.coreIfByID(want)
			if !ok {
				return fmt.Errorf("attachment_circuit %s: core_interface %q not programmed",
					c.ACID, want)
			}
			next = lender
		}
		prev, _ := d.circuits.coreIfByID(c.Unnumbered)
		if err := d.lend(ctx, api, c, prev, next); err != nil {
			return err
		}
		c.Unnumbered = want
	}

	for proto := range want {
		if !c.Punts[proto] {
			if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, true); err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			c.Punts[proto] = true
		}
	}
	for proto := range c.Punts {
		if !want[proto] {
			if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, false); err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			delete(c.Punts, proto)
		}
	}

	// Every access circuit runs bng_ipoe's anti-spoof filter whatever
	// it serves (ADR 0036 point 2): an IPv4 source without a session is
	// dropped at the UP. Without the plugin there is no filter and no
	// IPoE either (the Hello does not advertise it), so a circuit is
	// still programmed for what the box can do.
	if !c.IpoeFilter && d.PuntCapabilities().Ipoe != nil {
		if err := api.IpoeInterfaceEnableDisable(ctx, c.SwIfIndex, true); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.IpoeFilter = true
	}

	// A circuit runs cgnat-in2out while a NAT mapping names it (ADR
	// 0062; nat.go syncNatCircuit follows the mappings as they come and
	// go): a circuit with no NAT subscriber pays nothing for the plugin.
	// The plugin's enable is idempotent, and the delta is kept so an
	// adopted circuit's re-assert makes one call and a re-assert after
	// it none.
	if d.PuntCapabilities().Nat != nil {
		if want := d.circuits.natMappingsOnCircuit(c.ACID) > 0; c.NatEnabled != want {
			if err := api.NatInterfaceEnableDisable(ctx, c.SwIfIndex, want, false); err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			c.NatEnabled = want
		}
	}

	// Every access circuit runs bng_srg's ND node whatever it serves
	// (ADR 0041 point 7): the RA guard, the NS rule and the RS intake
	// are the circuit's hygiene, not a profile's. The RA parameters
	// follow the entity: set when it carries ipv6_ra, re-applied when
	// they change (the plugin restarts the initial burst), cleared with
	// the final RA when the field goes (rfc4861 6.2.5).
	if srg := d.PuntCapabilities().Srg; srg != nil && srg.NaResponder && srg.RaSender {
		if !c.NdEnabled {
			if err := api.SrgNdEnableDisable(ctx, c.SwIfIndex, true); err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			c.NdEnabled = true
		}
		var want *raParams
		if ac.GetIpv6Ra() != nil {
			ra, err := renderRA(ac.GetIpv6Ra(), false)
			if err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			want = ra
		}
		if !raEqual(c.RA, want) {
			if want == nil {
				if err := api.SrgRaConfig(ctx, raTarget{swIfIndex: c.SwIfIndex}, nil, false); err != nil {
					return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
				}
			} else if err := api.SrgRaConfig(ctx, raTarget{swIfIndex: c.SwIfIndex}, want, true); err != nil {
				return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
			}
			c.RA = want
		}
	} else if ac.GetIpv6Ra() != nil {
		return fmt.Errorf("attachment_circuit %s: ipv6_ra needs bng_srg's RA sender, which this dataplane lacks", c.ACID)
	}

	d.circuits.put(c)
	// The SLAAC links of the circuit's sessions are its RA parameters
	// around each one's prefix: they follow a change of them, and a
	// call is made only for a link that differs (slaac.go).
	return d.refreshSlaacLinks(ctx, api, c.ACID)
}

func (d *Driver) deleteAttachmentCircuit(id string) error {
	if held, err := d.deleteL2tpCircuit(id); held {
		return err
	}
	if held, err := d.deleteL2gwCircuit(id); held {
		return err
	}
	c, ok := d.circuits.circuitByAC(id)
	if !ok {
		// Never programmed (or already gone): deletion is idempotent on
		// the SCi, so this is success, not an error.
		return nil
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	if err := d.teardownCircuit(ctx, api, c); err != nil {
		return err
	}
	// A circuit leaving a grouped port leaves its group (ADR 0028).
	return d.refreshSrgMembers(ctx, api, c.PortName)
}

// teardownCircuit disables punts BEFORE deleting the sub-interface:
// bng_punt's enable bitmap is keyed by sw_if_index and VPP reuses
// indices, so a stale bit would punt someone else's traffic later.
func (d *Driver) teardownCircuit(ctx context.Context, api apiClient, c *circuit) error {
	// Unborrow before anything else: an untagged circuit rides the
	// parent port, and leaving the parent unnumbered after the AC is
	// gone leaks L3 enablement onto a bare port.
	if c.Unnumbered != "" {
		if lender, ok := d.circuits.coreIfByID(c.Unnumbered); ok {
			if err := d.lend(ctx, api, c, lender, nil); err != nil {
				return err
			}
		}
		c.Unnumbered = ""
	}
	for proto := range c.Punts {
		if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		delete(c.Punts, proto)
	}
	// The filter is keyed by sw_if_index like the punts: cleared before
	// the index can be reused, and off an untagged circuit's port.
	if c.IpoeFilter {
		if err := api.IpoeInterfaceEnableDisable(ctx, c.SwIfIndex, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.IpoeFilter = false
	}
	// cgnat-in2out the same: keyed by sw_if_index, off before the index
	// can be reused.
	if c.NatEnabled {
		if err := api.NatInterfaceEnableDisable(ctx, c.SwIfIndex, false, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.NatEnabled = false
	}
	// The RA links of the circuit's sessions (ADR 0104 point 2) are
	// keyed by sw_if_index as well, and bng_srg refuses a call that
	// names a deleted interface: a link left here stays in the plugin
	// on an index VPP will reuse, and the session's own delete then
	// fails at it on every sweep, so the member never audits clean
	// (osvbng #659). The session's delete finds no link and goes on.
	for _, id := range d.circuits.slaacLinksOn(c.ACID) {
		link, _ := d.circuits.slaacLinkOf(id)
		if err := finalRA(ctx, api, link); err != nil {
			return fmt.Errorf("attachment_circuit %s: slaac link of %s: %w", c.ACID, id, err)
		}
		if err := api.SrgRaConfig(ctx, link.target, nil, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: slaac link of %s: %w", c.ACID, id, err)
		}
		d.circuits.deleteSlaacLink(id)
	}
	// The RA parameters go first (the plugin sends the final RA with
	// Router Lifetime 0, rfc4861 6.2.5), then the ND node, both keyed
	// by sw_if_index like the punts.
	if c.RA != nil {
		if err := api.SrgRaConfig(ctx, raTarget{swIfIndex: c.SwIfIndex}, nil, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.RA = nil
	}
	if c.NdEnabled {
		if err := api.SrgNdEnableDisable(ctx, c.SwIfIndex, false); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		c.NdEnabled = false
	}
	if c.OwnsSubif {
		if err := api.DeleteSubif(ctx, c.SwIfIndex); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
		}
		d.forgetSrgMember(c.SwIfIndex)
		d.circuits.delete(c.ACID)
		return nil
	}
	// An untagged circuit leaves the port to its other writers, and
	// none of what it took from the port's observed record but the
	// table it is left in (lend unbound a borrow's).
	d.circuits.leaveObserved(c.SwIfIndex, func(o *observedIf) {
		o.Punts, o.IpoeFilter, o.NdEnabled, o.RA, o.Lender, o.Table = map[uint8]bool{}, false, false, nil, 0, c.Table
	})
	d.circuits.delete(c.ACID)
	if err := d.syncPortAdmin(ctx, api, c.PortName); err != nil {
		return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err)
	}
	return nil
}

func puntSet(protocols []upv1.PuntProtocol) (map[uint8]bool, error) {
	set := make(map[uint8]bool, len(protocols))
	for _, p := range protocols {
		// Contract v0.15 (ADR 0073 point 5; TR-459 R-52): L2TP control
		// is redirected per tunnel, by the tunnels and the L2TP
		// transport circuits a UP holds, and an interface that asks
		// for all of port 1701 is refused.
		if p == upv1.PuntProtocol_PUNT_PROTOCOL_L2TP {
			return nil, errors.New("punt protocol PUNT_PROTOCOL_L2TP is not an interface's: l2tp control is redirected per tunnel")
		}
		plugin, ok := puntFromContract[p]
		if !ok {
			return nil, fmt.Errorf("unsupported punt protocol %v", p)
		}
		set[plugin] = true
	}
	return set, nil
}

// lend moves the circuit's unnumbered borrow from prev to next (nil
// for none on either side) in the fewest calls (rule 12, ADR 0047).
// VPP refuses a borrow unless both interfaces are in the same table for
// both families (sw_interface_set_unnumbered answers "unexpected
// interface state"; v0 learned it in pkg/southbound/vpp), and refuses a
// table bind while the circuit borrows, since it then counts the
// lender's addresses as its own (ip_table_bind honours unnumbered). So:
// the borrow is dropped only when the circuit stops borrowing or must
// change tables; the tables are bound only when the next lender's VRF
// differs from the circuit's (none means the default tables, so an
// untagged circuit does not leave its port in a VRF); and the borrow
// is set on the next lender, which repoints an existing borrow in place
// (vnet_sw_interface_update_unnumbered). A lender change within one VRF
// is one call where it was six. The table number is this node's and
// never leaves it (rule 5).
func (d *Driver) lend(ctx context.Context, api apiClient, c *circuit, prev, next *coreIf) error {
	fail := func(err error) error { return fmt.Errorf("attachment_circuit %s: %w", c.ACID, err) }
	table := uint32(0)
	if next != nil {
		table = d.circuits.tableOf(next.VrfID)
	}
	move := table != c.Table
	if prev != nil && (next == nil || move) {
		if err := api.SetUnnumbered(ctx, prev.SwIfIndex, c.SwIfIndex, false); err != nil {
			return fail(err)
		}
	}
	if move {
		for _, ip6 := range []bool{false, true} {
			if err := api.SetInterfaceTable(ctx, c.SwIfIndex, ip6, table); err != nil {
				return fail(err)
			}
		}
		c.Table = table
	}
	if next != nil {
		if err := api.SetUnnumbered(ctx, next.SwIfIndex, c.SwIfIndex, true); err != nil {
			return fail(err)
		}
	}
	return nil
}

// applyVrf creates the node-local IPv4 and IPv6 tables for a contract
// VRF. The table number is allocated here and never leaves the node
// (common.proto: the CP references VRFs by id only).
func (d *Driver) applyVrf(id string, vrf *upv1.Vrf) error {
	if vrf == nil {
		return fmt.Errorf("vrf %s: empty entity", id)
	}
	if d.cfg.Netns != "" {
		// With the mirror every VRF has a kernel device, named for it
		// where Linux can hold the name and for its table where not
		// (kernelnet.VrfDevice, osvbng #1097); an id of a length Linux
		// holds that still cannot name one is refused before VPP holds
		// anything for it. The table does not matter to the check: a
		// name made from one is always a device's.
		if _, err := kernelnet.DeviceName(kernelnet.VrfDevice(id, 0)); err != nil {
			return fmt.Errorf("vrf %s: %w", id, err)
		}
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	table, existed := d.circuits.allocVrf(id)
	if existed {
		// Tables carry no reconcilable state of their own; the name is
		// the contract id (adoption finds the table by it) and is set
		// at creation. The operator's display name stays on the CP.
		// The kernel's VRF device is re-asserted: it is cheap, and a
		// device someone removed is the mirror broken silently.
		return d.ensureKernelVrf(id, table)
	}

	for _, ip6 := range []bool{false, true} {
		if err := api.IPTableAddDel(ctx, table, ip6, vrfTableName(id), true); err != nil {
			d.circuits.deleteVrf(id)
			return fmt.Errorf("vrf %s: %w", id, err)
		}
	}
	return d.ensureKernelVrf(id, table)
}

func (d *Driver) deleteVrf(id string) error {
	table, ok := d.circuits.vrfTable(id)
	if !ok {
		return nil // idempotent, same as circuits
	}
	if d.circuits.vrfInUse(id) {
		// The CP should never order deletes this way; refusing beats
		// deleting a table out from under bound interfaces.
		return fmt.Errorf("vrf %s: still bound by a core interface", id)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	for _, ip6 := range []bool{false, true} {
		if err := api.IPTableAddDel(ctx, table, ip6, "", false); err != nil {
			return fmt.Errorf("vrf %s: %w", id, err)
		}
	}
	d.circuits.deleteVrf(id)
	return d.deleteKernelVrf(id, table)
}

func (d *Driver) applyCoreInterface(id string, ci *upv1.CoreInterface) error {
	if ci == nil {
		return fmt.Errorf("core_interface %s: empty entity", id)
	}
	// Table 0 is the default VRF; a named VRF must already be applied.
	// Out-of-order arrival surfaces as an entity error the CP sees, and
	// converges on the next sync once the VRF lands.
	table := uint32(0)
	if ci.GetVrfId() != "" {
		t, ok := d.circuits.vrfTable(ci.GetVrfId())
		if !ok {
			return fmt.Errorf("core_interface %s: vrf %q not programmed", id, ci.GetVrfId())
		}
		table = t
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	isLoopback := ci.GetLoopback() != nil
	port, vlan := "", uint32(0)
	if up := ci.GetUplink(); up != nil {
		port, vlan = up.GetPort(), up.GetVlan()
	}
	// Punts are an uplink's: nothing arrives on a loopback, so a punt
	// set there is a CP mistake refused by name rather than enabled on
	// an interface that never sees a frame (ADR 0039 point 3).
	wantPunts, err := puntSet(ci.GetPuntProtocols())
	if err != nil {
		return fmt.Errorf("core_interface %s: %w", id, err)
	}
	if isLoopback && len(wantPunts) > 0 {
		return fmt.Errorf("core_interface %s: punt protocols on a loopback", id)
	}

	// Same placement reconciles in place; a changed kind, port or vlan
	// rebuilds, for the same reason as the AC retune rule: reconciling
	// onto a stale interface misconfigures it silently.
	if existing, ok := d.circuits.coreIfByID(id); ok {
		same := existing.IsLoopback == isLoopback &&
			existing.Port == port && existing.Vlan == vlan
		if same {
			if err := d.reconcileCoreIf(ctx, api, existing, ci, table); err != nil {
				return err
			}
			return d.syncNatInstance(ctx, api, table)
		}
		if err := d.teardownCoreIf(ctx, api, existing); err != nil {
			return err
		}
	}

	tag, err := tagFor("core_interface", id)
	if err != nil {
		return err
	}
	var swIfIndex uint32
	ownsIf, takeParent := true, false
	switch kind := ci.GetKind().(type) {
	case *upv1.CoreInterface_Loopback:
		swIfIndex, err = api.CreateLoopback(ctx, d.deviceMAC(id, kind.Loopback.GetKernelMirror()))
		if err != nil {
			return fmt.Errorf("core_interface %s: %w", id, err)
		}
		if err := api.SetInterfaceTag(ctx, swIfIndex, tag); err != nil {
			_ = api.DeleteLoopback(ctx, swIfIndex)
			return fmt.Errorf("core_interface %s: %w", id, err)
		}
	case *upv1.CoreInterface_Uplink:
		parent, ok := d.circuits.PortIndex(port)
		if !ok {
			return fmt.Errorf("core_interface %s: unknown port %q", id, port)
		}
		// A terminator's name resolves like a port's (design/vxlan.md
		// T4), and an uplink inside a subscriber tunnel is nothing the
		// design has.
		if d.circuits.isTerminator(port) {
			return fmt.Errorf("core_interface %s: %q is a vxlan terminator, not a port", id, port)
		}
		// An uplink waits for its port to be named, as a circuit waits
		// for its lender: refused, and retried once the DataplanePort
		// applies. Its mirror pair made on a port still down gives the
		// tap a down state whose netlink event linux-nl replays onto the
		// port after the port came up, and af_packet then takes the
		// kernel link down: the core lost carrier on every CP-down
		// restore (tests/02's VPP kill with the CP down, which restores
		// core_interface before dataplane_port).
		if !d.circuits.isNamed(port) {
			return fmt.Errorf("core_interface %s: port %q is not named yet", id, port)
		}
		if vlan != 0 {
			// What the mirror will need of the port is refused before the
			// sub-interface is made, so the retry of a refusal makes and
			// deletes nothing (mirror.go portParent).
			if mirrorWanted(ci) {
				if _, err := d.portParent(id, port); err != nil {
					return err
				}
			}
			swIfIndex, err = api.CreateSubif(ctx, parent, vlan<<12,
				interface_types.SUB_IF_API_FLAG_EXACT_MATCH|
					interface_types.SUB_IF_API_FLAG_ONE_TAG,
				uint16(vlan), 0)
			if err != nil {
				return fmt.Errorf("core_interface %s: %w", id, err)
			}
			if err := api.SetInterfaceTag(ctx, swIfIndex, tag); err != nil {
				_ = api.DeleteSubif(ctx, swIfIndex)
				return fmt.Errorf("core_interface %s: %w", id, err)
			}
			// The port's MTU, or the entity's own, is set below.
		} else {
			// A port the driver paired under its role name for its vlan
			// uplinks takes no untagged uplink while it is (Brandon,
			// 2026-12-07, vbng #637): the pair is their parent, and the
			// uplink's own could not stand beside it on the one interface
			// (mirror.go). An uplink whose id is the role name and wants a
			// mirror is the exception: the pair is the one its mirror would
			// make, and it takes it over, with no call; adoption could not
			// tell the two apart anyway.
			if d.circuits.parentHeld(port) {
				if name, _ := kernelnet.DeviceName(id); name != port || !mirrorWanted(ci) {
					return fmt.Errorf("core_interface %s: port %q is paired under its own name as the parent of its vlan uplinks' mirrors, and takes no untagged uplink while one of them stands", id, port)
				}
				takeParent = true
			}
			// An untagged uplink IS the port; the entity configures it
			// but does not own its existence.
			swIfIndex, ownsIf = parent, false
		}
		_ = kind
	default:
		return fmt.Errorf("core_interface %s: no kind set", id)
	}

	c := &coreIf{
		ID:         id,
		SwIfIndex:  swIfIndex,
		OwnsIf:     ownsIf,
		IsLoopback: isLoopback,
		Port:       port,
		Vlan:       vlan,
		Addrs:      map[string]bool{},
		Punts:      map[uint8]bool{},
	}
	if obs := d.circuits.observe(swIfIndex); obs != nil && !ownsIf {
		// The port existed before this attach: its addresses, table,
		// MTU, admin state and punt registrations are the starting
		// point, not a blank one.
		c.AdminUp, c.MTU = obs.AdminUp, obs.MTU
		c.Mirror, c.Mpls = obs.Mirror, obs.Mpls
		c.VrfID = d.circuits.vrfByTable(obs.Table)
		for a := range obs.Addrs {
			c.Addrs[a] = true
		}
		for p := range obs.Punts {
			c.Punts[p] = true
		}
	}
	if takeParent {
		c.Mirror = port
		d.circuits.holdParent(port, false)
	}
	if err := d.reconcileCoreIf(ctx, api, c, ci, table); err != nil {
		_ = d.teardownCoreIf(ctx, api, c)
		return err
	}
	// A routed interface joining an instance a static mapping names
	// runs cgnat-in2out from its first packet (ADR 0062 point 13).
	return d.syncNatInstance(ctx, api, table)
}

// reconcileCoreIf brings table binding, addresses, MTU and admin state
// to desired. Order matters twice: the table binding must precede the
// addresses that live in it, and a VRF move must first strip addresses
// because VPP refuses to rebind an addressed interface.
func (d *Driver) reconcileCoreIf(ctx context.Context, api apiClient,
	c *coreIf, ci *upv1.CoreInterface, table uint32) error {

	fail := func(err error) error {
		return fmt.Errorf("core_interface %s: %w", c.ID, err)
	}

	vrfChanged := c.VrfID != ci.GetVrfId()
	if vrfChanged {
		// One call strips them all (rule 12); the addresses come back
		// below, in the new table.
		if len(c.Addrs) > 0 {
			if err := api.DelAllAddresses(ctx, c.SwIfIndex); err != nil {
				return fail(err)
			}
			clear(c.Addrs)
		}
		for _, ip6 := range []bool{false, true} {
			if err := api.SetInterfaceTable(ctx, c.SwIfIndex, ip6, table); err != nil {
				return fail(err)
			}
		}
		c.VrfID = ci.GetVrfId()
	}

	// The admin state of an interface this driver made, before its
	// mirror: linux-cp copies the interface's state to the kernel
	// device when it makes the pair (lcp_itf_pair_create), and a
	// device that outlived the last dataplane (ADR 0120) is up and
	// carrying the routing stack's sessions. A pair made on an
	// interface still down wrote that down onto it: the kernel dropped
	// its IPv6 addresses and the routes through it, ospfd lost its
	// neighbour and a BGP session ran out its hold time with VPP long
	// back (context design/dataplane-restart.md, the proof by hand).
	// A new device is brought up by the same copy.
	c.Enabled = ci.GetEnabled()
	if (c.OwnsIf || c.IsLoopback) && c.AdminUp != c.Enabled {
		if err := api.SetInterfaceUp(ctx, c.SwIfIndex, c.Enabled); err != nil {
			return fail(err)
		}
		c.AdminUp = c.Enabled
	}

	// The mirror before the addresses: linux-cp's lcp-sync copies an
	// address to the tap when it changes on a paired interface, and
	// nothing copies what was there before the pair (found by the
	// routing check on tests/03: taps with no IPv4). The registry
	// entry is made first so a failed pair leaves the interface known
	// to the caller's rollback.
	d.circuits.putCoreIf(c)
	if err := d.reconcileMirror(ctx, api, c, mirrorWanted(ci), configuredAddrs(ci)); err != nil {
		return err
	}
	if err := d.reconcileMpls(ctx, api, c, ci.GetMplsEnabled()); err != nil {
		return err
	}

	want := map[string]bool{}
	for _, addr := range ci.GetIpv4Addresses() {
		want[addr] = true
	}
	for _, addr := range ci.GetIpv6Addresses() {
		want[addr] = true
	}
	for addr := range want {
		if !c.Addrs[addr] {
			if err := api.AddDelAddress(ctx, c.SwIfIndex, addr, true); err != nil {
				return fail(err)
			}
			c.Addrs[addr] = true
		}
	}
	for addr := range c.Addrs {
		if !want[addr] {
			if err := api.AddDelAddress(ctx, c.SwIfIndex, addr, false); err != nil {
				return fail(err)
			}
			delete(c.Addrs, addr)
		}
	}

	// The entity's own mtu, else its port's (ports.go): a cleared mtu
	// returns the interface to the port's. A loopback has no port; it
	// keeps VPP's unless it sets one.
	mtu := ci.GetMtu()
	c.MTUSet = mtu != 0
	if mtu == 0 {
		mtu = d.circuits.portMTUOf(c.Port)
	}
	if mtu != 0 && mtu != c.MTU {
		if err := api.SetMTU(ctx, c.SwIfIndex, mtu); err != nil {
			return fail(err)
		}
		c.MTU = mtu
	}

	if !c.OwnsIf && !c.IsLoopback {
		// An untagged uplink is the port's own interface: its admin
		// state is the port's, which waits for the port to be named.
		if err := d.syncPortAdmin(ctx, api, c.Port); err != nil {
			return fail(err)
		}
	}

	// The redirect rule of ADR 0039 point 3 (TR-459 R-55): bng_punt's
	// per-interface enable on the uplink, reconciled as the circuit's
	// punts are. The caller refused a loopback with punts, so the set
	// is an uplink's here. The plugin's enable is a bitmap write and
	// idempotent, but the delta is kept so an adopted registration is
	// neither re-enabled blindly nor forgotten at teardown.
	wantPunts, err := puntSet(ci.GetPuntProtocols())
	if err != nil { // covskip: the caller validated the same set
		return fail(err)
	}
	for proto := range wantPunts {
		if !c.Punts[proto] {
			if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, true); err != nil {
				return fail(err)
			}
			c.Punts[proto] = true
		}
	}
	for proto := range c.Punts {
		if !wantPunts[proto] {
			if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, false); err != nil {
				return fail(err)
			}
			delete(c.Punts, proto)
		}
	}

	d.circuits.putCoreIf(c)
	return nil
}

func (d *Driver) deleteCoreInterface(id string) error {
	c, ok := d.circuits.coreIfByID(id)
	if !ok {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return d.teardownCoreIf(ctx, api, c)
}

// teardownCoreIf strips addresses first so a non-owned parent port is
// left clean, then removes the interface only if the entity owns it.
func (d *Driver) teardownCoreIf(ctx context.Context, api apiClient, c *coreIf) error {
	fail := func(err error) error {
		return fmt.Errorf("core_interface %s: %w", c.ID, err)
	}
	// An untagged uplink whose pair is the parent of vlan mirrors is
	// refused before anything is undone, so a refusal leaves it whole.
	if err := d.refuseParentRemoval(c); err != nil {
		return err
	}
	// Punts go before the interface: bng_punt keys its enable bitmap by
	// sw_if_index and VPP reuses indices, so a stale bit would punt
	// someone else's traffic later (the circuit teardown's rule).
	for proto := range c.Punts {
		if err := api.PuntEnableDisable(ctx, c.SwIfIndex, proto, false); err != nil {
			return fail(err)
		}
		delete(c.Punts, proto)
	}
	// cgnat-in2out the same: keyed by sw_if_index, off before the index
	// can be reused (the circuit teardown's rule).
	if c.NatEnabled {
		if err := api.NatInterfaceEnableDisable(ctx, c.SwIfIndex, false, false); err != nil {
			return fail(err)
		}
		c.NatEnabled = false
	}
	// MPLS off before the pair: the sync copies the state to the tap
	// while the pair stands. Then the pair: linux-cp keys it by the
	// interface, which is about to be deleted or left bare. A vlan
	// uplink's port pair, when it was the last one under it, goes with
	// it, before the sub-interface does (mirror.go releaseParentPair).
	if err := d.reconcileMpls(ctx, api, c, false); err != nil {
		return err
	}
	if err := d.reconcileMirror(ctx, api, c, false, nil); err != nil {
		return err
	}
	if len(c.Addrs) > 0 {
		if err := api.DelAllAddresses(ctx, c.SwIfIndex); err != nil {
			return fail(err)
		}
		clear(c.Addrs)
	}
	if c.OwnsIf {
		if c.IsLoopback {
			if err := api.DeleteLoopback(ctx, c.SwIfIndex); err != nil {
				return fail(err)
			}
		} else if err := api.DeleteSubif(ctx, c.SwIfIndex); err != nil {
			return fail(err)
		}
		d.circuits.deleteCoreIf(c.ID)
		return nil
	}
	// An untagged uplink leaves the port's interface to the port, its
	// admin state to the port's other writers (ports.go); its MTU was
	// the port's already. The port goes back to the default table with
	// it: left bound to the instance's, it stayed there once the
	// instance was deleted, since a table no instance has reads as the
	// default instance's and the next uplink on the port saw no move
	// to make. The port then answered pings and carried nothing, with
	// the audit clean (osvbng #1080).
	if c.VrfID != "" {
		for _, ip6 := range []bool{false, true} {
			if err := api.SetInterfaceTable(ctx, c.SwIfIndex, ip6, 0); err != nil {
				return fail(err)
			}
		}
		c.VrfID = ""
	}
	d.circuits.leaveObserved(c.SwIfIndex, func(o *observedIf) {
		o.Mirror, o.Mpls, o.Table = "", false, 0
		o.Addrs, o.Punts = map[string]bool{}, map[uint8]bool{}
	})
	d.circuits.deleteCoreIf(c.ID)
	if err := d.syncPortAdmin(ctx, api, c.Port); err != nil {
		return fail(err)
	}
	return nil
}

// applyIpoeSession programs the IpoeSession entity on bng_ipoe (ADR
// 0036): one plugin add carrying the circuit, the client's address and
// MAC, the local MAC the downstream frame is sourced from (the group's
// virtual MAC on a grouped port, the port's own otherwise, as for
// PPPoE) and the circuit's exact tags, in the addressing VRF's table.
// The contract entity is what it was with the neighbour and host route
// of M0, which is the point of the driver boundary.
func (d *Driver) applyIpoeSession(id string, sess *upv1.IpoeSession) error {
	if sess == nil {
		return fmt.Errorf("ipoe_session %s: empty entity", id)
	}
	if d.PuntCapabilities().Ipoe == nil {
		// The CP gates IPoE on the capability (ADR 0036 point 6), so
		// this is a CP that ignored the Hello; refused by name.
		return fmt.Errorf("ipoe_session %s: bng_ipoe is not loaded on this dataplane", id)
	}
	addressing := sess.GetAddressing()
	// A session with no lease, one a Router Solicitation started
	// (contract v0.22, ADR 0105), has its SLAAC prefix and nothing
	// else. bng_ipoe names a session by an address or by its delegated
	// prefix, so there the /64 is programmed as the prefix delegated to
	// the subscriber, which is what it is to the dataplane: routed by
	// the subscriber's link-local and admitted whole as its source. A
	// lease joining later is another identity, and the session is
	// replaced with the /64 as a route of it.
	delegated, slaacRoute := addressing.GetDelegatedPrefix(), addressing.GetSlaacPrefix()
	if addressing.GetIpv4Address() == "" && addressing.GetIpv6Address() == "" && delegated == "" && slaacRoute != "" {
		routes, err := slaacRoutes(nil, slaacRoute)
		if err != nil {
			return fmt.Errorf("ipoe_session %s: %w", id, err)
		}
		delegated, slaacRoute = routes[0], ""
	}
	hasIPv6 := addressing.GetIpv6Address() != "" || delegated != ""
	// A session holds IPv4, IPv6 or both (ADR 0042 point 1); one with
	// neither forwards nothing and is refused rather than programmed
	// empty. IPv6 members on a plugin that says ipv6 false are refused
	// by name: the CP gates on Capabilities.ipv6, this is the last line.
	if addressing.GetIpv4Address() == "" && !hasIPv6 {
		return fmt.Errorf("ipoe_session %s: no address in either family", id)
	}
	if hasIPv6 && !d.PuntCapabilities().Ipoe.IPv6 {
		return fmt.Errorf("ipoe_session %s: ipv6 members on a bng_ipoe that does not forward IPv6", id)
	}
	mss4, mss6, err := mssValues(sess.GetServices().GetMssClamp(), d.PuntCapabilities().Ipoe.MssClamp, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}
	// The SLAAC prefix is routed to the session and admitted as its
	// source with the framed routes (contract v0.21, slaac.go).
	routes, err := slaacRoutes(addressing.GetFramedRoutes(), slaacRoute)
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}
	if addressing.GetSlaacPrefix() != "" && !d.PuntCapabilities().Ipoe.IPv6 {
		return fmt.Errorf("ipoe_session %s: a slaac prefix on a bng_ipoe that does not forward IPv6", id)
	}
	framed, err := framedRoutesText(routes, d.PuntCapabilities().Ipoe.FramedRoutes, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}
	up, err := policerOfEntity(sess.GetServices().GetUpstreamPolicer(), d.PuntCapabilities().Ipoe.QosPolicer, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: upstream: %w", id, err)
	}
	down, err := policerOfEntity(sess.GetServices().GetDownstreamPolicer(), d.PuntCapabilities().Ipoe.QosPolicer, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: downstream: %w", id, err)
	}
	ds := sess.GetServices().GetDownstreamScheduler()
	profile, _ := d.circuits.schedulerProfile(ds.GetProfileId())
	sched, err := schedulerOfEntity(ds, profile, d.PuntCapabilities().Ipoe.QosScheduler, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}

	// The session's BFD session (contract v0.23, ADR 0109). The CP sets
	// it only toward a UP that advertised ipoe_bfd, so on a plugin
	// without it this is a CP that ignored the Hello: refused by name.
	// What the member is asked to hold is checked here, where the
	// refusal names the session; the plugin checks again.
	bfd := bfdArgsOf(sess.GetBfd())
	if bfd.Enabled {
		switch {
		case !d.PuntCapabilities().Ipoe.Bfd || !d.PuntCapabilities().Ipoe.GroupGate:
			return fmt.Errorf("ipoe_session %s: bfd on a bng_ipoe that runs none", id)
		case addressing.GetIpv4Address() == "":
			return fmt.Errorf("ipoe_session %s: bfd on a session without an IPv4 address (rfc5881 section 2: one session per family)", id)
		case bfd.Discriminator == 0 || bfd.DetectMult == 0 || sess.GetBfd().GetDetectMultiplier() > 255:
			return fmt.Errorf("ipoe_session %s: bfd with a zero discriminator or a multiplier outside 1 to 255 (rfc5880 6.8.1)", id)
		}
	}

	circuit, ok := d.circuits.circuitByAC(sess.GetAcId())
	if !ok {
		// Ordering, same as every reference: refused now, converges on
		// the agent's retry once the AC lands.
		return fmt.Errorf("ipoe_session %s: attachment_circuit %q not programmed",
			id, sess.GetAcId())
	}
	outer, inner, tpid, err := circuitTags(circuit, sess.GetInnerVlan(), d.PuntCapabilities().Ipoe.AnyInnerVlan, "bng_ipoe")
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}
	// The local MAC is the session's group's virtual MAC whatever the
	// group's state here (ADR 0036 point 4; TR-459 4.4.6), the port's
	// own on an ungrouped port; the group is the entity's or the port's
	// one (sessionGroup, ADR 0065 point 4).
	group, err := d.sessionGroup(circuit.PortName, sess.GetSrgId())
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, err)
	}
	groupID := ""
	var localMAC net.HardwareAddr
	if group != nil {
		groupID, localMAC = group.id, group.vmac
	} else if mac, ok := d.circuits.PortMAC(circuit.PortName); ok {
		localMAC = mac
	} else {
		return fmt.Errorf("ipoe_session %s: no local MAC for port %q", id, circuit.PortName)
	}

	table := uint32(0)
	if vrfID := addressing.GetVrfId(); vrfID != "" {
		t, ok := d.circuits.vrfTable(vrfID)
		if !ok {
			return fmt.Errorf("ipoe_session %s: vrf %q not programmed", id, vrfID)
		}
		table = t
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	want := &ipoeSess{
		ID:              id,
		ACID:            sess.GetAcId(),
		SwIfIndex:       circuit.SwIfIndex,
		TableID:         table,
		IPv4:            addressing.GetIpv4Address(),
		IPv6:            addressing.GetIpv6Address(),
		DelegatedPrefix: delegated,
		LinkLocal:       addressing.GetIpv6NextHop(),
		MAC:             strings.ToLower(sess.GetClientMac()),
		LocalMAC:        localMAC.String(),
		Outer:           outer, Inner: inner, TPID: tpid,
		MSS4: mss4, MSS6: mss6, FramedRoutes: framed,
		UpPolicer: up, DownPolicer: down,
		DownScheduler: sched, SchedulerProfile: ds.GetProfileId(),
		Srg: groupID, Bfd: bfd,
	}

	// prev is what the add reshapes: the session this entity programmed,
	// or one adoption found in the plugin at the same addresses, claimed
	// by the entity that names it (the mirror supplies the id the
	// dataplane cannot hold, UPS-12). Unchanged, nothing is called: a
	// full sync's re-assert and an adoption cost no round trip.
	prev, ok := d.circuits.sessionByID(id)
	if ok {
		// The plugin's index is not the entity's to say: it follows the
		// session the entity names.
		want.Index = prev.Index
	}
	if ok && *prev == *want {
		// The session stands as it is; its SLAAC link may not (new
		// lifetimes, the option gone with the profile's ipv6).
		return d.reconcileSlaacLink(ctx, api, want, sess.GetSlaac(), sess.GetNeighborProbe())
	}
	if !ok {
		if orphan, found := d.circuits.takeOrphan(want.key()); found {
			// The id, the circuit and the scheduler's profile name are
			// the mirror's to supply: the plugin holds none of them. The
			// group it does hold since bng_ipoe 1.10, as the name its
			// BFD gate goes by, and that is compared.
			orphan.ID, orphan.ACID, orphan.SchedulerProfile = id, want.ACID, want.SchedulerProfile
			want.Index = orphan.Index
			if sess.GetSlaac() == nil && !circuit.anyInner() || !sameIpoeIdentity(orphan, want) {
				// The link an earlier life of this agent programmed is
				// not in the plugin's dump; an entity that names no
				// prefix, or another session, leaves none behind. On a
				// circuit that matches any inner tag the session has one
				// either way, and what follows sets it in place.
				d.dropUnheldSlaacLink(ctx, api, orphan)
			}
			if *orphan == *want {
				d.circuits.putSession(want)
				return d.reconcileSlaacLink(ctx, api, want, sess.GetSlaac(), sess.GetNeighborProbe())
			}
			prev = orphan
		}
	}
	if prev != nil {
		// A change is the one add (bng_ipoe 1.3's upsert): a family
		// joining or leaving, a new MAC, VRF or MSS, with no moment where
		// the family that stays is absent. The delete and the add it
		// replaced left a round trip in which the anti-spoof filter
		// dropped the subscriber's packets, a DHCPv4 RELEASE among them
		// when the IPv6 release's narrow landed with it (vbng #304).
		if !d.PuntCapabilities().Ipoe.Replace {
			return fmt.Errorf("ipoe_session %s: bng_ipoe cannot change a session in place (no replace capability)", id)
		}
		if !sameIpoeIdentity(prev, want) {
			// No address of the old session names the new one (the
			// IPv4 address and the IA_NA both gone or changed), so the
			// add would program a second session beside it: the old
			// one leaves first, the only change that has a gap.
			if err := d.teardownSession(ctx, api, prev); err != nil {
				return err
			}
			prev = nil
		}
	}

	// The add answers with the plugin's index: a new one for a new
	// session, the same one for a change in place, so the counters a
	// family change leaves running are still read by it (tests/29: a
	// final report in the batch of the IPv4 family's release must find
	// the session).
	det := ipoeDetailOf(want)
	// rfc5880 6.8.15: a session the agent's mirror puts back into a
	// dataplane that lost its forwarding state starts its BFD session
	// with Diag 4, so a gateway that is still Up learns why it is
	// answered Down. Only a session the dataplane did not hold; one it
	// held was never reset.
	det.BfdForwardingReset = want.Bfd.Enabled && prev == nil && d.restoringLost.Load()
	idx, err := api.IpoeSessionAdd(ctx, det)
	if err != nil {
		return fmt.Errorf("ipoe_session %s: %w", id, sessionVerdict(err))
	}
	want.Index = idx
	d.circuits.putSession(want)
	// A BFD session that this add made, or made anew (another
	// discriminator or address restarts it in the plugin), starts Down.
	if want.Bfd.Enabled && (prev == nil || prev.Bfd.Discriminator != want.Bfd.Discriminator || prev.Bfd.LocalAddress != want.Bfd.LocalAddress) {
		d.reportBfdInstalled(want, det.BfdForwardingReset)
	}
	// The session is a listener of its circuit's RA (ADR 0041 point 2):
	// the add sends the subscriber its unicast RA at once and keeps
	// the circuit advertising. bng_srg counts listeners, so a change
	// touches the listener only when it changes: an IPv4 family
	// leaving keeps the count and sends no second RA. A circuit without
	// RA parameters refuses the listener; the session forwards
	// regardless and the CPE's RS is answered once the profile gains
	// ipv6, so that is a log line.
	var before raListener
	had := false
	if prev != nil {
		before, had = d.raListenerOf(prev)
	}
	after, has := d.raListenerOf(want)
	if had && (!has || before != after) {
		if err := api.SrgRaListenerAddDel(ctx, before, false); err != nil {
			d.log.Debug("ipoe session was not an ra listener", "session", id, "err", err)
		}
	}
	if has && (!had || before != after) {
		if err := api.SrgRaListenerAddDel(ctx, after, true); err != nil {
			d.sample.Warn("ipoe session is not an ra listener", "session", id, "err", err)
		}
	}
	// After the add: the prefix is routed and admitted before the
	// subscriber is told of it.
	return d.reconcileSlaacLink(ctx, api, want, sess.GetSlaac(), sess.GetNeighborProbe())
}

// sameIpoeIdentity reports whether bng_ipoe's add of want finds prev:
// the same circuit and the same IPv4 address, or the same IPv6
// identity (the IA_NA address, else the delegated prefix), the keys the
// plugin indexes a session by.
func sameIpoeIdentity(prev, want *ipoeSess) bool {
	if prev.SwIfIndex != want.SwIfIndex {
		return false
	}
	if prev.IPv4 != "" && prev.IPv4 == want.IPv4 {
		return true
	}
	id6 := func(s *ipoeSess) string {
		if s.IPv6 != "" {
			return s.IPv6
		}
		return s.DelegatedPrefix
	}
	return id6(prev) != "" && id6(prev) == id6(want)
}

// raListenerOf is the RA listener a session is on its circuit, false
// when it is none: no IPv6, no link-local to unicast to, a circuit
// without the ND node, or one that matches any inner tag, whose
// multicast RA has no tag to leave with: its sessions have a link each
// (slaac.go).
func (d *Driver) raListenerOf(s *ipoeSess) (raListener, bool) {
	if !s.hasIPv6() || s.LinkLocal == "" {
		return raListener{}, false
	}
	if c, ok := d.circuits.circuitByAC(s.ACID); !ok || !c.NdEnabled || c.anyInner() {
		return raListener{}, false
	}
	return raListener{swIfIndex: s.SwIfIndex, clientMAC: s.MAC, linkLocal: s.LinkLocal,
		outer: s.Outer, inner: s.Inner, outerTPID: s.TPID, srg: s.Srg}, true
}

func (d *Driver) deleteIpoeSession(id string) error {
	s, ok := d.circuits.sessionByID(id)
	if !ok {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return d.teardownSession(ctx, api, s)
}

func (d *Driver) teardownSession(ctx context.Context, api apiClient, s *ipoeSess) error {
	// The listener leaves before the session (ADR 0041 point 2); a
	// circuit that never counted it (no RA parameters at the install)
	// refuses, which is not a failure of the teardown.
	if l, ok := d.raListenerOf(s); ok {
		if err := api.SrgRaListenerAddDel(ctx, l, false); err != nil {
			d.log.Debug("ipoe session was not an ra listener", "session", s.ID, "err", err)
		}
	}
	// The SLAAC link leaves before the session too: its last RA
	// deprecates the prefix while the session still forwards (slaac.go).
	if err := d.setSlaacLink(ctx, api, s, slaacLink{}, false); err != nil {
		return err
	}
	if err := api.IpoeSessionDel(ctx, s.key()); err != nil {
		return fmt.Errorf("ipoe_session %s: %w", s.ID, err)
	}
	d.circuits.deleteSession(s.ID)
	return nil
}
