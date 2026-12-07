// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"fmt"
	"net"
	"slices"
	"sort"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
)

// The IPv6 pools' verifiers (ADR 0040 point 7; design/dhcpv6-ipoe.md,
// "The pipeline, ipam and RADIUS").

// prefix6 is one IPv6 pool's prefix with what the overlap check needs.
type prefix6 struct {
	kind, name, instance string
	prefix               *net.IPNet
}

func pools6Of(t *config.Tree) (pools6Config, pdPoolsConfig, error) {
	var sm struct {
		Ipv6Pools pools6Config  `json:"ipv6-pools"`
		PdPools   pdPoolsConfig `json:"pd-pools"`
	}
	err := t.Decode(smPath, &sm)
	return sm.Ipv6Pools, sm.PdPools, err
}

// verifyRanges6 (osvbng:validate "ipv6-pool-range"): a pd-pool's
// delegated-length is longer than its prefix by at most 64 bits (the
// prefix count fits the allocator's index); two pools of one network
// instance, of either IPv6 kind, never overlap, since an address or a
// prefix names one session in one instance. Pools of different
// instances may overlap, which is what per-VRF addressing means. An
// interface address inside an ipv6-pool is allowed: the group's IPv6
// gateway lives inside the pool prefix that rides the group so a
// relayed server's reply routes to the active member, as the IPv4
// gateway lives inside its pool (ADR 0040 point 8; design/dhcpv6-
// ipoe.md, "The group's gateway inside the pool prefix"), and the
// allocator skips the instance's interface addresses (next6).
func verifyRanges6(t *config.Tree) error {
	v6, pd, err := pools6Of(t)
	if err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	instance := func(name string) string {
		if name == "" {
			return defaultInstance
		}
		return name
	}
	var prefixes []prefix6
	for _, p := range v6.Ipv6Pool {
		c := p.Config
		_, pfx, err := net.ParseCIDR(c.Prefix)
		if err != nil || pfx.IP.To4() != nil { // covskip: vt:ipv6-prefix admits only an IPv6 prefix ParseCIDR parses
			return fmt.Errorf("ipv6-pool %s: prefix %q is not an IPv6 prefix", c.Name, c.Prefix)
		}
		prefixes = append(prefixes, prefix6{"ipv6-pool", c.Name, instance(c.NetworkInstance), pfx})
	}
	for _, p := range pd.PdPool {
		c := p.Config
		_, pfx, err := net.ParseCIDR(c.Prefix)
		if err != nil || pfx.IP.To4() != nil { // covskip: as above
			return fmt.Errorf("pd-pool %s: prefix %q is not an IPv6 prefix", c.Name, c.Prefix)
		}
		ones, _ := pfx.Mask.Size()
		if int(c.DelegatedLength) <= ones {
			return fmt.Errorf("pd-pool %s: delegated-length %d is not longer than prefix %s", c.Name, c.DelegatedLength, c.Prefix)
		}
		if int(c.DelegatedLength)-ones > 64 {
			return fmt.Errorf("pd-pool %s: delegated-length %d carves more than 2^64 prefixes from %s", c.Name, c.DelegatedLength, c.Prefix)
		}
		prefixes = append(prefixes, prefix6{"pd-pool", c.Name, instance(c.NetworkInstance), pfx})
	}
	for i, a := range prefixes {
		for _, b := range prefixes[:i] {
			if a.instance == b.instance && (a.prefix.Contains(b.prefix.IP) || b.prefix.Contains(a.prefix.IP)) {
				return fmt.Errorf("%s %s: overlaps %s %s in the same network instance", a.kind, a.name, b.kind, b.name)
			}
		}
	}
	// A subscriber profile's slaac-pool is a pd-pool of delegated-length
	// 64 (rfc4862 5.5.3 d: the prefix length plus PPP's 64-bit interface
	// identifier is 128; issue #205) and never the same pool as its
	// pd-pool, which would hand one prefix out for two purposes.
	var profiles profilesConfig
	if err := t.Decode(profilesPath, &profiles); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	lengths := map[string]uint8{}
	for _, p := range pd.PdPool {
		lengths[p.Config.Name] = p.Config.DelegatedLength
	}
	for _, sp := range profiles.SubscriberProfile {
		c := sp.Config
		for _, slaac := range c.SlaacPool {
			if l, ok := lengths[slaac]; ok && l != 64 {
				return fmt.Errorf("subscriber profile %s: slaac-pool %s has delegated-length %d, a SLAAC prefix is a /64 (rfc4862 5.5.3)", c.Name, slaac, l)
			}
			if slices.Contains(c.PdPool, slaac) {
				return fmt.Errorf("subscriber profile %s: pd-pool and slaac-pool are both %s, one pool cannot serve both", c.Name, slaac)
			}
		}
	}
	return nil
}

// The instances' IPv6 interface addresses, which the allocator never
// hands out (next6).
type instancesConfig6 struct {
	NetworkInstance []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Interfaces struct {
			Interface []struct {
				Config struct {
					ID          string   `json:"id"`
					Ipv6Address []string `json:"ipv6-address"`
				} `json:"config"`
			} `json:"interface"`
		} `json:"interfaces"`
	} `json:"network-instance"`
}

// verifyInstances (osvbng:validate "pool-instances"): every pool a
// subscriber profile names shares one network instance, since a
// session is routed in one VRF and its instance is its addresses'
// (design/subscriber-management.md); a profile whose ipv4-pool and
// ipv6-pool sit in different instances would put one subscriber in two.
func verifyInstances(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	v6, pd, err := pools6Of(t)
	if err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	var profiles profilesConfig
	if err := t.Decode(profilesPath, &profiles); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	instance := func(name string) string {
		if name == "" {
			return defaultInstance
		}
		return name
	}
	instances := map[string]string{}
	for _, p := range cfg.Ipv4Pool {
		instances["ipv4-pool "+p.Config.Name] = instance(p.Config.NetworkInstance)
	}
	for _, p := range v6.Ipv6Pool {
		instances["ipv6-pool "+p.Config.Name] = instance(p.Config.NetworkInstance)
	}
	for _, p := range pd.PdPool {
		instances["pd-pool "+p.Config.Name] = instance(p.Config.NetworkInstance)
	}
	for _, sp := range profiles.SubscriberProfile {
		c := sp.Config
		var first, firstName string
		// Every pool of every kind's list: the lists name one pool per
		// resilience group (ADR 0065 point 5), and a profile is one
		// service in one instance whatever group a session lands in.
		var names []string
		for kind, pools := range map[string][]string{"ipv4-pool ": c.Ipv4Pool, "ipv6-pool ": c.Ipv6Pool, "pd-pool ": append(append([]string(nil), c.PdPool...), c.SlaacPool...)} {
			for _, pool := range pools {
				names = append(names, kind+pool)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			in, ok := instances[name]
			if !ok {
				continue // an unset leaf, or a leafref the commit validated
			}
			if first == "" {
				first, firstName = in, name
				continue
			}
			if in != first {
				return fmt.Errorf("subscriber profile %s: %s is in network instance %q and %s in %q, a session is routed in one", c.Name, firstName, first, name, in)
			}
		}
	}
	return nil
}
