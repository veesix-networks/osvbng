// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The frontend's delivery policy, read from the running tree
// (design/pppoe-and-radius.md, the pppoe profile): the circuit names
// its pppoe profile and its unnumbered interface, whose first address
// is the IP-Address our IPCP Configure-Request carries (the gateway
// the peer learns as its next hop, research/pppoe.md IPCP
// addressing). The subscriber profile is the core's (the trigger
// carries it) and the pool with its DNS servers is the Address
// stage's (the binding carries them), so nothing subscriber-generic
// is read here. Every leafref is validated at commit, so what can be
// missing is a binding the operator left unset, and that refuses the
// admission (rule 8a).
//
// The IPv6 half (issue #205; design/pppoe-and-radius.md "IPv6 over
// PPP"): the profile's ipv6 container rendered into the in-band
// DHCPv6 engine's Delivery and the link's RA parameters, the group
// link-local of the circuit's port (our IPv6CP identifier's address,
// ADR 0041 amendment point 4; nil on an ungrouped port, which refuses
// the family), and whether the circuit's subscriber profile names an
// IA_NA pool (the RA's M flag, amendment point 2).
//
// Rendered once per configuration generation and cached: a frame reads
// a map, a commit rebuilds it. A session captures its delivery at
// admission and is never re-read against it.

type delivery struct {
	profile      string
	acName       string
	acceptAny    bool
	serviceNames []string
	maxPayload   uint16
	// ppp is the profile's ppp-config leaves as the engine takes them
	// (ADR 0072 point 4).
	ppp   ppp.Config
	local net.IP
	port  string
	ipv6  ipv6Delivery
}

// ipv6Delivery is the profile's ipv6 container as the frontend reads
// it, plus what the circuit adds: the group's link-local and the
// subscriber profile's IA_NA source.
type ipv6Delivery struct {
	enabled bool
	// v6 is the engine's Delivery: the DUID-EN, the timers, the DNS
	// lists; Gateway is our link-local, the reply's source on the PPP
	// link (PP-105).
	v6 dhcpv6.Delivery
	// The link's RA parameters (the hub's ipv6-ra-config grouping).
	raInterval     uint16
	routerLifetime uint16 // 0 means 3 x raInterval, 6.2.1's default
	hopLimit       uint8
	mtu            uint32
	dnsServers     []string
	dnsSearch      []string
	// linkLocal is the modified EUI-64 link-local of the virtual MAC of
	// the group whose member lists the circuit's port; nil when the
	// port is in no group.
	linkLocal net.IP
	// ipv6Pool: the circuit's subscriber profile names an ipv6-pool, an
	// IA_NA source the RA's M flag announces.
	ipv6Pool bool
	// The relay half (ADR 0106 points 1 and 2): the profile's mode and
	// formats, the circuit's IPv6 gateway (the first IPv6 address of
	// its unnumbered interface, nil when it has none) and that
	// interface's network instance, where the servers are reached.
	relay    dhcpv6.RelayLeaves
	gateway6 net.IP
	instance string
}

type deliveryView struct {
	generation uint64
	byCircuit  map[string]delivery
	refusal    map[string]string
	// linkLocal is each resilience group's link-local, the EUI-64 of
	// its virtual MAC: a link's IPv6CP identifier and in-band DHCPv6
	// source are its own group's (ADR 0041 amendment point 4, ADR 0065
	// point 2), which forGroup resolves once the frame is placed.
	linkLocal map[string]net.IP
}

