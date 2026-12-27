// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	_ "embed"
	"fmt"
	"net/netip"

	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

//go:embed yang/osvbng-l2tp.yang
var moduleYANG string

// Module is the l2tp YANG module as loaded into the schema: the L2TP
// identity, the tunnel profiles, tunnel sets and l2tp profiles, the
// tunnel group's and the LAC binding's augments of the circuit, the
// LOCAL user's tunnel set and the state lists, all by augment (ADR
// 0030, ADR 0075).
var Module = config.Module{Name: "osvbng-l2tp", YANG: moduleYANG}

// Registration is what main hands the config component: the module,
// its verifiers and its classifier. No reconciler: a profile, a set
// and a binding are read when a tunnel is opened or a session
// admitted, and the tunnel group's circuit is placed by its own
// entities. The state lists and the tunnel's clear action are
// registered by the component that fills them.
func Registration() config.Registration {
	return config.Registration{
		Component: "l2tp",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"l2tp-tunnel-profile": verifyTunnelProfiles,
			"l2tp-tunnel-set":     verifyTunnelSets,
			"l2tp-tunnel-group":   verifyTunnelGroups,
			"l2tp-lac-binding":    verifyLacBindings,
			"l2tp-profile":        verifyProfiles,
		},
		Classifiers: []config.Classifier{classify},
	}
}

// minRetransmissionCap is rfc2661 5.8's floor: "if a cap is
// implemented, it MUST be no less than 8 seconds".
const minRetransmissionCap = 8

// standardPHBs are the recommended codepoints control-dscp and
// session-dscp may name (ADR 0078 point 7: "each names a standard PHB
// by its recommended codepoint"), from the texts in the corpus: the
// eight class selector codepoints xxx000 with the Default PHB's
// 000000 among them (rfc3140 section 3, citing rfc2474), and the
// twelve Assured Forwarding codepoints and Expedited Forwarding's
// 101110 as rfc4594 Figure 3 lists them (rfc2597, rfc3246). A PHB
// standardised by a text the corpus does not hold is refused until
// its text is read.
var standardPHBs = map[uint8]string{
	0: "DF", 8: "CS1", 16: "CS2", 24: "CS3", 32: "CS4", 40: "CS5", 48: "CS6", 56: "CS7",
	10: "AF11", 12: "AF12", 14: "AF13",
	18: "AF21", 20: "AF22", 22: "AF23",
	26: "AF31", 28: "AF32", 30: "AF33",
	34: "AF41", 36: "AF42", 38: "AF43",
	46: "EF",
}

// verifyTunnelProfiles (osvbng:validate "l2tp-tunnel-profile"): the
// retransmission cap's floor, a rate with its burst, the two DSCP
// values and the number formats' variables (design/l2tp.md "The
// tree").
func verifyTunnelProfiles(t *config.Tree) error {
	own, _ := readConfig(t)
	for _, p := range own.TunnelProfiles.TunnelProfile {
		c := p.Config
		name := "l2tp tunnel profile " + c.Name
		if c.RetransmissionCap < minRetransmissionCap {
			return fmt.Errorf("%s: retransmission-cap %d is below %d seconds (rfc2661 5.8)", name, c.RetransmissionCap, minRetransmissionCap)
		}
		// ADR 0080 point 3: no burst is derived from a rate, and a
		// burst alone limits nothing.
		if (c.ControlRate == 0) != (c.ControlBurst == 0) {
			return fmt.Errorf("%s: control-rate and control-burst go together (ADR 0080 point 3)", name)
		}
		for _, d := range []struct {
			leaf  string
			value *uint8
		}{{"control-dscp", c.ControlDSCP}, {"session-dscp", c.SessionDSCP}} {
			if d.value == nil {
				continue
			}
			if _, ok := standardPHBs[*d.value]; !ok {
				return fmt.Errorf("%s: %s %d is not a standard PHB's recommended codepoint (rfc3140 section 2; ADR 0078 point 7)", name, d.leaf, *d.value)
			}
		}
		// ADR 0075 point 5: the aaa component's variables, as
		// username-format has them, and no other.
		for _, f := range []struct{ leaf, format string }{
			{"calling-number-format", c.CallingNumberFormat},
			{"called-number-format", c.CalledNumberFormat},
			{"sub-address-format", c.SubAddressFormat},
		} {
			if err := aaa.CheckFormat(f.format); err != nil {
				return fmt.Errorf("%s: %s %w", name, f.leaf, err)
			}
		}
	}
	return nil
}

