// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Three UPs, the default instance and the VRF blue; the group srg-1 of
// up1 and up2 with access0 and the terminator vx1 as logical ports and
// an address of each family as its local addresses (IPv4 in blue, IPv6
// in the default instance); the group srg-2 of up3 alone; vx1 with a
// static remote, and one circuit inside it.
const vxlanWorld = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up3"}, "ports": {"port": [{"config": {"name": "access3"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}},
    {"config": {"name": "blue", "type": "L3VRF"}}]},
  "access": {
    "vxlan-terminators": {"vxlan-terminator": [
      {"config": {"name": "vx1", "vni": 100, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]},
    "circuits": {"circuit": [
      {"config": {"id": "ac-vx", "punt-protocol": ["DHCPV4"]},
       "handover": {"config": {"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}}]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0", "vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0", "vx1"]}}]},
       "local-addresses": {"local-address": [
         {"config": {"network-instance": "blue", "address": "198.51.100.1"}},
         {"config": {"network-instance": "default", "address": "2001:db8::1"}}]}},
      {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up3"},
       "members": {"member": [{"config": {"user-plane": "up3", "logical-port": ["access3"]}}]}}]}
  }}`

func startVxlan(t *testing.T) (*config.Component, *fakePlacer) {
	t.Helper()
	comp, p := start(t)
	if err := commit(t, comp.Datastore(), vxlanWorld); err != nil {
		t.Fatal(err)
	}
	return comp, p
}

func (f *fakePlacer) terminator(up, id string) *upv1.VxlanTerminator {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.placed[up]["vxlan_terminator/"+id]; e != nil {
		return e.GetVxlanTerminator()
	}
	return nil
}

func (f *fakePlacer) batchesSince(n int) []fakeBatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeBatch(nil), f.batches[n:]...)
}

func (f *fakePlacer) batchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches)
}

// terminatorDoc sets vx1's config leaves given as JSON members.
func terminatorDoc(leaves string) string {
	return `{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx1", ` + leaves + `}}]}}}`
}

// commitAck is commit with the impacts given acknowledged, as an
// operator must for a terminator's change of address family.
func commitAck(t *testing.T, ds *config.Datastore, js string, ack ...config.Impact) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

