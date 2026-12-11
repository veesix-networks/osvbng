// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pppoe owns the PPPoE access protocol (research/pppoe.md,
// ADR 0032, context/design/pppoe-and-radius.md): the pppoe profiles,
// the circuit's binding to one and the session's PPPoE evidence, as
// the module here; the frontend (discovery, LCP, PAP and CHAP against
// the policy's provider, IPCP from the Allocator, the goodbye of ADR
// 0032 point 2) lands with the frontend issue and touches no core
// file (rule 6).
//
// Resilience contract (rule 10): a profile applies on every member of
// a group identically; the binding is on the circuit, which is placed
// on every member; the session id is unique per circuit identity and
// host MAC, the same on every member (rule 5); the echo offload runs
// on the active member only and the backup generates nothing (ADR
// 0032 point 8). Nothing here is per UP.
package pppoe

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"

	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

//go:embed yang/osvbng-pppoe.yang
var pppoeYANG string

// Module is the pppoe YANG module as loaded into the schema: the PPPOE
// access protocol, its profiles, the circuit binding and the session's
// PPPoE evidence, all by augment (ADR 0030, YM-20).
var Module = config.Module{Name: "osvbng-pppoe", YANG: pppoeYANG}

// Registration is what main hands the config component. No reconciler:
// a profile is read when a host is admitted; the circuit's punt of
// PPPOE_DISCOVERY and PPPOE_SESSION is the access module's.
func Registration() config.Registration {
	return config.Registration{
		Component:   "pppoe",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"pppoe-service-names": verifyServiceNames, "pppoe-ipv6": verifyIPv6, "pppoe-max-payload": verifyMaxPayload},
		Classifiers: []config.Classifier{classify},
	}
}

// The running tree's pppoe profiles, as plain JSON decodes them
// (defaults materialised, identityrefs as bare names): the verifiers
// read the policy, the list, max-payload and the ipv6 container; the frontend's
// renderer reads every leaf through its own struct (delivery.go).
type profilesConfig struct {
	Profile []struct {
		Config struct {
			Name              string   `json:"name"`
			ServiceNamePolicy string   `json:"service-name-policy"`
			ServiceNames      []string `json:"service-names"`
			MaxPayload        uint16   `json:"max-payload"`
		} `json:"config"`
		IPv6 *struct {
			Config ipv6Config `json:"config"`
		} `json:"ipv6"`
	} `json:"profile"`
}

// verifyIPv6 (osvbng:validate "pppoe-ipv6"): the DUID-EN identifier is
// required when the family is enabled (ADR 0040 point 4; a mandatory
// leaf would force the container on a v4-only profile), and the hub
// groupings' rules hold (dhcpv6.VerifyTimers, dhcpv6.VerifyRA), the twin of the ipoe module's ipoe-families, dhcpv6-timers
// and ipv6-ra for a pppoe profile (issue #205).
func verifyIPv6(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if p.IPv6 == nil {
			continue
		}
		c := &p.IPv6.Config
		name := "pppoe profile " + p.Config.Name
		if c.Enabled && c.ServerDUID == "" {
			return fmt.Errorf("%s: ipv6 is enabled without a server-duid (ADR 0040 point 4)", name)
		}
		if err := dhcpv6.VerifyTimers(name, dhcpv6.ServerTimers{PreferredLifetime: c.PreferredLifetime, ValidLifetime: c.ValidLifetime, RenewalTime: c.RenewalTime, RebindingTime: c.RebindingTime}); err != nil {
			return err
		}
		if err := dhcpv6.VerifyRA(name, dhcpv6.RAConfig{RaInterval: c.RaInterval, RouterLifetime: c.RouterLifetime, DNSServer: c.DNSServer, DNSSearch: c.DNSSearch}); err != nil {
			return err
		}
		// The mode's companions (ADR 0106 point 1; PPR-11).
		if err := dhcpv6.VerifyRelay(name, c.RelayLeaves); err != nil {
			return err
		}
	}
	return nil
}

