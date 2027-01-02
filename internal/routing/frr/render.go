// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// The renderer turns the entity set into the integrated frr.conf.
//
// Every line is written in the form FRR's own running-config prints it
// (the sequence numbers FRR would assign, a static route's tag before
// its distance, interface-mode OSPF only), because frr-reload diffs the
// rendered file against `show running-config` line by line: a line in
// another spelling is a delete and an add on every reload, and the
// empty delta after a group flip (ADR 0038 point 6) is a lab assertion.
// What FRR does by default is not rendered (BGP sends every community
// kind unless told otherwise; graceful restart is off unless asked;
// BFD is off per neighbor unless asked, point 11).
//
// Order is fixed and sorted by name inside each section: VRFs,
// policy objects (a route map must exist before a neighbor names it),
// interfaces, BGP, OSPF, OSPFv3, IS-IS, LDP, static routes.

// header is what every rendered file starts with. The integrated
// config is what frr-reload and vtysh -b read; nothing else is set
// globally. FRR prints the system's hostname whether or not it was
// configured, so the renderer writes the same line (state.hostname);
// it prints no empty `line vty`, so neither does the renderer (both
// found by the empty-delta check on tests/03).
const header = "frr defaults traditional\n"

const headerTail = "log syslog informational\nservice integrated-vtysh-config\n!\n"

// rendered is one render: the file, and the entities it had to leave
// out because a reference was not there yet (an instance, a peer
// group), logged by the driver; apply order is not a contract and the
// next commit after the reference arrives renders them.
type rendered struct {
	conf    string
	skipped []string
}

// ifname is the kernel name of a CoreInterface's mirror, already
// validated at apply.
func ifname(id string) string {
	n, _ := kernelnet.DeviceName(id)
	return n
}

func render(s *state, placed []placedPrefix) rendered {
	var b strings.Builder
	r := rendered{}
	b.WriteString(header)
	if s.hostname != "" {
		fmt.Fprintf(&b, "hostname %s\n", s.hostname)
	}
	b.WriteString(headerTail)
	renderPolicy(&b, s)
	renderInterfaces(&b, s)
	renderBgp(&b, s, placed, &r.skipped)
	renderOspf(&b, s, &r.skipped)
	renderOspf6(&b, s, &r.skipped)
	renderIsis(&b, s)
	renderLdp(&b, s)
	renderStatics(&b, s, placed, &r.skipped)
	r.conf = b.String()
	return r
}

func renderPolicy(b *strings.Builder, s *state) {
	for _, id := range sortedKeys(s.prefixSets) {
		ps := s.prefixSets[id]
		entries := append([]*upv1.PrefixSetEntry(nil), ps.GetEntries()...)
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].GetSequence() < entries[j].GetSequence() })
		for i, e := range entries {
			pfx, _ := netip.ParsePrefix(e.GetPrefix())
			kw := "ip"
			if pfx.Addr().Is6() {
				kw = "ipv6"
			}
			fmt.Fprintf(b, "%s prefix-list %s seq %d %s %s", kw, ps.GetName(), seq(e.GetSequence(), i), action(e.GetAction()), pfx.Masked())
			if e.GetGe() != 0 {
				fmt.Fprintf(b, " ge %d", e.GetGe())
			}
			if e.GetLe() != 0 {
				fmt.Fprintf(b, " le %d", e.GetLe())
			}
			b.WriteString("\n")
		}
	}
	for _, id := range sortedKeys(s.communitySets) {
		cs := s.communitySets[id]
		kw := "community-list"
		switch cs.GetKind() {
		case upv1.CommunitySet_KIND_EXTENDED:
			kw = "extcommunity-list"
		case upv1.CommunitySet_KIND_LARGE:
			kw = "large-community-list"
		}
		for i, m := range cs.GetMembers() {
			fmt.Fprintf(b, "bgp %s standard %s seq %d permit %s\n", kw, cs.GetName(), seq(0, i), m)
		}
	}
	for _, id := range sortedKeys(s.asPathSets) {
		as := s.asPathSets[id]
		entries := append([]*upv1.AsPathSetEntry(nil), as.GetEntries()...)
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].GetSequence() < entries[j].GetSequence() })
		for i, e := range entries {
			fmt.Fprintf(b, "bgp as-path access-list %s seq %d %s %s\n", as.GetName(), seq(e.GetSequence(), i), action(e.GetAction()), e.GetRegex())
		}
	}
	for _, id := range sortedKeys(s.policies) {
		renderRouteMap(b, s, s.policies[id])
	}
	b.WriteString("!\n")
}

// seq is an entry's sequence number, or the one FRR assigns when the
// entry has none (5, 10, 15, ...), which is what running-config shows.
func seq(given uint32, i int) uint32 {
	if given != 0 {
		return given
	}
	return uint32(i+1) * 5
}

func action(a upv1.PolicyAction) string {
	if a == upv1.PolicyAction_POLICY_ACTION_DENY {
		return "deny"
	}
	return "permit"
}