// VXL-7, VXL-10, design/vxlan.md "The CP render": the terminator goes to
// every member of its group whatever the member's state, with the
// group's local address it names, that address's instance as the Vrf
// id and the group as srg_id, the UDP port and MTU at their defaults;
// its circuit goes to the same members with the terminator as the
// handover's parent and its tags; a UP outside the group gets neither.
// The members' groups list the terminator as a logical port, so the
// group's state gates it.
func TestATerminatorAndItsCircuitArePlacedOnEveryMemberOfItsGroup(t *testing.T) {
	comp, p := startVxlan(t)
	waitFor(t, "the terminator and its circuit on both members", func() bool {
		return p.terminator("up1", "vx1") != nil && p.terminator("up2", "vx1") != nil &&
			p.circuit("up1", "ac-vx") != nil && p.circuit("up2", "ac-vx") != nil
	})
	for _, up := range []string{"up1", "up2"} {
		vt := p.terminator(up, "vx1")
		if vt.GetId() != "vx1" || vt.GetVni() != 100 || vt.GetLocalAddress() != "198.51.100.1" || vt.GetNetworkInstance() != "blue" ||
			vt.GetRemoteAddress() != "203.0.113.9" || vt.GetUdpPort() != 4789 || vt.GetMtu() != 1500 || vt.GetSrgId() != "srg-1" {
			t.Fatalf("%s: terminator %v", up, vt)
		}
		h := p.circuit(up, "ac-vx").GetHandover()
		if h.GetVxlanTerminator() != "vx1" || h.GetPort() != "" || len(h.GetStack()) != 1 || h.GetStack()[0].GetVid() != 100 {
			t.Fatalf("%s: handover %v", up, h)
		}
		if ports := p.srg(up, "srg-1").GetLogicalPorts(); len(ports) != 2 || ports[1] != "vx1" {
			t.Fatalf("%s: the group's logical ports %v", up, ports)
		}
	}
	if p.srg("up1", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE || p.srg("up2", "srg-1").GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatal("the members' states")
	}
	if p.terminator("up3", "vx1") != nil || p.circuit("up3", "ac-vx") != nil {
		t.Fatal("a UP outside the group holds the terminator")
	}
	waitFor(t, "converged", comp.Converged)

	// The IPv6 address of the group is in the default instance: the
	// empty Vrf id. A change of family asks for the acknowledgement.
	if err := commitAck(t, comp.Datastore(), terminatorDoc(`"local-address": "2001:db8::1", "remote-address": "2001:db8::9", "udp-port": 8472, "mtu": 9000`), config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the IPv6 terminator", func() bool { return p.terminator("up2", "vx1").GetLocalAddress() == "2001:db8::1" })
	if vt := p.terminator("up1", "vx1"); vt.GetNetworkInstance() != "" || vt.GetRemoteAddress() != "2001:db8::9" || vt.GetUdpPort() != 8472 || vt.GetMtu() != 9000 {
		t.Fatalf("terminator %v", vt)
	}
	waitFor(t, "converged", comp.Converged)
}

// design/vxlan.md "Change", VXL-11, rule 12: a new remote, MTU, VNI,
// local address or UDP port is one upsert of the terminator where it
// stands on each member, its circuit untouched (the osvbng-vpp patch
// updates a tunnel's whole key in place). A local address of the other
// family is one upsert too once acknowledged, the UP refusing it while
// circuits ride the tunnel. Every address leaves in its canonical form,
// so a rewritten spelling sends nothing.
func TestATerminatorChangesInPlace(t *testing.T) {
	comp, p := startVxlan(t)
	waitFor(t, "placed", func() bool { return p.circuit("up2", "ac-vx") != nil })
	waitFor(t, "converged", comp.Converged)

	for _, c := range []struct {
		name, leaves string
		ack          []config.Impact
		changed      func(*upv1.VxlanTerminator) bool
	}{
		{"a remote and an mtu", `"remote-address": "203.0.113.10", "mtu": 1450`, nil, func(vt *upv1.VxlanTerminator) bool {
			return vt.GetRemoteAddress() == "203.0.113.10" && vt.GetMtu() == 1450
		}},
		{"a vni", `"vni": 200`, nil, func(vt *upv1.VxlanTerminator) bool { return vt.GetVni() == 200 }},
		{"a udp port", `"udp-port": 4790`, nil, func(vt *upv1.VxlanTerminator) bool { return vt.GetUdpPort() == 4790 }},
		{"a local address of the other family", `"local-address": "2001:DB8:0::1", "remote-address": "2001:DB8::9"`, []config.Impact{config.EntityDisruptive}, func(vt *upv1.VxlanTerminator) bool {
			return vt.GetLocalAddress() == "2001:db8::1" && vt.GetRemoteAddress() == "2001:db8::9" && vt.GetNetworkInstance() == ""
		}},
	} {
		mark := p.batchCount()
		if err := commitAck(t, comp.Datastore(), terminatorDoc(c.leaves), c.ack...); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		waitFor(t, c.name+" on both", func() bool { return c.changed(p.terminator("up1", "vx1")) && c.changed(p.terminator("up2", "vx1")) })
		waitFor(t, "converged", comp.Converged)
		for _, b := range p.batchesSince(mark) {
			if len(b.dels) != 0 || len(b.upserts) != 1 || b.upserts[0].GetVxlanTerminator() == nil {
				t.Fatalf("%s: %s sent %d upserts and %v", c.name, b.up, len(b.upserts), b.dels)
			}
		}
	}

	mark := p.batchCount()
	if err := commit(t, comp.Datastore(), terminatorDoc(`"local-address": "2001:db8::1", "remote-address": "2001:db8:0::9"`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "converged", comp.Converged)
	if b := p.batchesSince(mark); len(b) != 0 {
		t.Fatalf("a rewritten spelling sent %d batches", len(b))
	}

	// A terminator and its circuit taken out of the tree leave in one
	// batch, the circuit first (deletes in the reverse of the order).
	mark = p.batchCount()
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		for _, path := range []string{"/access/circuits/circuit[id=ac-vx]", "/access/vxlan-terminators/vxlan-terminator[name=vx1]",
			"/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up1]/config/logical-port",
			"/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up2]/config/logical-port"} {
			if err := tree.Delete(config.MustParsePath(path)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "gone from both", func() bool { return p.terminator("up1", "vx1") == nil && p.terminator("up2", "vx1") == nil })
	for _, b := range p.batchesSince(mark) {
		if len(b.dels) != 2 || b.dels[0].GetEntityId() != "ac-vx" || b.dels[1].GetEntityId() != "vx1" {
			t.Fatalf("%s: deletions %v", b.up, b.dels)
		}
	}
}

// design/vxlan.md "The contract": a member that associated without
// TRANSPORT_VXLAN is given neither the terminator nor its circuits and
// the reconcile names it, while the member that advertises it holds
// both. That member's Srg lists its ports and not the terminator, which
// a UP would refuse the whole group for; its readiness reads the
// configured list, so with the terminator unreported it is not ready.
// A Hello that names no access technology says nothing yet
// (advertisesLocked's reading), and a member that is not associated is
// placed and refuses by name itself.
func TestATerminatorIsNotPlacedOnAMemberWithoutTransportVxlan(t *testing.T) {
	comp, _ := startVxlan(t)
	tree, _ := comp.Datastore().Running()
	ipoe := []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE}
	own := newFakePlacer()
	own.hellos["up1"] = &upv1.Capabilities{AccessTechnologies: ipoe, Transports: []upv1.Transport{upv1.Transport_TRANSPORT_DOT1Q, upv1.Transport_TRANSPORT_VXLAN}}
	own.hellos["up2"] = &upv1.Capabilities{AccessTechnologies: ipoe, Transports: []upv1.Transport{upv1.Transport_TRANSPORT_DOT1Q}}
	_, err := (&reconciler{placer: own}).Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "vxlan-terminator vx1: user-plane up2 of resilience-group srg-1 does not advertise TRANSPORT_VXLAN") {
		t.Fatalf("want the refusal by name, got %v", err)
	}
	if own.terminator("up2", "vx1") != nil || own.circuit("up2", "ac-vx") != nil {
		t.Fatal("the member without the transport was given the terminator or its circuit")
	}
	if own.terminator("up1", "vx1") == nil || own.circuit("up1", "ac-vx") == nil || own.srg("up2", "srg-1") == nil {
		t.Fatal("the refusal kept the rest from the members")
	}
	if ports := own.srg("up2", "srg-1").GetLogicalPorts(); len(ports) != 1 || ports[0] != "access0" {
		t.Fatalf("up2's group names %v", ports)
	}
	if ports := own.srg("up1", "srg-1").GetLogicalPorts(); len(ports) != 2 || ports[1] != "vx1" {
		t.Fatalf("up1's group names %v", ports)
	}
	backup := map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}
	if why := notReady(report(backup, map[string]bool{"access0": true}), []string{"access0", "vx1"}, "srg-1"); why == "" {
		t.Fatal("a member without the terminator is ready for its group")
	}

	for name, hello := range map[string]*upv1.Capabilities{
		"a hello that says nothing yet": {Transports: []upv1.Transport{upv1.Transport_TRANSPORT_DOT1Q}},
		"the transport advertised":      {AccessTechnologies: ipoe, Transports: []upv1.Transport{upv1.Transport_TRANSPORT_VXLAN}},
		"not associated":                nil,
	} {
		own := newFakePlacer()
		if hello != nil {
			own.hellos["up1"], own.hellos["up2"] = hello, hello
		}
		if _, err := (&reconciler{placer: own}).Reconcile(context.Background(), tree); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if own.terminator("up2", "vx1") == nil || own.circuit("up2", "ac-vx") == nil {
			t.Fatalf("%s: not placed", name)
		}
	}
}

