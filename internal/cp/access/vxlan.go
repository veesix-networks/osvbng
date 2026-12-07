// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"fmt"
	"net/netip"
	"slices"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// The VXLAN terminator (ADR 0091 points 2 and 6; design/vxlan.md "The
// tree", "The verifier", "The CP render"): a VXLAN tunnel every member
// of a resilience group holds on one of the group's local addresses,
// and the parent of the circuits inside it. It is a logical port of its
// group (ADR 0028 point 2), so a circuit on it is grouped, placed and
// gated as a circuit on a port is, and the group's state decides which
// member the remote's traffic reaches (VXL-10).
//
// Resilience contract (rule 10): the terminator and its circuits go to
// every member of the group whatever the member's state, as an LNS
// tunnel group's circuit does (ADR 0069 points 1 and 4); nothing in
// either changes at a switchover, and all of it is configuration, so it
// survives CP failover.

type terminatorConfig struct {
	Config struct {
		Name            string `json:"name"`
		Vni             uint32 `json:"vni"`
		ResilienceGroup string `json:"resilience-group"`
		LocalAddress    string `json:"local-address"`
		RemoteAddress   string `json:"remote-address"`
		// Evpn is the other way to the remote (ADR 0091 points 3 and 4):
		// true, it is learned and RemoteAddress is empty (E0).
		Evpn                   bool     `json:"evpn"`
		EvpnRouteDistinguisher string   `json:"evpn-route-distinguisher"`
		EvpnImportRouteTarget  []string `json:"evpn-import-route-target"`
		EvpnExportRouteTarget  []string `json:"evpn-export-route-target"`
		UDPPort                uint32   `json:"udp-port"`
		MTU                    uint32   `json:"mtu"`
	} `json:"config"`
}

// parentVXLAN is the VXLAN_TERMINATOR handover parent as a decoded
// parent-type.
const parentVXLAN = "VXLAN_TERMINATOR"

// parent is the logical port a circuit hangs from: its VXLAN terminator
// or its port (T5 has a circuit set one or the other). Empty for a
// parent that is neither, an LNS tunnel group.
func (c circuitConfig) parent() string {
	if t := c.Handover.Config.VxlanTerminator; t != "" {
		return t
	}
	return c.Handover.Config.Port
}

// terminatorGroups is each terminator's group by the terminator's name.
func terminatorGroups(cfg accessConfig) map[string]string {
	out := map[string]string{}
	for _, tc := range cfg.VxlanTerminators.VxlanTerminator {
		out[tc.Config.Name] = tc.Config.ResilienceGroup
	}
	return out
}

