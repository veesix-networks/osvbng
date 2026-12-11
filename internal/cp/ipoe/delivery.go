// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"errors"
	"net"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The engine's parameter policy, read from the running tree
// (design/subscriber-management.md): the circuit names its ipoe
// profile (delivery) and its unnumbered interface, whose addresses are
// the gateway and server identifier (DH4-12). The subscriber profile
// is the core's (the trigger carries it) and the pool with its prefix
// and DNS servers is the Address stage's (the binding carries them),
// so nothing subscriber-generic is read here. Every leafref is
// validated at commit, so what can be missing is a binding the
// operator left unset, and that refuses the admission (rule 8a).
//
// Rendered once per configuration generation and cached: a frame reads
// a map, a commit rebuilds it.

type deliveryView struct {
	generation uint64
	byCircuit  map[string]Delivery
	refusal    map[string]string
	// gateways is every IPv4 address of every unnumbered interface in
	// the tree: the addresses this relay implements, which a reply's
	// giaddr must be one of (rfc1542 4.1.2, DH4-38) and a request's
	// giaddr must not spoof (rfc3046 2.1.1, DH4-43). gateways6 is the
	// IPv6 twin: what a Relay-reply's outermost link-address must be
	// (design/dhcpv6-ipoe.md "Server to client", step 1).
	gateways  map[string]bool
	gateways6 map[string]bool
	// linkLocal is each resilience group's link-local, the EUI-64 of
	// its virtual MAC (ADR 0041 point 4): a circuit whose sessions are
	// spread over several groups (ADR 0065 point 2) sources a session's
	// Relay-reply from its own group's, which forGroup resolves once
	// the frame is placed.
	linkLocal map[string]net.IP
}

