// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"fmt"
	"net"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The RA parameters' bounds as bng_srg takes them (rfc4861 6.2.1 for
// the intervals and the lifetime; the plugin's fixed arrays for the
// DNS options).
const (
	raMaxDNS      = 8
	raMaxDNSSL    = 240
	raMaxPrefixes = 4
)

// raPrefix is one Prefix Information option (rfc4861 4.6.2) as the
// plugin takes it: the prefix text in net's canonical form, the L and
// A flags, the two lifetimes in seconds.
type raPrefix struct {
	Prefix             string
	OnLink, Autonomous bool
	Valid, Preferred   uint32
}

// renderRA turns an Ipv6Ra into what bng_srg is programmed with (ADR
// 0041 point 3; design/dhcpv6-ipoe.md "The RA sender"; for a PPP link
// design/pppoe-and-radius.md "IPv6 over PPP"). The entity's ranges are
// checked here as the last line (the CP's verifier is the first) and
// the DNS search list is encoded as rfc1035 3.1 labels (rfc8106 5.2).
// A prefix list is the link's alone: a PPP link advertises its SLAAC
// /64 (ADR 0041 amendment point 1), an IPoE circuit advertises no
// prefix (ADR 0041 point 3) and a list on one is refused by name.
// Each prefix is checked as rfc4861 4.6.2 and rfc4862 5.5.3 bound it:
// an autonomous prefix is a /64 (the interface identifier is 64 bits
// over PPP, rfc5072 sec 5) and the preferred lifetime never exceeds
// the valid one.
func renderRA(ra *upv1.Ipv6Ra, link bool) (*raParams, error) {
	if !link && len(ra.GetPrefixes()) > 0 {
		return nil, errors.New("ipv6_ra: prefix information options are a PPP link's, an attachment circuit advertises none (ADR 0041 point 3)")
	}
	if n := len(ra.GetPrefixes()); n > raMaxPrefixes {
		return nil, fmt.Errorf("ipv6_ra: %d prefixes, the plugin carries at most %d", n, raMaxPrefixes)
	}
	if ra.GetMaxIntervalSeconds() < 4 || ra.GetMaxIntervalSeconds() > 1800 {
		return nil, fmt.Errorf("ipv6_ra: max_interval_seconds %d is outside 4 to 1800 (rfc4861 6.2.1)", ra.GetMaxIntervalSeconds())
	}
	if lt := ra.GetRouterLifetimeSeconds(); lt != 0 && (lt < ra.GetMaxIntervalSeconds() || lt > 9000) {
		return nil, fmt.Errorf("ipv6_ra: router_lifetime_seconds %d is neither zero nor between the interval and 9000 (rfc4861 6.2.1)", lt)
	}
	if ra.GetHopLimit() > 255 {
		return nil, fmt.Errorf("ipv6_ra: hop_limit %d exceeds 255", ra.GetHopLimit())
	}
	if n := len(ra.GetDnsServers()); n > raMaxDNS {
		return nil, fmt.Errorf("ipv6_ra: %d dns servers, the RDNSS option carries at most %d", n, raMaxDNS)
	}
	out := &raParams{
		MaxInterval:    uint16(ra.GetMaxIntervalSeconds()),
		RouterLifetime: uint16(ra.GetRouterLifetimeSeconds()),
		HopLimit:       uint8(ra.GetHopLimit()),
		MTU:            ra.GetMtu(),
		Managed:        ra.GetManaged(),
		Other:          ra.GetOther(),
	}
	for _, s := range ra.GetDnsServers() {
		ip := net.ParseIP(s)
		if ip == nil || ip.To4() != nil {
			return nil, fmt.Errorf("ipv6_ra: dns server %q is not an IPv6 address", s)
		}
		out.DNS = append(out.DNS, ip.String())
	}
	dnssl, err := encodeDNSSL(ra.GetDnsSearch())
	if err != nil {
		return nil, err
	}
	out.DNSSL = dnssl
	for _, p := range ra.GetPrefixes() {
		_, n, err := net.ParseCIDR(p.GetPrefix())
		if err != nil || n.IP.To4() != nil {
			return nil, fmt.Errorf("ipv6_ra: prefix %q is not an IPv6 prefix", p.GetPrefix())
		}
		if ones, _ := n.Mask.Size(); p.GetAutonomous() && ones != 64 {
			return nil, fmt.Errorf("ipv6_ra: autonomous prefix %q is not a /64 (rfc4862 5.5.3, rfc5072 sec 5)", p.GetPrefix())
		}
		if p.GetPreferredLifetimeSeconds() > p.GetValidLifetimeSeconds() {
			return nil, fmt.Errorf("ipv6_ra: prefix %q preferred lifetime %d exceeds valid %d (rfc4861 4.6.2)",
				p.GetPrefix(), p.GetPreferredLifetimeSeconds(), p.GetValidLifetimeSeconds())
		}
		out.Prefixes = append(out.Prefixes, raPrefix{Prefix: n.String(), OnLink: p.GetOnLink(), Autonomous: p.GetAutonomous(),
			Valid: p.GetValidLifetimeSeconds(), Preferred: p.GetPreferredLifetimeSeconds()})
	}
	return out, nil
}

