// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"net"
	"net/netip"
	"sort"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The component's view of the running tree (ADR 0075; design/l2tp.md
// "The tree"): the tunnel profiles with every default applied, the
// tunnel sets in the form a RADIUS answer hands them over, the l2tp
// profiles, the tunnel groups with their peers, the LAC binding of
// each circuit, the LOCAL users' sets and each resilience group's
// local addresses. Every leafref and every verifier rule was held at
// the commit, so what can be missing here is a leaf the operator left
// unset, and each unset leaf has the one meaning its field states.
//
// Rendered once per configuration generation by its reader. A tunnel
// runs under the leaves it was opened with and a session under the
// ones it was admitted with: the component captures what it reads and
// is never re-read against a later view, which is why every change in
// the module is hitless (module.go, classify).

// tunnelTypeL2TP and the two medium types are rfc2868 3.1 and 3.2's
// registry values, what a local tunnel set carries in the fields a
// RADIUS set carries them in.
const (
	tunnelTypeL2TP   = 3
	tunnelMediumIPv4 = 1
	tunnelMediumIPv6 = 2
)

// tunnelProfile is one tunnel profile as a tunnel takes it.
type tunnelProfile struct {
	name     string
	hostName string
	// The Hello and retransmission timers and the two counts (rfc2661
	// 6.5, 5.8; ADR 0076 point 5; ADR 0081 point 1).
	helloInterval                    time.Duration
	retransmissionInterval           time.Duration
	retransmissionCap                time.Duration
	maxRetransmissions               uint32
	maxRetransmissionsNotEstablished uint32
	receiveWindow                    uint16
	// The limits: the ids there are (sessionIDs, tunnelIDs) when unset
	// or set above them (ADR 0076 point 4, ADR 0131).
	sessionLimit uint32
	tunnelLimit  uint32
	// idleTimeout zero: an empty tunnel is closed at once. deadTime
	// zero: no dead time.
	idleTimeout time.Duration
	deadTime    time.Duration
	// dataChecksum acts on IPv4 tunnels only (ADR 0079 point 9).
	dataChecksum bool
	dfBit        bool
	// hideProxyAuthentication: avp-hiding is PROXY_AUTHENTICATION, the
	// only thing hidden on transmit (design/l2tp.md reading 11).
	hideProxyAuthentication bool
	// The two codepoints, nil when the AVP is not sent and nothing is
	// marked (ADR 0078 point 7); stopOnUnsupportedDSCP is
	// dscp-unsupported STOP (point 8).
	controlDSCP           *uint8
	sessionDSCP           *uint8
	stopOnUnsupportedDSCP bool
	// The per-tunnel limit on redirected control messages, both zero
	// when that level does not exist (ADR 0080 point 3).
	controlRate  uint32
	controlBurst uint32
	// The number formats, empty when the AVP is not sent (ADR 0075
	// points 4 and 5).
	callingNumberFormat string
	calledNumberFormat  string
	subAddressFormat    string
	// The connect speed fallbacks, nil when unset: the lac binding's
	// verifier holds both on a profile a LAC names (ADR 0078 point 3).
	txConnectSpeed *uint32
	rxConnectSpeed *uint32
	// accessLineAVPs is the filter by the leaf's enum names, nil when
	// every value held is sent (ADR 0078 point 2).
	accessLineAVPs []string
	// The LAC's proxy leaves (ADR 0077 points 4, 5 and 9).
	sendProxyLCP                 bool
	sendProxyAuthentication      bool
	proxyAuthenticationCleartext bool
	sendLCPOptions               bool
}

// l2tpProfile is one l2tp profile as an LNS session's link takes it
// (ADR 0075 point 9).
type l2tpProfile struct {
	name          string
	tunnelProfile string
	maxMRU        uint16
	// adoptLCP and adoptAuthentication are the two leaves at ADOPT
	// (ADR 0077 point 6); the verifier holds the second to the first.
	adoptLCP            bool
	adoptAuthentication bool
	ppp                 ppp.Config
	// The profile's ipv6 container as decoded, nil when the profile
	// has none: its sessions are then IPv4-only. It is held to its
	// rules at commit (verifyProfiles); what the DHCPv6 engine takes of
	// it is server below, what the link's RA takes is the LNS
	// frontend's linkRA.
	ipv6 *ipv6Leaves
}

