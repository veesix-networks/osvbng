// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// tunnelParent stands in for osvbng-l2tp, which imports this module and
// so cannot be loaded by this package's tests: the L2TP handover
// parent and the leaves ADR 0075 point 8 augments onto the handover,
// under the names and in the places the real module has them (the
// instance and the setup pair in the handover's config, the peers
// beside the tags). It registers no verifier, so what the reconciler
// does with a tunnel group no verifier held is reachable here.
const tunnelParent = `module osvbng-test-l2tp { yang-version 1.1; namespace "urn:v6n:osvbng:test-l2tp"; prefix osvbng-tl;
  import osvbng-extensions { prefix osvbng; } import osvbng-types { prefix vt; } import osvbng-access { prefix osvbng-acc; }
  organization "t"; contact "t"; description "An L2TP handover parent."; osvbng:version "0.1.0";
  revision 2026-12-05 { description "t"; reference "t"; }
  identity L2TP { base osvbng-acc:HANDOVER_PARENT; description "A tunnel group."; }
  grouping tunnel-group-config { description "The tunnel group's instance and setup limit.";
    leaf network-instance { type vt:name; description "The instance."; }
    leaf setup-rate { type uint32; description "The rate."; }
    leaf setup-burst { type uint32; description "The burst."; } }
  grouping peer-config { description "One peer.";
    leaf prefix { type union { type vt:ipv4-prefix; type vt:ipv6-prefix; } description "The prefix."; } }
  augment "/osvbng-acc:access/osvbng-acc:circuits/osvbng-acc:circuit/osvbng-acc:handover/osvbng-acc:config" {
    description "The tunnel group's leaves."; uses tunnel-group-config; }
  augment "/osvbng-acc:access/osvbng-acc:circuits/osvbng-acc:circuit/osvbng-acc:handover/osvbng-acc:state" {
    description "The applied leaves."; uses tunnel-group-config; }
  augment "/osvbng-acc:access/osvbng-acc:circuits/osvbng-acc:circuit/osvbng-acc:handover" {
    description "The allowed peers.";
    container peers { description "The peers.";
      list peer { key "prefix"; description "One peer.";
        leaf prefix { type leafref { path "../config/prefix"; } description "The prefix."; }
        container config { description "The peer."; uses peer-config; }
        container state { config false; description "The applied peer."; uses peer-config; } } }
  } }`

