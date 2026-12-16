// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	_ "embed"
	"fmt"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

//go:embed yang/osvbng-ipoe.yang
var ipoeYANG string

// Module is the ipoe YANG module as loaded into the schema: the IPOE
// access protocol, its profiles with one container per family, the
// circuit binding and the session's DHCPv4 evidence, all by augment
// (ADR 0030, YM-20; context/design/subscriber-management.md).
var Module = config.Module{Name: "osvbng-ipoe", YANG: ipoeYANG}

// Registration is what main hands the config component. No reconciler:
// a profile is read when a client is admitted; the circuit's punt of
// DHCPV4 is the access module's, and the access reconciler renders the
// ipv6 container's RA leaves into the circuit entity (ADR 0041).
//
// Resilience contract (rule 10): a profile applies on every member of
// a group identically; the binding is on the circuit, which is placed
// on every member; the lease and the timers are the CP's (DH4-28,
// DH4-29), so a switchover reads nothing here.
func Registration() config.Registration {
	return config.Registration{
		Component: "ipoe",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"dhcpv4-timers": verifyTimers,
			"dhcpv4-mode":   verifyMode,
			"dhcpv6-timers": verifyTimers6,
			"dhcpv6-mode":   verifyMode6,
			"ipoe-families": verifyFamilies,
			"ipoe-punt":     verifyPunt,
			"ipv6-ra":       verifyRA,
		},
		Classifiers: []config.Classifier{classify},
	}
}

// The running tree's ipoe profiles, as plain JSON decodes them: the
// verifiers read the timers and the mode's companions, the delivery
// renderer every IPv4 leaf, the access reconciler the ipv6 container
// by its own decode (the dependency runs that way, netinst's pattern).
type profilesConfig struct {
	Profile []profileEntry `json:"profile"`
}

// profileEntry is one profile as the tree holds it: the config of the
// profile itself and the two family containers beside it, OpenConfig
// shaped (config inside each, YM-11), present or nil.
type profileEntry struct {
	Config profileConfig `json:"config"`
	IPv4   *struct {
		Config  ipv4Config   `json:"config"`
		Servers relayServers `json:"servers"`
	} `json:"ipv4"`
	IPv6 *struct {
		Config  ipv6Config   `json:"config"`
		Servers relayServers `json:"servers"`
	} `json:"ipv6"`
}

// relayServers is a family's servers/server[address] list (ADR 0044
// point 7: the list that replaced the server leaf-list, so each
// server carries the relay's counters in its state), in the
// operator's order.
type relayServers struct {
	Server []struct {
		Config struct {
			Address string `json:"address"`
		} `json:"config"`
	} `json:"server"`
}

// addresses is the servers in the order listed.
func (s relayServers) addresses() []string {
	out := make([]string, 0, len(s.Server))
	for _, e := range s.Server {
		out = append(out, e.Config.Address)
	}
	return out
}

// servers4 and servers6 are the family's upstream servers, none for
// an absent container.
func (p *profileEntry) servers4() []string {
	if p.IPv4 == nil {
		return nil
	}
	return p.IPv4.Servers.addresses()
}

func (p *profileEntry) servers6() []string {
	if p.IPv6 == nil {
		return nil
	}
	return p.IPv6.Servers.addresses()
}

type profileConfig struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
}

// ipv4Config is the profile's DHCPv4 half (ADR 0040 point 3's ipv4
// presence container).
type ipv4Config struct {
	Enabled            bool   `json:"enabled"`
	AddressModel       string `json:"address-model"`
	LeaseTime          uint32 `json:"lease-time"`
	RenewalTime        uint32 `json:"renewal-time"`
	RebindingTime      uint32 `json:"rebinding-time"`
	LeaseGrace         uint32 `json:"lease-grace"`
	OfferTimeout       uint32 `json:"offer-timeout"`
	DeclineHold        uint32 `json:"decline-hold"`
	DomainName         string `json:"domain-name"`
	MaxHops            uint8  `json:"max-hops"`
	TransactionTimeout uint32 `json:"transaction-timeout"`
	Option82CircuitID  string `json:"option-82-circuit-id"`
	Option82RemoteID   string `json:"option-82-remote-id"`
	ClientLease        uint32 `json:"client-lease"`
}