var profilesPath = config.MustParsePath("/subscriber-management/pppoe/profiles")

func decode(t *config.Tree) (profilesConfig, error) {
	var cfg profilesConfig
	err := t.Decode(profilesPath, &cfg)
	return cfg, err
}

// verifyServiceNames (osvbng:validate "pppoe-service-names"): a
// service-names list is read under ACCEPT_LISTED only (rfc2516 sec 9's
// second policy); under ACCEPT_ANY every PADI is served and nothing is
// advertised, so a list there is a misconfiguration the operator is
// told at commit, never a list silently ignored (the username-format
// stance: refuse, never guess).
func verifyServiceNames(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		c := p.Config
		if c.ServiceNamePolicy == "ACCEPT_ANY" && len(c.ServiceNames) > 0 {
			return fmt.Errorf("pppoe profile %s: service-names are read under ACCEPT_LISTED only (rfc2516 sec 9); ACCEPT_ANY serves every name", c.Name)
		}
	}
	return nil
}

// pppoeOverhead is what a PPP payload carries inside an Ethernet
// payload: the 6 octet PPPoE header and the 2 octet PPP Protocol field
// (rfc2516 sec 7, rfc4638 5.1's "Interface MTU-8").
const pppoeOverhead = 8

// verifyMaxPayload (osvbng:validate "pppoe-max-payload"): a profile's
// max-payload plus the PPPoE overhead fits the mtu of every port a
// circuit bound to it rides, on every user-plane holding that port
// (rfc4638 5.1). The frontend caps the MRU at min(tag, max-payload),
// so this check is what makes that the spec's min(tag, MTU-8): a
// profile promising an MRU the port cannot carry is refused at the
// commit, whichever side changed (the profile raised, the port
// lowered, a circuit rebound). An unset mtu is 1500 (ADR 0052 point
// 4), so the default 1492 fits it exactly. VLAN tags add nothing: the
// port's mtu is the Ethernet payload, VPP's frame allowance is the
// header and two tags beyond it (vnet/ethernet/interface.c,
// frame_overhead), a circuit carries at most two (osvbng-access tag
// position 1..2), and its sub-interface takes the port's L3 MTU as is
// (the driver's inheritParentMTU). The same check on every member of a
// group is what lets a session move without its MRU changing (rule 10;
// the group verifier already holds the members' MTUs equal). A circuit
// inside a VXLAN terminator is held to the terminator's mtu, the IP
// MTU of its circuits as a port's mtu is (design/vxlan.md "The tree").
func verifyMaxPayload(t *config.Tree) error {
	profiles, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	maxPayload := map[string]uint16{}
	for _, p := range profiles.Profile {
		maxPayload[p.Config.Name] = p.Config.MaxPayload
	}
	var circuits circuitsView
	if err := t.Decode(accessPath, &circuits); err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	mtus, err := access.ParentMTUs(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, c := range circuits.Circuits.Circuit {
		name, port := c.Config.PppoeProfile, c.Handover.parent()
		mp, bound := maxPayload[name]
		if !bound {
			continue // no binding, or a dangling one the leafref refuses
		}
		// A port no user-plane holds is the access-port verifier's
		// refusal; it has no MTU to read here.
		for _, up := range slices.Sorted(maps.Keys(mtus[port])) {
			if mtu := mtus[port][up]; uint32(mp)+pppoeOverhead > mtu {
				return fmt.Errorf("pppoe profile %s: max-payload %d needs an mtu of at least %d on port %q, which circuit %s rides on user-plane %q at mtu %d (rfc4638 5.1)",
					name, mp, uint32(mp)+pppoeOverhead, port, c.Config.ID, up, mtu)
			}
		}
	}
	return nil
}

// classify: a session captures its profile at admission (the LCP
// values, the echo offload on the entity) and is never re-read against
// it; a changed profile reaches new admissions, and rebinding a circuit
// is the same. Nothing here drops a session.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