func renderRouteMap(b *strings.Builder, s *state, rp *upv1.RoutePolicy) {
	stmts := append([]*upv1.RoutePolicyStatement(nil), rp.GetStatements()...)
	sort.SliceStable(stmts, func(i, j int) bool { return stmts[i].GetSequence() < stmts[j].GetSequence() })
	for i, st := range stmts {
		fmt.Fprintf(b, "route-map %s %s %d\n", rp.GetName(), action(st.GetAction()), seq(st.GetSequence(), i))
		if n := st.GetMatchPrefixSet(); n != "" {
			fam := "ip"
			if ps := setByName(s, n); ps != nil && len(ps.GetEntries()) > 0 {
				if p, err := netip.ParsePrefix(ps.GetEntries()[0].GetPrefix()); err == nil && p.Addr().Is6() {
					fam = "ipv6"
				}
			}
			fmt.Fprintf(b, " match %s address prefix-list %s\n", fam, n)
		}
		if n := st.GetMatchCommunitySet(); n != "" {
			kw := "community"
			switch communityKind(s, n) {
			case upv1.CommunitySet_KIND_EXTENDED:
				kw = "extcommunity"
			case upv1.CommunitySet_KIND_LARGE:
				kw = "large-community"
			}
			fmt.Fprintf(b, " match %s %s\n", kw, n)
		}
		if n := st.GetMatchAsPathSet(); n != "" {
			fmt.Fprintf(b, " match as-path %s\n", n)
		}
		if v := st.GetMatchMetric(); v != 0 {
			fmt.Fprintf(b, " match metric %d\n", v)
		}
		if v := st.GetMatchTag(); v != 0 {
			fmt.Fprintf(b, " match tag %d\n", v)
		}
		// The instance a leaked route came from, bgpd's own name for it
		// (the CP maps the default instance to "default"; ADR 0058
		// amendment of 2026-11-16).
		// By the name FRR knows the instance's VRF by (state.dev). An
		// instance with no device has leaked nothing, and the match is
		// kept all the same, on a name no VRF has (table 0 is no
		// VRF's): a statement without it would match every route.
		if v := st.GetMatchSourceNetworkInstance(); v != "" {
			name := s.dev(v)
			if name == "" {
				name = kernelnet.VrfDevice(v, 0)
			}
			fmt.Fprintf(b, " match source-vrf %s\n", name)
		}
		if v := st.GetSetAsPathPrepend(); v != "" {
			fmt.Fprintf(b, " set as-path prepend %s\n", v)
		}
		if v := st.GetSetCommunity(); v != "" {
			fmt.Fprintf(b, " set community %s", v)
			if st.GetSetCommunityAdditive() {
				b.WriteString(" additive")
			}
			b.WriteString("\n")
		}
		if n := st.GetSetCommunityDelete(); n != "" {
			kw := "comm-list"
			switch communityKind(s, n) {
			case upv1.CommunitySet_KIND_EXTENDED:
				kw = "extended-comm-list"
			case upv1.CommunitySet_KIND_LARGE:
				kw = "large-comm-list"
			}
			fmt.Fprintf(b, " set %s %s delete\n", kw, n)
		}
		if v := st.GetSetLargeCommunity(); v != "" {
			fmt.Fprintf(b, " set large-community %s", v)
			if st.GetSetLargeCommunityAdditive() {
				b.WriteString(" additive")
			}
			b.WriteString("\n")
		}
		if v := st.GetSetLocalPreference(); v != 0 {
			fmt.Fprintf(b, " set local-preference %d\n", v)
		}
		if v := st.GetSetMetric(); v != 0 {
			fmt.Fprintf(b, " set metric %d\n", v)
		}
		if v := st.GetSetNextHop(); v != "" {
			if a, err := netip.ParseAddr(v); err == nil && a.Is6() {
				fmt.Fprintf(b, " set ipv6 next-hop global %s\n", v)
			} else {
				fmt.Fprintf(b, " set ip next-hop %s\n", v)
			}
		}
		switch st.GetSetOrigin() {
		case upv1.RoutePolicyStatement_ORIGIN_IGP:
			b.WriteString(" set origin igp\n")
		case upv1.RoutePolicyStatement_ORIGIN_EGP:
			b.WriteString(" set origin egp\n")
		case upv1.RoutePolicyStatement_ORIGIN_INCOMPLETE:
			b.WriteString(" set origin incomplete\n")
		}
		if v := st.GetSetTag(); v != 0 {
			fmt.Fprintf(b, " set tag %d\n", v)
		}
		if v := st.GetSetWeight(); v != 0 {
			fmt.Fprintf(b, " set weight %d\n", v)
		}
		b.WriteString("exit\n!\n")
	}
}

func setByName(s *state, name string) *upv1.PrefixSet {
	for _, ps := range s.prefixSets {
		if ps.GetName() == name {
			return ps
		}
	}
	return nil
}

func communityKind(s *state, name string) upv1.CommunitySet_Kind {
	for _, cs := range s.communitySets {
		if cs.GetName() == name {
			return cs.GetKind()
		}
	}
	return upv1.CommunitySet_KIND_STANDARD
}

// renderInterfaces writes one block per mirror interface any IGP
// names: OSPF and OSPFv3 in interface mode (ospfv2.md: `ip ospf area`
// and `network` cannot be mixed, so only the interface form is ever
// rendered), IS-IS by interface. FRR prints `interface X` without the
// VRF for a VRF-lite interface, whose name is unique in the namespace.
func renderInterfaces(b *strings.Builder, s *state) {
	lines := map[string][]string{}
	add := func(id string, l ...string) {
		n := ifname(id)
		lines[n] = append(lines[n], l...)
	}
	for _, id := range sortedKeys(s.ospf) {
		o := s.ospf[id]
		for _, a := range o.GetAreas() {
			for _, i := range a.GetInterfaces() {
				add(i.GetInterfaceId(), ospfInterfaceLines(a, i)...)
			}
		}
	}
	for _, id := range sortedKeys(s.ospf6) {
		o := s.ospf6[id]
		for _, a := range o.GetAreas() {
			for _, i := range a.GetInterfaces() {
				add(i.GetInterfaceId(), ospf6InterfaceLines(a, i)...)
			}
		}
	}
	for _, id := range sortedKeys(s.isis) {
		is := s.isis[id]
		for _, i := range is.GetInterfaces() {
			add(i.GetInterfaceId(), isisInterfaceLines(is, i)...)
		}
	}
	for _, n := range sortedKeys(lines) {
		fmt.Fprintf(b, "interface %s\n", n)
		for _, l := range lines[n] {
			b.WriteString(" " + l + "\n")
		}
		b.WriteString("exit\n!\n")
	}
}

var ospfNetworkTypes = map[upv1.OspfNetworkType]string{
	upv1.OspfNetworkType_OSPF_NETWORK_TYPE_BROADCAST:           "broadcast",
	upv1.OspfNetworkType_OSPF_NETWORK_TYPE_NON_BROADCAST:       "non-broadcast",
	upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_MULTIPOINT: "point-to-multipoint",
	upv1.OspfNetworkType_OSPF_NETWORK_TYPE_POINT_TO_POINT:      "point-to-point",
}

