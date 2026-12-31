// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package access owns the access root of the configuration tree
// (context/design/access-handover-and-srg.md, ADR 0028, ADR 0030
// shape): circuits as composed handovers on the logical ports of
// user-planes, and the logical port resilience groups of TR-459
// 4.4.9. Its reconciler renders the running tree into
// AttachmentCircuit, Srg and VxlanTerminator entities (vxlan.go) and
// places them on the UPs that hold the parents (ADR 0029 placement),
// and runs the CP-managed switchover procedure (4.5.47.2) when a
// group's active member changes.
//
// Resilience contract (rule 10): a circuit on a group's logical ports
// is placed on every member, and so is an LNS tunnel group's circuit,
// which has no port and names its one group (ADR 0069 points 1 and 4,
// tunnelGroupTransport); the Srg is placed per member with that
// member's requested state; a switchover flips requested states and
// reinstalls nothing. All of it is configuration in the datastore, so
// it survives CP failover; operational states are re-reported by the
// members on re-association.
package access

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-access.yang
var accessYANG string

// Module is the access YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-access", YANG: accessYANG}

// Placer is what the reconciler renders into: the shard's placed
// desired state per UP (cp.Server).
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	PlacedUPs() []string
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	// SrgOperational is what a member last reported for a group; the
	// switchover waits on it (4.5.47.2).
	SrgOperational(logicalUP, srgID string) (upv1.SrgStatus_OperationalState, bool)
}

// Registration is what main hands the config component. The members'
// state provider needs the server's memory (StateSource); a Placer
// that is not one, a test's fake, registers none.
func Registration(p Placer) config.Registration {
	var state []config.StateProvider
	rec := &reconciler{placer: p}
	if src, ok := p.(StateSource); ok {
		state = []config.StateProvider{membersProvider{src: src}}
		rec.src = src
	}
	return config.Registration{
		Component: "access",
		Modules:   []config.Module{Module},
		State:     state,
		Verifiers: map[string]config.Verifier{
			"access-port":                    verifyPorts,
			"active-member":                  verifyActiveMembers,
			"track-logical-port":             verifyTracking,
			"group-port-mtu":                 verifyGroupMTU,
			"unnumbered-interface":           verifyUnnumbered,
			"gateway-ipv6-address":           verifyGateways6,
			"advertised-prefix":              verifyAdvertisedPrefixes,
			"resilience-group-local-address": verifyLocalAddresses,
			"circuit-resilience-groups":      verifyCircuitGroups,
			"circuit-in-a-group":             verifyCircuitsGrouped,
			"vxlan-terminator":               verifyTerminators,
		},
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{rec},
	}
}

