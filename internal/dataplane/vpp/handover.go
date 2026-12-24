// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// handover is the one shape every circuit transport normalizes to at
// the driver's edge (ADR 0028): a parent port and an encapsulation
// stack. The legacy VlanTransport converts into it; the composed
// Handover maps onto it; everything below (sub-interface creation,
// adoption, inject) sees only this, so a new transport kind changes
// handoverOf and nothing else.
type handover struct {
	// port is the parent's name: a port's role name, or a VXLAN
	// terminator's id when terminator is set (design/vxlan.md
	// "Circuits": the terminator is a parent like a port, so nothing
	// below the parent's lookup tells them apart).
	port       string
	terminator bool
	stack      []tag
}

type tag struct {
	vid uint32
	any bool
	// tpid is the tag's type, 0x8100 for every tag but an outermost one.
	tpid uint16
}

const (
	tpidDot1q  = 0x8100
	tpidDot1ad = 0x88a8
	// What equipment older than 802.1ad sends outermost (ADR 0133).
	tpidQinQ9100 = 0x9100
	tpidQinQ9200 = 0x9200
)

// tpids is the contract's tag types as they are on the wire.
var tpids = map[upv1.Tpid]uint16{
	upv1.Tpid_TPID_DOT1Q:     tpidDot1q,
	upv1.Tpid_TPID_DOT1AD:    tpidDot1ad,
	upv1.Tpid_TPID_QINQ_9100: tpidQinQ9100,
	upv1.Tpid_TPID_QINQ_9200: tpidQinQ9200,
}

// tpidOf is the type of tag i of n: its own, else 802.1ad for the outer
// of two tags and 802.1Q otherwise (TR-459 R-139). A type this driver
// does not know is refused and never taken for another.
func tpidOf(t *upv1.Tag, i, n int) (uint16, error) {
	if t.GetTpid() == upv1.Tpid_TPID_UNSPECIFIED {
		if i == 0 && n == 2 {
			return tpidDot1ad, nil
		}
		return tpidDot1q, nil
	}
	tpid, ok := tpids[t.GetTpid()]
	if !ok {
		return 0, fmt.Errorf("tag type %v is not known here", t.GetTpid())
	}
	if i > 0 && tpid != tpidDot1q {
		return 0, fmt.Errorf("tag type 0x%x is for the outermost tag", tpid)
	}
	return tpid, nil
}

// sTag is the type of the outer tag when it is not 0x8100, 0 when it is
// or there is no tag: the port's one type beside 0x8100 (ADR 0133).
func (h handover) sTag() uint16 {
	if len(h.stack) == 0 || h.stack[0].tpid == tpidDot1q {
		return 0
	}
	return h.stack[0].tpid
}

// tagged reports whether the circuit needs a sub-interface; an empty
// stack rides the parent port itself.
func (h handover) tagged() bool { return len(h.stack) > 0 }

// outer and inner are the VLAN ids the legacy paths (inject rewrite,
// announce entries) still speak in; zero where there is no such tag.
func (h handover) outer() uint32 {
	if len(h.stack) > 0 {
		return h.stack[0].vid
	}
	return 0
}

func (h handover) inner() uint32 {
	if len(h.stack) > 1 && !h.stack[1].any {
		return h.stack[1].vid
	}
	return 0
}

// handoverOf normalizes an AttachmentCircuit's transport. The composed
// form is validated here, not trusted: the CP's verifier is the first
// line and the driver the last, because a sub-interface created from
// a bad stack misclassifies every frame on it. The l2tp transport has
// no handover and never reaches here (applyAttachmentCircuit hands it
// to bng_l2tp first).
func handoverOf(id string, ac *upv1.AttachmentCircuit) (handover, error) {
	switch t := ac.GetTransport().(type) {
	case *upv1.AttachmentCircuit_Handover:
		return fromComposed(id, t.Handover)
	case *upv1.AttachmentCircuit_Vlan:
		return fromVlan(id, t.Vlan), nil
	case nil:
		return handover{}, fmt.Errorf("attachment_circuit %s: no transport", id)
	default:
		// The legacy VXLAN, pseudowire and SR-MPLS members are
		// contract-visible features this driver has not implemented
		// (VXLAN is the composed Handover's vxlan_terminator parent);
		// claiming success would be a lie the CP acts on. Capability
		// gating keeps a well-behaved CP from sending them here.
		return handover{}, fmt.Errorf("attachment_circuit %s: transport %T is not implemented", id, t)
	}
}