func ospfInterfaceLines(a *upv1.OspfArea, i *upv1.OspfInterface) []string {
	var l []string
	auth := i.GetAuthentication()
	if auth == upv1.OspfAuthentication_OSPF_AUTHENTICATION_UNSPECIFIED {
		// The area's mode is in force; only the key is per interface.
		switch a.GetAuthentication() {
		case upv1.OspfAuthentication_OSPF_AUTHENTICATION_SIMPLE:
			if i.GetAuthenticationKey() != "" {
				l = append(l, "ip ospf authentication-key "+i.GetAuthenticationKey())
			}
		case upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST:
			if i.GetAuthenticationKey() != "" {
				l = append(l, fmt.Sprintf("ip ospf message-digest-key %d md5 %s", i.GetAuthenticationKeyId(), i.GetAuthenticationKey()))
			}
		}
	}
	switch auth {
	case upv1.OspfAuthentication_OSPF_AUTHENTICATION_NONE:
		l = append(l, "ip ospf authentication null")
	case upv1.OspfAuthentication_OSPF_AUTHENTICATION_SIMPLE:
		l = append(l, "ip ospf authentication", "ip ospf authentication-key "+i.GetAuthenticationKey())
	case upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST:
		l = append(l, "ip ospf authentication message-digest",
			fmt.Sprintf("ip ospf message-digest-key %d md5 %s", i.GetAuthenticationKeyId(), i.GetAuthenticationKey()))
	}
	l = append(l, "ip ospf area "+a.GetId())
	if i.GetBfd() {
		l = append(l, "ip ospf bfd")
	}
	if v := i.GetCost(); v != 0 {
		l = append(l, fmt.Sprintf("ip ospf cost %d", v))
	}
	if v := i.GetDeadIntervalSeconds(); v != 0 {
		l = append(l, fmt.Sprintf("ip ospf dead-interval %d", v))
	}
	if v := i.GetHelloIntervalSeconds(); v != 0 {
		l = append(l, fmt.Sprintf("ip ospf hello-interval %d", v))
	}
	if i.GetMtuIgnore() {
		l = append(l, "ip ospf mtu-ignore")
	}
	if n, ok := ospfNetworkTypes[i.GetNetworkType()]; ok {
		l = append(l, "ip ospf network "+n)
	}
	if i.GetPassive() {
		l = append(l, "ip ospf passive")
	}
	if v := i.GetPriority(); v != 0 {
		l = append(l, fmt.Sprintf("ip ospf priority %d", v))
	}
	return l
}

func ospf6InterfaceLines(a *upv1.Ospf6Area, i *upv1.Ospf6Interface) []string {
	l := []string{"ipv6 ospf6 area " + a.GetId()}
	if i.GetAuthenticationKey() != "" {
		l = append(l, fmt.Sprintf("ipv6 ospf6 authentication key-id %d hash-algo %s key %s",
			i.GetAuthenticationKeyId(), i.GetAuthenticationHash(), i.GetAuthenticationKey()))
	}
	if i.GetBfd() {
		l = append(l, "ipv6 ospf6 bfd")
	}
	if v := i.GetCost(); v != 0 {
		l = append(l, fmt.Sprintf("ipv6 ospf6 cost %d", v))
	}
	if v := i.GetDeadIntervalSeconds(); v != 0 {
		l = append(l, fmt.Sprintf("ipv6 ospf6 dead-interval %d", v))
	}
	if v := i.GetHelloIntervalSeconds(); v != 0 {
		l = append(l, fmt.Sprintf("ipv6 ospf6 hello-interval %d", v))
	}
	if i.GetMtuIgnore() {
		l = append(l, "ipv6 ospf6 mtu-ignore")
	}
	if n, ok := ospfNetworkTypes[i.GetNetworkType()]; ok {
		l = append(l, "ipv6 ospf6 network "+n)
	}
	if i.GetPassive() {
		l = append(l, "ipv6 ospf6 passive")
	}
	if v := i.GetPriority(); v != 0 {
		l = append(l, fmt.Sprintf("ipv6 ospf6 priority %d", v))
	}
	return l
}

var isisLevels = map[upv1.IsisInstance_Level]string{
	upv1.IsisInstance_LEVEL_1:   "level-1",
	upv1.IsisInstance_LEVEL_2:   "level-2-only",
	upv1.IsisInstance_LEVEL_1_2: "level-1-2",
}

func isisInterfaceLines(is *upv1.IsisInstance, i *upv1.IsisInterface) []string {
	l := []string{"ip router isis " + is.GetId(), "ipv6 router isis " + is.GetId()}
	if i.GetBfd() {
		l = append(l, "isis bfd")
	}
	if n, ok := isisLevels[i.GetCircuitLevel()]; ok {
		l = append(l, "isis circuit-type "+n)
	}
	if v := i.GetHelloIntervalSeconds(); v != 0 {
		l = append(l, fmt.Sprintf("isis hello-interval %d", v))
	}
	if v := i.GetHelloMultiplier(); v != 0 {
		l = append(l, fmt.Sprintf("isis hello-multiplier %d", v))
	}
	if v := i.GetMetric(); v != 0 {
		l = append(l, fmt.Sprintf("isis metric %d", v))
	}
	if i.GetPointToPoint() {
		l = append(l, "isis network point-to-point")
	}
	if i.GetPassive() {
		l = append(l, "isis passive")
	}
	if v := i.GetPriority(); v != 0 {
		l = append(l, fmt.Sprintf("isis priority %d", v))
	}
	return l
}

var families = map[upv1.AddressFamily]string{
	upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST: "ipv4 unicast",
	upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST: "ipv6 unicast",
	upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN:     "ipv4 vpn",
	upv1.AddressFamily_ADDRESS_FAMILY_IPV6_VPN:     "ipv6 vpn",
	upv1.AddressFamily_ADDRESS_FAMILY_L2VPN_EVPN:   "l2vpn evpn",
}

