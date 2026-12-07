// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package routing owns the routing protocols of the network instances
// (osvbng-routing, an augment of network-instances in the openconfig
// shape) and the routing policy root (osvbng-routing-policy), per ADR
// 0038 and context/design/routing.md. Its reconciler renders them into
// the routing entities of the contract per UP: a protocol runs on the
// UPs it lists, a neighbor on the UP it names, an OSPF interface
// wherever its network-instance interface is placed, a static route on
// its UP or on every UP, an LDP process on every UP it lists with that
// UP's transport address (ADR 0057 point 6), and the policies on every
// UP that holds a routing process. A UP whose advertised Capabilities
// lack a protocol the configuration places on it (or mpls, for LDP) is
// refused by name, so the component stays unconverged and the operator
// sees why.
//
// The subscriber prefixes are not rendered here: a pool bound to a
// resilience group becomes that group's SrgPrefix in the access
// reconciler (the Srg entity's owner), per TR-459 6.7.7.
//
// Resilience contract (rule 10): everything here is per UP, never per
// group; a backup member holds the same instances, neighbors and
// policies as the active one, and a switchover changes nothing in
// these entities (the member re-renders its prefixes under the new
// state's policy, which is the UP's job).
package routing

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-routing.yang
var routingYANG string

//go:embed yang/osvbng-routing-policy.yang
var policyYANG string

// Module is the routing YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-routing", YANG: routingYANG}

// PolicyModule is the routing-policy YANG module, which Module imports.
var PolicyModule = config.Module{Name: "osvbng-routing-policy", YANG: policyYANG}

// Placer is what the reconciler renders into (cp.Server), plus the
// capability view the gate reads.
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	PlacedUPs() []string
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	// Capabilities is what an associated UP advertised; false while the
	// UP has not associated, in which case the gate lets the placement
	// through and the UP's apply result says the rest.
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Registration is what main hands the config component.
func Registration(p Placer) config.Registration {
	return config.Registration{
		Component: "routing",
		Modules:   []config.Module{PolicyModule, Module},
		Verifiers: map[string]config.Verifier{
			"routing-user-plane": verifyPlacement,
			"routing-policy-ref": verifyPolicyRefs,
			"routing-vpn":        verifyVPN,
		},
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{&reconciler{placer: p}},
	}
}

// The protocol identifiers and the identities, as the tree encodes
// them without the module prefix.
const (
	protoBGP     = "BGP"
	protoOSPF    = "OSPF"
	protoOSPFV3  = "OSPFV3"
	protoStatic  = "STATIC"
	protoLDP     = "LDP"
	typeDefault  = "DEFAULT_INSTANCE"
	kindUplink   = "UPLINK"
	afIPv4       = "IPV4_UNICAST"
	afIPv6       = "IPV6_UNICAST"
	afIPv4VPN    = "IPV4_VPN"
	afIPv6VPN    = "IPV6_VPN"
	afEVPN       = "L2VPN_EVPN"
	capabilityMP = "MPLS"
)

// The running tree's network-instances subtree with the routing
// augment, as plain JSON decodes it.
type instancesConfig struct {
	NetworkInstance []instanceConfig `json:"network-instance"`
}