// ipv6Config is the profile's IPv6 half: the RA leaves (ADR 0041
// point 3) and the DHCPv6 server leaves (ADR 0040 points 4 to 7).
type ipv6Config struct {
	Enabled        bool     `json:"enabled"`
	RaInterval     uint16   `json:"ra-interval"`
	RouterLifetime *uint16  `json:"router-lifetime"`
	HopLimit       uint8    `json:"hop-limit"`
	MTU            uint32   `json:"mtu"`
	DNSServer      []string `json:"dns-server"`
	DNSSearch      []string `json:"dns-search"`

	ServerDUID        string `json:"server-duid"`
	PreferredLifetime uint32 `json:"preferred-lifetime"`
	ValidLifetime     uint32 `json:"valid-lifetime"`
	RenewalTime       uint32 `json:"renewal-time"`
	RebindingTime     uint32 `json:"rebinding-time"`
	RapidCommit       *bool  `json:"rapid-commit"`
	OfferTimeout      uint32 `json:"offer-timeout"`
	DeclineHold       uint32 `json:"decline-hold"`

	// The relay leaves (ADR 0040 points 8 and 10; design/dhcpv6-ipoe.md,
	// "The configuration (osvbng-ipoe 0.7.0, #204)"); the servers are
	// the list beside this container (profileEntry.IPv6.Servers).
	TransactionTimeout     uint32 `json:"transaction-timeout"`
	RemoteID               string `json:"remote-id"`
	SubscriberID           string `json:"subscriber-id"`
	ClientLinkLayerAddress *bool  `json:"client-link-layer-address"`
	ClientLease            uint32 `json:"client-lease"`
	// The neighbour probe of a session a Router Solicitation started
	// (ADR 0105 point 4).
	NeighborProbeInterval uint16 `json:"neighbor-probe-interval"`
	NeighborProbeRetries  uint8  `json:"neighbor-probe-retries"`
}

// rapidCommit is the leaf with its default of true (ADR 0040 point 5).
func (c *ipv6Config) rapidCommit() bool { return c.RapidCommit == nil || *c.RapidCommit }

// clientLinkLayer is the leaf with its default of true (ADR 0040 point
// 8: the client's MAC is a fact, not operator identity).
func (c *ipv6Config) clientLinkLayer() bool {
	return c.ClientLinkLayerAddress == nil || *c.ClientLinkLayerAddress
}

// The modes, as the tree encodes identities without the module prefix.
const (
	ModeServer = "SERVER"
	ModeRelay  = "RELAY"
	ModeProxy  = "PROXY"
)

// verifyFamilies (osvbng:validate "ipoe-families"): a profile serves at
// least one family (ADR 0040 point 3); one with neither admits nobody
// and is a configuration error, not a quiet profile.
func verifyFamilies(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		v4 := p.IPv4 != nil && p.IPv4.Config.Enabled
		v6 := p.IPv6 != nil && p.IPv6.Config.Enabled
		if !v4 && !v6 {
			return fmt.Errorf("ipoe profile %s: neither ipv4 nor ipv6 is enabled (ADR 0040 point 3)", p.Config.Name)
		}
		// address-model is required when the family is served, no
		// default (rule 8a); a mandatory leaf would make the container
		// itself mandatory on a v6-only profile, so the verifier holds it.
		if v4 && p.IPv4.Config.AddressModel == "" {
			return fmt.Errorf("ipoe profile %s: ipv4 is enabled without an address-model", p.Config.Name)
		}
		// The DUID-EN identifier is required when IPv6 is served (ADR
		// 0040 point 4) and, like address-model, cannot be mandatory in
		// the schema without forcing the container on a v4-only profile.
		if v6 && p.IPv6.Config.ServerDUID == "" {
			return fmt.Errorf("ipoe profile %s: ipv6 is enabled without a server-duid (ADR 0040 point 4)", p.Config.Name)
		}
	}
	return nil
}

// verifyTimers6 (osvbng:validate "dhcpv6-timers"): the hub grouping's
// rule (dhcpv6.VerifyTimers: rfc9915 21.4, 21.6, 21.21, 21.22;
// ADR 0040 point 5) over every ipoe profile's ipv6 container.
func verifyTimers6(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if p.IPv6 == nil {
			continue
		}
		c := &p.IPv6.Config
		if err := dhcpv6.VerifyTimers("ipoe profile "+p.Config.Name, dhcpv6.ServerTimers{PreferredLifetime: c.PreferredLifetime, ValidLifetime: c.ValidLifetime, RenewalTime: c.RenewalTime, RebindingTime: c.RebindingTime}); err != nil {
			return err
		}
	}
	return nil
}