// familyOrder is the order bgpd prints the families in its running
// configuration (afi outer, safi inner), followed so the rendered file
// reads as FRR's own.
var familyOrder = []upv1.AddressFamily{
	upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST,
	upv1.AddressFamily_ADDRESS_FAMILY_IPV4_VPN,
	upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST,
	upv1.AddressFamily_ADDRESS_FAMILY_IPV6_VPN,
	upv1.AddressFamily_ADDRESS_FAMILY_L2VPN_EVPN,
}

var bgpSources = map[upv1.RedistributeSource]string{
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_CONNECTED: "connected",
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_STATIC:    "static",
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPF:      "ospf",
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPFV3:    "ospf6",
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_ISIS:      "isis",
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_BGP:       "bgp",
	// The subscriber routes are the kernel routes the agent writes
	// (subroutes.go), the only kernel routes of a user plane's tables:
	// linux-cp writes none, and an address's connected route is
	// FRR's connected, not kernel (ADR 0118).
	upv1.RedistributeSource_REDISTRIBUTE_SOURCE_SUBSCRIBER: "kernel",
}

func redistributeLine(r *upv1.Redistribute) string {
	l := "redistribute " + bgpSources[r.GetSource()]
	if r.GetPolicy() != "" {
		l += " route-map " + r.GetPolicy()
	}
	return l
}

// renderBgp writes one `router bgp` per RoutingInstance with BGP. The
// session-level lines come first, then one address family block per
// family the instance carries or a group prefix needs, with the
// activations, the per-family neighbor settings, the redistributes and
// the networks of the group prefixes (ADR 0038 point 5: `network P
// route-map <policy>` per prefix, the policy of the state in force).
func renderBgp(b *strings.Builder, s *state, placed []placedPrefix, skipped *[]string) {
	for _, iid := range sortedKeys(s.instances) {
		inst := s.instances[iid]
		bgp := inst.GetBgp()
		if bgp.GetAsn() == 0 {
			continue
		}
		if s.vrfMissing(inst.GetVrfId()) {
			*skipped = append(*skipped, fmt.Sprintf("routing_instance %s: the vrf device %q is not present", iid, inst.GetVrfId()))
			continue
		}
		fmt.Fprintf(b, "router bgp %d", bgp.GetAsn())
		if inst.GetVrfId() != "" {
			fmt.Fprintf(b, " vrf %s", s.dev(inst.GetVrfId()))
		}
		b.WriteString("\n")
		if inst.GetRouterId() != "" {
			fmt.Fprintf(b, " bgp router-id %s\n", inst.GetRouterId())
		}
		b.WriteString(" no bgp default ipv4-unicast\n")
		// An advertised-only group prefix (ADR 0062 point 13) other than
		// the default route is the group's attractor, announced whether
		// or not the instance holds a route for it: there is no
		// blackhole to satisfy the import check (the instance's own route
		// carries the traffic), and a route the instance learns by BGP
		// does not satisfy it either. The pool prefixes keep their
		// blackholes regardless. The default route takes the other form
		// below (default-originate), so this stays off for it.
		for _, p := range placed {
			if p.advertiseOnly && p.prefix.Bits() != 0 && p.vrfID == inst.GetVrfId() {
				b.WriteString(" no bgp network import-check\n")
				break
			}
		}
		// The Forwarding State bit (rfc4724 section 3) is never rendered:
		// `bgp graceful-restart preserve-fw-state` would claim it from
		// every bgpd, one a whole UP start brought up included. It is set
		// per restart instead, for a bgpd watchfrr restarted alone after
		// the one before it died on its own under a running dataplane
		// (docker/frr-restart.sh, ADR 0038 point 11).
		if bgp.GetGracefulRestart() {
			b.WriteString(" bgp graceful-restart\n")
		}

		var groups []*upv1.BgpPeerGroup
		for _, id := range sortedKeys(s.peerGroups) {
			if pg := s.peerGroups[id]; pg.GetInstanceId() == iid {
				groups = append(groups, pg)
			}
		}
		groupNames := map[string]bool{}
		for _, pg := range groups {
			groupNames[pg.GetName()] = true
			n := pg.GetName()
			fmt.Fprintf(b, " neighbor %s peer-group\n", n)
			if pg.GetRemoteAsn() != 0 {
				fmt.Fprintf(b, " neighbor %s remote-as %d\n", n, pg.GetRemoteAsn())
			}
			sessionLines(b, n, pg.GetDescription(), pg.GetPassword(), pg.GetBfd(), "")
		}
		var neighbors []*upv1.BgpNeighbor
		for _, id := range sortedKeys(s.neighbors) {
			nb := s.neighbors[id]
			if nb.GetInstanceId() != iid {
				continue
			}
			if nb.GetPeerGroup() != "" && !groupNames[nb.GetPeerGroup()] {
				*skipped = append(*skipped, fmt.Sprintf("bgp_neighbor %s: peer group %q not present", id, nb.GetPeerGroup()))
				continue
			}
			neighbors = append(neighbors, nb)
			a := nb.GetAddress()
			if nb.GetRemoteAsn() != 0 {
				fmt.Fprintf(b, " neighbor %s remote-as %d\n", a, nb.GetRemoteAsn())
			}
			if nb.GetPeerGroup() != "" {
				fmt.Fprintf(b, " neighbor %s peer-group %s\n", a, nb.GetPeerGroup())
			}
			src := ""
			if nb.GetUpdateSourceInterfaceId() != "" {
				src = ifname(nb.GetUpdateSourceInterfaceId())
			}
			sessionLines(b, a, nb.GetDescription(), nb.GetPassword(), nb.GetBfd(), src)
		}

		fams := map[upv1.AddressFamily]*upv1.BgpAddressFamily{}
		for _, f := range bgp.GetAddressFamilies() {
			fams[f.GetFamily()] = f
		}
		// A family a group prefix needs is rendered whatever the group's
		// state: dropping the block when the group goes backup would
		// deactivate the neighbors in it, and a flip must change one
		// network line and nothing else.
		// An advertised-only default route is the one prefix the instance
		// also learns (the core's default, leaked in): a network statement
		// for it would win best path over the learned route (weight) and
		// FRR would then install neither, leaving the instance's table
		// with a drop default (tests/42 found it). So the default is
		// originated per neighbor with the group's policy
		// (default-originate), which attracts without touching what the
		// instance forwards by; a backup member that must not advertise
		// has no placed prefix and originates nothing.
		var nets, defaults []placedPrefix
		for _, p := range placed {
			if p.vrfID != inst.GetVrfId() {
				continue
			}
			if fams[p.family] == nil {
				fams[p.family] = &upv1.BgpAddressFamily{Family: p.family}
			}
			if p.advertiseOnly && p.prefix.Bits() == 0 {
				if p.advertise {
					defaults = append(defaults, p)
				}
				continue
			}
			if p.advertise {
				nets = append(nets, p)
			}
		}
		for _, fam := range familyOrder {
			f := fams[fam]
			if f == nil {
				continue
			}
			// The block's body is rendered first and the block only
			// around a body: FRR keeps no empty address-family in its
			// running configuration, so an empty block (a VPN family
			// configured for the leak with no peer activated in it,
			// tests/42) is a line to add on every frr-reload, the same
			// drift as the repeated activate below (#203).
			var fb strings.Builder
			for _, p := range nets {
				if p.family == fam {
					fb.WriteString("  " + networkLine(p) + "\n")
				}
			}
			for _, r := range f.GetRedistribute() {
				fb.WriteString("  " + redistributeLine(r) + "\n")
			}
			vpnExportLines(&fb, f, inst.GetVrfId() == "")
			activated := map[string]bool{}
			for _, pg := range groups {
				familyLines(&fb, pg.GetName(), fam, pg.GetAddressFamilies(), false)
				for _, f := range pg.GetAddressFamilies() {
					if f.GetFamily() == fam {
						activated[pg.GetName()] = true
					}
				}
			}
			for _, nb := range neighbors {
				// A member's own family block rides the group's
				// activation: FRR keeps only the group's line in its
				// running configuration, so a repeated activate for the
				// member reads as a line to add on every frr-reload and
				// re-activates the family (tests/03 and 12's drift, #203).
				familyLines(&fb, nb.GetAddress(), fam, nb.GetAddressFamilies(), activated[nb.GetPeerGroup()])
			}
			if fam == upv1.AddressFamily_ADDRESS_FAMILY_L2VPN_EVPN && inst.GetVrfId() == "" {
				evpnLines(&fb, s)
			}
			for _, p := range defaults {
				if p.family == fam {
					for _, l := range s.originateLines(p) {
						fb.WriteString("  " + l + "\n")
					}
				}
			}
			if fb.Len() == 0 {
				continue
			}
			fmt.Fprintf(b, " !\n address-family %s\n", families[fam])
			b.WriteString(fb.String())
			b.WriteString(" exit-address-family\n")
		}
		b.WriteString("exit\n!\n")
	}
}

