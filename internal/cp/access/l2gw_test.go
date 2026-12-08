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
	} {
		err := commit(t, comp.Datastore(), c.js)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}