// The running tree's access subtree, as RFC 7951 JSON decodes it in
// the ADR 0030 shape; identities arrive without their module prefix.
type accessConfig struct {
	VxlanTerminators struct {
		VxlanTerminator []terminatorConfig `json:"vxlan-terminator"`
	} `json:"vxlan-terminators"`
	Circuits struct {
		Circuit []circuitConfig `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []groupConfig `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type circuitConfig struct {
	Config struct {
		ID                  string   `json:"id"`
		Description         string   `json:"description"`
		Enabled             *bool    `json:"enabled"`
		UnnumberedInterface string   `json:"unnumbered-interface"`
		PuntProtocol        []string `json:"punt-protocol"`
		// ResilienceGroups is the circuit's candidate set (ADR 0065
		// point 2); empty is every group whose ports carry its port.
		ResilienceGroups []string `json:"resilience-groups"`
	} `json:"config"`
	Handover struct {
		Config struct {
			ParentType      string `json:"parent-type"`
			Port            string `json:"port"`
			VxlanTerminator string `json:"vxlan-terminator"`
			// What the module of an L2TP parent augments onto the
			// handover (ADR 0075 point 8), read by name as circuitRAs
			// reads the ipoe binding: the l2tp package imports this
			// one's module, so it cannot be imported here.
			NetworkInstance string `json:"network-instance"`
			SetupRate       uint32 `json:"setup-rate"`
			SetupBurst      uint32 `json:"setup-burst"`
		} `json:"config"`
		Tags struct {
			Tag []tagConfig `json:"tag"`
		} `json:"tags"`
		Peers struct {
			Peer []struct {
				Config struct {
					Prefix string `json:"prefix"`
				} `json:"config"`
			} `json:"peer"`
		} `json:"peers"`
	} `json:"handover"`
}

// parentL2TP is the HANDOVER_PARENT identity of an LNS tunnel group as
// a decoded parent-type (ADR 0071 point 2). The identity is osvbng-l2tp's
// and arrives without its module prefix.
const parentL2TP = "L2TP"

type tagConfig struct {
	Config struct {
		Position uint8  `json:"position"`
		Vid      uint32 `json:"vid"`
		Any      bool   `json:"any"`
		Tpid     string `json:"tpid"`
		// VidLast is osvbng-l2gw's augment (ADR 0091's amendment for osvbng
		// #634, point 1): the last S-VLAN of an L2GW circuit's outer
		// range, which that module's verifier holds to such a circuit.
		VidLast uint32 `json:"vid-last"`
	} `json:"config"`
}

type groupConfig struct {
	Config struct {
		Name               string   `json:"name"`
		VirtualMac         string   `json:"virtual-mac"`
		GatewayIpv4Address []string `json:"gateway-ipv4-address"`
		GatewayIpv6Address []string `json:"gateway-ipv6-address"`
		ActiveMember       string   `json:"active-member"`
		// Placement is who chooses ActiveMember (ADR 0065 point 6):
		// PINNED (and absent) the operator, BALANCED the Balancer.
		Placement           string `json:"placement"`
		OverlapSwitchover   bool   `json:"overlap-switchover"`
		AdvertiseWhenBackup bool   `json:"advertise-when-backup"`
		// SubscriberRoutes hands the group's session routes to the
		// members' routing stacks (ADR 0118).
		SubscriberRoutes bool `json:"subscriber-routes"`
		// PromoteOnPortDown is the CP's policy on the active member
		// reporting its port down (ADR 0038 point 9), acted on by the
		// Promoter; TrackLogicalPort hands the decision to the members
		// (TR-459 4.4.7, 4.5.47.3).
		PromoteOnPortDown bool `json:"promote-on-port-down"`
		// PromoteOnMemberLoss is the CP's policy on the active member's
		// association declared down (ADR 0046 point 2), acted on by the
		// Promoter's OnUpLost.
		PromoteOnMemberLoss bool `json:"promote-on-member-loss"`
		// PromoteOnIsolation is the CP's policy on the serving member
		// reporting the group DOWN with its ports up, its core lost
		// (ADR 0067 point 2; TR-459 4.4.5 trigger 7), acted on by the
		// Promoter.
		PromoteOnIsolation bool `json:"promote-on-isolation"`
		TrackLogicalPort   bool `json:"track-logical-port"`
	} `json:"config"`
	Members struct {
		Member []struct {
			Config struct {
				UserPlane   string   `json:"user-plane"`
				LogicalPort []string `json:"logical-port"`
			} `json:"config"`
		} `json:"member"`
	} `json:"members"`
	// AdvertisedPrefixes is the operator's list beside the pools' (ADR
	// 0062 point 13, vbng #458): advertised per state, never
	// blackholed.
	AdvertisedPrefixes struct {
		Prefix []struct {
			Config struct {
				NetworkInstance string `json:"network-instance"`
				Prefix          string `json:"prefix"`
				ActivePolicy    string `json:"active-policy"`
				BackupPolicy    string `json:"backup-policy"`
			} `json:"config"`
		} `json:"prefix"`
	} `json:"advertised-prefixes"`
	// LocalAddresses is the addresses every member of the group owns
	// (ADR 0069 point 2): held whatever the state, advertised by it.
	LocalAddresses struct {
		LocalAddress []struct {
			Config struct {
				NetworkInstance     string `json:"network-instance"`
				Address             string `json:"address"`
				AdvertiseWhenBackup bool   `json:"advertise-when-backup"`
				ActivePolicy        string `json:"active-policy"`
				BackupPolicy        string `json:"backup-policy"`
			} `json:"config"`
		} `json:"local-address"`
	} `json:"local-addresses"`
}

var accessPath = config.MustParsePath("/access")

// The pools, read by path for the prefixes a group advertises
// (TR-459 6.7.7; ADR 0038 point 4): the Srg is this package's entity,
// and the ipam package cannot be imported here because its tests
// import access.
type poolEntry struct {
	Config struct {
		Name            string `json:"name"`
		Prefix          string `json:"prefix"`
		NetworkInstance string `json:"network-instance"`
		ResilienceGroup string `json:"resilience-group"`
		ActivePolicy    string `json:"active-policy"`
		BackupPolicy    string `json:"backup-policy"`
	} `json:"config"`
}

// The three pool kinds (ADR 0040 point 7): a group advertises the
// prefixes of every kind bound to it, FRR rendering an IPv6 prefix
// into the ipv6 unicast family (ADR 0038).
type poolsConfig struct {
	Ipv4Pools struct {
		Ipv4Pool []poolEntry `json:"ipv4-pool"`
	} `json:"ipv4-pools"`
	Ipv6Pools struct {
		Ipv6Pool []poolEntry `json:"ipv6-pool"`
	} `json:"ipv6-pools"`
	PdPools struct {
		PdPool []poolEntry `json:"pd-pool"`
	} `json:"pd-pools"`
}

var poolsPath = config.MustParsePath("/subscriber-management")

// decode reads the access subtree; an absent subtree is an empty
// configuration, not an error.
func decode(t *config.Tree) (accessConfig, error) {
	var cfg accessConfig
	v, err := t.EncodeJSON(accessPath, false, true)
	if errors.Is(err, config.ErrNoNode) {
		return cfg, nil
	}
	if err != nil { // covskip: the only EncodeJSON failure on a schema path is the absent node handled above
		return cfg, err
	}
	raw, err := json.Marshal(v)
	if err != nil { // covskip: a value the tree encoded always marshals back to JSON
		return cfg, err
	}
	return cfg, json.Unmarshal(raw, &cfg)
}

// verifyPorts (osvbng:validate "access-port"): a PORT parent names a
// port some user-plane holds, and a tag stack is well formed (any on
// the innermost tag only, a vid or any per tag).
func verifyPorts(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	// A port's outer type beside 0x8100, and the circuit that said it.
	type outer struct{ tpid, circuit string }
	outers := map[string]outer{}
	for _, c := range cfg.Circuits.Circuit {
		id, h := c.Config.ID, c.Handover.Config
		if h.ParentType == "PORT" && len(ports[h.Port]) == 0 {
			return fmt.Errorf("circuit %s: port %q is not a port of any user-plane", id, h.Port)
		}
		tags := c.Handover.Tags.Tag
		for _, tag := range tags {
			tc := tag.Config
			if tc.Any && int(tc.Position) != len(tags) {
				return fmt.Errorf("circuit %s: any is allowed on the innermost tag only", id)
			}
			if !tc.Any && tc.Vid == 0 {
				return fmt.Errorf("circuit %s: tag %d needs a vid or any", id, tc.Position)
			}
			if tc.Position != 1 {
				if tc.Tpid != "" && tc.Tpid != "DOT1Q" {
					return fmt.Errorf("circuit %s: tpid %s is for the outermost tag, the one inside it is DOT1Q", id, tc.Tpid)
				}
				continue
			}
			tpid := tc.Tpid
			if tpid == "" && len(tags) == 2 {
				tpid = "DOT1AD"
			}
			if tpid == "" || tpid == "DOT1Q" {
				continue
			}
			// The dataplane has one outer type a port beside 0x8100
			// (ADR 0133 point 2).
			parent := h.ParentType + " " + h.Port + h.VxlanTerminator
			if o, ok := outers[parent]; ok && o.tpid != tpid {
				return fmt.Errorf("circuit %s: outer tpid %s on a port where circuit %s has %s; a port takes one beside DOT1Q", id, tpid, o.circuit, o.tpid)
			}
			outers[parent] = outer{tpid, id}
		}
	}
	return nil
}

// verifyActiveMembers (osvbng:validate "active-member"): a pinned
// group's active member is set and names a member, and every member's
// logical ports are ports of that user-plane or VXLAN terminators,
// which the members hold by the group and not by user-planes (ADR
// 0028 point 2; whose group a terminator is, T6, is verifyTerminators'
// rule). A balanced group's active member is the Balancer's to write
// (ADR 0065 point 6): absent, or naming a user-plane the same commit
// took out of the group, it is written after the commit, so neither is
// refused here. Balanced with track-logical-port is refused: the
// members decide there (TR-459 4.5.47.3) and there is no active member
// for a policy to choose.
func verifyActiveMembers(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	terminators := terminatorGroups(cfg)
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		name, active := g.Config.Name, g.Config.ActiveMember
		isMember := false
		for _, m := range g.Members.Member {
			mc := m.Config
			if mc.UserPlane == active {
				isMember = true
			}
			for _, p := range mc.LogicalPort {
				if _, ok := terminators[p]; !ok && !slices.Contains(ports[p], mc.UserPlane) {
					return fmt.Errorf("resilience-group %s: user-plane %q has no port %q", name, mc.UserPlane, p)
				}
			}
		}
		if g.Config.Placement == "BALANCED" {
			if g.Config.TrackLogicalPort {
				return fmt.Errorf("resilience-group %s: placement balanced is not allowed with track-logical-port, where the members decide (TR-459 4.5.47.3)", name)
			}
			continue
		}
		if active == "" {
			return fmt.Errorf("resilience-group %s: active-member is required while placement is pinned", name)
		}
		if !isMember {
			return fmt.Errorf("resilience-group %s: active-member %q is not a member", name, active)
		}
	}
	return nil
}

// verifyGroupMTU (osvbng:validate "group-port-mtu"): a logical port
// named by several members of a group carries the same MTU on each
// (DPP-17, ADR 0052 point 4). A group's circuits ride that port on
// whichever member is active, so a switchover must not change what a
// subscriber can send; refused at the commit, not found on the wire.
func verifyGroupMTU(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	mtus, err := userplanes.MTUs(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		first := map[string]string{} // port to the first member naming it
		for _, m := range g.Members.Member {
			up := m.Config.UserPlane
			for _, p := range m.Config.LogicalPort {
				ref, seen := first[p]
				if !seen {
					first[p] = up
					continue
				}
				// A port a member does not hold is verifyActiveMembers'
				// refusal; its zero MTU here would only repeat it.
				a, aok := mtus[p][ref]
				b, bok := mtus[p][up]
				if aok && bok && a != b {
					return fmt.Errorf("resilience-group %s: port %q has mtu %d on user-plane %q and %d on %q", g.Config.Name, p, a, ref, b, up)
				}
			}
		}
	}
	return nil
}

// verifyTracking (osvbng:validate "track-logical-port"): under Track
// Logical Port only a single logical port per member is allowed
// (TR-459 6.7.6, the BBF Logical-Port rule; R-140 keeps several for
// the CP-driven switchover only). A member with none, a group that
// holds only LNS tunnel groups, has no link to track and is refused
// by the same count (ADR 0069 point 8).
func verifyTracking(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		if !g.Config.TrackLogicalPort {
			continue
		}
		for _, m := range g.Members.Member {
			if n := len(m.Config.LogicalPort); n != 1 {
				return fmt.Errorf("resilience-group %s: track-logical-port allows one logical port per member, user-plane %q has %d (TR-459 6.7.6)", g.Config.Name, m.Config.UserPlane, n)
			}
		}
	}
	return nil
}

