// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package frr is the routing driver for FRRouting (ADR 0038): the
// contract's routing entities and each resilience group's prefixes
// become one rendered frr.conf, applied with frr-reload per commit,
// except the prefix lines a group's state flip changes, which are
// written over vtysh in place and into the file in the same step
// (point 6). The agent reads the kernel RIB for the network instance
// status (point 8) and asks vtysh for an on-demand show. FRR runs
// under watchfrr in the dataplane namespace, started by the image's
// entrypoint and never by this package (point 2): the agent restarts
// and FRR keeps peering.
//
// context/design/routing.md and context/research/routing.md (options
// 2, 5 to 8, 13, 14) govern; v0's templates/frr at bbcf9e0 are the
// shapes the renderer started from.
package frr

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// state is the entity set and the groups as last handed over by the
// agent, the whole input of the renderer. Maps are keyed by entity id;
// the renderer sorts them so the output is reproducible.
type state struct {
	instances     map[string]*upv1.RoutingInstance
	peerGroups    map[string]*upv1.BgpPeerGroup
	neighbors     map[string]*upv1.BgpNeighbor
	prefixSets    map[string]*upv1.PrefixSet
	communitySets map[string]*upv1.CommunitySet
	asPathSets    map[string]*upv1.AsPathSet
	policies      map[string]*upv1.RoutePolicy
	statics       map[string]*upv1.StaticRoute
	ospf          map[string]*upv1.OspfInstance
	ospf6         map[string]*upv1.Ospf6Instance
	isis          map[string]*upv1.IsisInstance
	ldp           map[string]*upv1.LdpInstance
	groups        map[string]*group
	// evpn is the VXLAN terminators learned by EVPN, by id: their VNIs
	// the default instance announces, with their RD and targets.
	evpn map[string]*upv1.VxlanTerminator
	// hostname is the UP's own, rendered as FRR prints it.
	hostname string
	// missingVrfs names the VRFs whose kernel device the namespace does
	// not hold yet; the driver sets it before every render and the
	// renderer leaves everything of those VRFs out. bgpd creates a
	// `router bgp vrf X` before zebra has told it of the device and
	// then asks the label pool for X's VPN labels with the VRF id
	// unknown; the pool's callback cannot find the instance by that
	// id, releases the label and drops the request, and a family with
	// no later route event never asks again (FRR 10.7.1, seen in one
	// run of four of tests/25). Nil, as in the tests and before the
	// namespace is open, means every device is present.
	missingVrfs map[string]bool
	// tables is the kernel table of each VRF device the namespace held
	// at the last Commit, by VRF id: what names the device of a VRF
	// whose id Linux cannot hold (dev).
	tables map[string]uint32
}

// vrfMissing reports whether a VRF's kernel device is absent, or not
// known by name.
func (s *state) vrfMissing(vrf string) bool {
	return vrf != "" && (s.missingVrfs[vrf] || s.dev(vrf) == "")
}

// dev is the name FRR and the kernel know a VRF by, its device's
// (kernelnet.VrfDevice): the VRF's id, or for an id Linux cannot hold
// a name made from the device's table, which is this node's own and
// is put in only where FRR is addressed. Every entity, and everything
// the driver reports, names the VRF by its id. Empty for a VRF of such
// an id whose device was not listed: its name is never guessed.
func (s *state) dev(vrf string) string {
	t, ok := s.tables[vrf]
	if !ok && kernelnet.VrfDevice(vrf, 0) != vrf {
		return ""
	}
	return kernelnet.VrfDevice(vrf, t)
}

// group is one resilience group's prefixes and the state the dataplane
// holds it in. Until the dataplane has reported a state the prefixes
// are not advertised (TR-459 6.7.7: under Not-ready the UP may choose
// not to advertise; RT-6).
type group struct {
	prefixes []*upv1.SrgPrefix
	active   bool
	known    bool
}

func newState() *state {
	return &state{
		instances:     map[string]*upv1.RoutingInstance{},
		peerGroups:    map[string]*upv1.BgpPeerGroup{},
		neighbors:     map[string]*upv1.BgpNeighbor{},
		prefixSets:    map[string]*upv1.PrefixSet{},
		communitySets: map[string]*upv1.CommunitySet{},
		asPathSets:    map[string]*upv1.AsPathSet{},
		policies:      map[string]*upv1.RoutePolicy{},
		statics:       map[string]*upv1.StaticRoute{},
		ospf:          map[string]*upv1.OspfInstance{},
		ospf6:         map[string]*upv1.Ospf6Instance{},
		isis:          map[string]*upv1.IsisInstance{},
		ldp:           map[string]*upv1.LdpInstance{},
		groups:        map[string]*group{},
		evpn:          map[string]*upv1.VxlanTerminator{},
	}
}