// terminatorLocal is the group's local address a terminator's
// local-address names, compared as addresses since the tree keeps each
// as written. Exactly one: the instance it is in is the terminator's
// underlay, which has no leaf of its own (design/vxlan.md "The tree",
// one source of truth). None is T1. The same address in two of the
// group's instances, which ADR 0069 point 3 allows, leaves the underlay
// undecided and is refused by name until the tree can say which (rule
// 8a).
func terminatorLocal(tc terminatorConfig, locals []*upv1.SrgLocalAddress) (*upv1.SrgLocalAddress, error) {
	c := tc.Config
	name := "vxlan-terminator " + c.Name
	addr, err := netip.ParseAddr(c.LocalAddress)
	if err != nil {
		// vt:ipv6-address admits the character set alone.
		return nil, fmt.Errorf("%s: local-address %q is not an address", name, c.LocalAddress)
	}
	var found []*upv1.SrgLocalAddress
	for _, la := range locals {
		if a, err := netip.ParseAddr(la.GetAddress()); err == nil && a == addr {
			found = append(found, la)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%s: local-address %s is not a local address of resilience-group %s (ADR 0069 point 2; design/vxlan.md T1)", name, c.LocalAddress, c.ResilienceGroup)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%s: local-address %s is a local address of resilience-group %s in more than one network instance, so the terminator's underlay is not one instance", name, c.LocalAddress, c.ResilienceGroup)
}

// notUnicast names why an address can be no VTEP of a terminator, ""
// when it can. Both ends are one unicast VTEP each: rfc7348 5 lets the
// outer destination be a multicast group (its 4.2 flooding), and ADR
// 0091 point 4 takes one remote per VNI instead, so a group is refused
// with the addresses a UP cannot source from or send to.
func notUnicast(a netip.Addr) string {
	switch {
	case a.IsUnspecified():
		return "the unspecified address"
	case a.IsMulticast():
		return "a multicast address"
	case a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		return "the limited broadcast address"
	case a.IsLoopback():
		return "a loopback address"
	case a.Is6() && a.IsLinkLocalUnicast():
		return "an IPv6 link-local address"
	}
	return ""
}

// vtepAddress parses one end of a terminator, refused by name unless it
// is a unicast VTEP's address.
func vtepAddress(name, leaf, text string) (netip.Addr, error) {
	a, err := netip.ParseAddr(text)
	if err != nil {
		// vt:ipv6-address admits the character set alone.
		return netip.Addr{}, fmt.Errorf("%s: %s %q is not an address", name, leaf, text)
	}
	if why := notUnicast(a); why != "" {
		return netip.Addr{}, fmt.Errorf("%s: %s %s is %s, not a unicast VTEP (ADR 0091 point 4)", name, leaf, text, why)
	}
	return a, nil
}

// evpnHeld is what the terminators learned by EVPN hold per member so
// far in a verify: each user-plane's VNIs and route distinguishers, to
// the terminator that holds each.
type evpnHeld struct {
	vnis map[string]map[uint32]string
	rds  map[string]map[string]string
}

// verify is design/vxlan.md's E1 to E3 for one terminator learned by
// EVPN:
//
//   - E1, its underlay is the default instance (ADR 0091 amendment of
//     2026-12-07, point 3): FRR has one EVPN underlay instance, the one
//     with advertise-all-vni, which the routing render puts in the
//     default instance's BGP;
//   - E2, one such VNI per user-plane: the routing stack announces a VNI
//     from one kernel device of that VNI (zebra holds one L2VNI per VNI
//     per box), and the tunnels of two would share VPP's no-remote key;
//   - E3, one route distinguisher per VNI of a user-plane (rfc7432 7.9:
//     unique per MAC-VRF of a PE; EVPN-6).
//
// E2 and E3 are per member: terminators of groups with no member in
// common never meet on a user-plane.
func (h evpnHeld) verify(tc terminatorConfig, la *upv1.SrgLocalAddress, g groupConfig) error {
	c := tc.Config
	name := "vxlan-terminator " + c.Name
	if ni := la.GetNetworkInstance(); ni != "" {
		return fmt.Errorf("%s: evpn needs its local-address %s in the default network instance, not %s: the EVPN underlay is the default instance (ADR 0091 amendment of 2026-12-07 point 3; design/vxlan.md E1)", name, c.LocalAddress, ni)
	}
	rd := c.EvpnRouteDistinguisher
	for _, m := range g.Members.Member {
		up := m.Config.UserPlane
		if h.vnis[up] == nil {
			h.vnis[up], h.rds[up] = map[uint32]string{}, map[string]string{}
		}
		if other, ok := h.vnis[up][c.Vni]; ok {
			return fmt.Errorf("%s: vxlan-terminator %s learns vni %d by evpn on user-plane %s too; a user-plane announces an EVPN VNI once (design/vxlan.md E2)", name, other, c.Vni, up)
		}
		h.vnis[up][c.Vni] = c.Name
		if rd == "" {
			continue
		}
		if other, ok := h.rds[up][rd]; ok {
			return fmt.Errorf("%s: vxlan-terminator %s has route-distinguisher %s on user-plane %s too; an RD is unique among a user-plane's VNIs (rfc7432 7.9; design/vxlan.md E3)", name, other, rd, up)
		}
		h.rds[up][rd] = c.Name
	}
	return nil
}

// verifyTerminators (osvbng:validate "vxlan-terminator"): the rules of
// design/vxlan.md "The verifier", T1 to T6, each refused by name (T7, a
// port tree on a terminator, is osvbng-qos's, beside the tree's other
// rules), and the two the design's backup gate needs:
//
//   - every member of the group lists the terminator as a logical-port.
//     Every member holds the tunnel on the one VTEP address, and the
//     group's state gates a member only on its logical ports, so a
//     backup that did not list it would transmit into the tunnel as if
//     it were the active (design/vxlan.md "The backup gate").
//   - not under track-logical-port, where a member holds the group
//     active while its logical port is up: a tunnel is up on every
//     member at once, so every member would be active, and TR-459 6.7.6
//     assumes an active-backup access link the tunnel does not give.
//
// T4 is held against the ports of every user-plane, not the group's
// members alone: the CP's own reading of a logical port (the placement
// candidates, the span rule) is by name across the shard, so a port of
// another user-plane with the terminator's name would be read as the
// terminator there.
func verifyTerminators(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, c := range cfg.Circuits.Circuit {
		h := c.Handover.Config
		name := "circuit " + c.Config.ID
		switch {
		case h.ParentType == parentVXLAN && h.VxlanTerminator == "":
			return fmt.Errorf("%s: parent-type VXLAN_TERMINATOR needs a vxlan-terminator (design/vxlan.md T5)", name)
		case h.ParentType == parentVXLAN && h.Port != "":
			return fmt.Errorf("%s: parent-type VXLAN_TERMINATOR takes no port, its parent is the terminator (design/vxlan.md T5)", name)
		case h.ParentType != parentVXLAN && h.VxlanTerminator != "":
			return fmt.Errorf("%s: vxlan-terminator is the parent of parent-type VXLAN_TERMINATOR only, not of %s", name, h.ParentType)
		}
	}
	if len(cfg.VxlanTerminators.VxlanTerminator) == 0 {
		return nil
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	groups := map[string]groupConfig{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		groups[g.Config.Name] = g
	}
	vteps := map[string]string{}  // instance, address, VNI and port to the terminator
	decap6 := map[string]string{} // instance, remote, VNI and port to the IPv6 terminator
	evpn := evpnHeld{vnis: map[string]map[uint32]string{}, rds: map[string]map[string]string{}}
	type v6key struct {
		name string
		evpn bool
	}
	v6keys := map[string]v6key{} // member, instance, VNI and port to an IPv6 terminator
	for _, tc := range cfg.VxlanTerminators.VxlanTerminator {
		c := tc.Config
		name := "vxlan-terminator " + c.Name
		local, err := vtepAddress(name, "local-address", c.LocalAddress)
		if err != nil {
			return err
		}
		// E0: the remote comes from one place (ADR 0091 point 4).
		evpnSet := c.EvpnRouteDistinguisher != "" || len(c.EvpnImportRouteTarget) > 0 || len(c.EvpnExportRouteTarget) > 0
		switch {
		case c.Evpn && c.RemoteAddress != "":
			return fmt.Errorf("%s: remote-address %s and evpn both name the remote; set one (design/vxlan.md E0)", name, c.RemoteAddress)
		case !c.Evpn && c.RemoteAddress == "":
			return fmt.Errorf("%s: no remote-address and evpn false; set one (design/vxlan.md E0)", name)
		case !c.Evpn && evpnSet:
			return fmt.Errorf("%s: the evpn route distinguisher and targets need evpn true (design/vxlan.md E0)", name)
		}
		var remote netip.Addr
		if !c.Evpn {
			if remote, err = vtepAddress(name, "remote-address", c.RemoteAddress); err != nil {
				return err
			}
		}
		g := groups[c.ResilienceGroup] // that it exists is the leafref's
		la, err := terminatorLocal(tc, groupLocalAddresses(g, defaultInstance))
		if err != nil {
			return err
		}
		// VPP's IPv6 decap key holds no local address, and a learned
		// remote is not known here: a static IPv6 terminator and one
		// learned by EVPN with one VNI, port and instance on a common
		// member would share the key the moment the fabric names the
		// static one's remote, and the learned one could never take it.
		if local.Is6() {
			for _, m := range g.Members.Member {
				key := fmt.Sprintf("%s|%s|%d|%d", m.Config.UserPlane, la.GetNetworkInstance(), c.Vni, c.UDPPort)
				if other, ok := v6keys[key]; ok && other.evpn != c.Evpn {
					return fmt.Errorf("%s: vxlan-terminator %s has vni %d, udp-port %d and the instance on user-plane %s, one learned by evpn and one static, which share one IPv6 decapsulation key once the remote is learned (design/vxlan.md E2)", name, other.name, c.Vni, c.UDPPort, m.Config.UserPlane)
				}
				v6keys[key] = v6key{name: c.Name, evpn: c.Evpn}
			}
		}
		if c.Evpn {
			if err := evpn.verify(tc, la, g); err != nil {
				return err
			}
		} else {
			if local.Is4() != remote.Is4() {
				return fmt.Errorf("%s: remote-address %s is not of the family of local-address %s (design/vxlan.md T2)", name, c.RemoteAddress, c.LocalAddress)
			}
			if local == remote {
				return fmt.Errorf("%s: remote-address %s is the local-address (design/vxlan.md T2)", name, c.RemoteAddress)
			}
			// VPP's IPv6 decap key holds no local address (the remote, the
			// UDP port, the encap FIB and the VNI), so two IPv6 terminators
			// that share those would take each other's frames whatever
			// their local addresses or groups. Two learned ones meet on a
			// UP only with one VNI, which E2 refuses.
			if remote.Is6() {
				key := fmt.Sprintf("%s|%s|%d|%d", la.GetNetworkInstance(), remote, c.Vni, c.UDPPort)
				if other, ok := decap6[key]; ok {
					return fmt.Errorf("%s: vxlan-terminator %s has the same remote-address, vni %d, udp-port %d and instance, which is one IPv6 decapsulation key whatever the local address (design/vxlan.md T3)", name, other, c.Vni, c.UDPPort)
				}
				decap6[key] = c.Name
			}
		}
		// One VNI per VTEP and port (rfc7348 5: the VNI designates one
		// overlay network); VPP keys its decap on the remote too, but
		// EVPN has one remote per VNI (ADR 0091 point 4).
		key := fmt.Sprintf("%s|%s|%d|%d", la.GetNetworkInstance(), local, c.Vni, c.UDPPort)
		if other, ok := vteps[key]; ok {
			return fmt.Errorf("%s: vxlan-terminator %s has the same local-address, vni %d and udp-port %d, one VNI per VTEP and port (design/vxlan.md T3)", name, other, c.Vni, c.UDPPort)
		}
		vteps[key] = c.Name
		if ups := ports[c.Name]; len(ups) > 0 {
			return fmt.Errorf("%s: user-plane %s has a port of that name; a logical port's name is one parent across the shard's ports and terminators (design/vxlan.md T4)", name, ups[0])
		}
		for _, m := range g.Members.Member {
			if !slices.Contains(m.Config.LogicalPort, c.Name) {
				return fmt.Errorf("%s: member %s of resilience-group %s does not list it as a logical-port; every member holds the tunnel, and a backup is kept from transmitting into it only through its logical ports (design/vxlan.md, The backup gate)", name, m.Config.UserPlane, c.ResilienceGroup)
			}
		}
		if g.Config.TrackLogicalPort {
			return fmt.Errorf("%s: resilience-group %s tracks its logical ports, and a tunnel is up on every member at once, so every member would hold the group active (TR-459 6.7.6 assumes an active-backup access link)", name, c.ResilienceGroup)
		}
	}
	owner := terminatorGroups(cfg)
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			for _, p := range m.Config.LogicalPort {
				if other, ok := owner[p]; ok && other != g.Config.Name {
					return fmt.Errorf("resilience-group %s: member %s lists vxlan-terminator %s of resilience-group %s as a logical-port; a terminator is a parent of its own group's members only (design/vxlan.md T6)", g.Config.Name, m.Config.UserPlane, p, other)
				}
			}
		}
	}
	return nil
}