// verifyTunnelSets (osvbng:validate "l2tp-tunnel-set"): a server
// endpoint is an address. The union's IPv6 member admits a character
// set, not a structure (osvbng-types), and an endpoint that does not
// parse would be an LNS no tunnel can be opened to.
func verifyTunnelSets(t *config.Tree) error {
	own, _ := readConfig(t)
	for _, s := range own.TunnelSets.TunnelSet {
		for _, tun := range s.Tunnels.Tunnel {
			if _, err := netip.ParseAddr(tun.Config.ServerEndpoint); err != nil {
				return fmt.Errorf("l2tp tunnel set %s: tunnel %s: server-endpoint %q is not an address", s.Config.Name, tun.Config.Name, tun.Config.ServerEndpoint)
			}
		}
	}
	return nil
}

// verifyTunnelGroups (osvbng:validate "l2tp-tunnel-group"; ADR 0075
// point 12): what a circuit whose handover parent is L2TP holds.
// Exactly one resilience group, since a tunnel belongs to one (ADR
// 0069 point 1); an l2tp profile and a subscriber profile, since its
// sessions are admitted like any other's (ADR 0071 point 2); at least
// one peer, since the user plane redirects a first SCCRQ only from one
// (ADR 0080 point 1); no port, no tags, no punt protocol and no pppoe
// or ipoe profile, since nothing of an Ethernet access reaches it; a
// local address of its group in the handover's instance of its peers'
// family, the tunnel's endpoint (ADR 0069 point 3); a setup rate with
// its burst (ADR 0080 point 3); and a peer prefix of one instance and
// group in one circuit, so an SCCRQ's source finds one tunnel group.
//
// Two more from ADR 0087. Its peers are of one address family (point
// 10): the circuit's L2tpTransport carries one local address, so an
// operator configures one tunnel group per family. And no two of its
// peer entries overlap (point 11), "so a source address has one entry,
// one Host Name and one secret".
//
// And one tunnel group per local address (point 18): the user plane
// keys a tunnel group's circuit by its table and local address, so a
// second circuit there would replace the first. The address is the one
// the access component renders into the circuit's L2tpTransport, its
// group's in the handover's instance of its peers' family, so two
// tunnel groups of one group, instance and family always meet, and so
// do two groups configured with one address in one instance. Several
// tunnel groups at one address, told apart by their peers, is osvbng
// #594.
//
// The instance itself is required: point 12 names "the handover's
// instance" and no text says what an unset one means, so it is
// refused, not read as any default (rule 8a).
func verifyTunnelGroups(t *config.Tree) error {
	_, access := readConfig(t)
	locals := groupLocalAddresses(access)
	type peerKey struct {
		instance, group string
		prefix          netip.Prefix
	}
	owner := map[peerKey]string{}
	type endpoint struct {
		instance string
		address  netip.Addr
	}
	holder := map[endpoint]string{}
	for _, c := range access.Circuits.Circuit {
		h := c.Handover.Config
		if h.ParentType != handoverL2TP {
			continue
		}
		cc := c.Config
		name := "circuit " + cc.ID + ": an L2TP tunnel group"
		switch {
		case len(cc.ResilienceGroups) != 1:
			return fmt.Errorf("%s names exactly one resilience group, not %d (ADR 0069 point 1)", name, len(cc.ResilienceGroups))
		case cc.L2tpProfile == "":
			return fmt.Errorf("%s needs an l2tp-profile (ADR 0075 point 12)", name)
		case cc.SubscriberProfile == "":
			return fmt.Errorf("%s needs a subscriber-profile (ADR 0075 point 12)", name)
		case len(c.Handover.Peers.Peer) == 0:
			return fmt.Errorf("%s needs at least one peer (ADR 0075 point 12)", name)
		case h.Port != "":
			return fmt.Errorf("%s has no port, it names %q (ADR 0075 point 12)", name, h.Port)
		case len(c.Handover.Tags.Tag) > 0:
			return fmt.Errorf("%s has no tags (ADR 0075 point 12)", name)
		case len(cc.PuntProtocol) > 0:
			return fmt.Errorf("%s has no punt-protocol, its control messages are redirected by its tunnels (ADR 0073 point 5)", name)
		case cc.PppoeProfile != "":
			return fmt.Errorf("%s has no pppoe-profile (ADR 0075 point 12)", name)
		case cc.IpoeProfile != "":
			return fmt.Errorf("%s has no ipoe-profile (ADR 0075 point 12)", name)
		case h.NetworkInstance == "":
			return fmt.Errorf("%s needs handover network-instance, the instance of its group's local address (ADR 0075 point 12)", name)
		case (h.SetupRate == 0) != (h.SetupBurst == 0):
			return fmt.Errorf("%s: setup-rate and setup-burst go together (ADR 0080 point 3)", name)
		}
		group := cc.ResilienceGroups[0]
		var own []netip.Prefix
		for _, p := range c.Handover.Peers.Peer {
			prefix, err := netip.ParsePrefix(p.Config.Prefix)
			if err != nil { // covskip: the schema's ip-prefix type refuses it first (TestATunnelGroupsPeerIsAPrefix)
				return fmt.Errorf("%s: peer %q is not a prefix", name, p.Config.Prefix)
			}
			prefix = prefix.Masked()
			family := "IPv4"
			if prefix.Addr().Is6() {
				family = "IPv6"
			}
			for _, other := range own {
				if other.Addr().Is6() != prefix.Addr().Is6() {
					return fmt.Errorf("%s: peers %s and %s are of both address families, a tunnel group has one local address: configure one tunnel group per family (ADR 0087 point 10)", name, other, prefix)
				}
				if other.Overlaps(prefix) {
					return fmt.Errorf("%s: peers %s and %s overlap, a source address has one peer entry (ADR 0087 point 11)", name, other, prefix)
				}
			}
			own = append(own, prefix)
			if _, ok := locals[localAddressKey{group, h.NetworkInstance, prefix.Addr().Is6()}]; !ok {
				return fmt.Errorf("%s: resilience-group %s has no %s local address in network-instance %s for peer %s (ADR 0069 point 3)", name, group, family, h.NetworkInstance, prefix)
			}
			key := peerKey{h.NetworkInstance, group, prefix}
			if other, ok := owner[key]; ok {
				return fmt.Errorf("%s: peer %s of network-instance %s and resilience-group %s is already circuit %s's, a peer prefix belongs to one circuit (ADR 0075 point 12)", name, prefix, h.NetworkInstance, group, other)
			}
			owner[key] = cc.ID
		}
		// The peers are of one family and the group has an address of
		// it in the instance, both held above.
		at := endpoint{h.NetworkInstance, locals[localAddressKey{group, h.NetworkInstance, own[0].Addr().Is6()}]}
		if other, ok := holder[at]; ok {
			return fmt.Errorf("%s: its local address %s in network-instance %s is already circuit %s's, a user plane holds one tunnel group per local address (ADR 0087 point 18)", name, at.address, h.NetworkInstance, other)
		}
		holder[at] = cc.ID
	}
	return nil
}