// apply stores one entity after the checks the stack would otherwise
// fail on late: an unparsable prefix or address, a reference the
// renderer needs resolved at render time (an instance id, a VRF) is
// checked when rendered, so apply order stays free (the agent retries
// what render refuses through the commit, not per entity). Returns
// whether anything changed.
func (s *state) apply(typeName, id string, e *upv1.Entity) (bool, error) {
	switch typeName {
	case "routing_instance":
		x := e.GetRoutingInstance()
		if x == nil || x.GetId() == "" {
			return false, fmt.Errorf("routing_instance %s: empty entity", id)
		}
		if x.GetRouterId() != "" {
			if a, err := netip.ParseAddr(x.GetRouterId()); err != nil || !a.Is4() {
				return false, fmt.Errorf("routing_instance %s: router id %q is not a dotted quad", id, x.GetRouterId())
			}
		}
		if err := checkInterfaces("routing_instance "+id, vrfDeviceOf(x.GetVrfId())); err != nil {
			return false, err
		}
		for _, f := range x.GetBgp().GetAddressFamilies() {
			if err := checkFamilies("routing_instance "+id, f.GetFamily()); err != nil {
				return false, err
			}
			if err := checkRedistribute("routing_instance "+id, upv1.RedistributeSource_REDISTRIBUTE_SOURCE_BGP, f.GetRedistribute()); err != nil {
				return false, err
			}
		}
		return put(s.instances, id, x), nil
	case "bgp_peer_group":
		x := e.GetBgpPeerGroup()
		if x == nil || x.GetName() == "" {
			return false, fmt.Errorf("bgp_peer_group %s: empty entity", id)
		}
		if err := checkFamilies("bgp_peer_group "+id, neighborFamilies(x.GetAddressFamilies())...); err != nil {
			return false, err
		}
		return put(s.peerGroups, id, x), nil
	case "bgp_neighbor":
		x := e.GetBgpNeighbor()
		if x == nil {
			return false, fmt.Errorf("bgp_neighbor %s: empty entity", id)
		}
		if _, err := netip.ParseAddr(x.GetAddress()); err != nil {
			return false, fmt.Errorf("bgp_neighbor %s: address %q: %w", id, x.GetAddress(), err)
		}
		if err := checkFamilies("bgp_neighbor "+id, neighborFamilies(x.GetAddressFamilies())...); err != nil {
			return false, err
		}
		if err := checkInterfaces("bgp_neighbor "+id, x.GetUpdateSourceInterfaceId()); err != nil {
			return false, err
		}
		return put(s.neighbors, id, x), nil
	case "prefix_set":
		x := e.GetPrefixSet()
		if x == nil || x.GetName() == "" {
			return false, fmt.Errorf("prefix_set %s: empty entity", id)
		}
		for _, en := range x.GetEntries() {
			if _, err := netip.ParsePrefix(en.GetPrefix()); err != nil {
				return false, fmt.Errorf("prefix_set %s: entry %d: %w", id, en.GetSequence(), err)
			}
		}
		return put(s.prefixSets, id, x), nil
	case "community_set":
		x := e.GetCommunitySet()
		if x == nil || x.GetName() == "" {
			return false, fmt.Errorf("community_set %s: empty entity", id)
		}
		return put(s.communitySets, id, x), nil
	case "as_path_set":
		x := e.GetAsPathSet()
		if x == nil || x.GetName() == "" {
			return false, fmt.Errorf("as_path_set %s: empty entity", id)
		}
		return put(s.asPathSets, id, x), nil
	case "route_policy":
		x := e.GetRoutePolicy()
		if x == nil || x.GetName() == "" {
			return false, fmt.Errorf("route_policy %s: empty entity", id)
		}
		return put(s.policies, id, x), nil
	case "static_route":
		x := e.GetStaticRoute()
		if x == nil {
			return false, fmt.Errorf("static_route %s: empty entity", id)
		}
		if _, err := netip.ParsePrefix(x.GetPrefix()); err != nil {
			return false, fmt.Errorf("static_route %s: prefix %q: %w", id, x.GetPrefix(), err)
		}
		targets := 0
		if x.GetNextHop() != "" {
			if _, err := netip.ParseAddr(x.GetNextHop()); err != nil {
				return false, fmt.Errorf("static_route %s: next hop %q: %w", id, x.GetNextHop(), err)
			}
			targets++
		}
		if x.GetInterfaceId() != "" {
			targets++
		}
		if x.GetBlackhole() {
			targets++
		}
		if targets != 1 {
			return false, fmt.Errorf("static_route %s: exactly one of next_hop, interface_id or blackhole", id)
		}
		if err := checkInterfaces("static_route "+id, x.GetInterfaceId(), vrfDeviceOf(x.GetVrfId())); err != nil {
			return false, err
		}
		return put(s.statics, id, x), nil
	case "ospf_instance":
		x := e.GetOspfInstance()
		if x == nil || x.GetId() == "" {
			return false, fmt.Errorf("ospf_instance %s: empty entity", id)
		}
		ids := []string{vrfDeviceOf(x.GetVrfId())}
		for _, a := range x.GetAreas() {
			for _, i := range a.GetInterfaces() {
				ids = append(ids, i.GetInterfaceId())
			}
		}
		if err := checkInterfaces("ospf_instance "+id, ids...); err != nil {
			return false, err
		}
		if err := checkRedistribute("ospf_instance "+id, upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPF, x.GetRedistribute()); err != nil {
			return false, err
		}
		return put(s.ospf, id, x), nil
	case "ospf6_instance":
		x := e.GetOspf6Instance()
		if x == nil || x.GetId() == "" {
			return false, fmt.Errorf("ospf6_instance %s: empty entity", id)
		}
		ids := []string{vrfDeviceOf(x.GetVrfId())}
		for _, a := range x.GetAreas() {
			for _, i := range a.GetInterfaces() {
				ids = append(ids, i.GetInterfaceId())
			}
		}
		if err := checkInterfaces("ospf6_instance "+id, ids...); err != nil {
			return false, err
		}
		if err := checkRedistribute("ospf6_instance "+id, upv1.RedistributeSource_REDISTRIBUTE_SOURCE_OSPFV3, x.GetRedistribute()); err != nil {
			return false, err
		}
		return put(s.ospf6, id, x), nil
	case "isis_instance":
		x := e.GetIsisInstance()
		if x == nil || x.GetNet() == "" {
			return false, fmt.Errorf("isis_instance %s: empty entity or no net", id)
		}
		var ids []string
		for _, i := range x.GetInterfaces() {
			ids = append(ids, i.GetInterfaceId())
		}
		if err := checkInterfaces("isis_instance "+id, ids...); err != nil {
			return false, err
		}
		if err := checkRedistribute("isis_instance "+id, upv1.RedistributeSource_REDISTRIBUTE_SOURCE_ISIS, x.GetRedistribute()); err != nil {
			return false, err
		}
		return put(s.isis, id, x), nil
	case "ldp_instance":
		x := e.GetLdpInstance()
		if x == nil {
			return false, fmt.Errorf("ldp_instance %s: empty entity", id)
		}
		for _, af := range x.GetAddressFamilies() {
			if err := checkInterfaces("ldp_instance "+id, af.GetInterfaceIds()...); err != nil {
				return false, err
			}
			if a := af.GetTransportAddress(); a != "" {
				// rfc5036 3.5.2: the transport address TLV carries an
				// address of the Hello's family; FRR refuses the other.
				ip, err := netip.ParseAddr(a)
				if err != nil || ip.Is4() != (af.GetFamily() == upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST) {
					return false, fmt.Errorf("ldp_instance %s: transport address %q is not an address of the family", id, a)
				}
			}
		}
		return put(s.ldp, id, x), nil
	}
	return false, fmt.Errorf("%s %s: not a routing entity", typeName, id)
}