// fromVlan converts the legacy member (accepted until the v1.0 freeze):
// outer 0 is untagged, inner 0 is single-tagged, inner_vlan_any matches
// any inner tag, tpid 0x88a8 marks an 802.1ad outer tag.
func fromVlan(id string, v *upv1.VlanTransport) handover {
	h := handover{port: v.GetPort()}
	if v.GetOuterVlan() == 0 {
		return h
	}
	outer := tag{vid: v.GetOuterVlan(), tpid: tpidDot1q}
	if v.GetTpid() == tpidDot1ad {
		outer.tpid = tpidDot1ad
	}
	h.stack = append(h.stack, outer)
	switch {
	case v.GetInnerVlanAny():
		h.stack = append(h.stack, tag{any: true, tpid: tpidDot1q})
	case v.GetInnerVlan() != 0:
		h.stack = append(h.stack, tag{vid: v.GetInnerVlan(), tpid: tpidDot1q})
	}
	return h
}

// fromComposed maps and validates the composed form (TR-459 R-138 and
// R-139 ranges; any only innermost; at most two tags; default TPIDs
// per ADR 0028: 802.1ad for the outer of two, 802.1Q otherwise).
func fromComposed(id string, c *upv1.Handover) (handover, error) {
	h := handover{}
	switch p := c.GetParent().(type) {
	case *upv1.Handover_Port:
		h.port = p.Port
	case *upv1.Handover_VxlanTerminator:
		// A circuit inside a terminator is a sub-interface of its tunnel
		// by the same stack (ADR 0091 point 2, VXL-8, VXL-9).
		h.port, h.terminator = p.VxlanTerminator, true
	case nil:
		return h, fmt.Errorf("attachment_circuit %s: handover without a parent", id)
	default:
		return h, fmt.Errorf("attachment_circuit %s: parent %T is not implemented on this UP", id, p)
	}
	if h.port == "" {
		return h, fmt.Errorf("attachment_circuit %s: empty port", id)
	}
	n := len(c.GetStack())
	if n > 2 {
		return h, fmt.Errorf("attachment_circuit %s: %d tags, at most two", id, n)
	}
	for i, t := range c.GetStack() {
		innermost := i == n-1
		switch {
		case t.GetAny() && !innermost:
			return h, fmt.Errorf("attachment_circuit %s: any is allowed on the innermost tag only", id)
		case !t.GetAny() && (t.GetVid() < 1 || t.GetVid() > 4094):
			return h, fmt.Errorf("attachment_circuit %s: vid %d outside 1 to 4094", id, t.GetVid())
		}
		tpid, err := tpidOf(t, i, n)
		if err != nil {
			return h, fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
		h.stack = append(h.stack, tag{vid: t.GetVid(), any: t.GetAny(), tpid: tpid})
	}
	return h, nil
}

// subifSpec derives the VPP sub-interface shape from the stack. sub_id
// is deterministic from the VLAN tuple so the same circuit always
// names the same sub-interface: outer<<12|inner cannot collide because
// VLAN ids are 12 bits.
func subifSpec(h handover) (interface_types.SubIfFlags, uint32) {
	flags := interface_types.SUB_IF_API_FLAG_EXACT_MATCH
	subID := h.outer() << 12
	switch {
	case len(h.stack) == 2 && h.stack[1].any:
		// Matching any inner tag is by definition not an exact match.
		flags = interface_types.SUB_IF_API_FLAG_TWO_TAGS |
			interface_types.SUB_IF_API_FLAG_INNER_VLAN_ID_ANY
	case len(h.stack) == 2:
		flags |= interface_types.SUB_IF_API_FLAG_TWO_TAGS
		subID |= h.inner()
	default:
		flags |= interface_types.SUB_IF_API_FLAG_ONE_TAG
	}
	// Another outer type than 0x8100 is a flag in VPP's sub-interface
	// model; which one it means is the port's (osvbng-vpp patch 0026).
	if h.sTag() != 0 {
		flags |= interface_types.SUB_IF_API_FLAG_DOT1AD
	}
	return flags, subID
}