// Two UPs, the default instance and the VRF blue, the port group
// srg-1 with its circuit, and the group lns, which no member lists a
// logical port for (ADR 0069 point 8) and which owns an address of
// each family in the default instance and one in blue.
const lnsWorld = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}},
    {"config": {"name": "blue", "type": "L3VRF"}}]},
  "access": {
    "circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"]}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
      {"config": {"name": "lns", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1"}}, {"config": {"user-plane": "up2"}}]},
       "local-addresses": {"local-address": [
         {"config": {"network-instance": "default", "address": "192.0.2.1"}},
         {"config": {"network-instance": "default", "address": "2001:db8::1"}},
         {"config": {"network-instance": "blue", "address": "198.51.100.1"}}]}}]}
  }}`

// tunnelGroup is a document that sets the circuit tg-1 as a tunnel
// group of the group lns with the given handover config leaves and
// peer prefixes.
func tunnelGroup(handover string, peers ...string) string {
	entries := make([]string, len(peers))
	for i, p := range peers {
		entries[i] = `{"config": {"prefix": "` + p + `"}}`
	}
	return `{"access": {"circuits": {"circuit": [{"config": {"id": "tg-1", "resilience-groups": ["lns"]},
	  "handover": {"config": {"parent-type": "osvbng-test-l2tp:L2TP", ` + handover + `}, "peers": {"peer": [` + strings.Join(entries, ",") + `]}}}]}}}`
}

func startTunnelGroups(t *testing.T) (*config.Component, *fakePlacer) {
	t.Helper()
	comp, p := start(t, config.Registration{Component: "test-l2tp", Modules: []config.Module{{Name: "osvbng-test-l2tp", YANG: tunnelParent}}})
	if err := commit(t, comp.Datastore(), lnsWorld); err != nil {
		t.Fatal(err)
	}
	return comp, p
}

// L2TP-TR-12, ADR 0073 point 4, ADR 0069 points 1, 3 and 4: an LNS
// tunnel group's circuit is an AttachmentCircuit whose transport is
// the L2tpTransport, on every member of its one group whatever the
// member's requested state, with no port and no tags: the handover's
// instance as the Vrf id (empty for the default), the group's local
// address in that instance of the peers' family, the peers and the
// setup limit as the tree holds them. A change of the handover's
// augmented leaves is one upsert of the same circuit, and a circuit
// taken out of the tree leaves both members.
func TestATunnelGroupsCircuitIsPlacedOnEveryMemberOfItsGroup(t *testing.T) {
	comp, p := startTunnelGroups(t)
	if err := commit(t, comp.Datastore(), tunnelGroup(`"network-instance": "blue", "setup-rate": 50, "setup-burst": 100`, "203.0.113.0/24", "203.0.113.77/32")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tunnel group on both members", func() bool { return p.circuit("up1", "tg-1") != nil && p.circuit("up2", "tg-1") != nil })
	if p.srg("up1", "lns").GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE || p.srg("up2", "lns").GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatalf("the group's states: up1 %v, up2 %v", p.srg("up1", "lns").GetRequestedState(), p.srg("up2", "lns").GetRequestedState())
	}
	for _, up := range []string{"up1", "up2"} {
		ac := p.circuit(up, "tg-1")
		tr := ac.GetL2Tp()
		if tr == nil || ac.GetHandover() != nil || !ac.GetEnabled() || len(ac.GetPuntProtocols()) != 0 {
			t.Fatalf("%s: circuit %v", up, ac)
		}
		if tr.GetNetworkInstance() != "blue" || tr.GetLocalAddress() != "198.51.100.1" || tr.GetSetupRate() != 50 || tr.GetSetupBurst() != 100 ||
			len(tr.GetPeers()) != 2 || tr.GetPeers()[0] != "203.0.113.0/24" || tr.GetPeers()[1] != "203.0.113.77/32" {
			t.Fatalf("%s: transport %v", up, tr)
		}
	}
	waitFor(t, "converged", comp.Converged)

	// The default instance is the empty Vrf id, an IPv6 peer takes the
	// group's IPv6 address there, and no setup pair is no limit.
	_, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=tg-1]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tunnel group gone from both", func() bool { return p.circuit("up1", "tg-1") == nil && p.circuit("up2", "tg-1") == nil })
	if p.circuit("up1", "ac-1") == nil || p.circuit("up2", "ac-1") == nil {
		t.Fatal("the port's circuit left with the tunnel group")
	}
	if err := commit(t, comp.Datastore(), tunnelGroup(`"network-instance": "default"`, "2001:db8:ffff::/48")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the IPv6 tunnel group on both members", func() bool { return p.circuit("up1", "tg-1") != nil && p.circuit("up2", "tg-1") != nil })
	for _, up := range []string{"up1", "up2"} {
		tr := p.circuit(up, "tg-1").GetL2Tp()
		if tr.GetNetworkInstance() != "" || tr.GetLocalAddress() != "2001:db8::1" || tr.GetSetupRate() != 0 || tr.GetSetupBurst() != 0 ||
			len(tr.GetPeers()) != 1 || tr.GetPeers()[0] != "2001:db8:ffff::/48" {
			t.Fatalf("%s: transport %v", up, tr)
		}
	}

	// An IPv4 peer in place of the IPv6 one, in one commit, changes
	// the circuit where it stands.
	v4, err := config.DecodeJSON([]byte(tunnelGroup(`"network-instance": "default", "setup-rate": 10, "setup-burst": 20`, "203.0.113.0/24")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		if err := tree.Delete(config.MustParsePath("/access/circuits/circuit[id=tg-1]/handover/peers")); err != nil {
			return err
		}
		return tree.MergeJSON(config.Path{}, v4, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the changed tunnel group on both members", func() bool {
		for _, up := range []string{"up1", "up2"} {
			tr := p.circuit(up, "tg-1").GetL2Tp()
			if tr.GetLocalAddress() != "192.0.2.1" || tr.GetSetupRate() != 10 || tr.GetSetupBurst() != 20 || len(tr.GetPeers()) != 1 {
				return false
			}
		}
		return true
	})
	waitFor(t, "converged", comp.Converged)
}

// ADR 0069 point 8: a group none of whose members lists a logical
// port is accepted and reaches every member as an Srg with no logical
// ports; it moves by the operator's commit, in the order every group
// moves (TR-459 4.5.47.2); track-logical-port is refused for it, there
// being no link to track; and a port's circuit cannot name it, since
// it spans no port (TR-459 6.7.6).
func TestAGroupWithNoLogicalPortMovesByTheCpsRequestAlone(t *testing.T) {
	comp, p := startTunnelGroups(t)
	waitFor(t, "the group on both members", func() bool { return p.srg("up1", "lns") != nil && p.srg("up2", "lns") != nil })
	for _, up := range []string{"up1", "up2"} {
		if s := p.srg(up, "lns"); len(s.GetLogicalPorts()) != 0 || len(s.GetLocalAddresses()) != 3 {
			t.Fatalf("%s: group %v", up, s)
		}
	}
	waitFor(t, "converged", comp.Converged)

	err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "lns", "track-logical-port": true}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), `track-logical-port allows one logical port per member, user-plane "up1" has 0`) {
		t.Fatalf("tracking with no logical port: %v", err)
	}
	err = commit(t, comp.Datastore(), `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "resilience-groups": ["lns"]}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), "resilience-group lns does not span port") {
		t.Fatalf("a port's circuit naming the group: %v", err)
	}

	p.report("up1", "lns", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	p.report("up2", "lns", upv1.SrgStatus_OPERATIONAL_STATE_BACKUP)
	if err := commit(t, comp.Datastore(), `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "lns", "active-member": "up2"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new member requested active", func() bool {
		return p.srg("up2", "lns").GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
	})
	p.report("up2", "lns", upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE)
	waitFor(t, "the old member demoted", func() bool {
		return p.srg("up1", "lns").GetRequestedState() == upv1.Srg_REQUESTED_STATE_BACKUP
	})
	waitFor(t, "converged after the switchover", comp.Converged)
}

// Rule 8a: a tunnel group the entity cannot be built for is placed on
// no user plane and the reconcile fails with the circuit and the
// reason, while everything else is placed. One with peers of both
// families is such a circuit although the tree allows it (ADR 0075
// point 12): the L2tpTransport carries one local address.
func TestATunnelGroupThatCannotBeRenderedIsRefusedByName(t *testing.T) {
	comp, _ := startTunnelGroups(t)
	if err := commit(t, comp.Datastore(), tunnelGroup(`"network-instance": "default"`, "203.0.113.0/24", "2001:db8:ffff::/48")); err != nil {
		t.Fatal(err)
	}
	tree, _ := comp.Datastore().Running()
	own := newFakePlacer()
	n, err := (&reconciler{placer: own}).Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "circuit tg-1: an L2TP tunnel group has IPv4 and IPv6 peers") {
		t.Fatalf("a tunnel group of both families: applied %d, %v", n, err)
	}
	if own.circuit("up1", "tg-1") != nil || own.circuit("up2", "tg-1") != nil {
		t.Fatal("the refused tunnel group was placed")
	}
	if own.circuit("up1", "ac-1") == nil || own.srg("up2", "lns") == nil {
		t.Fatal("the refusal kept the rest of the tree from its user planes")
	}

	locals := map[string][]*upv1.SrgLocalAddress{"lns": {{Address: "192.0.2.1"}, {Address: "198.51.100.1", NetworkInstance: "blue"}}}
	circuit := func(instance string, groups []string, peers ...string) circuitConfig {
		var c circuitConfig
		c.Config.ID, c.Config.ResilienceGroups = "tg-9", groups
		c.Handover.Config.ParentType, c.Handover.Config.NetworkInstance = parentL2TP, instance
		for _, prefix := range peers {
			c.Handover.Peers.Peer = append(c.Handover.Peers.Peer, struct {
				Config struct {
					Prefix string `json:"prefix"`
				} `json:"config"`
			}{})
			c.Handover.Peers.Peer[len(c.Handover.Peers.Peer)-1].Config.Prefix = prefix
		}
		return c
	}
	for name, tc := range map[string]struct {
		c    circuitConfig
		want string
	}{
		"no group":            {circuit("default", nil, "203.0.113.0/24"), "its one resilience group, it names 0"},
		"two groups":          {circuit("default", []string{"lns", "srg-1"}, "203.0.113.0/24"), "its one resilience group, it names 2"},
		"no instance":         {circuit("", []string{"lns"}, "203.0.113.0/24"), "has no handover network-instance"},
		"not a prefix":        {circuit("default", []string{"lns"}, "203.0.113.7"), `peer "203.0.113.7" is not a prefix`},
		"no peer":             {circuit("default", []string{"lns"}), "has no peer"},
		"no address there":    {circuit("green", []string{"lns"}, "203.0.113.0/24"), "resilience-group lns has no local address of its peers' family in network-instance green"},
		"no address of ipv6":  {circuit("blue", []string{"lns"}, "2001:db8:ffff::/48"), "resilience-group lns has no local address of its peers' family in network-instance blue"},
		"a group with none":   {circuit("default", []string{"srg-1"}, "203.0.113.0/24"), "resilience-group srg-1 has no local address"},
		"the default's is v4": {circuit("default", []string{"lns"}, "2001:db8:ffff::/48"), "no local address of its peers' family in network-instance default"},
	} {
		group, tr, err := tunnelGroupTransport(tc.c, locals, "default")
		if err == nil || !strings.Contains(err.Error(), "circuit tg-9: an L2TP tunnel group") || !strings.Contains(err.Error(), tc.want) || group != "" || tr != nil {
			t.Errorf("%s: group %q, transport %v, %v", name, group, tr, err)
		}
	}
}

// L2TP-TR-5, L2TP-TR-16, ADR 0087 point 8. The ledger's name says a
// core interface: there is no leaf to list a punt protocol on a core
// interface in this tree, so the one place L2TP could be listed is a
// circuit's punt-protocol, and the proof is the schema's refusal
// there. L2TP is no PUNT_PROTOCOL identity of this module, and the
// handover parent of the same name that another module derives is not
// one either, so a commit that lists it is refused whichever module
// it is named in; nothing renders the contract's PUNT_PROTOCOL_L2TP.
// The protocols a circuit does punt are taken as before.
func TestACoreInterfaceThatListsL2tpIsRefused(t *testing.T) {
	comp, p := startTunnelGroups(t)
	punts := func(protocols string) string {
		return `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "punt-protocol": [` + protocols + `]}}]}}}`
	}
	for _, name := range []string{`"L2TP"`, `"osvbng-access:L2TP"`, `"osvbng-test-l2tp:L2TP"`, `"DHCPV4", "L2TP"`} {
		if err := commit(t, comp.Datastore(), punts(name)); err == nil || !strings.Contains(err.Error(), "identity") {
			t.Errorf("punt-protocol %s: want the schema's refusal, got %v", name, err)
		}
	}
	if _, ok := puntByName["L2TP"]; ok {
		t.Error("L2TP is still rendered as a punt protocol")
	}
	if err := commit(t, comp.Datastore(), punts(`"DHCPV4", "PPPOE_DISCOVERY", "PPPOE_SESSION"`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the circuit's punts", func() bool { return len(p.circuit("up1", "ac-1").GetPuntProtocols()) == 3 })
	for _, pp := range p.circuit("up1", "ac-1").GetPuntProtocols() {
		if pp == upv1.PuntProtocol_PUNT_PROTOCOL_L2TP {
			t.Error("the circuit punts L2TP")
		}
	}
}