// vrfDeviceOf is what checkInterfaces is asked of a VRF id: the id
// where it is the device's name, and for an id Linux cannot hold a
// name of the kind the device gets (kernelnet.VrfDevice), which is
// always a device's whatever its table.
func vrfDeviceOf(vrf string) string {
	return kernelnet.VrfDevice(vrf, 0)
}

// checkInterfaces refuses an interface id that cannot name the mirror
// device the dataplane driver creates for it (kernelnet.DeviceName).
func checkInterfaces(what string, ids ...string) error {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := kernelnet.DeviceName(id); err != nil {
			return fmt.Errorf("%s: interface %w", what, err)
		}
	}
	return nil
}

// checkFamilies refuses a family the renderer has no spelling for. The
// VPN families render since ADR 0057, VPNv6 since its amendment for
// vbng #403 (the egress label popped by the payload's version nibble on
// the UP), L2VPN EVPN since vbng #633 for the VXLAN terminators learned
// by EVPN (ADR 0091 points 3 and 4).
func checkFamilies(what string, fams ...upv1.AddressFamily) error {
	for _, f := range fams {
		if _, ok := families[f]; !ok {
			return fmt.Errorf("%s: address family %s is not supported on this UP", what, f)
		}
	}
	return nil
}

func neighborFamilies(list []*upv1.BgpNeighborFamily) []upv1.AddressFamily {
	var out []upv1.AddressFamily
	for _, f := range list {
		out = append(out, f.GetFamily())
	}
	return out
}