// Rule 8a: what a VxlanTerminator cannot be built without is refused by
// name at render, whatever verifiers ran: a local address that is not
// the group's, one that is the group's in two instances, one that does
// not parse.
func TestATerminatorThatCannotBeRenderedIsRefusedByName(t *testing.T) {
	var tc terminatorConfig
	tc.Config.Name, tc.Config.ResilienceGroup, tc.Config.LocalAddress = "vx9", "g", "192.0.2.1"
	for name, c := range map[string]struct {
		local  string
		locals []*upv1.SrgLocalAddress
		want   string
	}{
		"not the group's": {"192.0.2.1", []*upv1.SrgLocalAddress{{Address: "192.0.2.2"}}, "is not a local address of resilience-group g"},
		"two instances":   {"192.0.2.1", []*upv1.SrgLocalAddress{{Address: "192.0.2.1"}, {Address: "192.0.2.1", NetworkInstance: "blue"}}, "in more than one network instance"},
		"not an address":  {"1:::2", []*upv1.SrgLocalAddress{{Address: "192.0.2.1"}}, `local-address "1:::2" is not an address`},
	} {
		tc.Config.LocalAddress = c.local
		e, err := terminatorEntity(tc, map[string][]*upv1.SrgLocalAddress{"g": c.locals})
		if err == nil || !strings.Contains(err.Error(), "vxlan-terminator vx9: ") || !strings.Contains(err.Error(), c.want) || e != nil {
			t.Errorf("%s: %v, %v", name, e, err)
		}
	}
	// Written another way, the group's address is the same address, and
	// the entity carries it as the group's Srg does.
	tc.Config.LocalAddress = "2001:DB8:0::1"
	e, err := terminatorEntity(tc, map[string][]*upv1.SrgLocalAddress{"g": {{Address: "2001:db8::1"}}})
	if err != nil || e.GetVxlanTerminator().GetLocalAddress() != "2001:db8::1" {
		t.Fatalf("%v, %v", e, err)
	}

	// The render places such a terminator nowhere and names it, its
	// circuit with it, and the group's member lists its ports alone; a
	// Placer that says nothing of the members' Hellos gates nothing.
	var cfg accessConfig
	cfg.VxlanTerminators.VxlanTerminator = []terminatorConfig{tc}
	var c circuitConfig
	c.Config.ID, c.Handover.Config.ParentType, c.Handover.Config.VxlanTerminator = "ac-9", parentVXLAN, "vx9"
	cfg.Circuits.Circuit = []circuitConfig{c}
	g := group("g", "PINNED", "up1", "up1")
	g.Members.Member[0].Config.LogicalPort = []string{"access0", "vx9"}
	cfg.ResilienceGroups.ResilienceGroup = []groupConfig{g}
	out, _, refused := (&reconciler{placer: newFakePlacer()}).render(cfg, nil, nil, nil, nil, nil, "default")
	if len(refused) != 1 || !strings.Contains(refused[0].Error(), "vxlan-terminator vx9: local-address 2001:DB8:0::1 is not a local address of resilience-group g") ||
		len(out) != 1 || len(out["up1"]) != 1 {
		t.Fatalf("rendered %v, refused %v", out, refused)
	}
	if ports := out["up1"][0].GetSrg().GetLogicalPorts(); len(ports) != 1 || ports[0] != "access0" {
		t.Fatalf("the member's group names %v", ports)
	}
	if _, lacks := lacksVXLAN(nil, "up1", true); lacks {
		t.Fatal("no Hellos withheld a terminator")
	}
}