type circuitsView struct {
	Circuits struct {
		Circuit []struct {
			Config struct {
				ID                  string   `json:"id"`
				UnnumberedInterface string   `json:"unnumbered-interface"`
				IpoeProfile         string   `json:"ipoe-profile"`
				Untrusted           bool     `json:"untrusted"`
				PuntProtocol        []string `json:"punt-protocol"`
			} `json:"config"`
			Handover handoverView `json:"handover"`
		} `json:"circuit"`
	} `json:"circuits"`
	// The groups, for the link-local a Relay-reply toward an LDRA is
	// sourced from: the EUI-64 of the virtual MAC of the session's
	// group (ADR 0041 point 4; design/dhcpv6-ipoe.md "The group's
	// link-local for the Relay-reply").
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

// parent is the circuit's logical port, the role name the relay
// formats read: its VXLAN terminator, which osvbng-access sets only on a
// VXLAN_TERMINATOR parent with no port, or its port. A circuit inside a
// terminator is an ordinary circuit of the terminator (ADR 0028 point
// 2; design/vxlan.md, VXL-9).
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

var (
	accessPath    = config.MustParsePath("/access")
	instancesPath = config.MustParsePath("/network-instances")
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

// delivery is the circuit's Delivery, or the reason it has none.
func (f *Frontend) delivery(acID string) (Delivery, string) {
	if acID == "" {
		return Delivery{}, "punt matched no circuit"
	}
	f.refreshView()
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.view.byCircuit[acID]; ok {
		return d, ""
	}
	if r, ok := f.view.refusal[acID]; ok {
		return Delivery{}, r
	}
	return Delivery{}, "circuit is not configured"
}

func render(tree *config.Tree, gen uint64) *deliveryView {
	v := &deliveryView{generation: gen, byCircuit: map[string]Delivery{}, refusal: map[string]string{}}
	var circuits circuitsView
	var instances instancesView
	var profiles profilesConfig
	// The modules are compiled in and the paths are theirs; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(accessPath, &circuits)
	_ = tree.Decode(instancesPath, &instances)
	_ = tree.Decode(profilesPath, &profiles)

	addresses := map[string][]string{}
	addresses6 := map[string][]string{}
	instanceOf := map[string]string{}
	v.gateways, v.gateways6 = map[string]bool{}, map[string]bool{}
	for _, ni := range instances.NetworkInstance {
		for _, i := range ni.Interfaces.Interface {
			addresses[i.Config.ID] = i.Config.Ipv4Address
			addresses6[i.Config.ID] = i.Config.Ipv6Address
			// An L3VRF's interfaces are routed in it by its name; the
			// default instance is "" (the entity's vrf_id convention).
			if ni.Config.Type == "L3VRF" {
				instanceOf[i.Config.ID] = ni.Config.Name
			}
			for _, a := range i.Config.Ipv4Address {
				if ip, _, err := net.ParseCIDR(a); err == nil {
					v.gateways[ip.String()] = true
				}
			}
			for _, a := range i.Config.Ipv6Address {
				if ip, _, err := net.ParseCIDR(a); err == nil {
					v.gateways6[ip.String()] = true
				}
			}
		}
	}
	// The link-local per group: the virtual MAC's EUI-64.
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
	// point 2). Before a frame is placed the Delivery carries the first
	// candidate's link-local, which is the circuit's own while it is in
	// one group and says "in a group" while it is in several.
	groups := pipeline.CircuitGroups(tree)
	for _, c := range circuits.Circuits.Circuit {
		cfg := c.Config
		d, reason := renderCircuit(cfg.IpoeProfile, cfg.UnnumberedInterface, addresses[cfg.UnnumberedInterface], addresses6[cfg.UnnumberedInterface], profiles)
		if reason != "" {
			v.refusal[cfg.ID] = reason
			continue
		}
		d.Untrusted, d.Port, d.NetworkInstance = cfg.Untrusted, c.Handover.parent(), instanceOf[cfg.UnnumberedInterface]
		if g := groups[cfg.ID]; len(g) > 0 {
			d.V6.GatewayLinkLocal = v.linkLocal[g[0]]
		}
		v.byCircuit[cfg.ID] = d
	}
	return v
}

// place runs the Place stage for the frame's subscriber (stage 2b,
// ADR 0065 point 3), under the key's serialization and before any
// reply. False when the frame goes no further: another member's copy
// of a frame of a placed subscriber, which the core counted and which
// is dropped in silence, or a refusal, counted and logged here.
func (f *Frontend) place(fctx *pipeline.FrameContext, key string) bool {
	err := fctx.Place(key, "")
	if err == nil {
		return true
	}
	if !errors.Is(err, pipeline.ErrNotGroupsActive) {
		f.drop("refused: placement")
		f.sample.Warn("admission refused at the place stage", "ac", fctx.Trigger().ACID, "key", key, "err", err)
	}
	return false
}

// forGroup is the DHCPv6 delivery with the facts of the session's
// group: the link-local a Relay-reply toward an LDRA leaves from is
// the EUI-64 of that group's virtual MAC (ADR 0041 point 4, DH6-254).
// A session in no group keeps what the circuit rendered.
func (f *Frontend) forGroup(d6 dhcpv6.Delivery, group string) dhcpv6.Delivery {
	if group == "" {
		return d6
	}
	f.refreshView()
	f.mu.Lock()
	defer f.mu.Unlock()
	d6.GatewayLinkLocal = f.view.linkLocal[group]
	return d6
}

// ownsGateway reports whether an address is one this relay implements
// (any unnumbered interface's address of its family in the running
// tree).
func (f *Frontend) ownsGateway(ip net.IP) bool {
	f.refreshView()
	f.mu.Lock()
	defer f.mu.Unlock()
	if ip.To4() == nil {
		return f.view.gateways6[ip.String()]
	}
	return f.view.gateways[ip.String()]
}

func renderCircuit(profileName, unnumbered string, local, local6 []string, profiles profilesConfig) (Delivery, string) {
	switch {
	case profileName == "":
		return Delivery{}, "circuit has no ipoe-profile"
	case unnumbered == "":
		return Delivery{}, "circuit has no unnumbered-interface"
	}
	var d Delivery
	found := false
	for _, p := range profiles.Profile {
		if p.Config.Name != profileName {
			continue
		}
		found = true
		d.Profile = profileName
		d.Mode = p.Config.Mode
		// The DHCPv4 leaves live under the ipv4 container (ADR 0040
		// point 3); a profile without it enabled serves no IPv4 and a
		// DISCOVER on its circuits is dropped and counted by the caller.
		if p.IPv4 != nil {
			c := &p.IPv4.Config
			d.IPv4Enabled = c.Enabled
			d.Unnumbered = c.AddressModel == "UNNUMBERED_PTP"
			d.LeaseTime, d.RenewalTime, d.RebindingTime = c.LeaseTime, c.RenewalTime, c.RebindingTime
			d.OfferTimeout = time.Duration(c.OfferTimeout) * time.Second
			d.DeclineHold = time.Duration(c.DeclineHold) * time.Second
			d.LeaseGrace = time.Duration(c.LeaseGrace) * time.Second
			d.DomainName = c.DomainName
			d.MaxHops = c.MaxHops
			d.TransactionTimeout = time.Duration(c.TransactionTimeout) * time.Second
			d.CircuitIDFormat, d.RemoteIDFormat = c.Option82CircuitID, c.Option82RemoteID
			d.ClientLease = c.ClientLease
			for _, s := range p.servers4() {
				d.Servers = append(d.Servers, net.ParseIP(s).To4()) // vt:ipv4-address admits only what ParseIP parses
			}
		}
		// The DHCPv6 leaves (ADR 0040 points 4 to 7): rendered whenever
		// the container exists, enabled or not, so a retired arm's Renew
		// can still be answered with lifetimes 0 after the family was
		// cleared (the Delivery's enable says whether new exchanges are
		// served).
		if p.IPv6 != nil {
			c := &p.IPv6.Config
			d.IPv6Configured, d.IPv6Enabled = true, c.Enabled
			d.V6 = dhcpv6.Delivery{
				Preferred: c.PreferredLifetime, Valid: c.ValidLifetime, RenewalTime: c.RenewalTime, RebindingTime: c.RebindingTime,
				RapidCommit:  c.rapidCommit(),
				OfferTimeout: time.Duration(c.OfferTimeout) * time.Second, DeclineHold: time.Duration(c.DeclineHold) * time.Second,
				DomainList: c.DNSSearch,
			}
			if c.ServerDUID != "" {
				d.V6.ServerDUID = dhcpv6.DUID(dhcpv6.VeesixEnterprise, c.ServerDUID)
			}
			for _, s := range c.DNSServer {
				d.V6.DNS = append(d.V6.DNS, net.ParseIP(s)) // vt:ipv6-address admits only what ParseIP parses
			}
			// The relay leaves (ADR 0040 points 8 and 10).
			for _, s := range p.servers6() {
				d.V6.Servers = append(d.V6.Servers, net.ParseIP(s)) // vt:ipv6-address admits only what ParseIP parses
			}
			d.V6.TransactionTimeout = time.Duration(c.TransactionTimeout) * time.Second
			d.V6.RemoteIDFormat, d.V6.SubscriberIDFormat = c.RemoteID, c.SubscriberID
			d.V6.ClientLinkLayer = c.clientLinkLayer()
			d.V6.ClientLease = c.ClientLease
			d.ProbeInterval, d.ProbeRetries = uint32(c.NeighborProbeInterval), uint32(c.NeighborProbeRetries)
		}
	}
	if !found { // covskip: the circuit's ipoe-profile is a leafref the commit validated
		return Delivery{}, "ipoe profile is not configured"
	}
	// A family whose gateway the unnumbered interface lacks is refused
	// at that family's frame (the other family is served), by the
	// interface's name.
	d.Interface = unnumbered
	for _, a := range local {
		ip, ipnet, _ := net.ParseCIDR(a) // vt:ipv4-prefix admits only what ParseCIDR parses
		d.Local = append(d.Local, &net.IPNet{IP: ip.To4(), Mask: ipnet.Mask})
	}
	for _, a := range local6 {
		ip, _, _ := net.ParseCIDR(a) // vt:ipv6-prefix admits only what ParseCIDR parses
		d.Local6 = append(d.Local6, ip)
	}
	if len(d.Local6) > 0 {
		// The reply's source and the DHCPv6 server's address on the
		// circuit: the first global address of the unnumbered interface
		// (DH4-12's twin, design/dhcpv6-ipoe.md "The codec").
		d.V6.Gateway = d.Local6[0]
	}
	return d, ""
}