func checkRedistribute(what string, into upv1.RedistributeSource, list []*upv1.Redistribute) error {
	for _, r := range list {
		if _, ok := bgpSources[r.GetSource()]; !ok || r.GetSource() == into {
			return fmt.Errorf("%s: cannot redistribute %s", what, r.GetSource())
		}
	}
	return nil
}

// put stores a clone and reports whether the stored value changed.
func put[T proto.Message](m map[string]T, id string, v T) bool {
	if cur, ok := m[id]; ok && proto.Equal(cur, v) {
		return false
	}
	m[id] = proto.Clone(v).(T)
	return true
}

func (s *state) remove(typeName, id string) (bool, error) {
	switch typeName {
	case "routing_instance":
		return del(s.instances, id), nil
	case "bgp_peer_group":
		return del(s.peerGroups, id), nil
	case "bgp_neighbor":
		return del(s.neighbors, id), nil
	case "prefix_set":
		return del(s.prefixSets, id), nil
	case "community_set":
		return del(s.communitySets, id), nil
	case "as_path_set":
		return del(s.asPathSets, id), nil
	case "route_policy":
		return del(s.policies, id), nil
	case "static_route":
		return del(s.statics, id), nil
	case "ospf_instance":
		return del(s.ospf, id), nil
	case "ospf6_instance":
		return del(s.ospf6, id), nil
	case "isis_instance":
		return del(s.isis, id), nil
	case "ldp_instance":
		return del(s.ldp, id), nil
	}
	return false, fmt.Errorf("%s %s: not a routing entity", typeName, id)
}

func del[T any](m map[string]T, id string) bool {
	if _, ok := m[id]; !ok {
		return false
	}
	delete(m, id)
	return true
}