// terminatorEntity is the VxlanTerminator a terminator renders to on
// every member of its group (design/vxlan.md "The CP render"; VXL-7):
// the group's local address it names, as the group's Srg carries it,
// that address's instance as the Vrf id (empty for the default, as
// tunnelGroupTransport has it) and the group as srg_id. Both addresses
// are in their canonical form (groupLocalAddresses for the local one),
// so a spelling rewritten in the tree changes nothing on a UP. What the
// entity cannot be built without is refused by name here whatever
// verifiers the schema was assembled with (rule 8a), as a tunnel
// group's is.
func terminatorEntity(tc terminatorConfig, locals map[string][]*upv1.SrgLocalAddress) (*upv1.Entity, error) {
	c := tc.Config
	la, err := terminatorLocal(tc, locals[c.ResilienceGroup])
	if err != nil {
		return nil, err
	}
	vt := &upv1.VxlanTerminator{
		Id: c.Name, Vni: c.Vni, LocalAddress: la.GetAddress(), NetworkInstance: la.GetNetworkInstance(),
		UdpPort: c.UDPPort, Mtu: c.MTU, SrgId: c.ResilienceGroup,
	}
	if c.Evpn {
		// The remote is learned on the UP (ADR 0091 point 3); the RD and
		// targets are the operator's or, empty, the stack's (point 4).
		vt.Evpn = &upv1.VxlanEvpn{RouteDistinguisher: c.EvpnRouteDistinguisher,
			ImportRouteTargets: c.EvpnImportRouteTarget, ExportRouteTargets: c.EvpnExportRouteTarget}
	} else {
		vt.RemoteAddress = c.RemoteAddress
		if a, err := netip.ParseAddr(c.RemoteAddress); err == nil {
			vt.RemoteAddress = a.String()
		}
	}
	return &upv1.Entity{Kind: &upv1.Entity_VxlanTerminator{VxlanTerminator: vt}}, nil
}

