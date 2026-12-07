// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	_ "embed"
	"encoding/binary"
	"fmt"
	"net"
	"slices"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
)

//go:embed yang/osvbng-ipam.yang
var ipamYANG string

// Module is the ipam YANG module as loaded into the schema: the IPv4
// pools under subscriber-management and the lease on a session's
// state (ADR 0030, context/design/subscriber-management.md).
var Module = config.Module{Name: "osvbng-ipam", YANG: ipamYANG}

// Registration is what main hands the config component. No reconciler:
// a pool is CP state the allocator reads (TR-459 R-64 to R-66, a UP
// holds no pool); the pool's prefix reaches the UPs as the SrgPrefix
// of the resilience group the pool is bound to, projected by the
// access reconciler (ADR 0038 point 4).
//
// Resilience contract (rule 10): pools are per shard, never per UP; a
// lease is the ipam component's journal record (ADR 0031) and nothing
// about it changes on a switchover; the prefix is projected to every
// member with both policies, so a switchover re-renders nothing here.
func Registration() config.Registration {
	return config.Registration{
		Component: "ipam",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"ipv4-pool-range":       verifyRanges,
			"ipv6-pool-range":       verifyRanges6,
			"pool-resilience-group": verifyBindings,
			"pool-instances":        verifyInstances,
		},
		Classifiers: []config.Classifier{classify},
	}
}

// The running tree's pools, as plain JSON decodes them.
type poolsConfig struct {
	Ipv4Pool []poolConfig `json:"ipv4-pool"`
}

// The IPv6 kinds (ADR 0040 point 7): ipv6-pool allocates /128s inside
// its prefix, pd-pool prefixes of delegated-length inside its aggregate.
type pools6Config struct {
	Ipv6Pool []pool6Config `json:"ipv6-pool"`
}

type pdPoolsConfig struct {
	PdPool []pdPoolConfig `json:"pd-pool"`
}

type pool6Config struct {
	Config struct {
		Name            string `json:"name"`
		NetworkInstance string `json:"network-instance"`
		Prefix          string `json:"prefix"`
		ResilienceGroup string `json:"resilience-group"`
		ActivePolicy    string `json:"active-policy"`
		BackupPolicy    string `json:"backup-policy"`
	} `json:"config"`
}

type pdPoolConfig struct {
	Config struct {
		Name            string `json:"name"`
		NetworkInstance string `json:"network-instance"`
		Prefix          string `json:"prefix"`
		DelegatedLength uint8  `json:"delegated-length"`
		ResilienceGroup string `json:"resilience-group"`
		ActivePolicy    string `json:"active-policy"`
		BackupPolicy    string `json:"backup-policy"`
	} `json:"config"`
}

type poolConfig struct {
	Config struct {
		Name            string   `json:"name"`
		NetworkInstance string   `json:"network-instance"`
		Prefix          string   `json:"prefix"`
		RangeStart      string   `json:"range-start"`
		RangeEnd        string   `json:"range-end"`
		DNSServer       []string `json:"dns-server"`
		ResilienceGroup string   `json:"resilience-group"`
		ActivePolicy    string   `json:"active-policy"`
		BackupPolicy    string   `json:"backup-policy"`
	} `json:"config"`
}