func (s *state) setGroupPrefixes(id string, prefixes []*upv1.SrgPrefix) bool {
	g := s.groups[id]
	if g == nil {
		g = &group{}
		s.groups[id] = g
	}
	if len(g.prefixes) == len(prefixes) {
		same := true
		for i := range prefixes {
			if !proto.Equal(g.prefixes[i], prefixes[i]) {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	g.prefixes = make([]*upv1.SrgPrefix, 0, len(prefixes))
	for _, p := range prefixes {
		g.prefixes = append(g.prefixes, proto.Clone(p).(*upv1.SrgPrefix))
	}
	return true
}

func (s *state) setGroupState(id string, active bool) bool {
	g := s.groups[id]
	if g == nil {
		g = &group{}
		s.groups[id] = g
	}
	if g.known && g.active == active {
		return false
	}
	g.known, g.active = true, active
	return true
}

// empty reports whether there is nothing to render beyond the header:
// no entity and no group with a prefix.
func (s *state) empty() bool {
	n := len(s.instances) + len(s.peerGroups) + len(s.neighbors) + len(s.prefixSets) +
		len(s.communitySets) + len(s.asPathSets) + len(s.policies) + len(s.statics) +
		len(s.ospf) + len(s.ospf6) + len(s.isis) + len(s.ldp) + len(s.evpn)
	for _, g := range s.groups {
		n += len(g.prefixes)
	}
	return n == 0
}

func (s *state) deleteGroup(id string) bool {
	return del(s.groups, id)
}

// sortedKeys is the renderer's iteration order.
func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// instanceOfVrf finds the routing instance of a VRF ("" the default);
// the second result is false when the UP holds no BGP process for it.
func (s *state) instanceOfVrf(vrfID string) (*upv1.RoutingInstance, bool) {
	for _, id := range sortedKeys(s.instances) {
		if s.instances[id].GetVrfId() == vrfID {
			return s.instances[id], true
		}
	}
	return nil, false
}

// placedPrefix is one group prefix as it lands in the configuration:
// the BGP process and family it is a network of, the policy name of
// the state in force (empty for a plain network) and whether the
// network line is present at all (a backup member without the flag
// keeps the blackhole static and advertises nothing).
type placedPrefix struct {
	group     string
	prefix    netip.Prefix
	vrfID     string
	asn       uint32
	family    upv1.AddressFamily
	policy    string
	advertise bool
	// advertiseOnly: no blackhole static for it; the route is the
	// instance's own (SrgPrefix.advertise_only, ADR 0062 point 13).
	advertiseOnly bool
}

// prefixError is one 6.9.22 condition for a prefix of a group. The
// code is TR-459's own value so the operator can look it up.
func prefixError(code int, prefix, what string) string {
	return fmt.Sprintf("prefix %s: %s (TR-459 6.9.22 0x%X)", prefix, what, code)
}

// placePrefixes decides for every group prefix what the configuration
// carries (TR-459 6.7.7, the paragraphs after Table 50: the state the
// CP assigned picks the active or the backup tag; 6.7.6 Route
// Advertisement State: a backup advertises only when the flag is set;
// RT-4, RT-5, RT-6) and which prefixes cannot be placed, with the
// 6.9.22 reason per group (RT-14): 0x9 no BGP process for the
// prefix's network instance on this UP, 0xA and 0xB a tag naming no
// RoutePolicy, 0x8 a prefix the stack cannot parse.
func (s *state) placePrefixes() (placed []placedPrefix, errs map[string]string) {
	errs = map[string]string{}
	for _, gid := range sortedKeys(s.groups) {
		g := s.groups[gid]
		var reasons []string
		for _, p := range g.prefixes {
			pfx, err := netip.ParsePrefix(p.GetPrefix())
			if err != nil {
				reasons = append(reasons, prefixError(0x8, p.GetPrefix(), "not a prefix"))
				continue
			}
			pfx = pfx.Masked()
			inst, ok := s.instanceOfVrf(p.GetVrfId())
			if !ok || inst.GetBgp().GetAsn() == 0 {
				reasons = append(reasons, prefixError(0x9, pfx.String(),
					fmt.Sprintf("no bgp process for network instance %q on this UP", p.GetVrfId())))
				continue
			}
			if p.GetActivePolicy() != "" {
				if _, ok := s.policies[p.GetActivePolicy()]; !ok {
					reasons = append(reasons, prefixError(0xA, pfx.String(),
						fmt.Sprintf("active tag %q names no route policy", p.GetActivePolicy())))
					continue
				}
			}
			if p.GetBackupPolicy() != "" {
				if _, ok := s.policies[p.GetBackupPolicy()]; !ok {
					reasons = append(reasons, prefixError(0xB, pfx.String(),
						fmt.Sprintf("backup tag %q names no route policy", p.GetBackupPolicy())))
					continue
				}
			}
			pp := placedPrefix{group: gid, prefix: pfx, vrfID: p.GetVrfId(), asn: inst.GetBgp().GetAsn(),
				family: upv1.AddressFamily_ADDRESS_FAMILY_IPV4_UNICAST, advertiseOnly: p.GetAdvertiseOnly()}
			if pfx.Addr().Is6() {
				pp.family = upv1.AddressFamily_ADDRESS_FAMILY_IPV6_UNICAST
			}
			switch {
			case !g.known:
			case g.active:
				pp.advertise, pp.policy = true, p.GetActivePolicy()
			case p.GetAdvertiseWhenBackup():
				pp.advertise, pp.policy = true, p.GetBackupPolicy()
			}
			placed = append(placed, pp)
		}
		if len(reasons) > 0 {
			errs[gid] = strings.Join(reasons, "; ")
		}
	}
	return placed, errs
}