// verifyLacBindings (osvbng:validate "l2tp-lac-binding"; ADR 0075
// points 10 and 12): a binding has both tunnel-profile and
// network-instance (a cross-module augment may not make a leaf
// mandatory, CFG-43); each candidate resilience group of the circuit
// has a local address in that instance, the source of its tunnels
// (ADR 0069 point 3); and the profile it names holds both connect
// speeds, since the (Tx) Connect Speed is mandatory in the ICCN and a
// session whose PPPoE tag gave no rate has nothing else to send (ADR
// 0075 point 4, ADR 0078 point 3).
func verifyLacBindings(t *config.Tree) error {
	own, access := readConfig(t)
	locals := groupLocalAddresses(access)
	groups := pipeline.CircuitGroups(t)
	profiles := map[string]tunnelProfileLeaves{}
	for _, p := range own.TunnelProfiles.TunnelProfile {
		profiles[p.Config.Name] = p.Config
	}
	for _, c := range access.Circuits.Circuit {
		lac := c.Lac.Config
		name := "circuit " + c.Config.ID + ": lac"
		switch {
		case lac.TunnelProfile == "" && lac.NetworkInstance == "" && lac.TunnelSet == "":
			continue
		case lac.TunnelProfile == "":
			return fmt.Errorf("%s needs tunnel-profile, without it the circuit is not a LAC and its other lac leaves are read by nothing (ADR 0075 point 10)", name)
		case lac.NetworkInstance == "":
			return fmt.Errorf("%s needs network-instance with tunnel-profile (ADR 0075 point 12)", name)
		}
		for _, g := range groups[c.Config.ID] {
			_, v4 := locals[localAddressKey{g, lac.NetworkInstance, false}]
			_, v6 := locals[localAddressKey{g, lac.NetworkInstance, true}]
			if !v4 && !v6 {
				return fmt.Errorf("%s: resilience-group %s has no local address in network-instance %s (ADR 0069 point 3)", name, g, lac.NetworkInstance)
			}
		}
		// The leafref holds the profile to exist.
		if p := profiles[lac.TunnelProfile]; p.TxConnectSpeed == nil || p.RxConnectSpeed == nil {
			return fmt.Errorf("%s: tunnel profile %s needs tx-connect-speed and rx-connect-speed (rfc2661 4.4.6; ADR 0075 point 4)", name, lac.TunnelProfile)
		}
	}
	return nil
}