// groupPeer is one allowed peer of a tunnel group. The secret is
// memory only: never a record, a state leaf or a log line.
type groupPeer struct {
	prefix   netip.Prefix
	hostName string
	secret   string
}

// tunnelGroup is one LNS tunnel group: a circuit whose handover parent
// is L2TP (ADR 0075 point 8), in the one resilience group the verifier
// holds it to.
type tunnelGroup struct {
	circuit           string
	resilienceGroup   string
	networkInstance   string
	profile           string
	subscriberProfile string
	// ipv6Pool: the circuit's subscriber profile names an ipv6-pool, an
	// IA_NA source the M flag of a session's RA announces (linkRA).
	ipv6Pool bool
	// Both zero when the setup level does not exist (ADR 0080 point 3).
	setupRate  uint32
	setupBurst uint32
	peers      []groupPeer
	// local is the first IPv4 address of the circuit's
	// unnumbered-interface, our IP-Address in IPCP, which the peer
	// learns as its next hop, as a PPPoE circuit's is (research/
	// pppoe.md, IPCP addressing). Nil when the circuit names no such
	// interface or it has no address: its sessions then have no IPv4.
	local net.IP
	// gateway6 is that interface's first IPv6 address, the gateway a
	// session's DHCPv6 is relayed from, and subscriberInstance its
	// network instance, where the servers are reached (ADR 0106 point
	// 1); networkInstance above is the tunnels' own. Nil when the
	// interface has no IPv6 address: nothing is relayed then.
	gateway6           net.IP
	subscriberInstance string
}

// peer is the group's entry for a source address: its prefix, the
// Host Name it requires and its secret, and whether one holds the
// address. At most one does: the l2tp-tunnel-group verifier refuses
// two entries of a circuit whose prefixes overlap, "so a source
// address has one entry, one Host Name and one secret" (ADR 0087 point
// 11).
func (g tunnelGroup) peer(addr netip.Addr) (groupPeer, bool) {
	for _, p := range g.peers {
		if p.prefix.Contains(addr) {
			return p, true
		}
	}
	return groupPeer{}, false
}

// lacBinding is a circuit's LAC binding (ADR 0075 point 10); only a
// circuit whose tunnel-profile is set has one. tunnelSet is empty when
// only AAA names the LNS.
type lacBinding struct {
	tunnelProfile   string
	networkInstance string
	tunnelSet       string
}

// localAddressKey finds a resilience group's local address: one per
// group, instance and family (ADR 0069 point 3), the source of a
// tunnel of that group to a peer of that family.
type localAddressKey struct {
	group    string
	instance string
	ipv6     bool
}

// configView is the tree at one generation.
type configView struct {
	generation     uint64
	tunnelProfiles map[string]tunnelProfile
	// tunnelSets is each set by name in the order a RADIUS answer's
	// sets are handed over (ADR 0074 point 5): preference lowest
	// first, an entry with none last, the tree's order among equals.
	tunnelSets map[string][]pipeline.TunnelSet
	profiles   map[string]l2tpProfile
	// tunnelGroups and lacBindings are keyed by circuit id.
	tunnelGroups map[string]tunnelGroup
	lacBindings  map[string]lacBinding
	// userTunnelSets is the tunnel-set of each LOCAL user that names
	// one, by username (ADR 0075 point 6).
	userTunnelSets map[string]string
	localAddresses map[localAddressKey]netip.Addr
	// groupMembers is the user planes of each resilience group, the
	// members a tunnel of the group is projected to and whose
	// capabilities it is held to (design/l2tp.md "The contract").
	groupMembers map[string][]string
	// linkLocals is each resilience group's link-local, the modified
	// EUI-64 of its virtual MAC: our Interface-Identifier in the IPv6CP
	// of an LNS session of the group (ADR 0041 amendment point 4, as a
	// PPPoE link's; rfc5072 4.1).
	linkLocals map[string]net.IP
	// defaultInstance is the DEFAULT_INSTANCE's name, empty when the
	// tree has none: an entity names that instance by the empty Vrf id
	// (the access module's rendering of a group's local address).
	defaultInstance string
}