// encodeDNSSL is the DNSSL option's name field (rfc8106 5.2): each
// name as rfc1035 3.1 labels, a length octet then the label, ending in
// a zero octet, the names concatenated as they are and never
// compressed. The plugin pads the field to a multiple of 8.
func encodeDNSSL(names []string) ([]byte, error) {
	var out []byte
	for _, name := range names {
		name = strings.TrimSuffix(name, ".")
		if name == "" {
			return nil, errors.New("ipv6_ra: an empty dns search name")
		}
		for _, label := range strings.Split(name, ".") {
			if len(label) == 0 || len(label) > 63 {
				return nil, fmt.Errorf("ipv6_ra: dns search name %q has a label outside 1 to 63 octets (rfc1035 2.3.4)", name)
			}
			out = append(out, byte(len(label)))
			out = append(out, label...)
		}
		out = append(out, 0)
	}
	if len(out) > raMaxDNSSL {
		return nil, fmt.Errorf("ipv6_ra: the dns search list encodes to %d octets, the DNSSL option carries at most %d", len(out), raMaxDNSSL)
	}
	return out, nil
}

// linkLocalOf is the modified EUI-64 link-local of a MAC (rfc4291
// 2.5.1, rfc2464 4): fe80:: with the OUI, ff:fe, the device part, and
// the universal/local bit inverted. The gateway link-local of a group
// is this of its virtual MAC, on every member (ADR 0041 point 4).
func linkLocalOf(mac net.HardwareAddr) net.IP {
	ip := make(net.IP, 16)
	ip[0], ip[1] = 0xfe, 0x80
	ip[8] = mac[0] ^ 0x02
	ip[9], ip[10] = mac[1], mac[2]
	ip[11], ip[12] = 0xff, 0xfe
	ip[13], ip[14], ip[15] = mac[3], mac[4], mac[5]
	return ip
}

// raEqual compares two rendered parameter sets, nil for none.
func raEqual(a, b *raParams) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.MaxInterval != b.MaxInterval || a.RouterLifetime != b.RouterLifetime || a.HopLimit != b.HopLimit ||
		a.MTU != b.MTU || a.Managed != b.Managed || a.Other != b.Other || len(a.DNS) != len(b.DNS) ||
		string(a.DNSSL) != string(b.DNSSL) || len(a.Prefixes) != len(b.Prefixes) ||
		a.ProbeInterval != b.ProbeInterval || a.ProbeMaxMissed != b.ProbeMaxMissed || a.ProbeTarget != b.ProbeTarget {
		return false
	}
	for i := range a.DNS {
		if a.DNS[i] != b.DNS[i] {
			return false
		}
	}
	for i := range a.Prefixes {
		if a.Prefixes[i] != b.Prefixes[i] {
			return false
		}
	}
	return true
}
