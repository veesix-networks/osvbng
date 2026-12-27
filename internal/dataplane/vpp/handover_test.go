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

// ADR 0133, STAG-1 to STAG-4: a port is told the outer type of its first
// circuit that has another than 0x8100 or 0x88a8, once and before the
// circuit's sub-interface is made; the session's rewrite has it; and a
// circuit of a second type on the port is refused, by the name of the one
// that is there, until that one has gone.
func TestAPortHasOneOuterTagTypeBesideDot1Q(t *testing.T) {
	d, api := newEntityDriver(t)
	put := func(id string, vid uint32, outer upv1.Tpid) error {
		e := composedAC([]*upv1.Tag{{Vid: vid, Tpid: outer}, {Vid: 7}})
		e.GetAttachmentCircuit().Id = id
		return d.ApplyEntity("attachment_circuit", id, e)
	}
	told := func() (n int, before bool) {
		for i, c := range api.calls {
			if strings.HasPrefix(c, "s_tag_type") {
				n++
				before = i+1 < len(api.calls) && strings.HasPrefix(api.calls[i+1], "create_subif")
			}
		}
		return n, before
	}
	if err := put("q", 90, upv1.Tpid_TPID_DOT1Q); err != nil {
		t.Fatal(err)
	}
	if n, _ := told(); n != 0 {
		t.Fatalf("a circuit with 0x8100 told the port a type: %v", api.calls)
	}
	for _, id := range []string{"a", "b"} {
		if err := put(id, 100+uint32(id[0]), upv1.Tpid_TPID_QINQ_9100); err != nil {
			t.Fatal(err)
		}
	}
	if n, before := told(); n != 1 || !before {
		t.Fatalf("the port was told %d times, right before a sub-interface %v, want once: %v", n, before, api.calls)
	}
	c, _ := d.circuits.circuitByAC("a")
	if _, _, tpid, err := circuitTags(c, 0, true, "bng_pppoe"); err != nil || tpid != 0x9100 {
		t.Fatalf("a session's outer type is 0x%x, %v, want 0x9100", tpid, err)
	}
	for _, other := range []upv1.Tpid{upv1.Tpid_TPID_DOT1AD, upv1.Tpid_TPID_UNSPECIFIED, upv1.Tpid_TPID_QINQ_9200} {
		if err := put("x", 300, other); err == nil || !strings.Contains(err.Error(), "where circuit a has 0x9100") {
			t.Fatalf("a circuit with outer type %v beside 0x9100: %v", other, err)
		}
	}
	for _, id := range []string{"a", "b"} {
		if err := d.DeleteEntity("attachment_circuit", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := put("x", 300, upv1.Tpid_TPID_UNSPECIFIED); err != nil {
		t.Fatalf("0x88a8 with no circuit of another type left: %v", err)
	}
	if n, before := told(); n != 2 || !before {
		t.Fatalf("the port was told %d times, want again for 0x88a8: %v", n, api.calls)
	}
}

// A port told nothing has 0x88a8, so its circuits make no call for it; a
// type from a later contract, and another than 0x8100 inside, are refused.
func TestOuterTagTypeDefaultsAndRefusals(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", composedAC([]*upv1.Tag{{Vid: 100}, {Vid: 7}})); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "s_tag_type") {
			t.Fatalf("0x88a8 was told to a port that has it: %v", api.calls)
		}
	}
	for want, stack := range map[string][]*upv1.Tag{
		"not known here":        {{Vid: 100, Tpid: upv1.Tpid(99)}, {Vid: 7}},
		"for the outermost tag": {{Vid: 100}, {Vid: 7, Tpid: upv1.Tpid_TPID_QINQ_9100}},
	} {
		if _, err := handoverOf("ac-2", composedAC(stack).GetAttachmentCircuit()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
	}
}

// ADR 0133 with rule 12: a port's outer type the dataplane refuses is
// the circuit's error, naming the port; and a circuit adopted from a
// dataplane that ran on, whose type this agent never told, has its
// port told again as the entity is applied, which changes nothing
// there.
func TestAPortsOuterTagTypeIsToldAgainAfterAnAdoption(t *testing.T) {
	d, api := newEntityDriver(t)
	e := composedAC([]*upv1.Tag{{Vid: 100, Tpid: upv1.Tpid_TPID_QINQ_9100}, {Vid: 7}})
	e.GetAttachmentCircuit().Id = "a"
	api.failNext = "s_tag_type"
	mustFail(t, d.ApplyEntity("attachment_circuit", "a", e), "attachment_circuit a: port ")
	mustApply(t, d, "attachment_circuit", "a", e)

	adopted := func() {
		c, _ := d.circuits.circuitByAC("a")
		d.circuits.mu.Lock()
		c.STag = 0
		delete(d.circuits.portSTags, c.PortName)
		d.circuits.mu.Unlock()
		api.calls = nil
	}
	adopted()
	api.failNext = "s_tag_type"
	mustFail(t, d.ApplyEntity("attachment_circuit", "a", e), "attachment_circuit a: port ")
	adopted()
	mustApply(t, d, "attachment_circuit", "a", e)
	if c, _ := d.circuits.circuitByAC("a"); c.STag != 0x9100 || len(api.calls) == 0 || !strings.HasPrefix(api.calls[0], "s_tag_type ") {
		t.Fatalf("after the adoption: type 0x%x, calls %q", c.STag, api.calls)
	}
}