// helloSource is what a member advertised in its Hello (cp.Server,
// ADR 0032 point 5). A Placer that is not one, a test's fake, gates
// nothing.
type helloSource interface {
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// lacksVXLAN is a member that associated without TRANSPORT_VXLAN: it
// would refuse a terminator by name, so it is given none and the
// reconcile names it (design/vxlan.md "The contract"). A member that is
// not associated is placed, as a tunnel group's is (the l2tp
// component's refuse): it gets the terminator at its full sync, and the
// first report of the association runs the render again. A Hello that
// names no access technology says nothing yet, as the server's session
// gate reads it (advertisesLocked): the agent's first Hello of a life
// leaves before its dataplane is attached, and withholding against it
// would take the circuits off a member that is only restarting.
//
// A terminator learned by EVPN needs vxlan_evpn beside the transport
// (contract v0.17): a member without it would hold a tunnel that never
// learns a remote, so it is given neither, the same way.
func lacksVXLAN(hellos helloSource, up string, evpn bool) (string, bool) {
	if hellos == nil {
		return "", false
	}
	caps, ok := hellos.Capabilities(up)
	if !ok || len(caps.GetAccessTechnologies()) == 0 {
		return "", false
	}
	switch {
	case !slices.Contains(caps.GetTransports(), upv1.Transport_TRANSPORT_VXLAN):
		return "TRANSPORT_VXLAN", true
	case evpn && !caps.GetVxlanEvpn():
		return "vxlan_evpn (a remote learned by EVPN)", true
	}
	return "", false
}

// lacksL2GW reports whether a member's Hello says it holds no L2GW
// circuit (bng_l2gw absent, contract v0.18). A member not yet heard
// from is placed as any other, and refuses what it cannot hold.
func lacksL2GW(hellos helloSource, up string) bool {
	if hellos == nil {
		return false
	}
	caps, ok := hellos.Capabilities(up)
	if !ok || len(caps.GetAccessTechnologies()) == 0 {
		return false
	}
	return !slices.Contains(caps.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW)
}

// ParentMTUs is each logical port's MTU by the user planes that hold
// it: a port's from user-planes (an unset leaf DefaultMTU), a VXLAN
// terminator's from its mtu leaf on every member of its group. Either
// is the IP MTU of the circuits on the parent (design/vxlan.md "The
// tree": the operator states the inner MTU and the UP adds the tags and
// the encapsulation), what a verifier holding a circuit to its link
// reads (osvbng-pppoe's max-payload).
func ParentMTUs(t *config.Tree) (map[string]map[string]uint32, error) {
	out, err := userplanes.MTUs(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return nil, err
	}
	members := map[string][]string{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			members[g.Config.Name] = append(members[g.Config.Name], m.Config.UserPlane)
		}
	}
	for _, tc := range cfg.VxlanTerminators.VxlanTerminator {
		c := tc.Config
		for _, up := range members[c.ResilienceGroup] {
			if out[c.Name] == nil {
				out[c.Name] = map[string]uint32{}
			}
			out[c.Name][up] = c.MTU
		}
	}
	return out, nil
}