// The tunnel profile's leaves as plain JSON decodes them (defaults
// materialised). A leaf whose zero is a value of its own is a pointer.
type tunnelProfileLeaves struct {
	Name                             string   `json:"name"`
	HostName                         string   `json:"host-name"`
	HelloInterval                    uint32   `json:"hello-interval"`
	RetransmissionInterval           uint32   `json:"retransmission-interval"`
	RetransmissionCap                uint32   `json:"retransmission-cap"`
	MaxRetransmissions               uint32   `json:"max-retransmissions"`
	MaxRetransmissionsNotEstablished uint32   `json:"max-retransmissions-not-established"`
	ReceiveWindow                    uint16   `json:"receive-window"`
	SessionLimit                     uint32   `json:"session-limit"`
	TunnelLimit                      uint32   `json:"tunnel-limit"`
	IdleTimeout                      uint32   `json:"idle-timeout"`
	DeadTime                         uint32   `json:"dead-time"`
	DataChecksum                     bool     `json:"data-checksum"`
	DfBit                            bool     `json:"df-bit"`
	AvpHiding                        string   `json:"avp-hiding"`
	ControlDSCP                      *uint8   `json:"control-dscp"`
	SessionDSCP                      *uint8   `json:"session-dscp"`
	DSCPUnsupported                  string   `json:"dscp-unsupported"`
	ControlRate                      uint32   `json:"control-rate"`
	ControlBurst                     uint32   `json:"control-burst"`
	CallingNumberFormat              string   `json:"calling-number-format"`
	CalledNumberFormat               string   `json:"called-number-format"`
	SubAddressFormat                 string   `json:"sub-address-format"`
	TxConnectSpeed                   *uint32  `json:"tx-connect-speed"`
	RxConnectSpeed                   *uint32  `json:"rx-connect-speed"`
	AccessLineAVPs                   []string `json:"access-line-avps"`
	SendProxyLCP                     bool     `json:"send-proxy-lcp"`
	SendProxyAuthentication          bool     `json:"send-proxy-authentication"`
	ProxyAuthenticationCleartext     bool     `json:"proxy-authentication-cleartext"`
	SendLCPOptions                   bool     `json:"send-lcp-options"`
}

type setTunnelLeaves struct {
	Name           string  `json:"name"`
	ServerEndpoint string  `json:"server-endpoint"`
	Preference     *uint32 `json:"preference"`
	Secret         string  `json:"secret"`
	ServerName     string  `json:"server-name"`
	ClientName     string  `json:"client-name"`
	AssignmentID   string  `json:"assignment-id"`
	PrivateGroupID string  `json:"private-group-id"`
}

// ipv6Leaves is a profile's ipv6 container, the grouping every
// PPP-carrying frontend shares (osvbng-ppp's ppp-ipv6; ADR 0072 point
// 4): the family enable and the DUID-EN identifier, and the hub's two
// groupings, the DHCPv6 server's leaves and the link's RA's. The
// l2tp-profile verifier reads the enable, the DUID and the two
// embedded rule inputs; the rest is the LNS frontend's.
type ipv6Leaves struct {
	Enabled    bool   `json:"enabled"`
	ServerDUID string `json:"server-duid"`
	dhcpv6.ServerTimers
	// Unset is the leaf's default, true (ADR 0040 point 5).
	RapidCommit  *bool  `json:"rapid-commit"`
	OfferTimeout uint32 `json:"offer-timeout"`
	DeclineHold  uint32 `json:"decline-hold"`
	// The mode and the relay leaves (ADR 0106 point 1).
	dhcpv6.RelayLeaves
	dhcpv6.RAConfig
	HopLimit uint8  `json:"hop-limit"`
	MTU      uint32 `json:"mtu"`
}