// A group's local addresses leave in their canonical form, so the Srg,
// a terminator and a tunnel group's transport carry the same text, and
// a spelling rewritten in the tree changes nothing on a UP.
func TestLocalAddressesLeaveInTheirCanonicalForm(t *testing.T) {
	var g groupConfig
	if err := json.Unmarshal([]byte(`{"local-addresses": {"local-address": [
	    {"config": {"network-instance": "default", "address": "2001:DB8:0::1"}},
	    {"config": {"network-instance": "blue", "address": "192.0.2.1"}}]}}`), &g); err != nil {
		t.Fatal(err)
	}
	got := groupLocalAddresses(g, "default")
	if len(got) != 2 || got[0].GetAddress() != "2001:db8::1" || got[0].GetNetworkInstance() != "" || got[1].GetAddress() != "192.0.2.1" || got[1].GetNetworkInstance() != "blue" {
		t.Fatalf("%v", got)
	}
}

// design/vxlan.md "The UP": a batch's deletions leave in the order a UP
// runs them, circuits, then terminators, then the rest, by id within a
// kind.
func TestDeletionsLeaveInTheUPsOrder(t *testing.T) {
	dels := []*upv1.Deletion{{EntityType: "srg", EntityId: "g"}, {EntityType: "vxlan_terminator", EntityId: "vx1"},
		{EntityType: "attachment_circuit", EntityId: "b"}, {EntityType: "attachment_circuit", EntityId: "a"}}
	sortDeletions(dels)
	var got []string
	for _, d := range dels {
		got = append(got, d.GetEntityType()+"/"+d.GetEntityId())
	}
	if strings.Join(got, " ") != "attachment_circuit/a attachment_circuit/b vxlan_terminator/vx1 srg/g" {
		t.Fatalf("order %v", got)
	}
}