// verifyCircuitGroups (osvbng:validate "circuit-resilience-groups"): a
// group a circuit names as a candidate spans the circuit's port, that
// is, some member lists the port among its logical ports (ADR 0065
// point 2). A VXLAN terminator is the logical port of the circuits
// inside it (ADR 0028 point 2) and is held to the same rule. TR-459
// 6.7.6 has the UP reject a session set up on a port outside its SGRP;
// the commit refuses the configuration that would produce one. That the
// group exists is the leafref's.
func verifyCircuitGroups(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	spans := map[string]map[string]bool{} // group -> port
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		ports := map[string]bool{}
		for _, m := range g.Members.Member {
			for _, p := range m.Config.LogicalPort {
				ports[p] = true
			}
		}
		spans[g.Config.Name] = ports
	}
	for _, c := range cfg.Circuits.Circuit {
		port := c.parent()
		if port == "" {
			// A parent that is neither a port nor a terminator (a
			// HANDOVER_PARENT identity of another transport's module; a
			// PORT parent without its port is refused by access-port, a
			// VXLAN_TERMINATOR without its terminator by T5) has no port
			// for a group to span: the groups it names are its placement
			// outright, and what such a circuit must hold is its own
			// module's rule (ADR 0071 point 2 for a tunnel group, ADR 0075
			// point 12).
			continue
		}
		for _, name := range c.Config.ResilienceGroups {
			if !spans[name][port] {
				return fmt.Errorf("circuit %s: resilience-group %s does not span port %q (TR-459 6.7.6)", c.Config.ID, name, port)
			}
		}
	}
	return nil
}

// verifyCircuitsGrouped (osvbng:validate "circuit-in-a-group", ADR
// 0149): a circuit's port is a logical port of a resilience group on
// every user plane that holds it. There is no standalone mode: one
// user plane is a group of one member, so the group gives every
// circuit its virtual MAC and its responder, and a second user plane
// is a member added. It refuses, with what to add, the circuit on a
// port no group lists, and the user plane that holds a group's port
// with circuits on it and is no member: committed out of the group it
// would go on serving them alone, beside the members still in it
// (osvbng #1057). A circuit inside a VXLAN terminator is in the
// terminator's group, which the terminator's own verifier requires.
func verifyCircuitsGrouped(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	grouped := map[[2]string]bool{} // user plane, port
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			for _, p := range m.Config.LogicalPort {
				grouped[[2]string{m.Config.UserPlane, p}] = true
			}
		}
	}
	for _, c := range cfg.Circuits.Circuit {
		port := c.Handover.Config.Port
		if c.Handover.Config.ParentType != "PORT" || port == "" {
			continue
		}
		ups := slices.Clone(ports[port])
		sort.Strings(ups)
		for _, up := range ups {
			if !grouped[[2]string{up, port}] {
				return fmt.Errorf("circuit %s: port %q of user-plane %s is in no resilience-group: add the port to a member of one, a group of that one user plane included (ADR 0149)", c.Config.ID, port, up)
			}
		}
	}
	return nil
}

// verifyUnnumbered (osvbng:validate "unnumbered-interface"): the
// interface a circuit borrows addressing from is a LOOPBACK under
// network-instances.
func verifyUnnumbered(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	kinds, err := netinst.Interfaces(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, c := range cfg.Circuits.Circuit {
		if ref := c.Config.UnnumberedInterface; ref != "" && kinds[ref] != "LOOPBACK" {
			return fmt.Errorf("circuit %s: unnumbered-interface %q is not a LOOPBACK under network-instances", c.Config.ID, ref)
		}
	}
	return nil
}

// The ipoe profiles' ipv6 containers and the circuits' bindings, read
// by path for the circuit entity's RA parameters (ADR 0041 point 3):
// the AttachmentCircuit is this package's entity and the ipoe package
// cannot be imported here (netinst's reason, the dependency runs the
// other way). Only the leaves the RA needs are decoded.
type raProfilesConfig struct {
	Profile []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		IPv6 *struct {
			Config struct {
				Enabled        bool     `json:"enabled"`
				RaInterval     uint32   `json:"ra-interval"`
				RouterLifetime *uint32  `json:"router-lifetime"`
				HopLimit       uint32   `json:"hop-limit"`
				MTU            uint32   `json:"mtu"`
				DNSServer      []string `json:"dns-server"`
				DNSSearch      []string `json:"dns-search"`
			} `json:"config"`
		} `json:"ipv6"`
	} `json:"profile"`
}

type bindingsConfig struct {
	Circuits struct {
		Circuit []struct {
			Config struct {
				ID          string `json:"id"`
				IpoeProfile string `json:"ipoe-profile"`
			} `json:"config"`
		} `json:"circuit"`
	} `json:"circuits"`
}

var ipoeProfilesPath = config.MustParsePath("/subscriber-management/ipoe/profiles")

// circuitRAs is each circuit's RA parameters from the ipv6 container of
// the profile it is bound to (design/dhcpv6-ipoe.md "The reconciler"):
// the leaves as set, the unset ones at their defaults (rfc4861 6.2.1:
// Router Lifetime 3 x the interval), M and O set whenever the profile
// serves IPv6 (rfc7084 WAA-6, WPD-4), no prefixes on an IPoE circuit.
// A circuit bound to a profile without ipv6, or to none, has no entry.
// A schema assembled without the ipoe module (a test of this package
// alone) renders none.
func circuitRAs(t *config.Tree) (map[string]*upv1.Ipv6Ra, error) {
	var profiles raProfilesConfig
	if err := t.Decode(ipoeProfilesPath, &profiles); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	var bindings bindingsConfig
	if err := t.Decode(accessPath, &bindings); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return nil, err
	}
	byProfile := map[string]*upv1.Ipv6Ra{}
	for _, p := range profiles.Profile {
		if p.IPv6 == nil || !p.IPv6.Config.Enabled {
			continue
		}
		c := &p.IPv6.Config
		lifetime := 3 * c.RaInterval
		if c.RouterLifetime != nil {
			lifetime = *c.RouterLifetime
		}
		byProfile[p.Config.Name] = &upv1.Ipv6Ra{
			MaxIntervalSeconds:    c.RaInterval,
			RouterLifetimeSeconds: lifetime,
			HopLimit:              c.HopLimit,
			Mtu:                   c.MTU,
			Managed:               true,
			Other:                 true,
			DnsServers:            append([]string(nil), c.DNSServer...),
			DnsSearch:             append([]string(nil), c.DNSSearch...),
		}
	}
	out := map[string]*upv1.Ipv6Ra{}
	for _, c := range bindings.Circuits.Circuit {
		if ra, ok := byProfile[c.Config.IpoeProfile]; ok {
			out[c.Config.ID] = ra
		}
	}
	return out, nil
}