type instanceConfig struct {
	Config struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"config"`
	Interfaces struct {
		Interface []interfaceConfig `json:"interface"`
	} `json:"interfaces"`
	Protocols struct {
		Protocol []protocolConfig `json:"protocol"`
	} `json:"protocols"`
}

// interfaceConfig is the network-instance interface as this package
// reads it: its UP for placement, its kind, MPLS leaf and addresses for
// the LDP verifier and the transport address (ADR 0057 point 6).
type interfaceConfig struct {
	Config struct {
		ID          string   `json:"id"`
		UserPlane   string   `json:"user-plane"`
		Type        string   `json:"type"`
		MplsEnabled bool     `json:"mpls-enabled"`
		Ipv4Address []string `json:"ipv4-address"`
		Ipv6Address []string `json:"ipv6-address"`
	} `json:"config"`
}

type protocolConfig struct {
	Config struct {
		Identifier string `json:"identifier"`
		Name       string `json:"name"`
	} `json:"config"`
	Bgp          bgpConfig    `json:"bgp"`
	Ospf         ospfConfig   `json:"ospf"`
	Ospfv3       ospfv3Config `json:"ospfv3"`
	Ldp          ldpConfig    `json:"ldp"`
	StaticRoutes struct {
		StaticRoute []staticRouteConfig `json:"static-route"`
	} `json:"static-routes"`
}

type ldpConfig struct {
	Global struct {
		Config struct {
			OrderedControl      bool   `json:"ordered-control"`
			DualStackPreferIpv4 bool   `json:"dual-stack-prefer-ipv4"`
			HelloHoldtime       uint32 `json:"hello-holdtime"`
			HelloInterval       uint32 `json:"hello-interval"`
		} `json:"config"`
	} `json:"global"`
	UserPlanes struct {
		UserPlane []ldpUserPlaneConfig `json:"user-plane"`
	} `json:"user-planes"`
	AddressFamilies struct {
		AddressFamily []ldpFamilyConfig `json:"address-family"`
	} `json:"address-families"`
	Neighbors struct {
		Neighbor []struct {
			Config struct {
				Address         string `json:"address"`
				Password        string `json:"password"`
				SessionHoldtime uint32 `json:"session-holdtime"`
			} `json:"config"`
		} `json:"neighbor"`
	} `json:"neighbors"`
}

type ldpUserPlaneConfig struct {
	Config struct {
		UserPlane              string `json:"user-plane"`
		RouterID               string `json:"router-id"`
		Ipv4TransportInterface string `json:"ipv4-transport-interface"`
		Ipv6TransportInterface string `json:"ipv6-transport-interface"`
	} `json:"config"`
}

type ldpFamilyConfig struct {
	Config struct {
		AfiSafi string `json:"afi-safi"`
	} `json:"config"`
	Interfaces struct {
		Interface []struct {
			Config struct {
				ID string `json:"id"`
			} `json:"config"`
		} `json:"interface"`
	} `json:"interfaces"`
}

type upList struct {
	UserPlane []struct {
		Config struct {
			UserPlane string `json:"user-plane"`
			RouterID  string `json:"router-id"`
		} `json:"config"`
	} `json:"user-plane"`
}

type bgpConfig struct {
	Global struct {
		Config struct {
			As              uint32 `json:"as"`
			GracefulRestart bool   `json:"graceful-restart"`
		} `json:"config"`
	} `json:"global"`
	UserPlanes      upList `json:"user-planes"`
	AddressFamilies struct {
		AddressFamily []struct {
			Config struct {
				AfiSafi            string   `json:"afi-safi"`
				Redistribute       []string `json:"redistribute"`
				RedistributePolicy string   `json:"redistribute-policy"`
				RouteDistinguisher string   `json:"route-distinguisher"`
				ImportRouteTarget  []string `json:"import-route-target"`
				ExportRouteTarget  []string `json:"export-route-target"`
			} `json:"config"`
		} `json:"address-family"`
	} `json:"address-families"`
	PeerGroups struct {
		PeerGroup []peerGroupConfig `json:"peer-group"`
	} `json:"peer-groups"`
	Neighbors struct {
		Neighbor []neighborConfig `json:"neighbor"`
	} `json:"neighbors"`
}

type neighborFamilies struct {
	AddressFamily []struct {
		Config struct {
			AfiSafi       string `json:"afi-safi"`
			NextHopSelf   bool   `json:"next-hop-self"`
			SendCommunity string `json:"send-community"`
			ImportPolicy  string `json:"import-policy"`
			ExportPolicy  string `json:"export-policy"`
		} `json:"config"`
	} `json:"address-family"`
}

type peerCommon struct {
	RemoteAs    uint32 `json:"remote-as"`
	Password    string `json:"password"`
	Bfd         bool   `json:"bfd"`
	Description string `json:"description"`
}

type peerGroupConfig struct {
	Config struct {
		Name string `json:"name"`
		peerCommon
	} `json:"config"`
	AddressFamilies neighborFamilies `json:"address-families"`
}

type neighborConfig struct {
	Config struct {
		Address      string `json:"address"`
		UserPlane    string `json:"user-plane"`
		PeerGroup    string `json:"peer-group"`
		UpdateSource string `json:"update-source"`
		peerCommon
	} `json:"config"`
	AddressFamilies neighborFamilies `json:"address-families"`
}

// ospfProcessConfig is the process grouping OSPFv2 and OSPFv3 share
// (the YANG's ospf-process-config); each protocol's global config
// embeds it.
type ospfProcessConfig struct {
	LogAdjacencyChanges         bool     `json:"log-adjacency-changes"`
	ReferenceBandwidth          uint32   `json:"reference-bandwidth"`
	MaximumPaths                uint32   `json:"maximum-paths"`
	Distance                    uint32   `json:"distance"`
	Redistribute                []string `json:"redistribute"`
	RedistributePolicy          string   `json:"redistribute-policy"`
	DefaultInformationOriginate bool     `json:"default-information-originate"`
	DefaultInformationAlways    bool     `json:"default-information-always"`
	DefaultInformationMetric    uint32   `json:"default-information-metric"`
	DefaultInformationType      uint32   `json:"default-information-metric-type"`
}

type ospfConfig struct {
	Global struct {
		Config struct {
			ospfProcessConfig
			DefaultMetric uint32 `json:"default-metric"`
		} `json:"config"`
	} `json:"global"`
	UserPlanes upList `json:"user-planes"`
	Areas      struct {
		Area []areaConfig `json:"area"`
	} `json:"areas"`
}

// ospfv3Config is the OSPFV3 protocol's container (ADR 0059): the
// shared process settings, areas with their id alone and interfaces
// carrying the rfc7166 trailer's manual key.
type ospfv3Config struct {
	Global struct {
		Config ospfProcessConfig `json:"config"`
	} `json:"global"`
	UserPlanes upList `json:"user-planes"`
	Areas      struct {
		Area []ospfv3AreaConfig `json:"area"`
	} `json:"areas"`
}

type areaConfig struct {
	Config struct {
		ID             string `json:"id"`
		Authentication string `json:"authentication"`
	} `json:"config"`
	Interfaces struct {
		Interface []ospfInterfaceConfig `json:"interface"`
	} `json:"interfaces"`
}

type ospfv3AreaConfig struct {
	Config struct {
		ID string `json:"id"`
	} `json:"config"`
	Interfaces struct {
		Interface []ospfv3InterfaceConfig `json:"interface"`
	} `json:"interfaces"`
}

// ospfInterfaceCommon is the interface grouping both protocols share
// (the YANG's ospf-interface-common-config).
type ospfInterfaceCommon struct {
	ID            string `json:"id"`
	Passive       bool   `json:"passive"`
	Cost          uint32 `json:"cost"`
	NetworkType   string `json:"network-type"`
	Bfd           bool   `json:"bfd"`
	HelloInterval uint32 `json:"hello-interval"`
	DeadInterval  uint32 `json:"dead-interval"`
	MtuIgnore     bool   `json:"mtu-ignore"`
	Priority      uint32 `json:"priority"`
}

type ospfInterfaceConfig struct {
	Config struct {
		ospfInterfaceCommon
		AuthenticationMode  string `json:"authentication-mode"`
		AuthenticationKey   string `json:"authentication-key"`
		AuthenticationKeyID uint32 `json:"authentication-key-id"`
	} `json:"config"`
}

type ospfv3InterfaceConfig struct {
	Config struct {
		ospfInterfaceCommon
		AuthenticationKeyID uint32 `json:"authentication-key-id"`
		AuthenticationHash  string `json:"authentication-hash"`
		AuthenticationKey   string `json:"authentication-key"`
	} `json:"config"`
}

type staticRouteConfig struct {
	Config struct {
		Prefix    string `json:"prefix"`
		UserPlane string `json:"user-plane"`
		NextHop   string `json:"next-hop"`
		Interface string `json:"interface"`
		Blackhole bool   `json:"blackhole"`
		Distance  uint32 `json:"distance"`
		Tag       uint32 `json:"tag"`
	} `json:"config"`
}

// The routing-policy root as plain JSON decodes it.
type policyConfig struct {
	DefinedSets struct {
		PrefixSets struct {
			PrefixSet []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				Prefixes struct {
					Prefix []struct {
						Config struct {
							Sequence uint32 `json:"sequence"`
							Prefix   string `json:"prefix"`
							Action   string `json:"action"`
							Ge       uint32 `json:"ge"`
							Le       uint32 `json:"le"`
						} `json:"config"`
					} `json:"prefix"`
				} `json:"prefixes"`
			} `json:"prefix-set"`
		} `json:"prefix-sets"`
		CommunitySets struct {
			CommunitySet []struct {
				Config struct {
					Name   string   `json:"name"`
					Type   string   `json:"type"`
					Member []string `json:"member"`
				} `json:"config"`
			} `json:"community-set"`
		} `json:"community-sets"`
		AsPathSets struct {
			AsPathSet []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				Entries struct {
					Entry []struct {
						Config struct {
							Sequence uint32 `json:"sequence"`
							Regex    string `json:"regex"`
							Action   string `json:"action"`
						} `json:"config"`
					} `json:"entry"`
				} `json:"entries"`
			} `json:"as-path-set"`
		} `json:"as-path-sets"`
	} `json:"defined-sets"`
	PolicyDefinitions struct {
		PolicyDefinition []struct {
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
			Statements struct {
				Statement []struct {
					Config statementConfig `json:"config"`
				} `json:"statement"`
			} `json:"statements"`
		} `json:"policy-definition"`
	} `json:"policy-definitions"`
}

type statementConfig struct {
	Sequence                  uint32 `json:"sequence"`
	Action                    string `json:"action"`
	MatchPrefixSet            string `json:"match-prefix-set"`
	MatchCommunitySet         string `json:"match-community-set"`
	MatchAsPathSet            string `json:"match-as-path-set"`
	MatchMetric               uint32 `json:"match-metric"`
	MatchTag                  uint32 `json:"match-tag"`
	MatchSourceNetworkInst    string `json:"match-source-network-instance"`
	SetLocalPreference        uint32 `json:"set-local-preference"`
	SetMetric                 uint32 `json:"set-metric"`
	SetWeight                 uint32 `json:"set-weight"`
	SetCommunity              string `json:"set-community"`
	SetCommunityAdditive      bool   `json:"set-community-additive"`
	SetCommunityDelete        string `json:"set-community-delete"`
	SetLargeCommunity         string `json:"set-large-community"`
	SetLargeCommunityAdditive bool   `json:"set-large-community-additive"`
	SetAsPathPrepend          string `json:"set-as-path-prepend"`
	SetOrigin                 string `json:"set-origin"`
	SetTag                    uint32 `json:"set-tag"`
	SetNextHop                string `json:"set-next-hop"`
}

var (
	instancesPath = config.MustParsePath("/network-instances")
	policyPath    = config.MustParsePath("/routing-policy")
)

func decodeInstances(t *config.Tree) (instancesConfig, error) {
	var cfg instancesConfig
	err := t.Decode(instancesPath, &cfg)
	return cfg, err
}

func decodePolicy(t *config.Tree) (policyConfig, error) {
	var cfg policyConfig
	err := t.Decode(policyPath, &cfg)
	return cfg, err
}

// PolicyNames lists the policy definitions, what the ipam verifier
// checks a pool's active and backup policies against.
func PolicyNames(t *config.Tree) (map[string]bool, error) {
	cfg, err := decodePolicy(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range cfg.PolicyDefinitions.PolicyDefinition {
		out[p.Config.Name] = true
	}
	return out, nil
}

// BgpUserPlanes lists, per network instance, the UPs its BGP process
// runs on: what the ipam verifier needs to refuse a prefix on an
// instance without BGP (ADR 0038 point 5).
func BgpUserPlanes(t *config.Tree) (map[string][]string, error) {
	cfg, err := decodeInstances(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return nil, err
	}
	out := map[string][]string{}
	for _, ni := range cfg.NetworkInstance {
		for _, p := range ni.Protocols.Protocol {
			if p.Config.Identifier != protoBGP {
				continue
			}
			for _, up := range p.Bgp.UserPlanes.UserPlane {
				out[ni.Config.Name] = append(out[ni.Config.Name], up.Config.UserPlane)
			}
		}
	}
	return out, nil
}

// verifyPlacement (osvbng:validate "routing-user-plane"): one protocol
// instance per identifier; a BGP or OSPF process lists at least one
// UP and every UP it lists exists; a neighbor runs on a UP its process
// lists, inherits from a peer group of the same process and sources
// from an interface of the same instance on that UP; an OSPF interface
// is an interface of the same instance; a static route names an
// existing UP and exactly one of next hop, interface or blackhole; an
// LDP process sits on the default instance with its interfaces and
// transport interfaces on the UPs it lists (verifyLDP).
func verifyPlacement(t *config.Tree) error {
	cfg, err := decodeInstances(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return err
	}
	names, err := userplanes.Names(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	known := map[string]bool{}
	for _, n := range names {
		known[n] = true
	}
	for _, ni := range cfg.NetworkInstance {
		inst := ni.Config.Name
		// interface id to the UP it lives on, "" for every UP; and the
		// whole interface for LDP, which also needs its kind, MPLS
		// leaf and addresses.
		ifaces := map[string]string{}
		byID := map[string]interfaceConfig{}
		for _, i := range ni.Interfaces.Interface {
			ifaces[i.Config.ID] = i.Config.UserPlane
			byID[i.Config.ID] = i
		}
		seen := map[string]bool{}
		for _, p := range ni.Protocols.Protocol {
			id := p.Config.Identifier
			if seen[id] {
				return fmt.Errorf("network-instance %s: more than one %s protocol instance", inst, id)
			}
			seen[id] = true
			switch id {
			case protoBGP:
				if err := verifyBGP(inst, p.Bgp, known, ifaces, byID); err != nil {
					return err
				}
			case protoOSPF:
				if err := verifyOSPF(inst, p.Ospf, known, ifaces); err != nil {
					return err
				}
			case protoOSPFV3:
				if err := verifyOSPFV3(inst, p.Ospfv3, known, ifaces); err != nil {
					return err
				}
			case protoLDP:
				if err := verifyLDP(inst, ni.Config.Type, p.Ldp, known, byID); err != nil {
					return err
				}
			case protoStatic:
				for _, r := range p.StaticRoutes.StaticRoute {
					c := r.Config
					if !known[c.UserPlane] {
						return fmt.Errorf("network-instance %s: static route %s names unknown user-plane %q", inst, c.Prefix, c.UserPlane)
					}
					set := 0
					for _, on := range []bool{c.NextHop != "", c.Interface != "", c.Blackhole} {
						if on {
							set++
						}
					}
					if set != 1 {
						return fmt.Errorf("network-instance %s: static route %s needs exactly one of next-hop, interface and blackhole", inst, c.Prefix)
					}
					if c.Interface != "" {
						if _, ok := ifaces[c.Interface]; !ok {
							return fmt.Errorf("network-instance %s: static route %s leaves by %q, not an interface of the instance", inst, c.Prefix, c.Interface)
						}
					}
				}
			}
		}
	}
	return nil
}

// A neighbor activating IPV6_VPN sources from an interface that carries
// an IPv6 address: bgpd computes the session's IPv6 next hop from the
// update-source and, finding none, sends Cease when an IPv6 family is
// negotiated (bgp_packet.c, "No local IPv6 address"), taking the IPv4
// VPN family down with it; the VPN-IPv6 next hop is that address over
// the IPv6 LSP (rfc4659 3.2.1.1; the ADR 0057 amendment of 2026-11-16).
// The Linux kernel holds no IPv6 route via an IPv4 gateway, so the
// IPv4-mapped form of 3.2.1.2 cannot reach the mirror.
func verifyBGP(inst string, b bgpConfig, known map[string]bool, ifaces map[string]string, byID map[string]interfaceConfig) error {
	if b.Global.Config.As == 0 {
		return fmt.Errorf("network-instance %s: bgp needs an as", inst)
	}
	ups := map[string]bool{}
	for _, up := range b.UserPlanes.UserPlane {
		if !known[up.Config.UserPlane] {
			return fmt.Errorf("network-instance %s: bgp names unknown user-plane %q", inst, up.Config.UserPlane)
		}
		ups[up.Config.UserPlane] = true
	}
	if len(ups) == 0 {
		return fmt.Errorf("network-instance %s: bgp runs on no user-plane", inst)
	}
	groups := map[string]neighborFamilies{}
	for _, g := range b.PeerGroups.PeerGroup {
		groups[g.Config.Name] = g.AddressFamilies
	}
	activates := func(fams neighborFamilies, want string) bool {
		for _, af := range fams.AddressFamily {
			if af.Config.AfiSafi == want {
				return true
			}
		}
		return false
	}
	for _, n := range b.Neighbors.Neighbor {
		c := n.Config
		if !ups[c.UserPlane] {
			return fmt.Errorf("network-instance %s: neighbor %s runs on user-plane %q, which its bgp does not list", inst, c.Address, c.UserPlane)
		}
		gfams, group := groups[c.PeerGroup]
		if c.PeerGroup != "" && !group {
			return fmt.Errorf("network-instance %s: neighbor %s names unknown peer-group %q", inst, c.Address, c.PeerGroup)
		}
		if c.UpdateSource != "" {
			up, ok := ifaces[c.UpdateSource]
			if !ok || (up != "" && up != c.UserPlane) {
				return fmt.Errorf("network-instance %s: neighbor %s update-source %q is not an interface of the instance on user-plane %s", inst, c.Address, c.UpdateSource, c.UserPlane)
			}
		}
		if activates(n.AddressFamilies, afIPv6VPN) || activates(gfams, afIPv6VPN) {
			if c.UpdateSource == "" || len(byID[c.UpdateSource].Config.Ipv6Address) == 0 {
				return fmt.Errorf("network-instance %s: neighbor %s activates IPV6_VPN but its update-source carries no IPv6 address: the VPN-IPv6 next hop is the update-source's IPv6 address over the IPv6 LSP (rfc4659 3.2.1.1), and FRR drops the whole session without one", inst, c.Address)
			}
		}
	}
	return nil
}

func verifyOSPF(inst string, o ospfConfig, known map[string]bool, ifaces map[string]string) error {
	if err := verifyProcessUPs(inst, "ospf", o.UserPlanes, known); err != nil {
		return err
	}
	for _, a := range o.Areas.Area {
		for _, i := range a.Interfaces.Interface {
			if _, ok := ifaces[i.Config.ID]; !ok {
				return fmt.Errorf("network-instance %s: ospf area %s interface %q is not an interface of the instance", inst, a.Config.ID, i.Config.ID)
			}
		}
	}
	return nil
}

// verifyOSPFV3: the OSPF rules (ADR 0059 point 4), and the rfc7166
// trailer's key id and key go together (one security association per
// interface, rfc7166 3: a key id names a key, a key has an id).
func verifyOSPFV3(inst string, o ospfv3Config, known map[string]bool, ifaces map[string]string) error {
	if err := verifyProcessUPs(inst, "ospfv3", o.UserPlanes, known); err != nil {
		return err
	}
	for _, a := range o.Areas.Area {
		for _, i := range a.Interfaces.Interface {
			c := i.Config
			if _, ok := ifaces[c.ID]; !ok {
				return fmt.Errorf("network-instance %s: ospfv3 area %s interface %q is not an interface of the instance", inst, a.Config.ID, c.ID)
			}
			if (c.AuthenticationKeyID == 0) != (c.AuthenticationKey == "") {
				return fmt.Errorf("network-instance %s: ospfv3 area %s interface %q: authentication-key-id and authentication-key go together", inst, a.Config.ID, c.ID)
			}
		}
	}
	return nil
}

// verifyProcessUPs: a process lists at least one UP and every UP it
// lists is configured.
func verifyProcessUPs(inst, proto string, ups upList, known map[string]bool) error {
	if len(ups.UserPlane) == 0 {
		return fmt.Errorf("network-instance %s: %s runs on no user-plane", inst, proto)
	}
	for _, up := range ups.UserPlane {
		if !known[up.Config.UserPlane] {
			return fmt.Errorf("network-instance %s: %s names unknown user-plane %q", inst, proto, up.Config.UserPlane)
		}
	}
	return nil
}

// verifyLDP: the process sits on the DEFAULT_INSTANCE (ldpd has no VRF,
// ADR 0057 point 6), lists at least one known UP, runs IPV4_UNICAST or
// IPV6_UNICAST, discovers on UPLINKs of the instance that carry
// mpls-enabled (ADR 0057 point 5) and live on a UP the process lists,
// and each UP's transport interface is an interface of the instance on
// that UP or shard-wide with an address of the family to advertise
// (rfc5036 2.5.2).
func verifyLDP(inst, instType string, l ldpConfig, known map[string]bool, ifaces map[string]interfaceConfig) error {
	if instType != typeDefault {
		return fmt.Errorf("network-instance %s: ldp runs in the default instance only", inst)
	}
	if len(l.UserPlanes.UserPlane) == 0 {
		return fmt.Errorf("network-instance %s: ldp runs on no user-plane", inst)
	}
	ups := map[string]bool{}
	for _, up := range l.UserPlanes.UserPlane {
		c := up.Config
		if !known[c.UserPlane] {
			return fmt.Errorf("network-instance %s: ldp names unknown user-plane %q", inst, c.UserPlane)
		}
		ups[c.UserPlane] = true
		for _, tr := range []struct{ id, family string }{{c.Ipv4TransportInterface, afIPv4}, {c.Ipv6TransportInterface, afIPv6}} {
			if tr.id == "" {
				continue
			}
			i, ok := ifaces[tr.id]
			if !ok || (i.Config.UserPlane != "" && i.Config.UserPlane != c.UserPlane) {
				return fmt.Errorf("network-instance %s: ldp transport interface %q is not an interface of the instance on user-plane %s", inst, tr.id, c.UserPlane)
			}
			if transportAddress(i, tr.family) == "" {
				return fmt.Errorf("network-instance %s: ldp transport interface %q has no %s address", inst, tr.id, map[string]string{afIPv4: "IPv4", afIPv6: "IPv6"}[tr.family])
			}
		}
	}
	for _, af := range l.AddressFamilies.AddressFamily {
		if fam := af.Config.AfiSafi; fam != afIPv4 && fam != afIPv6 {
			return fmt.Errorf("network-instance %s: ldp address-family %s is not IPV4_UNICAST or IPV6_UNICAST", inst, fam)
		}
		for _, i := range af.Interfaces.Interface {
			id := i.Config.ID
			c, ok := ifaces[id]
			if !ok {
				return fmt.Errorf("network-instance %s: ldp interface %q is not an interface of the instance", inst, id)
			}
			if c.Config.Type != kindUplink {
				return fmt.Errorf("network-instance %s: ldp interface %q is not an UPLINK", inst, id)
			}
			if !ups[c.Config.UserPlane] {
				return fmt.Errorf("network-instance %s: ldp interface %q lives on user-plane %q, which ldp does not list", inst, id, c.Config.UserPlane)
			}
			if !c.Config.MplsEnabled {
				return fmt.Errorf("network-instance %s: ldp interface %q is not mpls-enabled", inst, id)
			}
		}
	}
	return nil
}

// transportAddress is the first address of the family on the interface
// with its prefix length stripped, what the UP advertises in its Hellos
// (rfc5036 2.5.2); "" when the interface has none.
func transportAddress(i interfaceConfig, family string) string {
	addrs := i.Config.Ipv4Address
	if family == afIPv6 {
		addrs = i.Config.Ipv6Address
	}
	if len(addrs) == 0 {
		return ""
	}
	addr, _, _ := strings.Cut(addrs[0], "/")
	return addr
}

// verifyVPN (osvbng:validate "routing-vpn"): the RD and route targets are
// properties of an instance's family (rfc4364 4.1, 4.3.1), the default
// instance's included, since a leak between any two instances goes
// through the VPN RIB by the same targets (rfc4364 4.3.6; ADR 0058
// points 1 and 2); an export-route-target needs the route-distinguisher
// on the same family (bgpd exports nothing without it) and an
// import-route-target does not (bgpd imports by the target alone; both
// measured, research/vrf-leaking.md LEAK-6); and the IPV4_VPN and
// IPV6_VPN families are activated on the default instance's peers only,
// the provider edge's core sessions (rfc4760 8). Either unicast family
// may carry the route-distinguisher, the same value as the other
// family's or another (rfc4659 2, V6VPN-2); nothing relates the two (ADR
// 0057 amendment of 2026-11-15, vbng #403).
func verifyVPN(t *config.Tree) error {
	cfg, err := decodeInstances(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return err
	}
	for _, ni := range cfg.NetworkInstance {
		inst := ni.Config.Name
		isDefault := ni.Config.Type == typeDefault
		for _, p := range ni.Protocols.Protocol {
			if p.Config.Identifier != protoBGP {
				continue
			}
			for _, af := range p.Bgp.AddressFamilies.AddressFamily {
				c := af.Config
				if c.AfiSafi == afEVPN {
					if err := verifyEVPNFamily(inst, isDefault, c.RouteDistinguisher, c.ImportRouteTarget, c.ExportRouteTarget, c.Redistribute); err != nil {
						return err
					}
					continue
				}
				if c.RouteDistinguisher == "" && len(c.ExportRouteTarget) > 0 {
					return fmt.Errorf("network-instance %s: an export-route-target needs the route-distinguisher on the %s family", inst, c.AfiSafi)
				}
			}
			if isDefault {
				continue
			}
			peers := []neighborFamilies{}
			for _, g := range p.Bgp.PeerGroups.PeerGroup {
				peers = append(peers, g.AddressFamilies)
			}
			for _, n := range p.Bgp.Neighbors.Neighbor {
				peers = append(peers, n.AddressFamilies)
			}
			for _, f := range peers {
				for _, af := range f.AddressFamily {
					if fam := af.Config.AfiSafi; fam == afIPv4VPN || fam == afIPv6VPN {
						return fmt.Errorf("network-instance %s: the VPN families are activated on the default instance's peers", inst)
					}
					if af.Config.AfiSafi == afEVPN {
						return fmt.Errorf("network-instance %s: L2VPN_EVPN is activated on the default instance's peers, the EVPN underlay (design/vxlan.md E4)", inst)
					}
				}
			}
		}
	}
	return nil
}

// verifyEVPNFamily is design/vxlan.md's E4 for the L2VPN_EVPN family of
// an instance: the default instance's alone, since FRR has one EVPN
// underlay instance, the one whose BGP holds advertise-all-vni (ADR 0091
// amendment of 2026-12-07, point 3), and with nothing of its own beyond
// the activation: the RD and the targets are per VNI, on the terminator
// (point 1), and the family has no routes to redistribute.
func verifyEVPNFamily(inst string, isDefault bool, rd string, imp, exp, redistribute []string) error {
	switch {
	case !isDefault:
		return fmt.Errorf("network-instance %s: L2VPN_EVPN is the default instance's family, the EVPN underlay (design/vxlan.md E4)", inst)
	case rd != "" || len(imp) > 0 || len(exp) > 0:
		return fmt.Errorf("network-instance %s: the L2VPN_EVPN family takes no route-distinguisher or route targets; a VNI's are on its vxlan-terminator (ADR 0091 amendment of 2026-12-07, point 1)", inst)
	case len(redistribute) > 0:
		return fmt.Errorf("network-instance %s: the L2VPN_EVPN family has no routes to redistribute into", inst)
	}
	return nil
}

// verifyPolicyRefs (osvbng:validate "routing-policy-ref"): every policy,
// prefix set, community set and as-path set that a statement, a
// neighbor family or a redistribution names exists, and a prefix set
// holds one address family. The datastore types leafrefs without
// checking the target exists, so this is where a dangling name is
// caught.
func verifyPolicyRefs(t *config.Tree) error {
	pol, err := decodePolicy(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return err
	}
	prefixSets, communitySets, asPathSets, policies := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range pol.DefinedSets.PrefixSets.PrefixSet {
		prefixSets[s.Config.Name] = true
		v6 := -1
		for _, p := range s.Prefixes.Prefix {
			is6 := 0
			if strings.Contains(p.Config.Prefix, ":") {
				is6 = 1
			}
			if v6 >= 0 && v6 != is6 {
				return fmt.Errorf("prefix-set %s: mixes IPv4 and IPv6 prefixes", s.Config.Name)
			}
			v6 = is6
		}
	}
	for _, s := range pol.DefinedSets.CommunitySets.CommunitySet {
		communitySets[s.Config.Name] = true
	}
	for _, s := range pol.DefinedSets.AsPathSets.AsPathSet {
		asPathSets[s.Config.Name] = true
	}
	for _, p := range pol.PolicyDefinitions.PolicyDefinition {
		policies[p.Config.Name] = true
	}
	for _, p := range pol.PolicyDefinitions.PolicyDefinition {
		for _, st := range p.Statements.Statement {
			c := st.Config
			where := fmt.Sprintf("policy-definition %s statement %d", p.Config.Name, c.Sequence)
			if c.MatchPrefixSet != "" && !prefixSets[c.MatchPrefixSet] {
				return fmt.Errorf("%s: unknown prefix-set %q", where, c.MatchPrefixSet)
			}
			if c.MatchCommunitySet != "" && !communitySets[c.MatchCommunitySet] {
				return fmt.Errorf("%s: unknown community-set %q", where, c.MatchCommunitySet)
			}
			if c.SetCommunityDelete != "" && !communitySets[c.SetCommunityDelete] {
				return fmt.Errorf("%s: unknown community-set %q", where, c.SetCommunityDelete)
			}
			if c.MatchAsPathSet != "" && !asPathSets[c.MatchAsPathSet] {
				return fmt.Errorf("%s: unknown as-path-set %q", where, c.MatchAsPathSet)
			}
		}
	}
	cfg, err := decodeInstances(t)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return err
	}
	// A leaked route's source names a network instance of the tree
	// (ADR 0058 amendment of 2026-11-16); the projection maps the
	// default instance to bgpd's name for it.
	instances := map[string]bool{}
	for _, ni := range cfg.NetworkInstance {
		instances[ni.Config.Name] = true
	}
	for _, p := range pol.PolicyDefinitions.PolicyDefinition {
		for _, st := range p.Statements.Statement {
			if n := st.Config.MatchSourceNetworkInst; n != "" && !instances[n] {
				return fmt.Errorf("policy-definition %s statement %d: unknown network-instance %q", p.Config.Name, st.Config.Sequence, n)
			}
		}
	}
	check := func(where, name string) error {
		if name != "" && !policies[name] {
			return fmt.Errorf("%s: unknown policy %q", where, name)
		}
		return nil
	}
	for _, ni := range cfg.NetworkInstance {
		for _, p := range ni.Protocols.Protocol {
			where := fmt.Sprintf("network-instance %s %s", ni.Config.Name, strings.ToLower(p.Config.Identifier))
			for _, af := range p.Bgp.AddressFamilies.AddressFamily {
				if err := check(where, af.Config.RedistributePolicy); err != nil {
					return err
				}
			}
			if err := check(where, p.Ospf.Global.Config.RedistributePolicy); err != nil {
				return err
			}
			if err := check(where, p.Ospfv3.Global.Config.RedistributePolicy); err != nil {
				return err
			}
			families := func(peer string, f neighborFamilies) error {
				for _, af := range f.AddressFamily {
					if err := check(where+" "+peer, af.Config.ImportPolicy); err != nil {
						return err
					}
					if err := check(where+" "+peer, af.Config.ExportPolicy); err != nil {
						return err
					}
				}
				return nil
			}
			for _, g := range p.Bgp.PeerGroups.PeerGroup {
				if err := families("peer-group "+g.Config.Name, g.AddressFamilies); err != nil {
					return err
				}
			}
			for _, n := range p.Bgp.Neighbors.Neighbor {
				if err := families("neighbor "+n.Config.Address, n.AddressFamilies); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// classify: a BGP AS change or a process's router id change (BGP, OSPF
// or LDP, the same user-planes shape) recreates the process on that UP
// (every session drops); deleting a protocol instance drops its sessions
// too. Neighbors, peer groups, policies, static routes and the other LDP
// leaves apply in place (frr-reload's delta, ADR 0038 point 6).
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) < 4 || p[0].Name != "network-instances" || p[2].Name != "protocols" || p[3].Name != "protocol" {
		return config.Hitless, ""
	}
	what := strings.ToLower(p[3].Keys["identifier"]) + " " + p[1].Keys["name"]
	if len(p) == 4 && c.Op == config.ChangeDelete {
		return config.EntityDisruptive, what
	}
	if len(p) == 8 && p[4].Name == "bgp" && p[5].Name == "global" && p[6].Name == "config" && p[7].Name == "as" {
		return config.EntityDisruptive, what
	}
	if len(p) == 9 && p[5].Name == "user-planes" && p[6].Name == "user-plane" && p[7].Name == "config" && p[8].Name == "router-id" {
		return config.EntityDisruptive, what + " on " + p[6].Keys["user-plane"]
	}
	return config.Hitless, ""
}

// ownedTypes are the entity types this reconciler places.
var ownedTypes = map[string]bool{
	"routing_instance": true, "bgp_peer_group": true, "bgp_neighbor": true,
	"prefix_set": true, "community_set": true, "as_path_set": true, "route_policy": true,
	"static_route": true, "ospf_instance": true, "ospf6_instance": true, "ldp_instance": true,
}

type reconciler struct{ placer Placer }

func (r *reconciler) Name() string  { return "sci-render" }
func (r *reconciler) Priority() int { return 0 }

func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	cfg, err := decodeInstances(committed)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return 0, err
	}
	pol, err := decodePolicy(committed)
	if err != nil { // covskip: Decode fails only on a path outside the schema
		return 0, err
	}
	names, err := userplanes.Names(committed)
	if err != nil { // covskip: decode only fails in the marked ways
		return 0, err
	}
	desired := render(cfg, pol, names)
	for _, up := range r.placer.PlacedUPs() {
		if _, ok := desired[up]; !ok {
			desired[up] = nil
		}
	}
	ups := make([]string, 0, len(desired))
	for up := range desired {
		ups = append(ups, up)
	}
	sort.Strings(ups)
	applied := 0
	var errs []error
	for _, up := range ups {
		if missing := r.gate(up, desired[up]); missing != "" {
			errs = append(errs, fmt.Errorf("user-plane %s does not advertise %s; its routing is not placed", up, missing))
			continue
		}
		n, err := r.place(up, desired[up])
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, errors.Join(errs...)
}

// gate names the first protocol the UP's advertised Capabilities lack
// among those the desired entities need, or "" when all are there or
// the UP has not associated yet. An LDP process also needs the mpls
// capability (ADR 0057 point 7: a UP whose namespace cannot hold the
// label table cannot switch labels, whatever ldpd it runs).
func (r *reconciler) gate(up string, desired []*upv1.Entity) string {
	caps, known := r.placer.Capabilities(up)
	if !known {
		return ""
	}
	have := map[upv1.RoutingProtocol]bool{}
	for _, p := range caps.GetRoutingProtocols() {
		have[p] = true
	}
	for _, e := range desired {
		var need upv1.RoutingProtocol
		switch e.GetKind().(type) {
		case *upv1.Entity_RoutingInstance:
			// Rendered only for an instance whose BGP lists the UP.
			need = upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP
		case *upv1.Entity_OspfInstance:
			need = upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF
		case *upv1.Entity_Ospf6Instance:
			need = upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPFV3
		case *upv1.Entity_StaticRoute:
			need = upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC
		case *upv1.Entity_LdpInstance:
			need = upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP
			if have[need] && !caps.GetMpls() {
				return capabilityMP
			}
		default:
			continue
		}
		if !have[need] {
			return strings.TrimPrefix(need.String(), "ROUTING_PROTOCOL_")
		}
	}
	return ""
}

// render turns the configuration into entities per UP (design doc,
// "The routing reconciler").
func render(cfg instancesConfig, pol policyConfig, names []string) map[string][]*upv1.Entity {
	out := map[string][]*upv1.Entity{}
	for _, up := range names {
		out[up] = nil
	}
	withProcess := map[string]bool{}
	for _, ni := range cfg.NetworkInstance {
		inst := ni.Config.Name
		vrfID := inst
		if ni.Config.Type == typeDefault {
			vrfID = ""
		}
		ifaceUP := map[string]string{}
		byID := map[string]interfaceConfig{}
		for _, i := range ni.Interfaces.Interface {
			ifaceUP[i.Config.ID] = i.Config.UserPlane
			byID[i.Config.ID] = i
		}
		for _, p := range ni.Protocols.Protocol {
			switch p.Config.Identifier {
			case protoBGP:
				for _, up := range p.Bgp.UserPlanes.UserPlane {
					name := up.Config.UserPlane
					withProcess[name] = true
					out[name] = append(out[name], bgpEntities(inst, vrfID, up.Config.RouterID, name, p.Bgp)...)
				}
			case protoOSPF:
				for _, up := range p.Ospf.UserPlanes.UserPlane {
					name := up.Config.UserPlane
					withProcess[name] = true
					out[name] = append(out[name], ospfEntity(inst, vrfID, up.Config.RouterID, name, p.Ospf, ifaceUP))
				}
			case protoOSPFV3:
				for _, up := range p.Ospfv3.UserPlanes.UserPlane {
					name := up.Config.UserPlane
					withProcess[name] = true
					out[name] = append(out[name], ospf6Entity(inst, vrfID, up.Config.RouterID, name, p.Ospfv3, ifaceUP))
				}
			case protoLDP:
				for _, up := range p.Ldp.UserPlanes.UserPlane {
					name := up.Config.UserPlane
					withProcess[name] = true
					out[name] = append(out[name], ldpEntity(inst, up, p.Ldp, byID))
				}
			case protoStatic:
				for _, r := range p.StaticRoutes.StaticRoute {
					c := r.Config
					e := &upv1.Entity{Kind: &upv1.Entity_StaticRoute{StaticRoute: &upv1.StaticRoute{
						Id: inst + "/" + c.Prefix, VrfId: vrfID, Prefix: c.Prefix, NextHop: c.NextHop,
						InterfaceId: c.Interface, Blackhole: c.Blackhole, Distance: c.Distance, Tag: c.Tag,
					}}}
					// The UP is the list's key: a route meant for every
					// member is written once per member.
					out[c.UserPlane] = append(out[c.UserPlane], e)
				}
			}
		}
	}
	// A leaked route's source instance in bgpd's naming: a VRF by its
	// name, the default instance as "default" whatever the tree calls
	// it (FRR's VRF_DEFAULT_NAME; ADR 0058 amendment of 2026-11-16).
	sourceNames := map[string]string{}
	for _, ni := range cfg.NetworkInstance {
		name := ni.Config.Name
		if ni.Config.Type == typeDefault {
			name = "default"
		}
		sourceNames[ni.Config.Name] = name
	}
	policies := policyEntities(pol, sourceNames)
	for up := range withProcess {
		out[up] = append(out[up], policies...)
	}
	return out
}

func bgpEntities(inst, vrfID, routerID, up string, b bgpConfig) []*upv1.Entity {
	bgp := &upv1.Bgp{Asn: b.Global.Config.As, GracefulRestart: b.Global.Config.GracefulRestart}
	for _, af := range b.AddressFamilies.AddressFamily {
		// The VPN export (ADR 0057 point 1): the RD and targets are the
		// VRF's, copied as given; the UP's renderer derives the export
		// and import lines from what is set.
		fam := &upv1.BgpAddressFamily{
			Family: family(af.Config.AfiSafi), RouteDistinguisher: af.Config.RouteDistinguisher,
			ImportRouteTargets: append([]string(nil), af.Config.ImportRouteTarget...),
			ExportRouteTargets: append([]string(nil), af.Config.ExportRouteTarget...),
		}
		for _, src := range af.Config.Redistribute {
			fam.Redistribute = append(fam.Redistribute, &upv1.Redistribute{Source: redistributeSource(src), Policy: af.Config.RedistributePolicy})
		}
		bgp.AddressFamilies = append(bgp.AddressFamilies, fam)
	}
	ents := []*upv1.Entity{{Kind: &upv1.Entity_RoutingInstance{RoutingInstance: &upv1.RoutingInstance{
		Id: inst, VrfId: vrfID, RouterId: routerID, Bgp: bgp,
	}}}}
	for _, g := range b.PeerGroups.PeerGroup {
		c := g.Config
		ents = append(ents, &upv1.Entity{Kind: &upv1.Entity_BgpPeerGroup{BgpPeerGroup: &upv1.BgpPeerGroup{
			Id: inst + "/" + c.Name, InstanceId: inst, Name: c.Name, RemoteAsn: c.RemoteAs, Password: c.Password,
			Bfd: c.Bfd, Description: c.Description, AddressFamilies: neighborFamilyEntities(g.AddressFamilies),
		}}})
	}
	for _, n := range b.Neighbors.Neighbor {
		c := n.Config
		if c.UserPlane != up {
			continue
		}
		ents = append(ents, &upv1.Entity{Kind: &upv1.Entity_BgpNeighbor{BgpNeighbor: &upv1.BgpNeighbor{
			Id: inst + "/" + c.Address, InstanceId: inst, Address: c.Address, PeerGroup: c.PeerGroup,
			RemoteAsn: c.RemoteAs, UpdateSourceInterfaceId: c.UpdateSource, Password: c.Password, Bfd: c.Bfd,
			Description: c.Description, AddressFamilies: neighborFamilyEntities(n.AddressFamilies),
		}}})
	}
	return ents
}

func neighborFamilyEntities(f neighborFamilies) []*upv1.BgpNeighborFamily {
	var out []*upv1.BgpNeighborFamily
	for _, af := range f.AddressFamily {
		c := af.Config
		out = append(out, &upv1.BgpNeighborFamily{
			Family: family(c.AfiSafi), NextHopSelf: c.NextHopSelf,
			SendCommunity: upv1.BgpNeighborFamily_SendCommunity(upv1.BgpNeighborFamily_SendCommunity_value["SEND_COMMUNITY_"+c.SendCommunity]),
			ImportPolicy:  c.ImportPolicy, ExportPolicy: c.ExportPolicy,
		})
	}
	return out
}

// ospfEntity renders the process for one UP with the interfaces present
// there: an uplink on that UP, or a loopback placed on every UP.
func ospfEntity(inst, vrfID, routerID, up string, o ospfConfig, ifaceUP map[string]string) *upv1.Entity {
	g := o.Global.Config
	e := &upv1.OspfInstance{
		Id: inst, VrfId: vrfID, RouterId: routerID, LogAdjacencyChanges: g.LogAdjacencyChanges,
		ReferenceBandwidthMbps: g.ReferenceBandwidth, MaximumPaths: g.MaximumPaths, DefaultMetric: g.DefaultMetric, Distance: g.Distance,
	}
	for _, src := range g.Redistribute {
		e.Redistribute = append(e.Redistribute, &upv1.Redistribute{Source: redistributeSource(src), Policy: g.RedistributePolicy})
	}
	if g.DefaultInformationOriginate {
		e.DefaultInformation = &upv1.OspfDefaultInformation{Originate: true, Always: g.DefaultInformationAlways,
			Metric: g.DefaultInformationMetric, MetricType: g.DefaultInformationType}
	}
	for _, a := range o.Areas.Area {
		area := &upv1.OspfArea{Id: a.Config.ID, Authentication: ospfAuth(a.Config.Authentication)}
		for _, i := range a.Interfaces.Interface {
			c := i.Config
			if owner := ifaceUP[c.ID]; owner != "" && owner != up {
				continue
			}
			area.Interfaces = append(area.Interfaces, &upv1.OspfInterface{
				InterfaceId: c.ID, Passive: c.Passive, Cost: c.Cost,
				NetworkType: upv1.OspfNetworkType(upv1.OspfNetworkType_value["OSPF_NETWORK_TYPE_"+c.NetworkType]),
				Bfd:         c.Bfd, HelloIntervalSeconds: c.HelloInterval, DeadIntervalSeconds: c.DeadInterval,
				MtuIgnore: c.MtuIgnore, Priority: c.Priority, Authentication: ospfAuth(c.AuthenticationMode),
				AuthenticationKey: c.AuthenticationKey, AuthenticationKeyId: c.AuthenticationKeyID,
			})
		}
		e.Areas = append(e.Areas, area)
	}
	return &upv1.Entity{Kind: &upv1.Entity_OspfInstance{OspfInstance: e}}
}

// ospf6Entity renders the OSPFv3 process for one UP as ospfEntity does
// (ADR 0059: the same per-UP projection, a loopback placed on every UP
// in every member's instance), the interface carrying the rfc7166
// trailer's key id, hash and key in the stack's spelling of the hash.
func ospf6Entity(inst, vrfID, routerID, up string, o ospfv3Config, ifaceUP map[string]string) *upv1.Entity {
	g := o.Global.Config
	e := &upv1.Ospf6Instance{
		Id: inst, VrfId: vrfID, RouterId: routerID, LogAdjacencyChanges: g.LogAdjacencyChanges,
		ReferenceBandwidthMbps: g.ReferenceBandwidth, MaximumPaths: g.MaximumPaths, Distance: g.Distance,
	}
	for _, src := range g.Redistribute {
		e.Redistribute = append(e.Redistribute, &upv1.Redistribute{Source: redistributeSource(src), Policy: g.RedistributePolicy})
	}
	if g.DefaultInformationOriginate {
		e.DefaultInformation = &upv1.OspfDefaultInformation{Originate: true, Always: g.DefaultInformationAlways,
			Metric: g.DefaultInformationMetric, MetricType: g.DefaultInformationType}
	}
	for _, a := range o.Areas.Area {
		area := &upv1.Ospf6Area{Id: a.Config.ID}
		for _, i := range a.Interfaces.Interface {
			c := i.Config
			if owner := ifaceUP[c.ID]; owner != "" && owner != up {
				continue
			}
			x := &upv1.Ospf6Interface{
				InterfaceId: c.ID, Passive: c.Passive, Cost: c.Cost,
				NetworkType: upv1.OspfNetworkType(upv1.OspfNetworkType_value["OSPF_NETWORK_TYPE_"+c.NetworkType]),
				Bfd:         c.Bfd, HelloIntervalSeconds: c.HelloInterval, DeadIntervalSeconds: c.DeadInterval,
				MtuIgnore: c.MtuIgnore, Priority: c.Priority,
			}
			if c.AuthenticationKeyID != 0 {
				// The hash names are the enumeration's in the stack's
				// spelling (hmac-sha-256); the default is rfc7166 4.1's.
				x.AuthenticationKeyId = c.AuthenticationKeyID
				x.AuthenticationHash = strings.ToLower(strings.ReplaceAll(c.AuthenticationHash, "_", "-"))
				x.AuthenticationKey = c.AuthenticationKey
			}
			area.Interfaces = append(area.Interfaces, x)
		}
		e.Areas = append(e.Areas, area)
	}
	return &upv1.Entity{Kind: &upv1.Entity_Ospf6Instance{Ospf6Instance: e}}
}

// ldpEntity renders the LDP process for one UP (ADR 0057 point 6): the
// UP's router id and transport address per family, resolved from the
// interface the UP's entry names (rfc5036 2.5.2: one transport address
// per label space, so per UP), the interfaces present on this UP as
// ospfEntity filters them, and every neighbor.
func ldpEntity(inst string, up ldpUserPlaneConfig, l ldpConfig, ifaces map[string]interfaceConfig) *upv1.Entity {
	g := l.Global.Config
	c := up.Config
	e := &upv1.LdpInstance{
		Id: inst, RouterId: c.RouterID,
		DiscoveryHelloHoldtimeSeconds: g.HelloHoldtime, DiscoveryHelloIntervalSeconds: g.HelloInterval,
		OrderedControl: g.OrderedControl, DualStackPreferIpv4: g.DualStackPreferIpv4,
	}
	for _, af := range l.AddressFamilies.AddressFamily {
		fam := &upv1.LdpAddressFamily{Family: family(af.Config.AfiSafi)}
		transport := c.Ipv4TransportInterface
		if af.Config.AfiSafi == afIPv6 {
			transport = c.Ipv6TransportInterface
		}
		if transport != "" {
			fam.TransportAddress = transportAddress(ifaces[transport], af.Config.AfiSafi)
		}
		for _, i := range af.Interfaces.Interface {
			if owner := ifaces[i.Config.ID].Config.UserPlane; owner != "" && owner != c.UserPlane {
				continue
			}
			fam.InterfaceIds = append(fam.InterfaceIds, i.Config.ID)
		}
		e.AddressFamilies = append(e.AddressFamilies, fam)
	}
	for _, n := range l.Neighbors.Neighbor {
		nc := n.Config
		e.Neighbors = append(e.Neighbors, &upv1.LdpNeighbor{Address: nc.Address, Password: nc.Password, SessionHoldtimeSeconds: nc.SessionHoldtime})
	}
	return &upv1.Entity{Kind: &upv1.Entity_LdpInstance{LdpInstance: e}}
}

func policyEntities(pol policyConfig, sourceNames map[string]string) []*upv1.Entity {
	var out []*upv1.Entity
	for _, s := range pol.DefinedSets.PrefixSets.PrefixSet {
		e := &upv1.PrefixSet{Id: s.Config.Name, Name: s.Config.Name}
		for _, p := range s.Prefixes.Prefix {
			c := p.Config
			e.Entries = append(e.Entries, &upv1.PrefixSetEntry{Sequence: c.Sequence, Prefix: c.Prefix, Action: policyAction(c.Action), Ge: c.Ge, Le: c.Le})
		}
		out = append(out, &upv1.Entity{Kind: &upv1.Entity_PrefixSet{PrefixSet: e}})
	}
	for _, s := range pol.DefinedSets.CommunitySets.CommunitySet {
		c := s.Config
		out = append(out, &upv1.Entity{Kind: &upv1.Entity_CommunitySet{CommunitySet: &upv1.CommunitySet{
			Id: c.Name, Name: c.Name, Kind: upv1.CommunitySet_Kind(upv1.CommunitySet_Kind_value["KIND_"+c.Type]),
			Members: append([]string(nil), c.Member...),
		}}})
	}
	for _, s := range pol.DefinedSets.AsPathSets.AsPathSet {
		e := &upv1.AsPathSet{Id: s.Config.Name, Name: s.Config.Name}
		for _, en := range s.Entries.Entry {
			c := en.Config
			e.Entries = append(e.Entries, &upv1.AsPathSetEntry{Sequence: c.Sequence, Regex: c.Regex, Action: policyAction(c.Action)})
		}
		out = append(out, &upv1.Entity{Kind: &upv1.Entity_AsPathSet{AsPathSet: e}})
	}
	for _, p := range pol.PolicyDefinitions.PolicyDefinition {
		e := &upv1.RoutePolicy{Id: p.Config.Name, Name: p.Config.Name}
		for _, st := range p.Statements.Statement {
			c := st.Config
			e.Statements = append(e.Statements, &upv1.RoutePolicyStatement{
				Sequence: c.Sequence, Action: policyAction(c.Action),
				MatchPrefixSet: c.MatchPrefixSet, MatchCommunitySet: c.MatchCommunitySet, MatchAsPathSet: c.MatchAsPathSet,
				MatchMetric: c.MatchMetric, MatchTag: c.MatchTag,
				MatchSourceNetworkInstance: sourceNames[c.MatchSourceNetworkInst],
				SetLocalPreference:         c.SetLocalPreference, SetMetric: c.SetMetric, SetWeight: c.SetWeight,
				SetCommunity: c.SetCommunity, SetCommunityAdditive: c.SetCommunityAdditive, SetCommunityDelete: c.SetCommunityDelete,
				SetLargeCommunity: c.SetLargeCommunity, SetLargeCommunityAdditive: c.SetLargeCommunityAdditive,
				SetAsPathPrepend: c.SetAsPathPrepend,
				SetOrigin:        upv1.RoutePolicyStatement_Origin(upv1.RoutePolicyStatement_Origin_value["ORIGIN_"+c.SetOrigin]),
				SetTag:           c.SetTag, SetNextHop: c.SetNextHop,
			})
		}
		out = append(out, &upv1.Entity{Kind: &upv1.Entity_RoutePolicy{RoutePolicy: e}})
	}
	return out
}

// The tree's enumeration and identity names map onto the contract's
// enums by prefix; an unset leaf maps to the UNSPECIFIED value.
func family(afiSafi string) upv1.AddressFamily {
	return upv1.AddressFamily(upv1.AddressFamily_value["ADDRESS_FAMILY_"+afiSafi])
}

func redistributeSource(s string) upv1.RedistributeSource {
	return upv1.RedistributeSource(upv1.RedistributeSource_value["REDISTRIBUTE_SOURCE_"+s])
}

func policyAction(s string) upv1.PolicyAction {
	return upv1.PolicyAction(upv1.PolicyAction_value["POLICY_ACTION_"+s])
}

func ospfAuth(s string) upv1.OspfAuthentication {
	if s == "NULL" {
		return upv1.OspfAuthentication_OSPF_AUTHENTICATION_NONE
	}
	return upv1.OspfAuthentication(upv1.OspfAuthentication_value["OSPF_AUTHENTICATION_"+s])
}

// place diffs the rendering against what the placer holds for the UP
// among the owned types and applies the difference, the shape every
// sci-render reconciler shares (netinst, access).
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
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %s: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}