// vpnExportLines is a family's export to and import from the VPN RIB
// (ADR 0057 point 1, ADR 0058 points 1 to 4; rfc4364 4.1, 4.3.1,
// 4.3.6): the label zebra allocates, the RD, the route targets and the
// export and import, in bgpd's spelling (read from `show
// running-config` on FRR 10.7.1): `rt vpn both` when the import and
// export lists are the same, since bgpd prints that form and
// frr-reload would otherwise see a delete and an add of the lines on
// every reload. Export needs the RD and an export target, import an
// import target alone (measured, research/vrf-leaking.md LEAK-6); the
// CP's verifier refuses an export target without the RD. The default
// instance exports and imports by the same lines but without the
// label: its export is then implicit null, the one label that says
// "look up in the default table", which the core reaches unlabelled
// anyway, and no `<label> dev lo` route that the mirror cannot resolve
// is installed (ADR 0058 point 4, LEAK-10).
func vpnExportLines(b *strings.Builder, f *upv1.BgpAddressFamily, isDefault bool) {
	rd := f.GetRouteDistinguisher()
	imp, exp := f.GetImportRouteTargets(), f.GetExportRouteTargets()
	if rd == "" && len(imp) == 0 {
		return
	}
	if rd != "" {
		if !isDefault {
			b.WriteString("  label vpn export auto\n")
		}
		fmt.Fprintf(b, "  rd vpn export %s\n", rd)
	}
	if len(imp) > 0 && slices.Equal(imp, exp) {
		fmt.Fprintf(b, "  rt vpn both %s\n", strings.Join(imp, " "))
	} else {
		if len(imp) > 0 {
			fmt.Fprintf(b, "  rt vpn import %s\n", strings.Join(imp, " "))
		}
		if len(exp) > 0 {
			fmt.Fprintf(b, "  rt vpn export %s\n", strings.Join(exp, " "))
		}
	}
	if len(exp) > 0 && rd != "" {
		b.WriteString("  export vpn\n")
	}
	if len(imp) > 0 {
		b.WriteString("  import vpn\n")
	}
}

// evpnLines is the default instance's EVPN (ADR 0091 points 3 and 4;
// design/vxlan.md "The render"): advertise-all-vni makes the instance
// the EVPN underlay and announces an IMET route with ingress
// replication for every VNI whose mirror zebra sees (EVPN-1 to EVPN-5,
// FRR's own: the PMSI label is the VNI, the Ethernet Tag zero, the
// encapsulation community VXLAN, the next hop and originator the
// mirror's local address), and learns the remotes it installs as flood
// entries. A VNI with an operator RD or targets gets its block (EVPN-6);
// one without keeps the stack's rfc7432 7.9 RD and rfc8365 5.1.2.1
// targets and prints none. The spelling is FRR 10.7.1's running config,
// measured: one route-target line per target (a list on one line is
// refused in the VNI node, and vtysh then applies it to the family's
// IP-VRF targets), import and export apart even when equal.
func evpnLines(b *strings.Builder, s *state) {
	b.WriteString("  advertise-all-vni\n")
	vts := make([]*upv1.VxlanTerminator, 0, len(s.evpn))
	for _, id := range sortedKeys(s.evpn) {
		vts = append(vts, s.evpn[id])
	}
	sort.SliceStable(vts, func(i, j int) bool { return vts[i].GetVni() < vts[j].GetVni() })
	for _, vt := range vts {
		ev := vt.GetEvpn()
		if ev.GetRouteDistinguisher() == "" && len(ev.GetImportRouteTargets()) == 0 && len(ev.GetExportRouteTargets()) == 0 {
			continue
		}
		fmt.Fprintf(b, "  vni %d\n", vt.GetVni())
		if rd := ev.GetRouteDistinguisher(); rd != "" {
			fmt.Fprintf(b, "   rd %s\n", rd)
		}
		for _, rt := range ev.GetImportRouteTargets() {
			fmt.Fprintf(b, "   route-target import %s\n", rt)
		}
		for _, rt := range ev.GetExportRouteTargets() {
			fmt.Fprintf(b, "   route-target export %s\n", rt)
		}
		b.WriteString("  exit-vni\n")
	}
}