// The network instances' interfaces with their IPv6 addresses, read by
// path for the gateway verifier (the reason above).
type loopbacksConfig struct {
	NetworkInstance []struct {
		Interfaces struct {
			Interface []struct {
				Config struct {
					Type        string   `json:"type"`
					Ipv6Address []string `json:"ipv6-address"`
				} `json:"config"`
			} `json:"interface"`
		} `json:"interfaces"`
	} `json:"network-instance"`
}

var netinstPath = config.MustParsePath("/network-instances")

// verifyGateways6 (osvbng:validate "gateway-ipv6-address"): each IPv6
// gateway of a group is an address of a LOOPBACK under
// network-instances, the unnumbered lender its circuits borrow from
// (ADR 0041 point 4: the global gateway is the loopback's /128, the
// address the NA responder answers for and the relay sources from).
func verifyGateways6(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var ni loopbacksConfig
	if err := t.Decode(netinstPath, &ni); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the path is a compiled-in module's
		return err
	}
	held := map[string]bool{}
	for _, n := range ni.NetworkInstance {
		for _, i := range n.Interfaces.Interface {
			if i.Config.Type != "LOOPBACK" {
				continue
			}
			for _, a := range i.Config.Ipv6Address {
				if ip, _, err := net.ParseCIDR(a); err == nil {
					held[ip.String()] = true
				}
			}
		}
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, gw := range g.Config.GatewayIpv6Address {
			ip := net.ParseIP(gw)
			if ip == nil || ip.To4() != nil {
				return fmt.Errorf("resilience-group %s: gateway-ipv6-address %q is not an IPv6 address", g.Config.Name, gw)
			}
			if !held[ip.String()] {
				return fmt.Errorf("resilience-group %s: gateway-ipv6-address %s is not an address of a LOOPBACK under network-instances (ADR 0041 point 4)", g.Config.Name, gw)
			}
		}
	}
	return nil
}

// classify: a circuit's deletion ends its sessions and brings nothing
// back (ADR 0110); a handover change rebuilds the circuit and drops its
// sessions; a virtual MAC change recreates the group on every member
// (6.7.6.1). Everything else, the switchover included, is hitless.
//
// The handover that rebuilds is this module's own: the parent
// (parent-type, port) and the tag stack. What another transport's
// module augments onto the handover is that module's to classify (a
// tunnel group's instance, setup limit and peers are hitless to the
// tunnels that exist, design/l2tp.md "The tree"), and the highest
// answer wins, so an answer here would decide it for them.
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) == 3 && p[0].Name == "access" && p[1].Name == "circuits" && c.Op == config.ChangeDelete {
		return config.EntityDisruptive, "circuit " + p[2].Keys["id"]
	}
	if len(p) >= 4 && p[0].Name == "access" && p[1].Name == "circuits" && p[3].Name == "handover" && ownHandover(p[4:]) {
		return config.EntityDisruptive, "circuit " + p[2].Keys["id"]
	}
	if len(p) >= 5 && p[0].Name == "access" && p[1].Name == "resilience-groups" && p[3].Name == "config" && p[4].Name == "virtual-mac" {
		return config.EntityDisruptive, "resilience group " + p[2].Keys["name"]
	}
	// A terminator's group moves it and its circuits to other members.
	// Its key (VNI, local address, UDP port), its remote and its MTU are
	// changed in place on the tunnel the circuits ride (the osvbng-vpp
	// patch's one update; rule 12).
	if len(p) >= 5 && p[0].Name == "access" && p[1].Name == "vxlan-terminators" && p[3].Name == "config" && p[4].Name == "resilience-group" {
		return config.EntityDisruptive, "vxlan terminator " + p[2].Keys["name"]
	}
	// An address of the other family is a new tunnel, which a UP refuses
	// while circuits ride the old one: the operator removes them first.
	if len(p) >= 5 && p[0].Name == "access" && p[1].Name == "vxlan-terminators" && p[3].Name == "config" &&
		(p[4].Name == "local-address" || p[4].Name == "remote-address") {
		before, errB := netip.ParseAddr(c.Old)
		after, errA := netip.ParseAddr(c.New)
		if errB == nil && errA == nil && before.Is4() != after.Is4() {
			return config.EntityDisruptive, "vxlan terminator " + p[2].Keys["name"] +
				": a change of address family is a new tunnel, which a user plane refuses while circuits ride the terminator; remove its circuits first"
		}
	}
	return config.Hitless, ""
}

// ownHandover: the path below a circuit's handover names the handover
// itself, its config container, one of this module's three parent
// leaves, or the tag stack.
func ownHandover(below config.Path) bool {
	switch {
	case len(below) == 0 || below[0].Name == "tags":
		return true
	case below[0].Name != "config":
		return false
	}
	return len(below) == 1 || below[1].Name == "parent-type" || below[1].Name == "port" || below[1].Name == "vxlan-terminator"
}

// puntByName is the PUNT_PROTOCOL identities. L2TP is not one (ADR
// 0087 point 8): its control is redirected by the tunnels and the
// tunnel group's circuit (ADR 0073 point 5), so the schema refuses it
// on a circuit and the contract's PUNT_PROTOCOL_L2TP is never rendered.
var puntByName = map[string]upv1.PuntProtocol{
	"DHCPV4":          upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4,
	"DHCPV6":          upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6,
	"PPPOE_DISCOVERY": upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_DISCOVERY,
	"PPPOE_SESSION":   upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION,
	"ND_RS":           upv1.PuntProtocol_PUNT_PROTOCOL_ND_RS,
}

// ownedTypes are the entity types this reconciler places; anything
// else on a UP belongs to another component and is left alone.
var ownedTypes = map[string]bool{"attachment_circuit": true, "srg": true, "vxlan_terminator": true}

// src is the members' reports and the CP's own orders, what the hold
// of a switchover reads (switchoverStates); a Placer that is not a
// StateSource, a test's fake, holds nothing.
type reconciler struct {
	placer Placer
	src    StateSource
	// owed is the groups whose switchover has stood a member down and
	// not yet had its closing announce (closeSwitchovers, ADR 0083).
	// Written by Reconcile alone, which the config component runs one
	// at a time.
	owed map[string]bool
}

// errSwitching is returned while a switchover waits for the new active
// member's report, so the driver retries and convergence is honest.
var errSwitching = errors.New("switchover in progress")

func (r *reconciler) Name() string  { return "sci-render" }
func (r *reconciler) Priority() int { return 0 }