// server is the container as the DHCPv6 engine takes it for a session
// of a group (ADR 0040 points 4 to 7, as the pppoe frontend renders
// its own): the DUID-EN, the timers, rapid-commit with its default of
// true, the DNS lists the RA shares, and the group's link-local as the
// reply's source on the PPP link (L2TP-V6-13), and the relay leaves
// under RELAY and PROXY (ADR 0106 point 1).
func (c *ipv6Leaves) server(linkLocal net.IP) dhcpv6.Delivery {
	d := dhcpv6.Delivery{
		// The l2tp-profile verifier refuses an enabled container with no
		// server-duid, and only an enabled one opens IPv6CP.
		ServerDUID: dhcpv6.DUID(dhcpv6.VeesixEnterprise, c.ServerDUID),
		Gateway:    linkLocal,
		Preferred:  c.PreferredLifetime, Valid: c.ValidLifetime, RenewalTime: c.RenewalTime, RebindingTime: c.RebindingTime,
		RapidCommit:  c.RapidCommit == nil || *c.RapidCommit,
		OfferTimeout: time.Duration(c.OfferTimeout) * time.Second, DeclineHold: time.Duration(c.DeclineHold) * time.Second,
		DomainList: c.DNSSearch,
	}
	for _, s := range c.DNSServer {
		d.DNS = append(d.DNS, net.ParseIP(s)) // the verifier (dhcpv6.VerifyRA) admits only an IPv6 address
	}
	c.RelayLeaves.Apply(&d)
	return d
}

// subscriberProfilesConfig is /subscriber-management/subscriber-
// profiles with the one leaf this module reads: whether a profile
// names an ipv6-pool.
type subscriberProfilesConfig struct {
	SubscriberProfile []struct {
		Config struct {
			Name     string   `json:"name"`
			Ipv6Pool []string `json:"ipv6-pool"`
		} `json:"config"`
	} `json:"subscriber-profile"`
}

// l2tpConfig is /subscriber-management/l2tp.
type l2tpConfig struct {
	TunnelProfiles struct {
		TunnelProfile []struct {
			Config tunnelProfileLeaves `json:"config"`
		} `json:"tunnel-profile"`
	} `json:"tunnel-profiles"`
	TunnelSets struct {
		TunnelSet []struct {
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
			Tunnels struct {
				Tunnel []struct {
					Config setTunnelLeaves `json:"config"`
				} `json:"tunnel"`
			} `json:"tunnels"`
		} `json:"tunnel-set"`
	} `json:"tunnel-sets"`
	Profiles struct {
		Profile []struct {
			Config struct {
				Name                string `json:"name"`
				TunnelProfile       string `json:"tunnel-profile"`
				MaxMRU              uint16 `json:"max-mru"`
				ProxyLCP            string `json:"proxy-lcp"`
				ProxyAuthentication string `json:"proxy-authentication"`
				ppp.Leaves
			} `json:"config"`
			IPv6 *struct {
				Config ipv6Leaves `json:"config"`
			} `json:"ipv6"`
		} `json:"profile"`
	} `json:"profiles"`
}

// circuitLeaves is one circuit of /access with what this module reads
// of it: its own augments, and the leaves ADR 0075 point 12 holds a
// tunnel group's circuit to.
type circuitLeaves struct {
	Config struct {
		ID                  string   `json:"id"`
		PuntProtocol        []string `json:"punt-protocol"`
		ResilienceGroups    []string `json:"resilience-groups"`
		SubscriberProfile   string   `json:"subscriber-profile"`
		UnnumberedInterface string   `json:"unnumbered-interface"`
		IpoeProfile         string   `json:"ipoe-profile"`
		PppoeProfile        string   `json:"pppoe-profile"`
		L2tpProfile         string   `json:"l2tp-profile"`
	} `json:"config"`
	Lac struct {
		Config struct {
			TunnelProfile   string `json:"tunnel-profile"`
			NetworkInstance string `json:"network-instance"`
			TunnelSet       string `json:"tunnel-set"`
		} `json:"config"`
	} `json:"lac"`
	Handover struct {
		Config struct {
			ParentType      string `json:"parent-type"`
			Port            string `json:"port"`
			NetworkInstance string `json:"network-instance"`
			SetupRate       uint32 `json:"setup-rate"`
			SetupBurst      uint32 `json:"setup-burst"`
		} `json:"config"`
		Tags struct {
			Tag []struct {
				Config struct {
					Position uint8 `json:"position"`
				} `json:"config"`
			} `json:"tag"`
		} `json:"tags"`
		Peers struct {
			Peer []struct {
				Config struct {
					Prefix   string `json:"prefix"`
					HostName string `json:"host-name"`
					Secret   string `json:"secret"`
				} `json:"config"`
			} `json:"peer"`
		} `json:"peers"`
	} `json:"handover"`
}