// networkLine is the one line a group flip rewrites in place.
func networkLine(p placedPrefix) string {
	l := "network " + p.prefix.String()
	if p.policy != "" {
		l += " route-map " + p.policy
	}
	return l
}

func sessionLines(b *strings.Builder, peer, description, password string, bfd bool, updateSource string) {
	if description != "" {
		fmt.Fprintf(b, " neighbor %s description %s\n", peer, description)
	}
	if password != "" {
		fmt.Fprintf(b, " neighbor %s password %s\n", peer, password)
	}
	if bfd {
		fmt.Fprintf(b, " neighbor %s bfd\n", peer)
	}
	if updateSource != "" {
		fmt.Fprintf(b, " neighbor %s update-source %s\n", peer, updateSource)
	}
}

// inFamily says whether a peer's family list names the family.
func inFamily(list []*upv1.BgpNeighborFamily, fam upv1.AddressFamily) bool {
	for _, f := range list {
		if f.GetFamily() == fam {
			return true
		}
	}
	return false
}

// originateLines are the `neighbor X default-originate [route-map M]`
// lines of an advertised-only default route in its instance's family
// block: one per peer group that lists the family and one per neighbor
// that lists it outside such a group (the group's line covers its
// members, as the activation does). The render writes them and a group
// flip re-enters them over vtysh, the same lines in both places.
func (s *state) originateLines(p placedPrefix) []string {
	iid := ""
	for _, id := range sortedKeys(s.instances) {
		inst := s.instances[id]
		if inst.GetVrfId() == p.vrfID && inst.GetBgp().GetAsn() == p.asn {
			iid = id
			break
		}
	}
	if iid == "" {
		return nil
	}
	line := " default-originate"
	if p.policy != "" {
		line += " route-map " + p.policy
	}
	var lines []string
	covered := map[string]bool{}
	for _, id := range sortedKeys(s.peerGroups) {
		if pg := s.peerGroups[id]; pg.GetInstanceId() == iid && inFamily(pg.GetAddressFamilies(), p.family) {
			lines = append(lines, "neighbor "+pg.GetName()+line)
			covered[pg.GetName()] = true
		}
	}
	for _, id := range sortedKeys(s.neighbors) {
		nb := s.neighbors[id]
		if nb.GetInstanceId() == iid && inFamily(nb.GetAddressFamilies(), p.family) && !covered[nb.GetPeerGroup()] {
			lines = append(lines, "neighbor "+nb.GetAddress()+line)
		}
	}
	return lines
}

// familyLines activates a peer in the family it lists (point 11:
// explicit per-family activation under `no bgp default ipv4-unicast`)
// with its per-family settings. Sending communities is FRR's default
// for every kind, so a narrower choice is the negation of the others.
func familyLines(b *strings.Builder, peer string, fam upv1.AddressFamily, list []*upv1.BgpNeighborFamily, inherited bool) {
	for _, f := range list {
		if f.GetFamily() != fam {
			continue
		}
		if !inherited {
			fmt.Fprintf(b, "  neighbor %s activate\n", peer)
		}
		if f.GetNextHopSelf() {
			fmt.Fprintf(b, "  neighbor %s next-hop-self\n", peer)
		}
		var off []string
		switch f.GetSendCommunity() {
		case upv1.BgpNeighborFamily_SEND_COMMUNITY_STANDARD:
			off = []string{"extended", "large"}
		case upv1.BgpNeighborFamily_SEND_COMMUNITY_EXTENDED:
			off = []string{"standard", "large"}
		case upv1.BgpNeighborFamily_SEND_COMMUNITY_LARGE:
			off = []string{"standard", "extended"}
		}
		for _, k := range off {
			fmt.Fprintf(b, "  no neighbor %s send-community %s\n", peer, k)
		}
		if v := f.GetImportPolicy(); v != "" {
			fmt.Fprintf(b, "  neighbor %s route-map %s in\n", peer, v)
		}
		if v := f.GetExportPolicy(); v != "" {
			fmt.Fprintf(b, "  neighbor %s route-map %s out\n", peer, v)
		}
	}
}

func renderOspf(b *strings.Builder, s *state, skipped *[]string) {
	for _, id := range sortedKeys(s.ospf) {
		o := s.ospf[id]
		if s.vrfMissing(o.GetVrfId()) {
			*skipped = append(*skipped, fmt.Sprintf("ospf_instance %s: the vrf device %q is not present", id, o.GetVrfId()))
			continue
		}
		b.WriteString("router ospf")
		if o.GetVrfId() != "" {
			fmt.Fprintf(b, " vrf %s", s.dev(o.GetVrfId()))
		}
		b.WriteString("\n")
		if o.GetRouterId() != "" {
			fmt.Fprintf(b, " ospf router-id %s\n", o.GetRouterId())
		}
		if o.GetLogAdjacencyChanges() {
			b.WriteString(" log-adjacency-changes\n")
		}
		if v := o.GetReferenceBandwidthMbps(); v != 0 {
			fmt.Fprintf(b, " auto-cost reference-bandwidth %d\n", v)
		}
		for _, r := range o.GetRedistribute() {
			b.WriteString(" " + redistributeLine(r) + "\n")
		}
		if v := o.GetDefaultMetric(); v != 0 {
			fmt.Fprintf(b, " default-metric %d\n", v)
		}
		defaultInformation(b, o.GetDefaultInformation())
		if v := o.GetDistance(); v != 0 {
			fmt.Fprintf(b, " distance %d\n", v)
		}
		if v := o.GetMaximumPaths(); v != 0 {
			fmt.Fprintf(b, " maximum-paths %d\n", v)
		}
		for _, a := range o.GetAreas() {
			switch a.GetAuthentication() {
			case upv1.OspfAuthentication_OSPF_AUTHENTICATION_SIMPLE:
				fmt.Fprintf(b, " area %s authentication\n", a.GetId())
			case upv1.OspfAuthentication_OSPF_AUTHENTICATION_MESSAGE_DIGEST:
				fmt.Fprintf(b, " area %s authentication message-digest\n", a.GetId())
			}
		}
		b.WriteString("exit\n!\n")
	}
}