// design/vxlan.md "The verifier": T1 to T6, each refused by name at the
// commit, with the two rules the backup gate needs and the span rule a
// terminator is held to as a port is. A refused commit leaves the
// running tree as it was, so every case starts from the world.
func TestTheTerminatorVerifierRefusesByName(t *testing.T) {
	comp, _ := startVxlan(t)
	second := func(leaves string) string {
		return `{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx2", "resilience-group": "srg-1", ` + leaves + `}}]},
		  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "members": {"member": [
		    {"config": {"user-plane": "up1", "logical-port": ["vx2"]}}, {"config": {"user-plane": "up2", "logical-port": ["vx2"]}}]}}]}}}`
	}
	circuit := func(handover string) string {
		return `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-9"}, "handover": {"config": {` + handover + `}}}]}}}`
	}
	// vxa in srg-1 and vxb in srg-2, each listed by its members, srg-2
	// given the local address local2 in instance.
	pair := func(instance, local1, local2, remote string) string {
		return `{"access": {"vxlan-terminators": {"vxlan-terminator": [
		    {"config": {"name": "vxa", "vni": 600, "resilience-group": "srg-1", "local-address": "` + local1 + `", "remote-address": "` + remote + `"}},
		    {"config": {"name": "vxb", "vni": 600, "resilience-group": "srg-2", "local-address": "` + local2 + `", "remote-address": "` + remote + `"}}]},
		  "resilience-groups": {"resilience-group": [
		    {"config": {"name": "srg-1"}, "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["vxa"]}}, {"config": {"user-plane": "up2", "logical-port": ["vxa"]}}]}},
		    {"config": {"name": "srg-2"}, "members": {"member": [{"config": {"user-plane": "up3", "logical-port": ["vxb"]}}]},
		     "local-addresses": {"local-address": [{"config": {"network-instance": "` + instance + `", "address": "` + local2 + `"}}]}}]}}}`
	}
	for _, c := range []struct{ name, js, want string }{
		{"a multicast remote", terminatorDoc(`"remote-address": "239.1.1.1"`), "vxlan-terminator vx1: remote-address 239.1.1.1 is a multicast address, not a unicast VTEP"},
		{"an IPv6 multicast remote", terminatorDoc(`"remote-address": "ff02::1"`), "remote-address ff02::1 is a multicast address"},
		{"an unspecified remote", terminatorDoc(`"remote-address": "0.0.0.0"`), "remote-address 0.0.0.0 is the unspecified address"},
		{"an unspecified IPv6 remote", terminatorDoc(`"remote-address": "::"`), "remote-address :: is the unspecified address"},
		{"a broadcast remote", terminatorDoc(`"remote-address": "255.255.255.255"`), "remote-address 255.255.255.255 is the limited broadcast address"},
		{"a loopback remote", terminatorDoc(`"remote-address": "127.0.0.1"`), "remote-address 127.0.0.1 is a loopback address"},
		{"a link-local remote", terminatorDoc(`"remote-address": "fe80::1"`), "remote-address fe80::1 is an IPv6 link-local address"},
		{"a multicast local address", terminatorDoc(`"local-address": "224.0.0.5"`), "vxlan-terminator vx1: local-address 224.0.0.5 is a multicast address, not a unicast VTEP"},
		{"T3 one IPv6 decapsulation key", pair("default", "2001:db8::1", "2001:db8::2", "2001:db8::9"),
			"has the same remote-address, vni 600, udp-port 4789 and instance, which is one IPv6 decapsulation key whatever the local address"},
		{"T1 not the group's address", second(`"vni": 7, "local-address": "192.0.2.77", "remote-address": "203.0.113.9"`),
			"vxlan-terminator vx2: local-address 192.0.2.77 is not a local address of resilience-group srg-1"},
		{"T1 the group's address in two instances",
			`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "198.51.100.1"}}]}}]}}}`,
			"vxlan-terminator vx1: local-address 198.51.100.1 is a local address of resilience-group srg-1 in more than one network instance"},
		{"T2 another family", terminatorDoc(`"remote-address": "2001:db8::9"`),
			"vxlan-terminator vx1: remote-address 2001:db8::9 is not of the family of local-address 198.51.100.1"},
		{"T2 the local address", terminatorDoc(`"remote-address": "198.51.100.1"`), "vxlan-terminator vx1: remote-address 198.51.100.1 is the local-address"},
		{"T2 not an address", terminatorDoc(`"remote-address": "1:::2"`), `remote-address: 1:::2 is none of ipv4-address, ipv6-address`},
		{"T3 the same VTEP, VNI and port", second(`"vni": 100, "local-address": "198.51.100.1", "remote-address": "203.0.113.20"`),
			"vxlan-terminator vx2: vxlan-terminator vx1 has the same local-address, vni 100 and udp-port 4789"},
		{"T4 a port's name", `{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "access3", "vni": 9, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]}}}`,
			"vxlan-terminator access3: user-plane up3 has a port of that name"},
		{"T5 no terminator", circuit(`"parent-type": "VXLAN_TERMINATOR"`), "circuit ac-9: parent-type VXLAN_TERMINATOR needs a vxlan-terminator"},
		{"T5 a port too", circuit(`"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1", "port": "access0"`), "circuit ac-9: parent-type VXLAN_TERMINATOR takes no port"},
		{"T5 a port's circuit naming a terminator", circuit(`"parent-type": "PORT", "port": "access0", "vxlan-terminator": "vx1"`),
			"circuit ac-9: vxlan-terminator is the parent of parent-type VXLAN_TERMINATOR only, not of PORT"},
		{"T6 another group's terminator",
			`{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-2"}, "members": {"member": [{"config": {"user-plane": "up3", "logical-port": ["vx1"]}}]}}]}}}`,
			"resilience-group srg-2: member up3 lists vxlan-terminator vx1 of resilience-group srg-1 as a logical-port"},
		{"a member that does not list it",
			`{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx3", "vni": 300, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]}}}`,
			"vxlan-terminator vx3: member up1 of resilience-group srg-1 does not list it as a logical-port"},
		{"tracking a terminator", `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "track-logical-port": true}}]}}}`,
			"vxlan-terminator vx1: resilience-group srg-1 tracks its logical ports"},
		{"a group off the terminator", `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-vx", "resilience-groups": ["srg-2"]}}]}}}`,
			`circuit ac-vx: resilience-group srg-2 does not span port "vx1"`},
		{"an unknown terminator", circuit(`"parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx9"`), "refers to no existing"},
		{"a vni out of range", terminatorDoc(`"vni": 16777216`), "vni"},
		{"an mtu out of range", terminatorDoc(`"mtu": 9001`), "mtu"},
		// VPP's 63-octet interface tag holds "osvbng:vxlan_terminator:" and
		// "osvbng:attachment_circuit:" before the name, so a UP would refuse
		// a longer one at apply; the schema refuses it at commit.
		{"a terminator name over 39 octets", `{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "` + strings.Repeat("t", 40) + `", "vni": 9, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]}}}`,
			"length"},
		{"a circuit id over 37 octets", `{"access": {"circuits": {"circuit": [{"config": {"id": "` + strings.Repeat("c", 38) + `"}}]}}}`, "length"},
		{"E0 a remote and evpn", terminatorDoc(`"evpn": true`), "vxlan-terminator vx1: remote-address 203.0.113.9 and evpn both name the remote"},
		{"E0 no remote at all", `{"access": {"vxlan-terminators": {"vxlan-terminator": [{"config": {"name": "vx3", "vni": 300, "resilience-group": "srg-1", "local-address": "198.51.100.1"}}]}}}`,
			"vxlan-terminator vx3: no remote-address and evpn false"},
		{"E0 an rd without evpn", terminatorDoc(`"evpn-route-distinguisher": "65000:1"`), "vxlan-terminator vx1: the evpn route distinguisher and targets need evpn true"},
		{"E0 a target without evpn", terminatorDoc(`"evpn-import-route-target": ["65000:1"]`), "need evpn true"},
		{"E1 an underlay in a vrf", second(`"vni": 7, "local-address": "198.51.100.1", "evpn": true`),
			"vxlan-terminator vx2: evpn needs its local-address 198.51.100.1 in the default network instance, not blue"},
		{"E2 one vni twice", evpnPair(`"vni": 700`, `"vni": 700, "udp-port": 4790`),
			"vxlan-terminator vx3: vxlan-terminator vx2 learns vni 700 by evpn on user-plane up1 too"},
		{"E3 one rd twice", evpnPair(`"vni": 701, "evpn-route-distinguisher": "65000:9"`, `"vni": 702, "evpn-route-distinguisher": "65000:9"`),
			"vxlan-terminator vx3: vxlan-terminator vx2 has route-distinguisher 65000:9 on user-plane up1 too"},
		{"an rd that is no rd", terminatorDoc(`"evpn-route-distinguisher": "65000"`), "evpn-route-distinguisher"},
		{"E2 a static and a learned IPv6 terminator on one key", `{"access": {"vxlan-terminators": {"vxlan-terminator": [
		    {"config": {"name": "vx2", "vni": 900, "resilience-group": "srg-1", "local-address": "2001:db8::1", "remote-address": "2001:db8::9"}},
		    {"config": {"name": "vx3", "vni": 900, "resilience-group": "srg-1", "local-address": "2001:db8::2", "evpn": true}}]},
		  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"},
		    "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "2001:db8::2"}}]},
		    "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["vx2", "vx3"]}}, {"config": {"user-plane": "up2", "logical-port": ["vx2", "vx3"]}}]}}]}}}`,
			"vxlan-terminator vx3: vxlan-terminator vx2 has vni 900, udp-port 4789 and the instance on user-plane up1, one learned by evpn and one static"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := commit(t, comp.Datastore(), c.js); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}

	// The same VNI on another port is another VTEP key, the circuit may
	// name the terminator's group, and a terminator of the group is a
	// member's logical port beside its ports.
	if err := commit(t, comp.Datastore(), second(`"vni": 100, "udp-port": 4790, "local-address": "198.51.100.1", "remote-address": "203.0.113.20"`)); err != nil {
		t.Fatalf("the same vni on another port: %v", err)
	}
	if err := commit(t, comp.Datastore(), `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-vx", "resilience-groups": ["srg-1"]}}]}}}`); err != nil {
		t.Fatalf("the terminator's group named: %v", err)
	}
	// VPP's IPv4 decap key holds the local address, so two IPv4
	// terminators of one remote, VNI and port on two local addresses are
	// two keys.
	if err := commit(t, comp.Datastore(), pair("blue", "198.51.100.1", "198.51.100.2", "203.0.113.9")); err != nil {
		t.Fatalf("two IPv4 terminators on two local addresses: %v", err)
	}
	// Two learned VNIs on the members, each with its own RD, and one
	// with the stack's RD.
	if err := commit(t, comp.Datastore(), evpnTerminators("vx4", `"vni": 801, "evpn-route-distinguisher": "65000:801", "evpn-import-route-target": ["65000:1", "65000:2"]`,
		"vx5", `"vni": 802, "evpn-export-route-target": ["65000:3"]`)); err != nil {
		t.Fatalf("two learned vnis: %v", err)
	}
}

// EVPN-8, ADR 0091 point 4: each member's report of a terminator is its
// state/members/member: the remote in force, what EVPN learned, and why
// it forwards to none; a member that does not report it has no entry.
func TestATerminatorsMembersStateIsTheirReports(t *testing.T) {
	comp, p := startVxlan(t)
	waitFor(t, "converged", comp.Converged)
	// A member whose report names only another terminator, and one that
	// has not reported: no member of vx1 has state, so it has no list.
	p.reportStatus("up1", &upv1.StatusReport{VxlanTerminators: []*upv1.VxlanTerminatorStatus{{Id: "vx-other"}}})
	waitFor(t, "placed", func() bool { return p.terminator("up1", "vx1") != nil && p.terminator("up2", "vx1") != nil })
	none, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/state")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := none.Get(config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/state/members")); err == nil {
		t.Fatal("members of a terminator no member reports")
	}
	p.reportStatus("up1", &upv1.StatusReport{VxlanTerminators: []*upv1.VxlanTerminatorStatus{{Id: "vx1", RemoteAddress: "203.0.113.9",
		LearnedRemoteAddresses: []string{"203.0.113.9"}}}})
	p.reportStatus("up2", &upv1.StatusReport{VxlanTerminators: []*upv1.VxlanTerminatorStatus{{Id: "vx1",
		LearnedRemoteAddresses: []string{"203.0.113.9", "203.0.113.10"}, Detail: "2 remotes learned, forwarding to none"}}})
	// A read of the terminator's state alone, the subtree an operator's
	// get assembles, holds the members too.
	waitFor(t, "placed", func() bool { return p.terminator("up1", "vx1") != nil && p.terminator("up2", "vx1") != nil })
	tree, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/state")})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) []string {
		n, err := tree.Get(config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/state/members/" + p))
		if err != nil {
			return nil
		}
		if vals := n.Values(); len(vals) > 0 {
			return vals
		}
		return []string{n.Lexical()}
	}
	for p, want := range map[string][]string{
		"member[user-plane=up1]/state/remote-address":         {"203.0.113.9"},
		"member[user-plane=up1]/state/learned-remote-address": {"203.0.113.9"},
		"member[user-plane=up1]/state/detail":                 nil,
		"member[user-plane=up2]/state/remote-address":         nil,
		"member[user-plane=up2]/state/learned-remote-address": {"203.0.113.10", "203.0.113.9"},
		"member[user-plane=up2]/state/detail":                 {"2 remotes learned, forwarding to none"},
		"member[user-plane=up3]/state/user-plane":             nil,
	} {
		got := leaf(p)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

// evpnPair is vx2 and vx3 learned by EVPN, as evpnTerminators.
func evpnPair(vx2, vx3 string) string { return evpnTerminators("vx2", vx2, "vx3", vx3) }

// evpnTerminators is two terminators learned by EVPN on srg-1's
// default-instance address, both listed by up1 and up2, each with the
// leaves given.
func evpnTerminators(a, aLeaves, b, bLeaves string) string {
	return `{"access": {"vxlan-terminators": {"vxlan-terminator": [
	    {"config": {"name": "` + a + `", "resilience-group": "srg-1", "local-address": "2001:db8::1", "evpn": true, ` + aLeaves + `}},
	    {"config": {"name": "` + b + `", "resilience-group": "srg-1", "local-address": "2001:db8::1", "evpn": true, ` + bLeaves + `}}]},
	  "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1"}, "members": {"member": [
	    {"config": {"user-plane": "up1", "logical-port": ["` + a + `", "` + b + `"]}}, {"config": {"user-plane": "up2", "logical-port": ["` + a + `", "` + b + `"]}}]}}]}}}`
}

// ADR 0091 points 3 and 4 and its amendment of 2026-12-07; design/
// vxlan.md "The contract (v0.17)": a terminator turned to EVPN keeps its
// tunnel (one upsert, no delete), leaves with no remote and its VNI's
// RD and targets, and a member that advertises TRANSPORT_VXLAN without
// vxlan_evpn gets neither it nor its circuits, named.
func TestATerminatorLearnedByEvpnIsPlacedWithItsRDAndTargets(t *testing.T) {
	comp, p := startVxlan(t)
	waitFor(t, "placed", func() bool { return p.circuit("up2", "ac-vx") != nil })
	waitFor(t, "converged", comp.Converged)
	// To the IPv6 address in the default instance first (E1), a change
	// of family acknowledged as any is.
	if err := commitAck(t, comp.Datastore(), terminatorDoc(`"local-address": "2001:db8::1", "remote-address": "2001:db8::9"`), config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "converged", comp.Converged)
	mark := p.batchCount()
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		if err := tree.Delete(config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/remote-address")); err != nil {
			return err
		}
		v, err := config.DecodeJSON([]byte(terminatorDoc(`"evpn": true, "evpn-route-distinguisher": "192.0.2.1:101",
		    "evpn-import-route-target": ["65000:999"], "evpn-export-route-target": ["65000:999", "65000:1000"]`)))
		if err != nil {
			return err
		}
		return tree.MergeJSON(config.Path{}, v, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	learned := func(vt *upv1.VxlanTerminator) bool {
		ev := vt.GetEvpn()
		return vt.GetRemoteAddress() == "" && ev.GetRouteDistinguisher() == "192.0.2.1:101" &&
			slices.Equal(ev.GetImportRouteTargets(), []string{"65000:999"}) &&
			slices.Equal(ev.GetExportRouteTargets(), []string{"65000:1000", "65000:999"}) // a leaf-list is held sorted
	}
	waitFor(t, "learned by evpn on both", func() bool { return learned(p.terminator("up1", "vx1")) && learned(p.terminator("up2", "vx1")) })
	waitFor(t, "converged", comp.Converged)
	for _, b := range p.batchesSince(mark) {
		if len(b.dels) != 0 {
			t.Fatalf("%s: turning to evpn deleted %v", b.up, b.dels)
		}
	}

	tree, _ := comp.Datastore().Running()
	ipoe := []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE}
	vxlan := []upv1.Transport{upv1.Transport_TRANSPORT_VXLAN}
	own := newFakePlacer()
	own.hellos["up1"] = &upv1.Capabilities{AccessTechnologies: ipoe, Transports: vxlan, VxlanEvpn: true}
	own.hellos["up2"] = &upv1.Capabilities{AccessTechnologies: ipoe, Transports: vxlan}
	_, err = (&reconciler{placer: own}).Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "vxlan-terminator vx1: user-plane up2 of resilience-group srg-1 does not advertise vxlan_evpn") {
		t.Fatalf("want the refusal by name, got %v", err)
	}
	if own.terminator("up2", "vx1") != nil || own.circuit("up2", "ac-vx") != nil || own.terminator("up1", "vx1") == nil {
		t.Fatal("the member without vxlan_evpn was given the terminator, or the one with it was not")
	}
}