// verifyProfiles (osvbng:validate "l2tp-profile"): ADOPT of
// authentication without ADOPT of LCP is refused, since a
// renegotiated LCP voids the authentication that ran under the old
// one (ADR 0077 point 6); and the ipv6 container's rules, which the
// shared grouping's own tag gives the pppoe component for a pppoe
// profile only (a verifier name is one component's): the DUID-EN
// identifier when the family is enabled (ADR 0040 point 4) and the
// hub groupings' rules (dhcpv6.VerifyTimers, dhcpv6.VerifyRA).
func verifyProfiles(t *config.Tree) error {
	own, _ := readConfig(t)
	for _, p := range own.Profiles.Profile {
		c := p.Config
		name := "l2tp profile " + c.Name
		if c.ProxyAuthentication == "ADOPT" && c.ProxyLCP != "ADOPT" {
			return fmt.Errorf("%s: proxy-authentication ADOPT needs proxy-lcp ADOPT (ADR 0077 point 6)", name)
		}
		if p.IPv6 == nil {
			continue
		}
		v6 := p.IPv6.Config
		if v6.Enabled && v6.ServerDUID == "" {
			return fmt.Errorf("%s: ipv6 is enabled without a server-duid (ADR 0040 point 4)", name)
		}
		if err := dhcpv6.VerifyTimers(name, v6.ServerTimers); err != nil {
			return err
		}
		if err := dhcpv6.VerifyRA(name, v6.RAConfig); err != nil {
			return err
		}
		// The mode's companions (ADR 0106 point 1; PPR-11).
		if err := dhcpv6.VerifyRelay(name, v6.RelayLeaves); err != nil {
			return err
		}
	}
	return nil
}

// classify: every change in the module is hitless to what exists
// (design/l2tp.md "The tree"). A tunnel runs under the leaves it was
// opened with and a session under the ones it was admitted with, so a
// changed or deleted profile, set, peer or binding reaches the next
// tunnel and the next admission and drops nothing; ending what exists
// is the operator's clear. It answers per change, which is per leaf,
// and has no opinion on another module's subtree.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