func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	cfg, err := decode(committed)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return 0, err
	}
	ports, err := userplanes.DecodePorts(committed)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return 0, err
	}
	prefixes, err := groupPrefixes(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	ras, err := circuitRAs(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	defaultInstance, err := netinst.DefaultInstance(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	locals := map[string][]*upv1.SrgLocalAddress{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		locals[g.Config.Name] = groupLocalAddresses(g, defaultInstance)
	}
	armings, err := l2gw.Arming(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	desired, waiting, refused := r.render(cfg, ports, prefixes, locals, ras, armings, defaultInstance)
	// Read before the placement below moves the members' requested
	// states: which groups this run stands a member down in.
	r.oweAnnounces(desired)

	ups := map[string]bool{}
	for up := range desired {
		ups[up] = true
	}
	for _, up := range r.placer.PlacedUPs() {
		ups[up] = true
	}
	applied := 0
	for up := range ups {
		n, err := r.place(up, desired[up])
		applied += n
		if err != nil {
			return applied, err
		}
	}
	waiting = append(waiting, r.closeSwitchovers(cfg)...)
	if len(waiting) > 0 {
		return applied, fmt.Errorf("%w: waiting for %s", errSwitching, strings.Join(waiting, ", "))
	}
	// Everything that could be rendered is placed by now; a tunnel
	// group that could not be is on no user plane and the commit does
	// not converge, with the reason.
	return applied, errors.Join(refused...)
}

// oweAnnounces marks every group in which this run requests BACKUP of
// a member that holds it ACTIVE: the switchover's second half
// (4.5.47.2 step 5), after which the active member owes the access
// network one more announce (closeSwitchovers).
func (r *reconciler) oweAnnounces(desired map[string][]*upv1.Entity) {
	if _, ok := r.placer.(Announcer); !ok {
		return
	}
	for up, entities := range desired {
		for _, e := range entities {
			s := e.GetSrg()
			if s == nil || s.GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP || !r.wasActive(up, s.GetId()) {
				continue
			}
			if r.owed == nil {
				r.owed = map[string]bool{}
			}
			r.owed[s.GetId()] = true
		}
	}
}

// closeSwitchovers is the last step of a CP managed switchover on a
// learning access network (ADR 0083): once every member that was
// stood down reports the group BACKUP, the active member is asked to
// announce again.
//
// TR-459 4.5.47.2 activates the new member first and has each member
// "indicate to the Access Network" its link's forwarding state, by a
// mapping it leaves to the UP (steps 2 and 6). On an access network
// that learns the group's MAC from frames, the new member's indication
// is its activation announce, and the old member, still active until
// step 5 reaches it, goes on sending from the same MAC behind it: the
// network's last word is then the old member's port. A backup sends
// nothing from the MAC (bng_srg's gate), so its indication of step 6
// is silence, and the announce asked for here, after step 8, is what
// leaves the MAC on the active member's port for good. A group whose
// switchover is not over is named in the waiting list, so the commit
// converges when the announce has been sent. A member with no report
// is not associated and sends nothing; a group the tree no longer
// holds owes nothing.
//
// The debt is this process's memory: a CP that fails over between the
// demotion and the announce does not send it, and the access network
// then moves the MAC at the active member's next frame from it, as it
// did before this step existed.
func (r *reconciler) closeSwitchovers(cfg accessConfig) []string {
	a, ok := r.placer.(Announcer)
	if !ok || len(r.owed) == 0 {
		return nil
	}
	groups := map[string]groupConfig{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		groups[g.Config.Name] = g
	}
	names := make([]string, 0, len(r.owed))
	for name := range r.owed {
		names = append(names, name)
	}
	sort.Strings(names)
	var waiting []string
	for _, name := range names {
		g, held := groups[name]
		if !held || g.Config.TrackLogicalPort {
			delete(r.owed, name)
			continue
		}
		active := g.Config.ActiveMember
		standing := ""
		for _, m := range g.Members.Member {
			up := m.Config.UserPlane
			if up == active {
				continue
			}
			if st, ok := a.SrgOperational(up, name); ok && st == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
				standing = up
				break
			}
		}
		if standing != "" {
			waiting = append(waiting, fmt.Sprintf("%s on %s to stand down", name, standing))
			continue
		}
		if st, ok := a.SrgOperational(active, name); !ok || st != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			// Under overlap-switchover the old member can report
			// BACKUP before the new one reports ACTIVE: the announce
			// waits for the member that will send it.
			waiting = append(waiting, fmt.Sprintf("%s on %s to report active", name, active))
			continue
		}
		if err := a.Announce(active, name); err != nil {
			waiting = append(waiting, fmt.Sprintf("%s: the closing announce on %s: %v", name, active, err))
			continue
		}
		delete(r.owed, name)
	}
	return waiting
}

// groupPrefixes is each group's SrgPrefix list from the pools bound to
// it (ADR 0038 point 4): the pool's prefix in the pool's instance
// (empty for the default instance), with the pool's active and backup
// policies; the group's advertise-when-backup flag is added at render.
// Pools are visited in name order, so the list is stable.
func groupPrefixes(t *config.Tree) (map[string][]*upv1.SrgPrefix, error) {
	var pools poolsConfig
	if err := t.Decode(poolsPath, &pools); err != nil { // covskip: the path is a compiled-in module's
		return nil, err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return nil, err
	}
	out := map[string][]*upv1.SrgPrefix{}
	all := append(append(append([]poolEntry{}, pools.Ipv4Pools.Ipv4Pool...), pools.Ipv6Pools.Ipv6Pool...), pools.PdPools.PdPool...)
	for _, p := range all {
		c := p.Config
		if c.ResilienceGroup == "" {
			continue
		}
		vrfID := c.NetworkInstance
		if vrfID == defaultInstance {
			vrfID = ""
		}
		out[c.ResilienceGroup] = append(out[c.ResilienceGroup], &upv1.SrgPrefix{
			Prefix: c.Prefix, VrfId: vrfID, ActivePolicy: c.ActivePolicy, BackupPolicy: c.BackupPolicy,
		})
	}
	// A nat pool's outside prefixes are advertised the same way (ADR
	// 0062 point 14; CGN-16 to CGN-18): one SrgPrefix per outside prefix
	// in the pool's outside instance, after the ipam pools, in pool
	// name order.
	natPools, err := nat.Pools(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	natNames := make([]string, 0, len(natPools))
	for name := range natPools {
		natNames = append(natNames, name)
	}
	sort.Strings(natNames)
	for _, name := range natNames {
		p := natPools[name]
		if p.ResilienceGroup == "" {
			continue
		}
		for _, prefix := range p.Entity.GetOutsidePrefixes() {
			out[p.ResilienceGroup] = append(out[p.ResilienceGroup], &upv1.SrgPrefix{
				Prefix: prefix, VrfId: p.Entity.GetOutsideNetworkInstance(), ActivePolicy: p.ActivePolicy, BackupPolicy: p.BackupPolicy,
			})
		}
	}
	// The group's own advertised prefixes last (ADR 0062 point 13; TR-459.2
	// R-25 to R-28): advertised per state like a pool's and never
	// blackholed, since the route to such a prefix is the instance's
	// own (the leaked default a standalone CGNAT group attracts its
	// inside traffic with).
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways
		return nil, err
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, ap := range g.AdvertisedPrefixes.Prefix {
			c := ap.Config
			vrfID := c.NetworkInstance
			if vrfID == defaultInstance {
				vrfID = ""
			}
			out[g.Config.Name] = append(out[g.Config.Name], &upv1.SrgPrefix{
				Prefix: c.Prefix, VrfId: vrfID, ActivePolicy: c.ActivePolicy, BackupPolicy: c.BackupPolicy, AdvertiseOnly: true,
			})
		}
	}
	return out, nil
}

// verifyAdvertisedPrefixes (osvbng:validate "advertised-prefix"): the
// instance exists, both policies or neither (osvbng-ipam's binding rule),
// and the prefix is not a pool's in the same instance, which the pool
// already advertises with its blackhole.
func verifyAdvertisedPrefixes(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var any bool
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		any = any || len(g.AdvertisedPrefixes.Prefix) > 0
	}
	if !any {
		return nil
	}
	instances, err := netinst.Names(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	pooled, err := groupPrefixesOfPools(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	policies, err := routing.PolicyNames(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, ap := range g.AdvertisedPrefixes.Prefix {
			c := ap.Config
			name := fmt.Sprintf("resilience-group %s: advertised prefix %s in %s", g.Config.Name, c.Prefix, c.NetworkInstance)
			if !slices.Contains(instances, c.NetworkInstance) {
				return fmt.Errorf("%s: network-instance %q does not exist", name, c.NetworkInstance)
			}
			if (c.ActivePolicy == "") != (c.BackupPolicy == "") {
				return fmt.Errorf("%s: active-policy and backup-policy go together", name)
			}
			for _, pol := range []string{c.ActivePolicy, c.BackupPolicy} {
				if pol != "" && !policies[pol] {
					return fmt.Errorf("%s: policy %q is no policy-definition", name, pol)
				}
			}
			vrfID := c.NetworkInstance
			if vrfID == defaultInstance {
				vrfID = ""
			}
			if pooled[vrfID+"|"+c.Prefix] {
				return fmt.Errorf("%s: a pool already advertises it (with its blackhole)", name)
			}
		}
	}
	return nil
}

// verifyLocalAddresses (osvbng:validate "resilience-group-local-address";
// ADR 0069 point 3): the instance exists, both policies or neither and
// each a policy-definition (the advertised-prefix rules), one address
// per group, instance and family, so a tunnel's source is found from
// its group alone, and an address in one group: two groups that held
// it in one instance would both attract it. The same address in two
// instances is two addresses.
func verifyLocalAddresses(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var any bool
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		any = any || len(g.LocalAddresses.LocalAddress) > 0
	}
	if !any {
		return nil
	}
	instances, err := netinst.Names(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	policies, err := routing.PolicyNames(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	owner := map[string]string{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		family := map[string]string{}
		for _, la := range g.LocalAddresses.LocalAddress {
			c := la.Config
			name := fmt.Sprintf("resilience-group %s: local address %s in %s", g.Config.Name, c.Address, c.NetworkInstance)
			addr, err := netip.ParseAddr(c.Address)
			if err != nil { // covskip: the schema's address types admit only what parses
				return fmt.Errorf("%s: %w", name, err)
			}
			if !slices.Contains(instances, c.NetworkInstance) {
				return fmt.Errorf("%s: network-instance %q does not exist", name, c.NetworkInstance)
			}
			if (c.ActivePolicy == "") != (c.BackupPolicy == "") {
				return fmt.Errorf("%s: active-policy and backup-policy go together", name)
			}
			for _, pol := range []string{c.ActivePolicy, c.BackupPolicy} {
				if pol != "" && !policies[pol] {
					return fmt.Errorf("%s: policy %q is no policy-definition", name, pol)
				}
			}
			fam := c.NetworkInstance + "|ipv4"
			if addr.Is6() {
				fam = c.NetworkInstance + "|ipv6"
			}
			if other, ok := family[fam]; ok {
				return fmt.Errorf("%s: the group already has %s there, one address per group, instance and family (ADR 0069 point 3)", name, other)
			}
			family[fam] = c.Address
			key := c.NetworkInstance + "|" + addr.String()
			if other, ok := owner[key]; ok && other != g.Config.Name {
				return fmt.Errorf("%s: resilience-group %s holds it, an address belongs to one group (ADR 0069 point 3)", name, other)
			}
			owner[key] = g.Config.Name
		}
	}
	return nil
}

// groupLocalAddresses is a group's SrgLocalAddress list in the tree's
// order (the list's keys), the instance as the Vrf entity id: empty for
// the default instance. The address is in its canonical form, so a
// spelling rewritten in the tree is no change on a UP, and the entities
// that name the address (a terminator, a tunnel group's transport)
// carry the same text.
func groupLocalAddresses(g groupConfig, defaultInstance string) []*upv1.SrgLocalAddress {
	var out []*upv1.SrgLocalAddress
	for _, la := range g.LocalAddresses.LocalAddress {
		c := la.Config
		vrfID := c.NetworkInstance
		if vrfID == defaultInstance {
			vrfID = ""
		}
		addr := c.Address
		if a, err := netip.ParseAddr(addr); err == nil {
			addr = a.String()
		}
		out = append(out, &upv1.SrgLocalAddress{
			Address: addr, NetworkInstance: vrfID, AdvertiseWhenBackup: c.AdvertiseWhenBackup,
			ActivePolicy: c.ActivePolicy, BackupPolicy: c.BackupPolicy,
		})
	}
	return out
}

// groupPrefixesOfPools is every pool prefix any group advertises, keyed
// by instance and prefix, for the advertised-prefix verifier.
func groupPrefixesOfPools(t *config.Tree) (map[string]bool, error) {
	var pools poolsConfig
	if err := t.Decode(poolsPath, &pools); err != nil { // covskip: the path is a compiled-in module's
		return nil, err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	out := map[string]bool{}
	all := append(append(append([]poolEntry{}, pools.Ipv4Pools.Ipv4Pool...), pools.Ipv6Pools.Ipv6Pool...), pools.PdPools.PdPool...)
	for _, p := range all {
		vrfID := p.Config.NetworkInstance
		if vrfID == defaultInstance {
			vrfID = ""
		}
		out[vrfID+"|"+p.Config.Prefix] = true
	}
	natPools, err := nat.Pools(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	for _, p := range natPools {
		for _, prefix := range p.Entity.GetOutsidePrefixes() {
			out[p.Entity.GetOutsideNetworkInstance()+"|"+prefix] = true
		}
	}
	return out, nil
}

// render turns the configuration into entities per UP. A group member
// whose requested state must wait for the switchover order (4.5.47.2:
// activate the new member first, demote the old one once it reports
// active) is kept at its current state and named in waiting. Every
// member gets the group's prefixes with both policies (4.4.7: the
// actions for active and backup held irrespective of state), and the
// group's local addresses, which every member owns whatever its state
// (ADR 0069 point 2).
//
// A circuit is placed by its parent: a port's on every UP that holds
// the port, an LNS tunnel group's on every member of its one group
// whatever the member's state (ADR 0069 points 1 and 4), since it has
// no port and its endpoint is the group's local address, which every
// member owns. A VXLAN terminator goes to every member of its group
// whatever the member's state, for the same reason, and a circuit
// inside it to every member the terminator went to (design/vxlan.md
// "The CP render"; VXL-10). A tunnel group or a terminator that cannot
// be rendered is placed nowhere and named in refused, and so is a
// terminator on a member that associated without TRANSPORT_VXLAN.
func (r *reconciler) render(cfg accessConfig, ports userplanes.Ports, prefixes map[string][]*upv1.SrgPrefix, locals map[string][]*upv1.SrgLocalAddress, ras map[string]*upv1.Ipv6Ra, armings map[string]*upv1.L2GwArming, defaultInstance string) (out map[string][]*upv1.Entity, waiting []string, refused []error) {
	out = map[string][]*upv1.Entity{}
	for _, ups := range ports {
		for _, up := range ups {
			if _, ok := out[up]; !ok {
				out[up] = nil
			}
		}
	}
	members := map[string][]string{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			members[g.Config.Name] = append(members[g.Config.Name], m.Config.UserPlane)
		}
	}
	hellos, _ := r.placer.(helloSource)
	owner := terminatorGroups(cfg)
	placedOn := map[string][]string{} // terminator -> the members it is placed on
	for _, tc := range cfg.VxlanTerminators.VxlanTerminator {
		c := tc.Config
		e, err := terminatorEntity(tc, locals)
		if err != nil {
			refused = append(refused, err)
			continue
		}
		for _, up := range members[c.ResilienceGroup] {
			if lacks, ok := lacksVXLAN(hellos, up, c.Evpn); ok {
				refused = append(refused, fmt.Errorf("vxlan-terminator %s: user-plane %s of resilience-group %s does not advertise %s, so neither the terminator nor its circuits are placed there", c.Name, up, c.ResilienceGroup, lacks))
				continue
			}
			out[up] = append(out[up], e)
			placedOn[c.Name] = append(placedOn[c.Name], up)
		}
	}
	for _, c := range cfg.Circuits.Circuit {
		e := circuitEntity(c, ras[c.Config.ID])
		// An L2GW circuit (osvbng-l2gw, ADR 0091 point 5) carries its
		// arming, a static one its map, and is placed only where the UP
		// holds L2GW circuits: elsewhere it would be refused one member
		// at a time.
		arming := armings[c.Config.ID]
		e.GetAttachmentCircuit().L2Gw = arming
		holds := func(up string) bool {
			if arming == nil {
				return true
			}
			if lacksL2GW(hellos, up) {
				refused = append(refused, fmt.Errorf("circuit %s: user-plane %s does not advertise ACCESS_TECHNOLOGY_L2GW, so the L2GW circuit is not placed there", c.Config.ID, up))
				return false
			}
			return true
		}
		switch c.Handover.Config.ParentType {
		case parentVXLAN:
			for _, up := range placedOn[c.Handover.Config.VxlanTerminator] {
				if holds(up) {
					out[up] = append(out[up], e)
				}
			}
		case parentL2TP:
			group, transport, err := tunnelGroupTransport(c, locals, defaultInstance)
			if err != nil {
				refused = append(refused, err)
				continue
			}
			e.GetAttachmentCircuit().Transport = &upv1.AttachmentCircuit_L2Tp{L2Tp: transport}
			for _, up := range members[group] {
				out[up] = append(out[up], e)
			}
		default:
			for _, up := range ports[c.Handover.Config.Port] {
				if holds(up) {
					out[up] = append(out[up], e)
				}
			}
		}
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		gc := g.Config
		states, held := r.switchoverStates(g)
		if held != "" {
			waiting = append(waiting, fmt.Sprintf("%s on %s, held while it is not ready: %s", gc.Name, gc.ActiveMember, held))
		}
		for _, m := range g.Members.Member {
			mc := m.Config
			state := states[mc.UserPlane]
			if state == upv1.Srg_REQUESTED_STATE_UNSPECIFIED {
				waiting = append(waiting, fmt.Sprintf("%s on %s", gc.Name, gc.ActiveMember))
				state = upv1.Srg_REQUESTED_STATE_ACTIVE // the old active stays active meanwhile
			}
			// A terminator not placed on this member (refused, or the
			// member associated without TRANSPORT_VXLAN) is no logical
			// port of its Srg there: a UP refuses an Srg that names a
			// parent it does not hold, which would take the whole group
			// down on the member, its ports and switchovers with it. Its
			// readiness reads the configured list, so the terminator
			// unreported keeps the member not ready, which is what it is.
			var logical []string
			for _, p := range mc.LogicalPort {
				if _, ok := owner[p]; !ok || slices.Contains(placedOn[p], mc.UserPlane) {
					logical = append(logical, p)
				}
			}
			var srgPrefixes []*upv1.SrgPrefix
			for _, p := range prefixes[gc.Name] {
				srgPrefixes = append(srgPrefixes, &upv1.SrgPrefix{
					Prefix: p.Prefix, VrfId: p.VrfId, AdvertiseWhenBackup: gc.AdvertiseWhenBackup,
					ActivePolicy: p.ActivePolicy, BackupPolicy: p.BackupPolicy, AdvertiseOnly: p.AdvertiseOnly,
				})
			}
			out[mc.UserPlane] = append(out[mc.UserPlane], &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
				Id: gc.Name, Name: gc.Name, VirtualMac: gc.VirtualMac,
				RequestedState: state, LogicalPorts: logical,
				BackupStrategy:       upv1.Srg_BACKUP_STRATEGY_FULL,
				GatewayIpv4Addresses: append([]string(nil), gc.GatewayIpv4Address...),
				GatewayIpv6Addresses: append([]string(nil), gc.GatewayIpv6Address...),
				Prefixes:             srgPrefixes,
				LocalAddresses:       locals[gc.Name],
				OverlapSwitchover:    gc.OverlapSwitchover,
				SubscriberRoutes:     gc.SubscriberRoutes,
			}}})
		}
	}
	return out, waiting, refused
}

// tunnelGroupTransport is the L2tpTransport of an LNS tunnel group's
// circuit and the group whose members hold it (ADR 0073 point 4, ADR
// 0075 point 8): the handover's instance as the Vrf entity id, empty
// for the default instance; the peers' prefixes as the tree holds
// them; the setup limit, both zero for none (ADR 0080 point 3); and
// the local address of the circuit's one group in that instance, of
// the peers' family (ADR 0069 point 3).
//
// What ADR 0075 point 12 holds such a circuit to is osvbng-l2tp's
// verifier; what is tested here is what the entity cannot be built
// without, each refused by name (rule 8a), so this package renders
// nothing it guessed whatever verifiers the schema was assembled
// with. The message carries one local address and a UP takes peers of
// that address's family only, while the tree allows peers of both
// families with one address each: a tunnel group with both is refused
// here until the contract or the tree says how the second is carried.
func tunnelGroupTransport(c circuitConfig, locals map[string][]*upv1.SrgLocalAddress, defaultInstance string) (string, *upv1.L2TpTransport, error) {
	cc, h := c.Config, c.Handover.Config
	name := "circuit " + cc.ID + ": an L2TP tunnel group"
	if len(cc.ResilienceGroups) != 1 {
		return "", nil, fmt.Errorf("%s is placed on the members of its one resilience group, it names %d (ADR 0069 point 1)", name, len(cc.ResilienceGroups))
	}
	if h.NetworkInstance == "" {
		return "", nil, fmt.Errorf("%s has no handover network-instance, the instance of its local address (ADR 0075 point 12)", name)
	}
	group := cc.ResilienceGroups[0]
	vrfID := h.NetworkInstance
	if vrfID == defaultInstance {
		vrfID = ""
	}
	tr := &upv1.L2TpTransport{NetworkInstance: vrfID, SetupRate: h.SetupRate, SetupBurst: h.SetupBurst}
	var ipv4, ipv6 bool
	for _, p := range c.Handover.Peers.Peer {
		prefix, err := netip.ParsePrefix(p.Config.Prefix)
		if err != nil {
			return "", nil, fmt.Errorf("%s: peer %q is not a prefix", name, p.Config.Prefix)
		}
		ipv4 = ipv4 || !prefix.Addr().Is6()
		ipv6 = ipv6 || prefix.Addr().Is6()
		tr.Peers = append(tr.Peers, p.Config.Prefix)
	}
	if ipv4 == ipv6 {
		if !ipv4 {
			return "", nil, fmt.Errorf("%s has no peer (ADR 0075 point 12)", name)
		}
		return "", nil, fmt.Errorf("%s has IPv4 and IPv6 peers: its L2tpTransport carries one local address, so peers of one family", name)
	}
	for _, la := range locals[group] {
		addr, err := netip.ParseAddr(la.GetAddress())
		if err == nil && la.GetNetworkInstance() == vrfID && addr.Is6() == ipv6 {
			tr.LocalAddress = la.GetAddress()
			return group, tr, nil
		}
	}
	return "", nil, fmt.Errorf("%s: resilience-group %s has no local address of its peers' family in network-instance %s (ADR 0069 point 3)", name, group, h.NetworkInstance)
}

// switchoverStates decides each member's requested state for one
// group. Under track-logical-port every member is TRACK_LOGICAL_PORT
// and decides for itself (TR-459 4.5.47.3; the switchover order below
// is the CP's and does not apply). Otherwise the configured active
// member is always ACTIVE. A member that was active before and is not
// any more stays ACTIVE (UNSPECIFIED here, meaning "wait") until the
// new active reports ACTIVE, or at once with overlap-switchover; every
// other member is BACKUP.
//
// The order is held, and nothing is requested, while the configured
// active member is not ready for the group and the member that serves
// it reports it ACTIVE and UP (ADR 0067 point 8, restoring ADR 0066
// point 4; SWR-5; TR-459 6.9.18: the CP waits on a member that is
// Not-ready). The roles stay as they are, held names the member's
// reason for the waiting list, and the run after the member's report
// of UP makes the move. overlap-switchover does not skip this wait: it
// only spares the wait for the ACTIVE report of a member that can
// serve. The hold protects a member that is serving: when that member
// is itself DOWN or NOT_READY, or nobody reports the group ACTIVE (a
// first activation, ADR 0066 point 5), the order is run as committed.
func (r *reconciler) switchoverStates(g groupConfig) (states map[string]upv1.Srg_RequestedState, held string) {
	gc := g.Config
	states = map[string]upv1.Srg_RequestedState{}
	if gc.TrackLogicalPort {
		for _, m := range g.Members.Member {
			states[m.Config.UserPlane] = upv1.Srg_REQUESTED_STATE_TRACK_LOGICAL_PORT
		}
		return states, ""
	}
	if holder, why := r.holds(g); why != "" {
		for _, m := range g.Members.Member {
			states[m.Config.UserPlane] = upv1.Srg_REQUESTED_STATE_BACKUP
		}
		states[holder] = upv1.Srg_REQUESTED_STATE_ACTIVE
		return states, why
	}
	newActiveReady := gc.OverlapSwitchover
	if !newActiveReady {
		if st, ok := r.placer.SrgOperational(gc.ActiveMember, gc.Name); ok && st == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			newActiveReady = true
		}
	}
	for _, m := range g.Members.Member {
		up := m.Config.UserPlane
		switch {
		case up == gc.ActiveMember:
			states[up] = upv1.Srg_REQUESTED_STATE_ACTIVE
		case r.wasActive(up, gc.Name) && !newActiveReady:
			states[up] = upv1.Srg_REQUESTED_STATE_UNSPECIFIED
		default:
			states[up] = upv1.Srg_REQUESTED_STATE_BACKUP
		}
	}
	return states, ""
}