func defaultInformation(b *strings.Builder, d *upv1.OspfDefaultInformation) {
	if !d.GetOriginate() {
		return
	}
	b.WriteString(" default-information originate")
	if d.GetAlways() {
		b.WriteString(" always")
	}
	if d.GetMetric() != 0 {
		fmt.Fprintf(b, " metric %d", d.GetMetric())
	}
	if d.GetMetricType() != 0 {
		fmt.Fprintf(b, " metric-type %d", d.GetMetricType())
	}
	b.WriteString("\n")
}

func renderOspf6(b *strings.Builder, s *state, skipped *[]string) {
	for _, id := range sortedKeys(s.ospf6) {
		o := s.ospf6[id]
		if s.vrfMissing(o.GetVrfId()) {
			*skipped = append(*skipped, fmt.Sprintf("ospf6_instance %s: the vrf device %q is not present", id, o.GetVrfId()))
			continue
		}
		b.WriteString("router ospf6")
		if o.GetVrfId() != "" {
			fmt.Fprintf(b, " vrf %s", s.dev(o.GetVrfId()))
		}
		b.WriteString("\n")
		if o.GetRouterId() != "" {
			fmt.Fprintf(b, " ospf6 router-id %s\n", o.GetRouterId())
		}
		if o.GetLogAdjacencyChanges() {
			b.WriteString(" log-adjacency-changes\n")
		}
		if v := o.GetReferenceBandwidthMbps(); v != 0 {
			fmt.Fprintf(b, " auto-cost reference-bandwidth %d\n", v)
		}
		for _, r := range o.GetRedistribute() {
			b.WriteString(" " + redistributeLine(r) + "\n")
		}
		defaultInformation(b, o.GetDefaultInformation())
		if v := o.GetDistance(); v != 0 {
			fmt.Fprintf(b, " distance %d\n", v)
		}
		if v := o.GetMaximumPaths(); v != 0 {
			fmt.Fprintf(b, " maximum-paths %d\n", v)
		}
		b.WriteString("exit\n!\n")
	}
}

var isisMetricStyles = map[upv1.IsisInstance_MetricStyle]string{
	upv1.IsisInstance_METRIC_STYLE_NARROW:     "narrow",
	upv1.IsisInstance_METRIC_STYLE_WIDE:       "wide",
	upv1.IsisInstance_METRIC_STYLE_TRANSITION: "transition",
}

// renderIsis: the IS-IS instance is named for its RoutingInstance id
// (v0 used a fixed tag); its lab has not run yet (design/routing.md).
func renderIsis(b *strings.Builder, s *state) {
	for _, id := range sortedKeys(s.isis) {
		is := s.isis[id]
		fmt.Fprintf(b, "router isis %s\n", is.GetId())
		fmt.Fprintf(b, " net %s\n", is.GetNet())
		if n, ok := isisLevels[is.GetLevel()]; ok {
			fmt.Fprintf(b, " is-type %s\n", n)
		}
		if n, ok := isisMetricStyles[is.GetMetricStyle()]; ok {
			fmt.Fprintf(b, " metric-style %s\n", n)
		}
		if is.GetLogAdjacencyChanges() {
			b.WriteString(" log-adjacency-changes\n")
		}
		if !is.GetDynamicHostname() {
			b.WriteString(" no hostname dynamic\n")
		}
		if is.GetSetOverloadBit() {
			b.WriteString(" set-overload-bit\n")
		}
		if v := is.GetLspMtu(); v != 0 {
			fmt.Fprintf(b, " lsp-mtu %d\n", v)
		}
		if v := is.GetLspGenIntervalSeconds(); v != 0 {
			fmt.Fprintf(b, " lsp-gen-interval %d\n", v)
		}
		if v := is.GetLspRefreshIntervalSeconds(); v != 0 {
			fmt.Fprintf(b, " lsp-refresh-interval %d\n", v)
		}
		if v := is.GetMaxLspLifetimeSeconds(); v != 0 {
			fmt.Fprintf(b, " max-lsp-lifetime %d\n", v)
		}
		if v := is.GetSpfIntervalSeconds(); v != 0 {
			fmt.Fprintf(b, " spf-interval %d\n", v)
		}
		if v := is.GetAreaPassword(); v != "" {
			fmt.Fprintf(b, " area-password clear %s\n", v)
		}
		if v := is.GetDomainPassword(); v != "" {
			fmt.Fprintf(b, " domain-password clear %s\n", v)
		}
		for _, r := range is.GetRedistribute() {
			for _, fam := range []string{"ipv4", "ipv6"} {
				l := fmt.Sprintf(" redistribute %s %s level-2", fam, bgpSources[r.GetSource()])
				if r.GetPolicy() != "" {
					l += " route-map " + r.GetPolicy()
				}
				b.WriteString(l + "\n")
			}
		}
		if is.GetDefaultInformationOriginate() {
			b.WriteString(" default-information originate ipv4 level-2\n")
		}
		b.WriteString("exit\n!\n")
	}
}

