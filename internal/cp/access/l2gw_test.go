// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
)

// Two UPs, each with an access port and a handoff port, in one group,
// a subscriber profile for the dynamic circuits, and two handoff
// groups: the ISP's port and its VLAN ranges.
const l2gwWorld = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "lines"}}]},
    "l2gw": {"handoff-groups": {"handoff-group": [
      {"config": {"name": "isp-blue", "parent-type": "PORT", "port": "handoff0", "svlan-first": 200, "svlan-last": 299, "cvlan-first": 1, "cvlan-last": 4000}},
      {"config": {"name": "isp-green", "parent-type": "PORT", "port": "handoff0", "outer-tpid": "DOT1Q"}}]}}},
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "wh", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-blue"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 100, "vid-last": 199}}, {"config": {"position": 2, "any": true}}]}}},
      {"config": {"id": "st"}, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 10, "vid-last": 99}}]}}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}
  }}`

// design/l2gw.md "The CP": an L2GW circuit is placed on every member
// with its arming and its outer range; a static one carries its map
// (the handoff, each S kept, and the group gating it), configuration
// that survives the CP's state loss (R-173), and punts nothing.
func TestAnL2gwCircuitIsPlacedWithItsArming(t *testing.T) {
	comp, p := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool {
		return p.circuit("up1", "wh") != nil && p.circuit("up2", "wh") != nil && p.circuit("up2", "st") != nil
	})
	wh := p.circuit("up2", "wh")
	if wh.GetL2Gw().GetMode() != upv1.L2GwMode_L2GW_MODE_PACKET || wh.GetL2Gw().GetHandoff() != nil ||
		wh.GetHandover().GetStack()[0].GetVidLast() != 199 || len(wh.GetPuntProtocols()) != 0 {
		t.Fatalf("dynamic circuit %v", wh)
	}
	st := p.circuit("up1", "st").GetL2Gw()
	if st.GetMode() != upv1.L2GwMode_L2GW_MODE_STATIC || st.GetHandoff().GetPort() != "handoff0" ||
		len(st.GetHandoff().GetStack()) != 0 || st.GetSrgId() != "srg-1" {
		t.Fatalf("static circuit %v", st)
	}
}

// Contract v0.18: an L2GW circuit is placed only on a member whose Hello
// advertises ACCESS_TECHNOLOGY_L2GW (bng_l2gw loaded), refused by name
// on another; the rest still reaches both. A member not heard from, or
// no Hello source at all, is placed as any other.
func TestAnL2gwCircuitIsNotPlacedOnAMemberWithoutL2gw(t *testing.T) {
	comp, _ := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	techs := []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE}
	own := newFakePlacer()
	own.hellos["up1"] = &upv1.Capabilities{AccessTechnologies: append(slices.Clone(techs), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW)}
	own.hellos["up2"] = &upv1.Capabilities{AccessTechnologies: techs}
	_, err := (&reconciler{placer: own}).Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "circuit wh: user-plane up2 does not advertise ACCESS_TECHNOLOGY_L2GW") {
		t.Fatalf("want the refusal by name, got %v", err)
	}
	if own.circuit("up2", "wh") != nil || own.circuit("up1", "wh") == nil {
		t.Fatal("the L2GW circuit went to the member without L2GW, or not to the one with it")
	}
	if lacksL2GW(nil, "up1") {
		t.Fatal("no Hello source refused the circuit")
	}
}

// What the frontend holds an AAA answer to: an S a static map or a
// circuit takes on the handoff is claimed (L2GW-15), and a handoff
// group is held where every member of the line's group has its port.
func TestTheL2gwViewHoldsAnAAAAnswer(t *testing.T) {
	comp, _ := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	v, err := l2gw.Decode(tree)
	if err != nil {
		t.Fatal(err)
	}
	if owner, ok := v.Claimed("port/handoff0", 50); !ok || owner != "circuit st's static map" {
		t.Fatalf("S 50 on handoff0: %q %v", owner, ok)
	}
	if owner, ok := v.Claimed("port/access0", 150); !ok || owner != "circuit wh" {
		t.Fatalf("S 150 on access0: %q %v", owner, ok)
	}
	if _, ok := v.Claimed("port/handoff0", 250); ok {
		t.Fatal("S 250 on handoff0 is no one's")
	}
	g, _ := v.Group("isp-blue")
	if why := v.HeldFor(g, "srg-1"); why != "" {
		t.Fatal(why)
	}
	g.Port = "handoff9"
	if why := v.HeldFor(g, "srg-1"); why != "user-plane up1 of resilience-group srg-1 has no port handoff9" {
		t.Fatalf("a port no member has: %q", why)
	}
}

// design/l2gw.md "The verifier", each refused by name (rule 8a).
// Two circuits that are not L2GW share an S-VLAN, told apart by their
// C-VLANs (QinQ): only an L2GW circuit's S-VLANs are its own. The
// first form of the check refused every IPoE suite's access0.
func TestCircuitsThatAreNotL2gwShareAnSvlan(t *testing.T) {
	comp, _ := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	qinq := `{"access": {"circuits": {"circuit": [
	  {"config": {"id": "q1", "punt-protocol": ["DHCPV4"]}, "handover": {"config": {"parent-type": "PORT", "port": "access0"},
	    "tags": {"tag": [{"config": {"position": 1, "vid": 700}}, {"config": {"position": 2, "vid": 10}}]}}},
	  {"config": {"id": "q2", "punt-protocol": ["DHCPV4"]}, "handover": {"config": {"parent-type": "PORT", "port": "access0"},
	    "tags": {"tag": [{"config": {"position": 1, "vid": 700}}, {"config": {"position": 2, "vid": 20}}]}}}]}}}`
	if err := commit(t, comp.Datastore(), qinq); err != nil {
		t.Fatalf("two QinQ circuits on one S-VLAN refused: %v", err)
	}
}

func TestTheL2gwVerifierRefusesByName(t *testing.T) {
	comp, _ := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	circuit := func(id, cfg, l2, tags string) string {
		return `{"access": {"circuits": {"circuit": [{"config": {"id": "` + id + `"` + cfg + `}` + l2 + `,
		  "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [` + tags + `]}}}]}}}`
	}
	one := `{"config": {"position": 1, "vid": 500}}`
	for _, c := range []struct{ name, js, want string }{
		{"a range off an L2GW circuit", circuit("x", `, "punt-protocol": ["DHCPV4"]`, ``, `{"config": {"position": 1, "vid": 500, "vid-last": 510}}`),
			"circuit x: vid-last is an L2GW circuit's outer tag only"},
		{"a range on the inner tag", circuit("x", `, "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "PACKET"}}`,
			`{"config": {"position": 1, "vid": 500}}, {"config": {"position": 2, "vid": 5, "vid-last": 9}}`), "vid-last is the outer tag's only"},
		{"L1 a punt protocol", circuit("x", `, "punt-protocol": ["DHCPV4"], "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "PACKET"}}`, one),
			"an L2GW circuit lists no punt-protocol"},
		{"L2 an exact inner tag", circuit("x", `, "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "PACKET"}}`,
			`{"config": {"position": 1, "vid": 500}}, {"config": {"position": 2, "vid": 7}}`), "one S-VLAN, or an S-VLAN and any C-VLAN"},
		{"L3 no subscriber profile", circuit("x", ``, `, "l2gw": {"config": {"mode": "DHCP"}}`, one), "a DHCP L2GW circuit needs a subscriber-profile"},
		{"L4 handoff-svlan on a dynamic circuit", circuit("x", `, "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "DHCP", "handoff-svlan": 5}}`, one),
			"handoff-svlan is a static map's"},
		{"L5 a static map with no group", circuit("x", ``, `, "l2gw": {"config": {"mode": "STATIC"}}`, one), "a static L2GW circuit needs a handoff-group"},
		{"one egress S for a range", circuit("x", ``, `, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green", "handoff-svlan": 7}}`,
			`{"config": {"position": 1, "vid": 500, "vid-last": 501}}`), "an S-VLAN range leaves its handoff with each S as it is"},
		{"L9 two maps on one egress", circuit("x", ``, `, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green", "handoff-svlan": 50}}`, one),
			"S-VLAN 50 leaves handoff-group isp-green as circuit st does"},
		{"L7 a handoff port a member lacks", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "isp-blue", "port": "handoff9"}}]}}}}`, "handoff-group isp-blue leaves through port handoff9, which user-plane up1 does not have"},
		{"a circuit inside an L2GW range", circuit("x", `, "punt-protocol": ["DHCPV4"]`, ``, `{"config": {"position": 1, "vid": 150}}`),
			"circuit wh and circuit x share S-VLANs on port/access0"},
		{"a handoff range over a static egress", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "isp-blue", "svlan-first": 50, "svlan-last": 60}}]}}}}`, "include S-VLAN 50, which circuit st's static map leaves with"},
		{"keep-cvlan with a C range", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "isp-blue", "keep-cvlan": true}}]}}}}`, "keep-cvlan and a C-VLAN range are two answers to one question"},
		{"L8 a C range with no S range", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "PORT", "port": "handoff0", "cvlan-first": 1}}]}}}}`, "l2gw handoff-group bad: a C-VLAN range needs an S-VLAN range"},
		{"a port handoff with no port", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "PORT"}}]}}}}`, "l2gw handoff-group bad: parent-type PORT needs port"},
		{"a terminator handoff with no terminator", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "VXLAN_TERMINATOR"}}]}}}}`, "l2gw handoff-group bad: parent-type VXLAN_TERMINATOR needs vxlan-terminator"},
		{"L8 a range's first above its last", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "PORT", "port": "handoff0", "svlan-first": 300, "svlan-last": 299}}]}}}}`,
			"l2gw handoff-group bad: a range's first is above its last"},
		{"L8 a range's last with no first", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "PORT", "port": "handoff0", "svlan-first": 300, "cvlan-last": 5}}]}}}}`,
			"l2gw handoff-group bad: a range's last needs its first"},
		{"a range below its vid", circuit("x", `, "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "PACKET"}}`,
			`{"config": {"position": 1, "vid": 600, "vid-last": 590}}`), "circuit x: vid-last 590 is below vid 600"},
		{"L1 an unnumbered interface", circuit("x", `, "unnumbered-interface": "ci-lo0", "subscriber-profile": "lines"`, `, "l2gw": {"config": {"mode": "PACKET"}}`, one),
			"circuit x: an L2GW circuit has no unnumbered-interface"},
		// The port in a second group puts the static circuit st, which
		// names no group, in both: its map would be gated by two states.
		{"a static map in two groups", `{"access": {"resilience-groups": {"resilience-group": [
		    {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
		     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}}}`,
			"circuit st: a static L2GW circuit is in one resilience group at most, not [srg-1 srg-2]"},
		{"a handoff range over a circuit on the handoff port", `{"access": {"circuits": {"circuit": [{"config": {"id": "x", "punt-protocol": ["DHCPV4"]},
		    "handover": {"config": {"parent-type": "PORT", "port": "handoff0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 250}}]}}}]}}}`,
			"isp-blue's S-VLANs 200 to 299 on port/handoff0 overlap circuit x's"},
		// A static map with no handoff-svlan leaves with its group's one
		// S, which is then also the group's whole allocator range: the
		// two would name the same S on the handoff (L2GW-15).
		{"a static map leaving with its group's one S", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "one", "parent-type": "PORT", "port": "handoff0", "svlan-first": 300}}]}}},
		  "access": {"circuits": {"circuit": [{"config": {"id": "x"}, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "one"}},
		    "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [` + one + `]}}}]}}}`,
			"one's S-VLANs 300 to 300 on port/handoff0 include S-VLAN 300, which circuit x's static map leaves with"},
		// L7 for a circuit in no group: every UP that holds its port.
		{"L7 a circuit in no group, a handoff port its UP lacks", `{"user-planes": {"user-plane": [
		    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "handoff1"}}]}},
		    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access2"}}]}}]},
		  "subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "isp-edge", "parent-type": "PORT", "port": "handoff1"}}]}}},
		  "access": {"circuits": {"circuit": [{"config": {"id": "x", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-edge"}},
		    "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [` + one + `]}}}]}}}`,
			"circuit x: handoff-group isp-edge leaves through port handoff1, which user-plane up2 does not have"},
	} {
		err := commit(t, comp.Datastore(), c.js)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

// An untagged circuit takes no S-VLAN, so it shares its port with an
// L2GW range without a refusal (L2GW-15 holds S-VLANs only).
func TestAnUntaggedCircuitBesideAnL2gwRange(t *testing.T) {
	comp, _ := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	plain := `{"access": {"circuits": {"circuit": [{"config": {"id": "plain", "punt-protocol": ["DHCPV4"]},
	  "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]}}}`
	if err := commit(t, comp.Datastore(), plain); err != nil {
		t.Fatalf("an untagged circuit beside an L2GW range: %v", err)
	}
}

// ipoeProfile stands in for osvbng-ipoe, which this package's tests do
// not load: the circuit's ipoe-profile leaf under the name the real
// module gives it, so L1's profile arm is reachable.
const ipoeProfile = `module osvbng-test-ipoe { yang-version 1.1; namespace "urn:v6n:osvbng:test-ipoe"; prefix osvbng-ti;
  import osvbng-extensions { prefix osvbng; } import osvbng-access { prefix osvbng-acc; }
  organization "t"; contact "t"; description "An ipoe profile leaf."; osvbng:version "0.1.0";
  revision 2026-12-08 { description "t"; reference "t"; }
  augment "/osvbng-acc:access/osvbng-acc:circuits/osvbng-acc:circuit/osvbng-acc:config" {
    description "The profile."; leaf ipoe-profile { type string; description "The profile."; } }
  augment "/osvbng-acc:access/osvbng-acc:circuits/osvbng-acc:circuit/osvbng-acc:state" {
    description "The applied profile."; leaf ipoe-profile { type string; description "The profile."; } } }`

// L1's profile arm, and a parent that is neither a port nor a
// terminator (an L2TP tunnel group's, the one other handover parent):
// an L2GW circuit and a handoff group are each refused by name.
func TestTheL2gwVerifierRefusesOtherModulesLeaves(t *testing.T) {
	comp, _ := start(t, l2gw.Registration(),
		config.Registration{Component: "test-l2tp", Modules: []config.Module{{Name: "osvbng-test-l2tp", YANG: tunnelParent}}},
		config.Registration{Component: "test-ipoe", Modules: []config.Module{{Name: "osvbng-test-ipoe", YANG: ipoeProfile}}})
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, js, want string }{
		{"L1 an ipoe profile", `{"access": {"circuits": {"circuit": [{"config": {"id": "x", "subscriber-profile": "lines", "ipoe-profile": "p"},
		    "l2gw": {"config": {"mode": "PACKET"}},
		    "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 500}}]}}}]}}}`,
			"circuit x: an L2GW circuit sets no ipoe, pppoe or l2tp profile and no lac binding"},
		{"an L2GW circuit in a tunnel group", `{"access": {"circuits": {"circuit": [{"config": {"id": "x", "subscriber-profile": "lines"},
		    "l2gw": {"config": {"mode": "PACKET"}},
		    "handover": {"config": {"parent-type": "osvbng-test-l2tp:L2TP"}, "tags": {"tag": [{"config": {"position": 1, "vid": 500}}]}}}]}}}`,
			"circuit x: an L2GW circuit's parent is a port or a VXLAN terminator"},
		{"a handoff group in a tunnel group", `{"subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
		    {"config": {"name": "bad", "parent-type": "osvbng-test-l2tp:L2TP"}}]}}}}`, "is not PORT or VXLAN_TERMINATOR"},
	} {
		err := commit(t, comp.Datastore(), c.js)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

// The terminator vx1 of srg-1 on the group's address, the handoff group
// isp-vx leaving through it, and three L2GW circuits: a static map on
// access0 into it with its own egress S, a dynamic circuit inside the
// terminator and one on access0 that names srg-1 itself; beside them a
// static map into the DOT1Q port handoff with an egress S.
const l2gwVxlan = `{
  "subscriber-management": {"l2gw": {"handoff-groups": {"handoff-group": [
    {"config": {"name": "isp-vx", "parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1", "svlan-first": 500, "svlan-last": 599}}]}}},
  "access": {
    "vxlan-terminators": {"vxlan-terminator": [
      {"config": {"name": "vx1", "vni": 100, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0", "vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0", "vx1"]}}]},
      "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "198.51.100.1"}}]}}]},
    "circuits": {"circuit": [
      {"config": {"id": "vs"}, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-vx", "handoff-svlan": 30}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}},
      {"config": {"id": "vd", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "DHCP", "handoff-group": "isp-vx"}},
       "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1"}, "tags": {"tag": [{"config": {"position": 1, "vid": 400}}]}}},
      {"config": {"id": "vr", "subscriber-profile": "lines", "resilience-groups": ["srg-1"]}, "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-vx"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 450}}]}}},
      {"config": {"id": "sq"}, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green", "handoff-svlan": 150}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 5}}]}}}]}
  }}`

// L6, L2GW-14, L2GW-15: a handoff through a terminator holds the lines
// of the terminator's group and no other; a static map's egress S rides
// its arming with the group's TPID, 802.1ad unless the group says
// 802.1Q; and the S a static map or a circuit takes on a terminator is
// claimed there as on a port.
func TestAnL2gwHandoffThroughATerminator(t *testing.T) {
	comp, p := start(t, l2gw.Registration())
	if err := commit(t, comp.Datastore(), l2gwWorld); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), l2gwVxlan); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placements", func() bool { return p.circuit("up1", "vs") != nil && p.circuit("up1", "sq") != nil })
	vs := p.circuit("up1", "vs").GetL2Gw()
	if vs.GetHandoff().GetVxlanTerminator() != "vx1" || len(vs.GetHandoff().GetStack()) != 1 || vs.GetHandoff().GetStack()[0].GetVid() != 30 ||
		vs.GetHandoff().GetStack()[0].GetTpid() != upv1.Tpid_TPID_DOT1AD || vs.GetSrgId() != "srg-1" {
		t.Fatalf("static map into a terminator %v", vs)
	}
	sq := p.circuit("up1", "sq").GetL2Gw()
	if sq.GetHandoff().GetPort() != "handoff0" || len(sq.GetHandoff().GetStack()) != 1 || sq.GetHandoff().GetStack()[0].GetVid() != 150 ||
		sq.GetHandoff().GetStack()[0].GetTpid() != upv1.Tpid_TPID_DOT1Q {
		t.Fatalf("static map with an egress S on a DOT1Q handoff %v", sq)
	}

	tree, _ := comp.Datastore().Running()
	v, err := l2gw.Decode(tree)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := v.Group("isp-vx")
	if g.ParentKey() != "vxlan/vx1" || !g.IsVXLAN() {
		t.Fatalf("isp-vx's parent %q", g.ParentKey())
	}
	if why := v.HeldFor(g, "srg-1"); why != "" {
		t.Fatal(why)
	}
	if why := v.HeldFor(g, "srg-2"); why != "vxlan-terminator vx1 is resilience-group srg-1's, the line is srg-2's" {
		t.Fatalf("a line of another group: %q", why)
	}
	for _, c := range []struct {
		parent string
		s      uint32
		owner  string
	}{{"vxlan/vx1", 30, "circuit vs's static map"}, {"vxlan/vx1", 400, "circuit vd"}, {"port/handoff0", 150, "circuit sq's static map"}} {
		if owner, ok := v.Claimed(c.parent, c.s); !ok || owner != c.owner {
			t.Errorf("S %d on %s: %q %v, want %q", c.s, c.parent, owner, ok, c.owner)
		}
	}

	// A circuit inside no terminator's group cannot leave through vx1:
	// its lines would be active where the terminator's VTEP is backup.
	stray := `{"access": {"circuits": {"circuit": [{"config": {"id": "x", "subscriber-profile": "lines"},
	  "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-vx"}},
	  "handover": {"config": {"parent-type": "VXLAN_TERMINATOR"}, "tags": {"tag": [{"config": {"position": 1, "vid": 700}}]}}}]}}}`
	want := "circuit x: handoff-group isp-vx leaves through vxlan-terminator vx1 of resilience-group srg-1, and the circuit's lines are in []"
	if err := commit(t, comp.Datastore(), stray); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}