// accessConfig is /access: the circuits and each group's local
// addresses.
type accessConfig struct {
	Circuits struct {
		Circuit []circuitLeaves `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name       string `json:"name"`
				VirtualMac string `json:"virtual-mac"`
			} `json:"config"`
			LocalAddresses struct {
				LocalAddress []struct {
					Config struct {
						NetworkInstance string `json:"network-instance"`
						Address         string `json:"address"`
					} `json:"config"`
				} `json:"local-address"`
			} `json:"local-addresses"`
			Members struct {
				Member []struct {
					Config struct {
						UserPlane string `json:"user-plane"`
					} `json:"config"`
				} `json:"member"`
			} `json:"members"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

// usersConfig is /subscriber-management/aaa/users with the one leaf
// this module augments onto a user.
type usersConfig struct {
	User []struct {
		Config struct {
			Username  string `json:"username"`
			TunnelSet string `json:"tunnel-set"`
		} `json:"config"`
	} `json:"user"`
}

// instancesConfig is /network-instances with each interface's
// addresses, for a tunnel group's unnumbered-interface, and each
// instance's name and type, for where a relayed DHCPv6 message's
// servers are reached (ADR 0106 point 1).
type instancesConfig struct {
	NetworkInstance []struct {
		Config struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"config"`
		Interfaces struct {
			Interface []struct {
				Config struct {
					ID          string   `json:"id"`
					Ipv4Address []string `json:"ipv4-address"`
					Ipv6Address []string `json:"ipv6-address"`
				} `json:"config"`
			} `json:"interface"`
		} `json:"interfaces"`
	} `json:"network-instance"`
}

var (
	l2tpPath      = config.MustParsePath("/subscriber-management/l2tp")
	accessPath    = config.MustParsePath("/access")
	usersPath     = config.MustParsePath("/subscriber-management/aaa/users")
	instancesPath = config.MustParsePath("/network-instances")
	// osvbng-subscriber-management's.
	subscriberProfilesPath = config.MustParsePath("/subscriber-management/subscriber-profiles")
)

// readConfig decodes the module's own subtree and /access. The modules
// are compiled in and the paths are theirs; a decode failure would be
// a schema the loader refused.
func readConfig(t *config.Tree) (l2tpConfig, accessConfig) {
	var own l2tpConfig
	var access accessConfig
	_ = t.Decode(l2tpPath, &own)
	_ = t.Decode(accessPath, &access)
	return own, access
}

// handoverL2TP is the module's L2TP identity as a decoded parent-type
// carries it.
const handoverL2TP = "L2TP"

// groupLocalAddresses is every group's local addresses by group,
// instance and family. An address that does not parse is left out:
// the access module's resilience-group-local-address verifier refuses
// it, and what reads this then finds none and refuses too.
func groupLocalAddresses(access accessConfig) map[localAddressKey]netip.Addr {
	out := map[localAddressKey]netip.Addr{}
	for _, g := range access.ResilienceGroups.ResilienceGroup {
		for _, la := range g.LocalAddresses.LocalAddress {
			if addr, err := netip.ParseAddr(la.Config.Address); err == nil {
				out[localAddressKey{g.Config.Name, la.Config.NetworkInstance, addr.Is6()}] = addr
			}
		}
	}
	return out
}

// renderView is the view of one tree. The commit's verifiers already
// held every rule, so nothing is refused here.
func renderView(tree *config.Tree, gen uint64) *configView {
	own, access := readConfig(tree)
	var users usersConfig
	_ = tree.Decode(usersPath, &users) // as readConfig: the path is osvbng-aaa's
	var instances instancesConfig
	_ = tree.Decode(instancesPath, &instances) // and this one osvbng-network-instances'
	var subscribers subscriberProfilesConfig
	_ = tree.Decode(subscriberProfilesPath, &subscribers)
	ipv6Pool := map[string]bool{}
	for _, sp := range subscribers.SubscriberProfile {
		ipv6Pool[sp.Config.Name] = len(sp.Config.Ipv6Pool) > 0
	}
	addresses := map[string][]string{}
	// The relay's gateway and instance per interface (ADR 0106 point 1,
	// as the ipoe and pppoe frontends read them): the first IPv6
	// address, and the L3VRF's name, the default instance being "".
	gateway6 := map[string]net.IP{}
	instanceOf := map[string]string{}
	for _, ni := range instances.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			addresses[i.Config.ID] = i.Config.Ipv4Address
			if len(i.Config.Ipv6Address) > 0 {
				ip, _, _ := net.ParseCIDR(i.Config.Ipv6Address[0]) // vt:ipv6-prefix admits only what ParseCIDR parses
				gateway6[i.Config.ID] = ip
			}
			if ni.Config.Type == "L3VRF" {
				instanceOf[i.Config.ID] = ni.Config.Name
			}
		}
	}
	v := &configView{
		generation:     gen,
		tunnelProfiles: map[string]tunnelProfile{},
		tunnelSets:     map[string][]pipeline.TunnelSet{},
		profiles:       map[string]l2tpProfile{},
		tunnelGroups:   map[string]tunnelGroup{},
		lacBindings:    map[string]lacBinding{},
		userTunnelSets: map[string]string{},
		localAddresses: groupLocalAddresses(access),
		groupMembers:   map[string][]string{},
		linkLocals:     map[string]net.IP{},
	}
	// As readConfig: the module is compiled in and the path is its own.
	v.defaultInstance, _ = netinst.DefaultInstance(tree)
	for _, g := range access.ResilienceGroups.ResilienceGroup {
		// vt:mac-address admits only what ParseMAC parses, and a parsed
		// MAC has the six octets LinkLocalOf asks for.
		mac, _ := net.ParseMAC(g.Config.VirtualMac)
		if ll, err := dhcpv6.LinkLocalOf(mac); err == nil {
			v.linkLocals[g.Config.Name] = ll
		}
		for _, m := range g.Members.Member {
			v.groupMembers[g.Config.Name] = append(v.groupMembers[g.Config.Name], m.Config.UserPlane)
		}
	}
	for _, p := range own.TunnelProfiles.TunnelProfile {
		v.tunnelProfiles[p.Config.Name] = renderTunnelProfile(p.Config)
	}
	for _, s := range own.TunnelSets.TunnelSet {
		sets := []pipeline.TunnelSet{}
		for _, t := range s.Tunnels.Tunnel {
			sets = append(sets, renderSetTunnel(t.Config))
		}
		sort.SliceStable(sets, func(i, j int) bool {
			a, b := sets[i], sets[j]
			if a.HasPreference != b.HasPreference {
				return a.HasPreference
			}
			return a.Preference < b.Preference
		})
		v.tunnelSets[s.Config.Name] = sets
	}
	for _, p := range own.Profiles.Profile {
		c := p.Config
		profile := l2tpProfile{
			name: c.Name, tunnelProfile: c.TunnelProfile, maxMRU: c.MaxMRU,
			adoptLCP: c.ProxyLCP == "ADOPT", adoptAuthentication: c.ProxyAuthentication == "ADOPT",
			ppp: c.Leaves.Config(),
		}
		if p.IPv6 != nil {
			profile.ipv6 = &p.IPv6.Config
		}
		v.profiles[c.Name] = profile
	}
	for _, c := range access.Circuits.Circuit {
		id := c.Config.ID
		if lac := c.Lac.Config; lac.TunnelProfile != "" {
			v.lacBindings[id] = lacBinding{tunnelProfile: lac.TunnelProfile, networkInstance: lac.NetworkInstance, tunnelSet: lac.TunnelSet}
		}
		h := c.Handover.Config
		if h.ParentType != handoverL2TP {
			continue
		}
		g := tunnelGroup{
			circuit: id, networkInstance: h.NetworkInstance,
			profile: c.Config.L2tpProfile, subscriberProfile: c.Config.SubscriberProfile,
			ipv6Pool:  ipv6Pool[c.Config.SubscriberProfile],
			setupRate: h.SetupRate, setupBurst: h.SetupBurst,
		}
		// Exactly one by the verifier; a stored tree that predates a
		// rule is started on as stored, so nothing is indexed blind.
		if groups := c.Config.ResilienceGroups; len(groups) > 0 {
			g.resilienceGroup = groups[0]
		}
		for _, p := range c.Handover.Peers.Peer {
			prefix, _ := netip.ParsePrefix(p.Config.Prefix) // the l2tp-tunnel-group verifier parsed it
			g.peers = append(g.peers, groupPeer{prefix: prefix.Masked(), hostName: p.Config.HostName, secret: p.Config.Secret})
		}
		if local := addresses[c.Config.UnnumberedInterface]; len(local) > 0 {
			ip, _, _ := net.ParseCIDR(local[0]) // vt:ipv4-prefix admits only what ParseCIDR parses
			g.local = ip.To4()
		}
		g.gateway6, g.subscriberInstance = gateway6[c.Config.UnnumberedInterface], instanceOf[c.Config.UnnumberedInterface]
		v.tunnelGroups[id] = g
	}
	for _, u := range users.User {
		if u.Config.TunnelSet != "" {
			v.userTunnelSets[u.Config.Username] = u.Config.TunnelSet
		}
	}
	return v
}

func renderTunnelProfile(c tunnelProfileLeaves) tunnelProfile {
	p := tunnelProfile{
		name: c.Name, hostName: c.HostName,
		helloInterval:                    time.Duration(c.HelloInterval) * time.Second,
		retransmissionInterval:           time.Duration(c.RetransmissionInterval) * time.Second,
		retransmissionCap:                time.Duration(c.RetransmissionCap) * time.Second,
		maxRetransmissions:               c.MaxRetransmissions,
		maxRetransmissionsNotEstablished: c.MaxRetransmissionsNotEstablished,
		receiveWindow:                    c.ReceiveWindow,
		sessionLimit:                     c.SessionLimit,
		tunnelLimit:                      c.TunnelLimit,
		idleTimeout:                      time.Duration(c.IdleTimeout) * time.Second,
		deadTime:                         time.Duration(c.DeadTime) * time.Second,
		dataChecksum:                     c.DataChecksum,
		dfBit:                            c.DfBit,
		hideProxyAuthentication:          c.AvpHiding == "PROXY_AUTHENTICATION",
		controlDSCP:                      c.ControlDSCP,
		sessionDSCP:                      c.SessionDSCP,
		stopOnUnsupportedDSCP:            c.DSCPUnsupported == "STOP",
		controlRate:                      c.ControlRate,
		controlBurst:                     c.ControlBurst,
		callingNumberFormat:              c.CallingNumberFormat,
		calledNumberFormat:               c.CalledNumberFormat,
		subAddressFormat:                 c.SubAddressFormat,
		txConnectSpeed:                   c.TxConnectSpeed,
		rxConnectSpeed:                   c.RxConnectSpeed,
		accessLineAVPs:                   c.AccessLineAVPs,
		sendProxyLCP:                     c.SendProxyLCP,
		sendProxyAuthentication:          c.SendProxyAuthentication,
		proxyAuthenticationCleartext:     c.ProxyAuthenticationCleartext,
		sendLCPOptions:                   c.SendLCPOptions,
	}
	// A tunnel holds no more calls than there are session ids, and a
	// local address no more tunnels than tunnel ids (call.go, ADR
	// 0131): a limit above either, set or not, is that many, so a
	// full tunnel opens the next one where it would refuse a call.
	if p.sessionLimit == 0 || p.sessionLimit > sessionIDs {
		p.sessionLimit = sessionIDs
	}
	if p.tunnelLimit == 0 || p.tunnelLimit > tunnelIDs {
		p.tunnelLimit = tunnelIDs
	}
	return p
}

// renderSetTunnel is one entry of a local set in the fields rfc2868
// gives a RADIUS set (ADR 0075 point 6): the secret where
// Tunnel-Password sits, server-name and client-name where the two
// Auth-IDs sit, so the LAC reads one shape whoever named the LNS.
func renderSetTunnel(c setTunnelLeaves) pipeline.TunnelSet {
	set := pipeline.TunnelSet{
		Type: tunnelTypeL2TP, Medium: tunnelMediumIPv4,
		ServerEndpoint: c.ServerEndpoint,
		Password:       c.Secret,
		PrivateGroupID: c.PrivateGroupID,
		AssignmentID:   c.AssignmentID,
		ClientAuthID:   c.ClientName,
		ServerAuthID:   c.ServerName,
	}
	// The l2tp-tunnel-set verifier parsed the endpoint.
	if addr, _ := netip.ParseAddr(c.ServerEndpoint); addr.Is6() {
		set.Medium = tunnelMediumIPv6
	}
	if c.Preference != nil {
		set.Preference, set.HasPreference = *c.Preference, true
	}
	return set
}