// The impact classes (CFG-45; design/vxlan.md "Change"): a terminator's
// group is disruptive, the terminator and its circuits moved to other
// members; its key, remote and MTU change in place; a circuit's
// terminator is its handover.
func TestTerminatorImpactClasses(t *testing.T) {
	for path, want := range map[string]config.Impact{
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/vni":              config.Hitless,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/local-address":    config.Hitless,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/udp-port":         config.Hitless,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/resilience-group": config.EntityDisruptive,
		"/access/circuits/circuit[id=ac-vx]/handover/config/vxlan-terminator":          config.EntityDisruptive,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/remote-address":   config.Hitless,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/mtu":              config.Hitless,
		"/access/vxlan-terminators/vxlan-terminator[name=vx1]":                         config.Hitless,
	} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath(path), Op: config.ChangeUpdate}); impact != want {
			t.Errorf("%s classified %v, want %v", path, impact, want)
		}
	}
	// An address of the other family is a new tunnel the UP refuses
	// under circuits, so it asks for the acknowledgement with the reason;
	// one of the same family is changed in place.
	for _, c := range []struct {
		leaf, old, new string
		want           config.Impact
	}{
		{"local-address", "198.51.100.1", "2001:db8::1", config.EntityDisruptive},
		{"remote-address", "2001:db8::9", "203.0.113.9", config.EntityDisruptive},
		{"local-address", "198.51.100.1", "198.51.100.2", config.Hitless},
		{"remote-address", "2001:db8::9", "2001:db8::10", config.Hitless},
	} {
		path := config.MustParsePath("/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/" + c.leaf)
		impact, what := classify(config.Change{Path: path, Op: config.ChangeUpdate, Old: c.old, New: c.new})
		if impact != c.want {
			t.Errorf("%s %s to %s classified %v, want %v", c.leaf, c.old, c.new, impact, c.want)
		}
		if c.want == config.EntityDisruptive && !strings.Contains(what, "vxlan terminator vx1: a change of address family is a new tunnel, which a user plane refuses while circuits ride the terminator; remove its circuits first") {
			t.Errorf("%s: the reason %q", c.leaf, what)
		}
	}
}