// holds reports whether the group's switchover is held: the member
// that serves it and why the configured active member cannot take it
// yet, "" when the order may run.
func (r *reconciler) holds(g groupConfig) (holder, why string) {
	gc := g.Config
	if r.src == nil || gc.ActiveMember == "" {
		return "", ""
	}
	holder = serving(r.src, g)
	if holder == gc.ActiveMember {
		return "", ""
	}
	st := reported(r.src.UpStatus(holder), gc.Name)
	if st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
		return "", ""
	}
	for _, m := range g.Members.Member {
		if m.Config.UserPlane == gc.ActiveMember {
			why = notReady(r.src.UpStatus(gc.ActiveMember), m.Config.LogicalPort, gc.Name)
		}
	}
	return holder, why
}

func (r *reconciler) wasActive(up, srgID string) bool {
	for _, e := range r.placer.PlacedEntities(up) {
		if s := e.GetSrg(); s != nil && s.GetId() == srgID {
			return s.GetRequestedState() == upv1.Srg_REQUESTED_STATE_ACTIVE
		}
	}
	return false
}

func circuitEntity(c circuitConfig, ra *upv1.Ipv6Ra) *upv1.Entity {
	tags := append([]tagConfig(nil), c.Handover.Tags.Tag...)
	sort.Slice(tags, func(i, j int) bool { return tags[i].Config.Position < tags[j].Config.Position })
	h := &upv1.Handover{Parent: &upv1.Handover_Port{Port: c.Handover.Config.Port}}
	if c.Handover.Config.ParentType == parentVXLAN {
		h.Parent = &upv1.Handover_VxlanTerminator{VxlanTerminator: c.Handover.Config.VxlanTerminator}
	}
	for _, t := range tags {
		tag := &upv1.Tag{Vid: t.Config.Vid, Any: t.Config.Any, VidLast: t.Config.VidLast}
		// The leaf's enums are the contract's, less its prefix.
		tag.Tpid = upv1.Tpid(upv1.Tpid_value["TPID_"+t.Config.Tpid])
		h.Stack = append(h.Stack, tag)
	}
	cc := c.Config
	ac := &upv1.AttachmentCircuit{
		Id:                        cc.ID,
		Transport:                 &upv1.AttachmentCircuit_Handover{Handover: h},
		Enabled:                   cc.Enabled == nil || *cc.Enabled,
		UnnumberedCoreInterfaceId: cc.UnnumberedInterface,
		Ipv6Ra:                    ra,
	}
	for _, p := range cc.PuntProtocol {
		if pp, ok := puntByName[p]; ok {
			ac.PuntProtocols = append(ac.PuntProtocols, pp)
		}
	}
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: ac}}
}