// verifyPunt (osvbng:validate "ipoe-punt"): a circuit bound to a profile
// that serves a family lists that family's protocol in punt-protocol,
// since a profile the user plane never punts for admits nobody and the
// refusal belongs at commit (rule 8a).
func verifyPunt(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var circuits circuitsView
	if err := t.Decode(accessPath, &circuits); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	byName := map[string]profileEntry{}
	for _, p := range cfg.Profile {
		byName[p.Config.Name] = p
	}
	for _, c := range circuits.Circuits.Circuit {
		p, ok := byName[c.Config.IpoeProfile]
		if !ok {
			continue
		}
		punts := map[string]bool{}
		for _, pp := range c.Config.PuntProtocol {
			punts[pp] = true
		}
		if p.ipv4Enabled() && !punts["DHCPV4"] {
			return fmt.Errorf("circuit %s: ipoe profile %s serves ipv4 but punt-protocol lists no DHCPV4", c.Config.ID, p.Config.Name)
		}
		if p.ipv6Enabled() && !punts["DHCPV6"] {
			return fmt.Errorf("circuit %s: ipoe profile %s serves ipv6 but punt-protocol lists no DHCPV6", c.Config.ID, p.Config.Name)
		}
		// A Router Solicitation starts a session only to give it a
		// SLAAC prefix, which a profile that serves no IPv6 never
		// advertises (ADR 0105).
		if punts["ND_RS"] && !p.ipv6Enabled() {
			return fmt.Errorf("circuit %s: punt-protocol lists ND_RS but ipoe profile %s serves no ipv6", c.Config.ID, p.Config.Name)
		}
	}
	return nil
}

func (p *profileEntry) ipv4Enabled() bool { return p.IPv4 != nil && p.IPv4.Config.Enabled }
func (p *profileEntry) ipv6Enabled() bool { return p.IPv6 != nil && p.IPv6.Config.Enabled }

// verifyMode (osvbng:validate "dhcpv4-mode"): the mode's companions
// (ADR 0039 points 4 to 7; design/dhcpv4-relay-and-proxy.md): a RELAY
// or PROXY profile names at least one server and a SERVER profile
// none; client-lease is present under PROXY and absent otherwise; the
// option 82 formats expand to the portable variables only (DH4-48).
// The companions live under ipv4; a profile without it has none to
// check until part 2's ipv6 servers.
func verifyMode(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if !p.ipv4Enabled() {
			continue
		}
		c := &p.IPv4.Config
		relaying := p.Config.Mode == ModeRelay || p.Config.Mode == ModeProxy
		switch {
		case relaying && len(p.servers4()) == 0:
			return fmt.Errorf("ipoe profile %s: mode %s needs at least one server (ADR 0039 point 5)", p.Config.Name, p.Config.Mode)
		case !relaying && len(p.servers4()) > 0:
			return fmt.Errorf("ipoe profile %s: mode %s names servers it never relays to", p.Config.Name, p.Config.Mode)
		case p.Config.Mode == ModeProxy && c.ClientLease == 0:
			return fmt.Errorf("ipoe profile %s: mode PROXY needs client-lease (ADR 0039 point 7)", p.Config.Name)
		case p.Config.Mode != ModeProxy && c.ClientLease != 0:
			return fmt.Errorf("ipoe profile %s: client-lease applies to mode PROXY only, not %s", p.Config.Name, p.Config.Mode)
		}
		for _, f := range []string{c.Option82CircuitID, c.Option82RemoteID} {
			if err := verifyFormat(f); err != nil {
				return fmt.Errorf("ipoe profile %s: option-82 format %q: %w", p.Config.Name, f, err)
			}
		}
	}
	return nil
}