type circuitsView struct {
	Circuits struct {
		Circuit []struct {
			Config struct {
				ID                  string `json:"id"`
				UnnumberedInterface string `json:"unnumbered-interface"`
				PppoeProfile        string `json:"pppoe-profile"`
				SubscriberProfile   string `json:"subscriber-profile"`
			} `json:"config"`
			Handover handoverView `json:"handover"`
		} `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name       string `json:"name"`
				VirtualMac string `json:"virtual-mac"`
			} `json:"config"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type handoverView struct {
	Config struct {
		Port            string `json:"port"`
		VxlanTerminator string `json:"vxlan-terminator"`
	} `json:"config"`
}

// parent is the circuit's logical port: its VXLAN terminator, which
// osvbng-access sets only on a VXLAN_TERMINATOR parent with no port, or
// its port. A circuit inside a terminator is an ordinary circuit of the
// terminator (ADR 0028 point 2; design/vxlan.md, VXL-9).
func (h handoverView) parent() string {
	if t := h.Config.VxlanTerminator; t != "" {
		return t
	}
	return h.Config.Port
}

type instancesView struct {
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

type subscriberProfilesView struct {
	SubscriberProfile []struct {
		Config struct {
			Name     string   `json:"name"`
			Ipv6Pool []string `json:"ipv6-pool"`
		} `json:"config"`
	} `json:"subscriber-profile"`
}

// The running tree's pppoe profiles with every leaf the frontend
// reads, as plain JSON decodes them (defaults materialised,
// identityrefs as bare names): its own and, embedded, the ppp-config
// grouping's.
type fullProfiles struct {
	Profile []struct {
		Config struct {
			Name              string   `json:"name"`
			AcName            string   `json:"ac-name"`
			ServiceNamePolicy string   `json:"service-name-policy"`
			ServiceNames      []string `json:"service-names"`
			MaxPayload        uint16   `json:"max-payload"`
			ppp.Leaves
		} `json:"config"`
		IPv6 *struct {
			Config ipv6Config `json:"config"`
		} `json:"ipv6"`
	} `json:"profile"`
}

// ipv6Config is the profile's ipv6 container: the family enable and
// the DUID-EN identifier (the module's own leaves) and the hub's two
// groupings (osvbng-subscriber-management dhcpv6-server-config and
// ipv6-ra-config).
type ipv6Config struct {
	Enabled    bool   `json:"enabled"`
	ServerDUID string `json:"server-duid"`

	PreferredLifetime uint32 `json:"preferred-lifetime"`
	ValidLifetime     uint32 `json:"valid-lifetime"`
	RenewalTime       uint32 `json:"renewal-time"`
	RebindingTime     uint32 `json:"rebinding-time"`
	RapidCommit       *bool  `json:"rapid-commit"`
	OfferTimeout      uint32 `json:"offer-timeout"`
	DeclineHold       uint32 `json:"decline-hold"`
	// The mode and the relay leaves (ADR 0106 point 1).
	dhcpv6.RelayLeaves

	RaInterval     uint16   `json:"ra-interval"`
	RouterLifetime *uint16  `json:"router-lifetime"`
	HopLimit       uint8    `json:"hop-limit"`
	MTU            uint32   `json:"mtu"`
	DNSServer      []string `json:"dns-server"`
	DNSSearch      []string `json:"dns-search"`
}

// rapidCommit is the leaf with its default of true (ADR 0040 point 5).
func (c *ipv6Config) rapidCommit() bool { return c.RapidCommit == nil || *c.RapidCommit }

var (
	accessPath             = config.MustParsePath("/access")
	instancesPath          = config.MustParsePath("/network-instances")
	subscriberProfilesPath = config.MustParsePath("/subscriber-management/subscriber-profiles")
)

// refreshView renders the view when the running generation moved. The
// tree is copied only then (every frame asks; a copy per frame was a
// fifth of the CP's CPU in vbng #279's storm), outside mu; a view a
// racing caller rendered from a newer generation is kept.
func (f *Frontend) refreshView() {
	gen := f.ds.RunningGeneration()
	f.mu.Lock()
	fresh := f.view != nil && f.view.generation == gen
	f.mu.Unlock()
	if fresh {
		return
	}
	tree, gen := f.ds.Running()
	f.mu.Lock()
	if f.view == nil || f.view.generation < gen {
		f.view = render(tree, gen)
	}
	f.mu.Unlock()
}

// delivery is the circuit's delivery, or the reason it has none.
func (f *Frontend) delivery(acID string) (delivery, string) {
	if acID == "" {
		return delivery{}, "punt matched no circuit"
	}
	f.refreshView()
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.view.byCircuit[acID]; ok {
		return d, ""
	}
	if r, ok := f.view.refusal[acID]; ok {
		return delivery{}, r
	}
	return delivery{}, "circuit is not configured"
}

func render(tree *config.Tree, gen uint64) *deliveryView {
	v := &deliveryView{generation: gen, byCircuit: map[string]delivery{}, refusal: map[string]string{}}
	var circuits circuitsView
	var instances instancesView
	var profiles fullProfiles
	var subscribers subscriberProfilesView
	// The modules are compiled in and the paths are theirs; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(accessPath, &circuits)
	_ = tree.Decode(instancesPath, &instances)
	_ = tree.Decode(profilesPath, &profiles)
	_ = tree.Decode(subscriberProfilesPath, &subscribers)

	addresses := map[string][]string{}
	// The relay's gateway and instance per interface (ADR 0106 point 1,
	// as the ipoe frontend reads them): the first IPv6 address, and the
	// L3VRF's name, the default instance being "".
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
	// The link-local per group: the virtual MAC's EUI-64 (ADR 0041
	// point 4; rfc5072 4.1 case 1 with the u bit inverted, the same
	// bits as rfc4291 2.5.1).
	v.linkLocal = map[string]net.IP{}
	for _, g := range circuits.ResilienceGroups.ResilienceGroup {
		mac, err := net.ParseMAC(g.Config.VirtualMac)
		if err != nil { // covskip: vt:mac-address admits only what ParseMAC parses
			continue
		}
		ll, err := dhcpv6.LinkLocalOf(mac)
		if err != nil { // covskip: a parsed MAC has six octets
			continue
		}
		v.linkLocal[g.Config.Name] = ll
	}
	// A circuit's candidate groups are the core's to say (ADR 0065
	// point 2). Before a frame is placed the delivery carries the first
	// candidate's link-local, which is the circuit's own while it is in
	// one group.
	groups := pipeline.CircuitGroups(tree)
	ipv6Pool := map[string]bool{}
	for _, sp := range subscribers.SubscriberProfile {
		ipv6Pool[sp.Config.Name] = len(sp.Config.Ipv6Pool) > 0
	}
	for _, c := range circuits.Circuits.Circuit {
		cfg := c.Config
		d, reason := renderCircuit(cfg.PppoeProfile, cfg.UnnumberedInterface, addresses[cfg.UnnumberedInterface], profiles)
		if reason != "" {
			v.refusal[cfg.ID] = reason
			continue
		}
		d.port = c.Handover.parent()
		if g := groups[cfg.ID]; len(g) > 0 {
			d.ipv6.linkLocal = v.linkLocal[g[0]]
		}
		d.ipv6.v6.Gateway = d.ipv6.linkLocal
		d.ipv6.ipv6Pool = ipv6Pool[cfg.SubscriberProfile]
		d.ipv6.gateway6, d.ipv6.instance = gateway6[cfg.UnnumberedInterface], instanceOf[cfg.UnnumberedInterface]
		v.byCircuit[cfg.ID] = d
	}
	return v
}

// forGroup is the delivery with the facts of the session's group: the
// link-local our IPv6CP identifier and the in-band DHCPv6 replies are
// formed from is the EUI-64 of that group's virtual MAC. A session in
// no group keeps what the circuit rendered.
func (f *Frontend) forGroup(d delivery, group string) delivery {
	if group == "" {
		return d
	}
	f.refreshView()
	f.mu.Lock()
	defer f.mu.Unlock()
	d.ipv6.linkLocal = f.view.linkLocal[group]
	d.ipv6.v6.Gateway = d.ipv6.linkLocal
	return d
}

func renderCircuit(profileName, unnumbered string, local []string, profiles fullProfiles) (delivery, string) {
	switch {
	case profileName == "":
		return delivery{}, "circuit has no pppoe-profile"
	case unnumbered == "":
		return delivery{}, "circuit has no unnumbered-interface"
	case len(local) == 0:
		return delivery{}, "unnumbered interface " + unnumbered + " has no ipv4-address"
	}
	var d delivery
	found := false
	for _, p := range profiles.Profile {
		if p.Config.Name != profileName {
			continue
		}
		found = true
		c := p.Config
		d = delivery{
			profile:      profileName,
			acName:       c.AcName,
			acceptAny:    c.ServiceNamePolicy == "ACCEPT_ANY",
			serviceNames: c.ServiceNames,
			maxPayload:   c.MaxPayload,
			ppp:          c.Leaves.Config(),
		}
		if p.IPv6 != nil {
			d.ipv6 = renderIPv6(&p.IPv6.Config)
		}
	}
	if !found { // covskip: the circuit's pppoe-profile is a leafref the commit validated
		return delivery{}, "pppoe profile " + profileName + " is not configured"
	}
	ip, _, _ := net.ParseCIDR(local[0]) // vt:ipv4-prefix admits only what ParseCIDR parses
	d.local = ip.To4()
	return d, ""
}

// renderIPv6 is the ipv6 container as the engine and the link's RA
// take it (ADR 0040 points 4 to 7 for the engine's leaves, ADR 0041
// point 3 for the RA's), and the relay leaves under RELAY and PROXY
// (ADR 0106 point 1).
func renderIPv6(c *ipv6Config) ipv6Delivery {
	out := ipv6Delivery{
		enabled: c.Enabled,
		v6: dhcpv6.Delivery{
			Preferred: c.PreferredLifetime, Valid: c.ValidLifetime, RenewalTime: c.RenewalTime, RebindingTime: c.RebindingTime,
			RapidCommit:  c.rapidCommit(),
			OfferTimeout: time.Duration(c.OfferTimeout) * time.Second, DeclineHold: time.Duration(c.DeclineHold) * time.Second,
			DomainList: c.DNSSearch,
		},
		raInterval: c.RaInterval, hopLimit: c.HopLimit, mtu: c.MTU,
		dnsServers: c.DNSServer, dnsSearch: c.DNSSearch,
		relay: c.RelayLeaves,
	}
	c.RelayLeaves.Apply(&out.v6)
	if c.RouterLifetime != nil {
		out.routerLifetime = *c.RouterLifetime
	}
	if c.ServerDUID != "" {
		out.v6.ServerDUID = dhcpv6.DUID(dhcpv6.VeesixEnterprise, c.ServerDUID)
	}
	for _, s := range c.DNSServer {
		out.v6.DNS = append(out.v6.DNS, net.ParseIP(s)) // vt:ipv6-address admits only what ParseIP parses
	}
	return out
}