func (r *reconciler) place(up string, desired []*upv1.Entity) (int, error) {
	want := map[string]*upv1.Entity{}
	for _, e := range desired {
		typeName, id, _ := contract.EntityKey(e)
		want[typeName+"/"+id] = e
	}
	have := map[string]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if ownedTypes[typeName] {
			have[typeName+"/"+id] = e
		}
	}
	var upserts []*upv1.Entity
	var dels []*upv1.Deletion
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if cur, ok := have[k]; !ok || !proto.Equal(cur, want[k]) {
			upserts = append(upserts, want[k])
		}
	}
	for k, e := range have {
		if _, ok := want[k]; !ok {
			typeName, id, _ := contract.EntityKey(e)
			dels = append(dels, &upv1.Deletion{EntityType: typeName, EntityId: id})
		}
	}
	sortDeletions(dels)
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %s: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}

// sortDeletions puts a batch's deletions in the order a UP runs them,
// since the agent keeps the order sent: a circuit before the terminator
// it rides, that before the group whose logical port it is
// (design/vxlan.md "The UP", deletes in the reverse of the order), and
// by id within a kind.
func sortDeletions(dels []*upv1.Deletion) {
	rank := func(typeName string) int {
		switch typeName {
		case "attachment_circuit":
			return 0
		case "vxlan_terminator":
			return 1
		}
		return 2
	}
	slices.SortFunc(dels, func(a, b *upv1.Deletion) int {
		if d := rank(a.GetEntityType()) - rank(b.GetEntityType()); d != 0 {
			return d
		}
		return strings.Compare(a.GetEntityId(), b.GetEntityId())
	})
}