// verifyMode6 (osvbng:validate "dhcpv6-mode"): the mode's IPv6
// companions (ADR 0040 points 8 and 10; design/dhcpv6-ipoe.md "The
// configuration (osvbng-ipoe 0.7.0, #204)"), the twin of verifyMode for
// a profile whose ipv6 is enabled: a RELAY or PROXY profile names at
// least one server and a SERVER profile none; client-lease is present
// under PROXY and absent otherwise; the Remote-ID and Subscriber-ID
// formats expand to the portable variables only.
func verifyMode6(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if !p.ipv6Enabled() {
			continue
		}
		c := &p.IPv6.Config
		relaying := p.Config.Mode == ModeRelay || p.Config.Mode == ModeProxy
		switch {
		case relaying && len(p.servers6()) == 0:
			return fmt.Errorf("ipoe profile %s: mode %s needs at least one dhcpv6 server under ipv6 (ADR 0040 point 8)", p.Config.Name, p.Config.Mode)
		case !relaying && len(p.servers6()) > 0:
			return fmt.Errorf("ipoe profile %s: mode %s names dhcpv6 servers it never relays to", p.Config.Name, p.Config.Mode)
		case p.Config.Mode == ModeProxy && c.ClientLease == 0:
			return fmt.Errorf("ipoe profile %s: mode PROXY needs client-lease under ipv6 (ADR 0040 point 10)", p.Config.Name)
		case p.Config.Mode != ModeProxy && c.ClientLease != 0:
			return fmt.Errorf("ipoe profile %s: ipv6 client-lease applies to mode PROXY only, not %s", p.Config.Name, p.Config.Mode)
		}
		for _, f := range []string{c.RemoteID, c.SubscriberID} {
			if err := verifyFormat(f); err != nil {
				return fmt.Errorf("ipoe profile %s: ipv6 relay option format %q: %w", p.Config.Name, f, err)
			}
		}
	}
	return nil
}

var profilesPath = config.MustParsePath("/subscriber-management/ipoe/profiles")

func decode(t *config.Tree) (profilesConfig, error) {
	var cfg profilesConfig
	err := t.Decode(profilesPath, &cfg)
	return cfg, err
}

// verifyTimers (osvbng:validate "dhcpv4-timers"): rfc2131 4.4.5, "T1 MUST
// be earlier than T2, which, in turn, MUST be earlier than the time at
// which the client's lease will expire". An unset timer takes the
// section's default fraction of the lease and always satisfies it.
func verifyTimers(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if !p.ipv4Enabled() {
			continue
		}
		c := &p.IPv4.Config
		t1, t2 := c.RenewalTime, c.RebindingTime
		// Under PROXY the client holds client-lease, so the timers are
		// measured against it (DH4-57); lease-time is unused there.
		lease, name := c.LeaseTime, "lease-time"
		if p.Config.Mode == ModeProxy && c.ClientLease != 0 {
			lease, name = c.ClientLease, "client-lease"
		}
		if t1 != 0 && t1 >= lease {
			return fmt.Errorf("ipoe profile %s: renewal-time %d is not earlier than %s %d (rfc2131 4.4.5)", p.Config.Name, t1, name, lease)
		}
		if t2 != 0 && t2 >= lease {
			return fmt.Errorf("ipoe profile %s: rebinding-time %d is not earlier than %s %d (rfc2131 4.4.5)", p.Config.Name, t2, name, lease)
		}
		if t1 != 0 && t2 != 0 && t1 >= t2 {
			return fmt.Errorf("ipoe profile %s: renewal-time %d is not earlier than rebinding-time %d (rfc2131 4.4.5)", p.Config.Name, t1, t2)
		}
	}
	return nil
}

// verifyRA (osvbng:validate "ipv6-ra"): the hub grouping's rule
// (dhcpv6.VerifyRA: rfc4861 6.2.1, rfc8106 5.2) over every enabled
// ipoe profile's ipv6 container.
func verifyRA(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Profile {
		if !p.ipv6Enabled() {
			continue
		}
		c := &p.IPv6.Config
		if err := dhcpv6.VerifyRA("ipoe profile "+p.Config.Name, dhcpv6.RAConfig{RaInterval: c.RaInterval, RouterLifetime: c.RouterLifetime, DNSServer: c.DNSServer, DNSSearch: c.DNSSearch}); err != nil {
			return err
		}
	}
	return nil
}

// classify: a session captures its profile at admission; a changed
// profile reaches new admissions, and renewals read the lease record
// plus the profile's current lease-time (rfc2131 4.3.2 extends "per
// policy"). Rebinding a circuit to another profile is the same. A
// change under ipv6 re-renders the circuit's RA parameters in place.
// Clearing a family's enabled leaf ends that family's arms on the
// profile's live sessions at the commit (the frontend's sweep) and
// leaves the other family forwarding: the effect the operator named,
// stated in the leaf's description, so hitless (design/dhcpv6-ipoe.md,
// "Impact classes").
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
