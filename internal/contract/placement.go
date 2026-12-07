// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import upv1 "github.com/veesix-networks/osvbng/gen/up/v1"

// SessionCircuit is the attachment circuit a session-class entity
// lives on, the link from a session to its group (srg.proto: a
// circuit is in a group through its parent). Empty for an entity that
// names no circuit (an L2tpTunnel, which names its group alone). An
// L2tpSession's is its tunnel group's circuit, an AttachmentCircuit
// with the l2tp transport (ADR 0073 point 2).
func SessionCircuit(e *upv1.Entity) string {
	switch k := e.GetKind().(type) {
	case *upv1.Entity_IpoeSession:
		return k.IpoeSession.GetAcId()
	case *upv1.Entity_PppoeSession:
		return k.PppoeSession.GetAcId()
	case *upv1.Entity_L2TpSession:
		return k.L2TpSession.GetAcId()
	case *upv1.Entity_NatMapping:
		return k.NatMapping.GetAcId()
	}
	return ""
}

// SessionGroup is the resilience group a session entity names (srg_id,
// contract v0.14; TR-459 4.4.3: a session is tagged with its SGRP), the
// link from a session to the members that carry it when its circuit is
// in several groups (ADR 0065 point 4). Empty for a session that names
// none, which is in its circuit's one group or in no group, and for
// every other entity.
func SessionGroup(e *upv1.Entity) string {
	switch k := e.GetKind().(type) {
	case *upv1.Entity_IpoeSession:
		return k.IpoeSession.GetSrgId()
	case *upv1.Entity_PppoeSession:
		return k.PppoeSession.GetSrgId()
	case *upv1.Entity_L2TpTunnel:
		// A tunnel belongs to one group and is held by every member of
		// it (ADR 0069 point 1), so it follows the group's rules like a
		// session: placed on the members, kept or dropped with them.
		return k.L2TpTunnel.GetSrgId()
	case *upv1.Entity_L2TpSession:
		return k.L2TpSession.GetSrgId()
	}
	return ""
}

// CircuitParent is the parent reference a circuit hangs from, the
// value an Srg's logical_ports lists (srg.proto): a DataplanePort
// name, a pseudowire headend or VXLAN terminator id, or the port of a
// legacy VLAN transport (ADR 0028). Empty for a transport with no
// parent reference.
func CircuitParent(ac *upv1.AttachmentCircuit) string {
	switch t := ac.GetTransport().(type) {
	case *upv1.AttachmentCircuit_Handover:
		switch p := t.Handover.GetParent().(type) {
		case *upv1.Handover_Port:
			return p.Port
		case *upv1.Handover_PseudowireHeadend:
			return p.PseudowireHeadend
		case *upv1.Handover_VxlanTerminator:
			return p.VxlanTerminator
		}
	case *upv1.AttachmentCircuit_Vlan:
		return t.Vlan.GetPort()
	}
	return ""
}
