// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"fmt"
	"net"
	"strings"
)

// The rules of the hub's two IPv6 groupings (osvbng-subscriber-management
// dhcpv6-server-config and ipv6-ra-config; issue #205), shared by the
// verifiers of every protocol profile that uses them (osvbng-ipoe's
// dhcpv6-timers and ipv6-ra, osvbng-pppoe's pppoe-ipv6). They live here,
// beside the frontend-neutral engine (ADR 0040 point 1), because the
// pipeline core names no protocol (rule 6, the arch test) and the RA's
// DNS lists are the engine's DNS options (one list, so the two cannot
// disagree).

// ServerTimers is the dhcpv6-server-config grouping's timers as JSON
// decodes them.
type ServerTimers struct {
	PreferredLifetime uint32 `json:"preferred-lifetime"`
	ValidLifetime     uint32 `json:"valid-lifetime"`
	RenewalTime       uint32 `json:"renewal-time"`
	RebindingTime     uint32 `json:"rebinding-time"`
}

// RAConfig is the ipv6-ra-config grouping's leaves the rules read.
type RAConfig struct {
	RaInterval     uint16   `json:"ra-interval"`
	RouterLifetime *uint16  `json:"router-lifetime"`
	DNSServer      []string `json:"dns-server"`
	DNSSearch      []string `json:"dns-search"`
}

// VerifyTimers: rfc9915 21.6 and 21.22, the client discards an address
// or prefix whose preferred lifetime exceeds its valid lifetime; 21.4
// and 21.21, T1 at or before T2 and both inside the preferred lifetime
// (ADR 0040 point 5). An unset timer takes the 0.5 and 0.8 fractions
// and always satisfies it. name is the profile for the message.
func VerifyTimers(name string, c ServerTimers) error {
	if c.PreferredLifetime > c.ValidLifetime {
		return fmt.Errorf("%s: preferred-lifetime %d exceeds valid-lifetime %d (rfc9915 21.6)", name, c.PreferredLifetime, c.ValidLifetime)
	}
	t1, t2 := c.RenewalTime, c.RebindingTime
	if t1 != 0 && t1 >= c.PreferredLifetime {
		return fmt.Errorf("%s: renewal-time %d is not earlier than preferred-lifetime %d (rfc9915 21.4)", name, t1, c.PreferredLifetime)
	}
	if t2 != 0 && t2 >= c.PreferredLifetime {
		return fmt.Errorf("%s: rebinding-time %d is not earlier than preferred-lifetime %d (rfc9915 21.4)", name, t2, c.PreferredLifetime)
	}
	if t1 != 0 && t2 != 0 && t1 > t2 {
		return fmt.Errorf("%s: renewal-time %d is later than rebinding-time %d (rfc9915 21.4)", name, t1, t2)
	}
	return nil
}

// VerifyRA: rfc4861 6.2.1, AdvDefaultLifetime "MUST be either zero or
// between MaxRtrAdvInterval and 9000 seconds"; rfc8106 5.2's DNSSL
// names as rfc1035 3.1 labels within the option the user plane carries
// (240 octets, design/dhcpv6-ipoe.md); the RDNSS addresses IPv6.
func VerifyRA(name string, c RAConfig) error {
	if c.RouterLifetime != nil && *c.RouterLifetime != 0 && *c.RouterLifetime < c.RaInterval {
		return fmt.Errorf("%s: router-lifetime %d is neither zero nor at least ra-interval %d (rfc4861 6.2.1)", name, *c.RouterLifetime, c.RaInterval)
	}
	if _, err := EncodeDNSSL(c.DNSSearch); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	for _, s := range c.DNSServer {
		if ip := net.ParseIP(s); ip == nil || ip.To4() != nil {
			return fmt.Errorf("%s: dns-server %q is not an IPv6 address", name, s)
		}
	}
	return nil
}

// AdvertiseInterval is MaxRtrAdvInterval for a link whose RA carries a
// prefix the subscriber autoconfigures from. The unsolicited RA is all
// that extends such a prefix's lifetimes, so the interval "MUST,
// therefore, be lower than the preferred lifetime" (rfc8273 section
// 5): the profile's ra-interval, and no more than a third of the
// preferred lifetime, so two advertisements in a row can be lost
// before an address is deprecated (the margin rfc4861 6.2.1 gives the
// router lifetime), and never under 6.2.1's floor of 4 s. A profile
// whose lifetimes are short for the sake of DHCPv6 is not refused for
// it; its SLAAC links advertise more often.
func AdvertiseInterval(raInterval uint16, preferred uint32) uint32 {
	max := uint32(raInterval)
	if preferred != 0 && preferred/3 < max {
		max = preferred / 3
	}
	if max < 4 {
		max = 4
	}
	return max
}

// EncodeDNSSL is the DNSSL option's name field (rfc8106 5.2): each
// name as rfc1035 3.1 labels, a length octet then the label, ending in
// a zero octet, the names concatenated as they are and never
// compressed. The verifiers and the lab's expectations share it; the
// user plane pads the field to a multiple of 8.
func EncodeDNSSL(names []string) ([]byte, error) {
	var out []byte
	for _, name := range names {
		name = strings.TrimSuffix(name, ".")
		if name == "" {
			return nil, fmt.Errorf("dns-search: an empty name")
		}
		for _, label := range strings.Split(name, ".") {
			if len(label) == 0 || len(label) > 63 {
				return nil, fmt.Errorf("dns-search %q: a label is outside 1 to 63 octets (rfc1035 2.3.4)", name)
			}
			out = append(out, byte(len(label)))
			out = append(out, label...)
		}
		out = append(out, 0)
	}
	if len(out) > 240 {
		return nil, fmt.Errorf("dns-search encodes to %d octets, the DNSSL option carries at most 240", len(out))
	}
	return out, nil
}
