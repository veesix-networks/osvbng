// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

func composedAC(stack []*upv1.Tag, punts ...upv1.PuntProtocol) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Handover{Handover: &upv1.Handover{
				Parent: &upv1.Handover_Port{Port: "access0"}, Stack: stack,
			}},
			PuntProtocols: punts,
			Enabled:       true,
		},
	}}
}

// TRS-3: the three handover shapes from the composed form, with the
// ADR 0028 TPID defaults (802.1ad outer of two, 802.1Q otherwise).
func TestComposedHandoverShapes(t *testing.T) {
	const exact = interface_types.SUB_IF_API_FLAG_EXACT_MATCH
	cases := []struct {
		name   string
		stack  []*upv1.Tag
		tagged bool
		flags  interface_types.SubIfFlags
		subID  uint32
	}{
		{"untagged", nil, false, 0, 0},
		{"dot1q", []*upv1.Tag{{Vid: 100}}, true, exact | interface_types.SUB_IF_API_FLAG_ONE_TAG, 100 << 12},
		{"qinq exact, outer 802.1ad by default", []*upv1.Tag{{Vid: 100}, {Vid: 200}}, true,
			exact | interface_types.SUB_IF_API_FLAG_TWO_TAGS | interface_types.SUB_IF_API_FLAG_DOT1AD, 100<<12 | 200},
		{"qinq exact, outer 802.1q explicit", []*upv1.Tag{{Vid: 100, Tpid: upv1.Tpid_TPID_DOT1Q}, {Vid: 200}}, true,
			exact | interface_types.SUB_IF_API_FLAG_TWO_TAGS, 100<<12 | 200},
		{"inner any", []*upv1.Tag{{Vid: 100}, {Any: true}}, true,
			interface_types.SUB_IF_API_FLAG_TWO_TAGS | interface_types.SUB_IF_API_FLAG_INNER_VLAN_ID_ANY | interface_types.SUB_IF_API_FLAG_DOT1AD, 100 << 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := handoverOf("ac-1", composedAC(tc.stack).GetAttachmentCircuit())
			if err != nil {
				t.Fatal(err)
			}
			if h.port != "access0" || h.tagged() != tc.tagged {
				t.Fatalf("handover %+v", h)
			}
			if !tc.tagged {
				return
			}
			flags, subID := subifSpec(h)
			if flags != tc.flags || subID != tc.subID {
				t.Fatalf("flags=%d sub=%d, want flags=%d sub=%d", flags, subID, tc.flags, tc.subID)
			}
		})
	}
}

// The legacy member converts to the same handover the composed form
// yields for the same circuit, so the driver programs them alike.
func TestLegacyVlanConvertsToTheSameHandover(t *testing.T) {
	legacy := fromVlan("ac-1", &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlan: 200, Tpid: 0x88a8})
	composed, err := fromComposed("ac-1", &upv1.Handover{
		Parent: &upv1.Handover_Port{Port: "access0"}, Stack: []*upv1.Tag{{Vid: 100}, {Vid: 200}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lf, ls := subifSpec(legacy)
	cf, cs := subifSpec(composed)
	if lf != cf || ls != cs || legacy.port != composed.port {
		t.Fatalf("legacy %+v (%d,%d) vs composed %+v (%d,%d)", legacy, lf, ls, composed, cf, cs)
	}
	// Legacy with tpid unset keeps its 802.1Q outer, the old behavior.
	if f, _ := subifSpec(fromVlan("ac-1", &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlan: 200})); f&interface_types.SUB_IF_API_FLAG_DOT1AD != 0 {
		t.Fatal("legacy two-tag circuit gained 802.1ad by conversion")
	}
	untagged := fromVlan("ac-1", &upv1.VlanTransport{Port: "access0"})
	if untagged.tagged() || untagged.outer() != 0 || untagged.inner() != 0 {
		t.Fatalf("untagged legacy: %+v", untagged)
	}
}

// TRS-2 and the stack rules: refusals name the rule.
func TestComposedHandoverRefusals(t *testing.T) {
	cases := []struct {
		name string
		h    *upv1.Handover
		want string
	}{
		{"no parent", &upv1.Handover{Stack: []*upv1.Tag{{Vid: 1}}}, "without a parent"},
		{"empty port", &upv1.Handover{Parent: &upv1.Handover_Port{Port: ""}}, "empty port"},
		{"three tags", &upv1.Handover{Parent: &upv1.Handover_Port{Port: "access0"},
			Stack: []*upv1.Tag{{Vid: 1}, {Vid: 2}, {Vid: 3}}}, "at most two"},
		{"any outer", &upv1.Handover{Parent: &upv1.Handover_Port{Port: "access0"},
			Stack: []*upv1.Tag{{Any: true}, {Vid: 2}}}, "innermost"},
		{"vid 0", &upv1.Handover{Parent: &upv1.Handover_Port{Port: "access0"},
			Stack: []*upv1.Tag{{Vid: 0}}}, "outside 1 to 4094"},
		{"vid 4095", &upv1.Handover{Parent: &upv1.Handover_Port{Port: "access0"},
			Stack: []*upv1.Tag{{Vid: 4095}}}, "outside 1 to 4094"},
		{"pseudowire parent not implemented", &upv1.Handover{
			Parent: &upv1.Handover_PseudowireHeadend{PseudowireHeadend: "pw-1"}}, "not implemented"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fromComposed("ac-1", tc.h)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	if _, err := handoverOf("ac-1", &upv1.AttachmentCircuit{}); err == nil {
		t.Fatal("no transport accepted")
	}
	if _, err := handoverOf("ac-1", &upv1.AttachmentCircuit{Transport: &upv1.AttachmentCircuit_Vxlan{Vxlan: &upv1.VxlanTransport{Vni: 7}}}); err == nil {
		t.Fatal("vxlan accepted by a driver that does not implement it")
	}
}

// End to end through the driver: a composed inner-any circuit programs
// the same sub-interface the legacy form did, and an untagged composed
// circuit rides the port.
func TestComposedCircuitProgramsLikeLegacy(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		composedAC([]*upv1.Tag{{Vid: 100, Tpid: upv1.Tpid_TPID_DOT1Q}, {Any: true}},
			upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	legacyFlags, legacySub := subifSpec(fromVlan("ac-1", &upv1.VlanTransport{Port: "access0", OuterVlan: 100, InnerVlanAny: true}))
	want := fmt.Sprintf("create_subif parent=1 sub=%d flags=%d", legacySub, legacyFlags)
	if !strings.HasPrefix(api.calls[0], want) {
		t.Fatalf("composed inner-any did not program the legacy shape: %v, want prefix %q", api.calls, want)
	}

	api.calls = nil
	untagged := composedAC(nil)
	untagged.GetAttachmentCircuit().Id = "ac-2"
	if err := d.ApplyEntity("attachment_circuit", "ac-2", untagged); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "create_subif") {
			t.Fatalf("untagged circuit created a sub-interface: %v", api.calls)
		}
	}
	if c, ok := d.circuits.circuitByAC("ac-2"); !ok || c.OwnsSubif || c.SwIfIndex != 1 {
		t.Fatalf("untagged circuit %+v", c)
	}
}