// renderLdp writes the LDP process (rfc5036; ADR 0057 point 6) in the
// shape ldpd prints it: the `!` separators and the `exit` after each
// interface are bgpd's running-config spelling (read on FRR 10.7.1),
// kept so the empty reload delta holds. The transport address is the
// CP's resolution of the UP's transport interface (rfc5036 2.5.2);
// unset, ldpd takes the router id for IPv4.
func renderLdp(b *strings.Builder, s *state) {
	for _, id := range sortedKeys(s.ldp) {
		l := s.ldp[id]
		b.WriteString("mpls ldp\n")
		if l.GetRouterId() != "" {
			fmt.Fprintf(b, " router-id %s\n", l.GetRouterId())
		}
		if l.GetOrderedControl() {
			b.WriteString(" ordered-control\n")
		}
		if l.GetDualStackPreferIpv4() {
			b.WriteString(" dual-stack transport-connection prefer ipv4\n")
		}
		if v := l.GetDiscoveryHelloHoldtimeSeconds(); v != 0 {
			fmt.Fprintf(b, " discovery hello holdtime %d\n", v)
		}
		if v := l.GetDiscoveryHelloIntervalSeconds(); v != 0 {
			fmt.Fprintf(b, " discovery hello interval %d\n", v)
		}
		for _, n := range l.GetNeighbors() {
			if n.GetPassword() != "" {
				fmt.Fprintf(b, " neighbor %s password %s\n", n.GetAddress(), n.GetPassword())
			}
			if n.GetSessionHoldtimeSeconds() != 0 {
				fmt.Fprintf(b, " neighbor %s session holdtime %d\n", n.GetAddress(), n.GetSessionHoldtimeSeconds())
			}
		}
		// With two families, each is enabled before either gets an
		// interface. FRR applies a configuration a line at a time,
		// from this file at a daemon's start and from frr-reload's
		// delta, and ldpd sends a hello the moment a family has an
		// interface: written a family whole after the other, the first
		// family's hello leaves while ldpd is still single-stack,
		// without the Dual-Stack capability TLV a dual-stack LSR MUST
		// carry in all its hellos (rfc7552 6.1.1), and the next ones
		// carry it. A neighbour takes the change for a transient,
		// ignores every hello until the first adjacency's hold time
		// runs out, and resets the session built on it: 15 s in, every
		// label gone for 5 s more (FRR's ldpd, hello.c recv_hello;
		// measured on tests/69, where it moved the group at every
		// start). frr-reload keys a context by its lines, so the
		// family named twice is one context there and the delta
		// against ldpd's own spelling stays empty. One family is
		// written as before.
		afs := l.GetAddressFamilies()
		split := len(afs) > 1
		for _, af := range afs {
			fmt.Fprintf(b, " !\n address-family %s\n", ldpFamily(af))
			if a := af.GetTransportAddress(); a != "" {
				fmt.Fprintf(b, "  discovery transport-address %s\n", a)
			}
			if !split {
				for _, i := range af.GetInterfaceIds() {
					fmt.Fprintf(b, "  !\n  interface %s\n  exit\n", ifname(i))
				}
			}
			b.WriteString("  !\n exit-address-family\n")
		}
		if split {
			for _, af := range afs {
				if len(af.GetInterfaceIds()) == 0 {
					continue
				}
				fmt.Fprintf(b, " !\n address-family %s\n", ldpFamily(af))
				for _, i := range af.GetInterfaceIds() {
					fmt.Fprintf(b, "  !\n  interface %s\n  exit\n", ifname(i))
				}
				b.WriteString("  !\n exit-address-family\n")
			}
		}
		b.WriteString(" !\nexit\n!\n")
	}
}

// ldpFamily is ldpd's keyword for an address family of the LDP entity.
func ldpFamily(af *upv1.LdpAddressFamily) string {
	if af.GetFamily() == upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST {
		return "ipv6"
	}
	return "ipv4"
}

// renderStatics writes the StaticRoute entities and the blackhole
// static of every placed group prefix (ADR 0038 point 5: import-check
// is satisfied and traffic to unassigned addresses is dropped), on the
// backup member too, so a flip changes no static. VRF routes go inside
// their `vrf X` block as FRR prints them.
func renderStatics(b *strings.Builder, s *state, placed []placedPrefix, skipped *[]string) {
	byVrf := map[string][]string{}
	for _, id := range sortedKeys(s.statics) {
		r := s.statics[id]
		if s.vrfMissing(r.GetVrfId()) {
			*skipped = append(*skipped, fmt.Sprintf("static_route %s: the vrf device %q is not present", id, r.GetVrfId()))
			continue
		}
		pfx, _ := netip.ParsePrefix(r.GetPrefix())
		pfx = pfx.Masked()
		l := staticKeyword(pfx) + " " + pfx.String()
		switch {
		case r.GetBlackhole():
			l += " blackhole"
		case r.GetNextHop() != "":
			l += " " + r.GetNextHop()
		default:
			l += " " + ifname(r.GetInterfaceId())
		}
		if r.GetTag() != 0 {
			l += fmt.Sprintf(" tag %d", r.GetTag())
		}
		if r.GetDistance() != 0 && r.GetDistance() != 1 {
			l += fmt.Sprintf(" %d", r.GetDistance())
		}
		byVrf[r.GetVrfId()] = append(byVrf[r.GetVrfId()], l)
	}
	seen := map[string]bool{}
	for _, p := range placed {
		key := p.vrfID + "|" + p.prefix.String()
		// An advertised-only prefix (a group's operator prefix, ADR 0062
		// point 13) is routed by the instance itself: a blackhole here
		// would shadow the leaked or static route that carries it.
		if seen[key] || s.vrfMissing(p.vrfID) || p.advertiseOnly {
			continue
		}
		seen[key] = true
		byVrf[p.vrfID] = append(byVrf[p.vrfID], staticKeyword(p.prefix)+" "+p.prefix.String()+" blackhole")
	}
	for _, v := range sortedKeys(byVrf) {
		lines := byVrf[v]
		sort.Strings(lines)
		indent := ""
		if v != "" {
			fmt.Fprintf(b, "vrf %s\n", s.dev(v))
			indent = " "
		}
		for _, l := range lines {
			b.WriteString(indent + l + "\n")
		}
		if v != "" {
			b.WriteString("exit-vrf\n")
		}
		b.WriteString("!\n")
	}
}

func staticKeyword(p netip.Prefix) string {
	if p.Addr().Is6() {
		return "ipv6 route"
	}
	return "ip route"
}