// ADR 0066 point 3, ADR 0038 point 9; design/vxlan.md "The UP": a
// member reports a terminator's state under its name in the per
// logical port status a port's is in, and the CP reads it as a port's:
// a member whose terminator is not reported up is not ready for the
// group, and the active member reporting it down is the trigger of
// promote-on-port-down (TR-459 4.4.7). Nothing asks that a logical
// port name a DataplanePort.
func TestATerminatorIsReportedAndReadAsALogicalPort(t *testing.T) {
	comp, p := startVxlan(t)
	ds := comp.Datastore()
	waitFor(t, "placed", func() bool { return p.srg("up2", "srg-1") != nil })
	ports := []string{"access0", "vx1"}
	backup := map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_BACKUP}
	if why := notReady(report(backup, map[string]bool{"access0": true}), ports, "srg-1"); why != "logical port access0,vx1 not reported up" {
		t.Fatalf("a terminator not reported: %q", why)
	}
	if why := notReady(report(backup, map[string]bool{"access0": true, "vx1": true}), ports, "srg-1"); why != "" {
		t.Fatalf("a terminator reported up: %q", why)
	}

	statuses := fakeStatuses{}
	prom := NewPromoter(slog.Default(), ds, statuses, nil)
	deliver := func(up string, r *upv1.StatusReport) {
		statuses[up] = r
		prom.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: up, At: time.Now(), Msg: r})
	}
	deliver("up2", report(backup, map[string]bool{"access0": true, "vx1": true}))
	deliver("up1", report(map[string]upv1.SrgStatus_OperationalState{"srg-1": upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}, map[string]bool{"access0": true, "vx1": false}))
	if am := activeMember(t, ds); am != "up2" {
		t.Fatalf("the active member's terminator down promoted nobody: active-member %s", am)
	}
	if msg := lastMessage(ds); !strings.Contains(msg, "up1 reported vx1 link down") {
		t.Fatalf("promotion generation %q", msg)
	}
}

// ParentMTUs: a terminator's mtu on every member of its group beside
// the ports' MTUs, the default 1500 when its leaf is unset.
func TestParentMTUs(t *testing.T) {
	comp, _ := startVxlan(t)
	tree, _ := comp.Datastore().Running()
	mtus, err := ParentMTUs(tree)
	if err != nil {
		t.Fatal(err)
	}
	if mtus["vx1"]["up1"] != 1500 || mtus["vx1"]["up2"] != 1500 || len(mtus["vx1"]) != 2 || mtus["access0"]["up1"] != 1500 || mtus["access3"]["up3"] != 1500 {
		t.Fatalf("%v", mtus)
	}
}

// A terminator's address is an ipv6-address or ipv4-address to the
// schema, which admits the characters alone: text that is no address
// is refused by the leaf's name.
func TestAVtepAddressThatDoesNotParseIsRefusedByName(t *testing.T) {
	_, err := vtepAddress("vxlan-terminator vx9", "remote-address", "1:::2")
	if err == nil || err.Error() != `vxlan-terminator vx9: remote-address "1:::2" is not an address` {
		t.Fatalf("err %v", err)
	}
}