// What the binding verifier reads beside the pools: the groups and
// their members' ports, the circuits with their subscriber profile and
// port, the profiles with their pool. Decoded by path, since the
// access package must not be imported here (its tests import ipam).
type accessConfig struct {
	Circuits struct {
		Circuit []struct {
			Config struct {
				ID                string `json:"id"`
				SubscriberProfile string `json:"subscriber-profile"`
			} `json:"config"`
			Handover struct {
				Config struct {
					Port string `json:"port"`
				} `json:"config"`
			} `json:"handover"`
		} `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
			Members struct {
				Member []struct {
					Config struct {
						UserPlane   string   `json:"user-plane"`
						LogicalPort []string `json:"logical-port"`
					} `json:"config"`
				} `json:"member"`
			} `json:"members"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type profilesConfig struct {
	SubscriberProfile []struct {
		Config struct {
			Name      string   `json:"name"`
			Ipv4Pool  []string `json:"ipv4-pool"`
			Ipv6Pool  []string `json:"ipv6-pool"`
			PdPool    []string `json:"pd-pool"`
			SlaacPool []string `json:"slaac-pool"`
		} `json:"config"`
	} `json:"subscriber-profile"`
}

var (
	accessPath   = config.MustParsePath("/access")
	profilesPath = config.MustParsePath("/subscriber-management/subscriber-profiles")
)

// verifyBindings (osvbng:validate "pool-resilience-group"): a pool bound
// to a group names a group that exists and policies that exist; its
// instance runs BGP on every member of the group, since the prefix is
// advertised by BGP and nothing else (ADR 0038 point 5); and every
// circuit whose subscriber profile allocates from the pool sits on a
// logical port of that group, since a pool used by a group that does
// not own it would put subscribers behind a prefix another group
// advertises (ADR 0038 point 4). A policy without a group is refused:
// nothing would advertise with it.
func verifyBindings(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var acc accessConfig
	if err := t.Decode(accessPath, &acc); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	var profiles profilesConfig
	if err := t.Decode(profilesPath, &profiles); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	policies, err := routing.PolicyNames(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	bgpUPs, err := routing.BgpUserPlanes(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	// group name to the (member, port) pairs it spans.
	groupPorts := map[string]map[string]bool{}
	groupMembers := map[string][]string{}
	for _, g := range acc.ResilienceGroups.ResilienceGroup {
		ports := map[string]bool{}
		for _, m := range g.Members.Member {
			groupMembers[g.Config.Name] = append(groupMembers[g.Config.Name], m.Config.UserPlane)
			for _, p := range m.Config.LogicalPort {
				ports[p] = true
			}
		}
		groupPorts[g.Config.Name] = ports
	}
	// The pools of every kind with the subscriber profiles that name
	// each (ADR 0040 point 7: the binding rules are the same for an
	// IA_NA or IA_PD prefix as for an IPv4 one).
	type bound struct {
		kind, name, instance, group, active, backup string
	}
	var pools []bound
	groupOf := map[string]map[string]string{"ipv4-pool": {}, "ipv6-pool": {}, "pd-pool": {}}
	add := func(kind, name, instance, group, active, backup string) {
		pools = append(pools, bound{kind, name, instance, group, active, backup})
		groupOf[kind][name] = group
	}
	for _, p := range cfg.Ipv4Pool {
		add("ipv4-pool", p.Config.Name, p.Config.NetworkInstance, p.Config.ResilienceGroup, p.Config.ActivePolicy, p.Config.BackupPolicy)
	}
	v6, pd, err := pools6Of(t)
	if err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	for _, p := range v6.Ipv6Pool {
		add("ipv6-pool", p.Config.Name, p.Config.NetworkInstance, p.Config.ResilienceGroup, p.Config.ActivePolicy, p.Config.BackupPolicy)
	}
	for _, p := range pd.PdPool {
		add("pd-pool", p.Config.Name, p.Config.NetworkInstance, p.Config.ResilienceGroup, p.Config.ActivePolicy, p.Config.BackupPolicy)
	}
	for _, b := range pools {
		if b.group == "" {
			if b.active != "" || b.backup != "" {
				return fmt.Errorf("%s %s: a policy without a resilience-group advertises nothing", b.kind, b.name)
			}
			continue
		}
		members, ok := groupMembers[b.group]
		if !ok {
			return fmt.Errorf("%s %s: unknown resilience-group %q", b.kind, b.name, b.group)
		}
		for _, pol := range []string{b.active, b.backup} {
			if pol != "" && !policies[pol] {
				return fmt.Errorf("%s %s: unknown policy %q", b.kind, b.name, pol)
			}
		}
		instance := b.instance
		if instance == "" {
			instance = defaultInstance
		}
		for _, m := range members {
			if !slices.Contains(bgpUPs[instance], m) {
				return fmt.Errorf("%s %s: network-instance %q runs no bgp on member %s of resilience-group %s, which would advertise the prefix", b.kind, b.name, instance, m, b.group)
			}
		}
	}
	// The profiles' pools against their circuits' groups (ADR 0065
	// point 5; TR-459.2 3.3.3: a subnet is one group's). Of the pools a
	// profile names for a kind, a session allocates from the one bound
	// to its group, else from the one bound to none
	// (pipeline.PickPool), so: at most one pool per group, and at most
	// one bound to none, or the choice would be the list's order; and
	// for every circuit bound to the profile, every group a session of
	// it may be placed in has a pool, as does a circuit in no group.
	// A kind the profile does not name is not required of any group.
	candidates := pipeline.CircuitGroups(t)
	for _, sp := range profiles.SubscriberProfile {
		c := sp.Config
		for _, named := range []struct {
			leaf, kind string
			names      []string
		}{
			{"ipv4-pool", "ipv4-pool", c.Ipv4Pool},
			{"ipv6-pool", "ipv6-pool", c.Ipv6Pool},
			{"pd-pool", "pd-pool", c.PdPool},
			{"slaac-pool", "pd-pool", c.SlaacPool}, // a slaac-pool is a pd-pool of length 64 (issue #205)
		} {
			if len(named.names) == 0 {
				continue
			}
			serves := map[string]string{} // group ("" for none) -> pool
			for _, name := range named.names {
				g := groupOf[named.kind][name]
				if other, taken := serves[g]; taken {
					if g == "" {
						return fmt.Errorf("subscriber profile %s: %s %s and %s are both bound to no resilience-group, a profile names one pool per group", c.Name, named.leaf, other, name)
					}
					return fmt.Errorf("subscriber profile %s: %s %s and %s are both bound to resilience-group %s, a profile names one pool per group", c.Name, named.leaf, other, name, g)
				}
				serves[g] = name
			}
			_, any := serves[""]
			for _, circuit := range acc.Circuits.Circuit {
				if circuit.Config.SubscriberProfile != c.Name || any {
					continue
				}
				groups := candidates[circuit.Config.ID]
				if len(groups) == 0 {
					return fmt.Errorf("subscriber profile %s: circuit %s on port %q is in no resilience group and every %s the profile names is bound to one", c.Name, circuit.Config.ID, circuit.Handover.Config.Port, named.leaf)
				}
				for _, g := range groups {
					if _, ok := serves[g]; !ok {
						return fmt.Errorf("subscriber profile %s: a session of circuit %s may be placed in resilience-group %s, for which the profile names no %s", c.Name, circuit.Config.ID, g, named.leaf)
					}
				}
			}
		}
	}
	return nil
}

var poolsPath = config.MustParsePath("/subscriber-management/ipv4-pools")

func decode(t *config.Tree) (poolsConfig, error) {
	var cfg poolsConfig
	err := t.Decode(poolsPath, &cfg)
	return cfg, err
}

// span is a pool's allocatable addresses as host-order integers.
type span struct {
	name, instance string
	lo, hi         uint32
}

// The instances' interface addresses, the only other thing the range
// verifier reads.
type instancesConfig struct {
	NetworkInstance []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Interfaces struct {
			Interface []struct {
				Config struct {
					ID          string   `json:"id"`
					Ipv4Address []string `json:"ipv4-address"`
				} `json:"config"`
			} `json:"interface"`
		} `json:"interfaces"`
	} `json:"network-instance"`
}

var instancesPath = config.MustParsePath("/network-instances")

// verifyRanges (osvbng:validate "ipv4-pool-range"): the range lies
// inside the prefix with its start before its end, two pools of one
// network instance never overlap, since an address names one session
// in one instance, and no interface of the instance has an address
// inside a range, since the allocator would otherwise hand the
// gateway to a subscriber (v0 excluded the gateway from every pool;
// here the operator is told at commit). Pools of different instances
// may overlap: that is what per-VRF addressing means.
func verifyRanges(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	defaultInstance, err := netinst.DefaultInstance(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	var spans []span
	for _, p := range cfg.Ipv4Pool {
		c := p.Config
		s, err := poolSpan(c.Name, c.Prefix, c.RangeStart, c.RangeEnd)
		if err != nil {
			return err
		}
		s.instance = c.NetworkInstance
		if s.instance == "" {
			s.instance = defaultInstance
		}
		for _, o := range spans {
			if o.instance == s.instance && s.lo <= o.hi && o.lo <= s.hi {
				return fmt.Errorf("ipv4-pool %s: overlaps pool %s in the same network instance", c.Name, o.name)
			}
		}
		spans = append(spans, s)
	}
	var instances instancesConfig
	if err := t.Decode(instancesPath, &instances); err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	for _, ni := range instances.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			for _, a := range i.Config.Ipv4Address {
				ip, _, _ := net.ParseCIDR(a) // vt:ipv4-prefix admits only what ParseCIDR parses
				v := binary.BigEndian.Uint32(ip.To4())
				for _, s := range spans {
					if s.instance == ni.Config.Name && v >= s.lo && v <= s.hi {
						return fmt.Errorf("ipv4-pool %s: range holds interface %s address %s", s.name, i.Config.ID, ip)
					}
				}
			}
		}
	}
	return nil
}

func poolSpan(name, prefix, start, end string) (span, error) {
	_, ipnet, err := net.ParseCIDR(prefix)
	if err != nil { // covskip: the vt:ipv4-prefix pattern admits only what ParseCIDR parses
		return span{}, err
	}
	network := binary.BigEndian.Uint32(ipnet.IP.To4())
	ones, _ := ipnet.Mask.Size()
	broadcast := network | (^uint32(0) >> ones)
	s := span{name: name, lo: network, hi: broadcast}
	// A /31 or /32 has no network or broadcast address to skip
	// (rfc3021); anything wider keeps both out of allocation.
	if ones < 31 {
		s.lo, s.hi = network+1, broadcast-1
	}
	if start != "" {
		v := binary.BigEndian.Uint32(net.ParseIP(start).To4())
		if v < s.lo || v > s.hi {
			return span{}, fmt.Errorf("ipv4-pool %s: range-start %s is outside %s", name, start, prefix)
		}
		s.lo = v
	}
	if end != "" {
		v := binary.BigEndian.Uint32(net.ParseIP(end).To4())
		if v < s.lo || v > s.hi {
			return span{}, fmt.Errorf("ipv4-pool %s: range-end %s is outside %s or before range-start", name, end, prefix)
		}
		s.hi = v
	}
	return s, nil
}

// classify: a pool's addresses are its identity; moving them (prefix,
// range, instance) or deleting the pool invalidates the leases outside
// the new shape, so the operator acknowledges the pool's sessions. A
// new pool is one change at its own path (Diff) and has no sessions;
// the description, the group binding and the policies apply in place
// (TR-459 6.7.7.1: a tag change is a modify; the instance change is
// the delete and create of 6.7.7.2, already disruptive above).
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) < 3 || p[0].Name != "subscriber-management" {
		return config.Hitless, ""
	}
	var entity string
	switch p[1].Name {
	case "ipv4-pools":
		entity = "ipv4-pool " + p[2].Keys["name"]
	case "ipv6-pools":
		entity = "ipv6-pool " + p[2].Keys["name"]
	case "pd-pools":
		entity = "pd-pool " + p[2].Keys["name"]
	default:
		return config.Hitless, ""
	}
	if len(p) == 3 && c.Op == config.ChangeDelete {
		return config.EntityDisruptive, entity
	}
	if len(p) == 5 && p[3].Name == "config" {
		switch p[4].Name {
		case "prefix", "range-start", "range-end", "network-instance", "delegated-length":
			return config.EntityDisruptive, entity
		}
	}
	return config.Hitless, ""
}
