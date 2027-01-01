// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"fmt"
	"net/netip"
	"strings"
)

// The framed routes of an Accept (RADIUS Framed-Route and
// Framed-IPv6-Route, rfc2865 5.22, rfc3162 2.5; research/
// framed-route.md) are installed by every member of the session's
// group next hop the session, and reach the core only under a prefix
// the group advertises: an SrgPrefix is a pool bound to the group, in
// the pool's instance (access.groupPrefixes; ADR 0038 point 4). A
// route no such prefix covers in the session's own instance would be
// forwarded by the UP and attract nothing from the core, the silent
// half-service rule 8a forbids, so the admission is refused by name
// here at stage 3, where an Accept naming an unknown pool is refused
// too (FR-8). A route a live session holds already is refused as well
// (FR-12): one FIB source per entry on the UP means the second
// session's add would move the block and the first's ending would take
// it. Decided with Brandon (2026-11-11): the CP at Admit, the whole
// admission, the pool as the aggregate.

// advertisedPrefix is one SrgPrefix of a group as the CP projects it:
// the pool's prefix in the pool's instance ("" for the default, the
// entity's vrf_id convention).
type advertisedPrefix struct {
	prefix   netip.Prefix
	instance string
}

// profilePools is the pool each family of a subscriber profile draws
// from when the Accept names none (RAD-62: Framed-Pool ahead of the
// profile's).
//
// Each kind is a list since ADR 0065 point 5: a pool is bound to one
// group (ADR 0038 point 4), so a profile whose circuits' sessions are
// spread over several groups names one pool per group per kind, and a
// one-entry list is the profile of before.
type profilePools struct {
	ipv4, ipv6, pd, slaac []string
}

// PickPool is the pool of a profile's list a session of a group
// allocates from (ADR 0065 point 5): the one bound to the session's
// group, else the one bound to no group, which serves any session as
// a pool did before a profile could name several. "" when the list
// holds neither; the ipam verifier refuses a profile that would leave
// a candidate group of one of its circuits there. groupOf is the
// pool's resilience-group, "" for none. Shared by the core's gates and
// the Address stage provider so both resolve one pool.
func PickPool(names []string, group string, groupOf func(name string) string) string {
	unbound := ""
	for _, name := range names {
		switch g := groupOf(name); {
		case g == group && g != "":
			return name
		case g == "" && unbound == "":
			unbound = name
		}
	}
	return unbound
}

// profilePool is the profile's pool of a kind for a session's group.
func (v *profilesView) profilePool(kind string, names []string, group string) string {
	return PickPool(names, group, func(name string) string { return v.poolGroup[poolKey(kind, name)] })
}

// sessionInstance is the instance the session's addresses will be
// routed in, resolved as the Address stage resolves it: the pool the
// Accept named for the family, else the profile's for the session's
// group (the pool-instances verifier keeps a profile's pools in one
// instance); with no pool at all, the instance the provider named.
func (v *profilesView) sessionInstance(profile, group string, res *AuthResult, v6 bool) string {
	pools := v.profilePools[profile]
	var names []string
	if v6 {
		names = []string{res.IPv6Pool, res.PDPool, res.SLAACPool, v.profilePool("ipv6-pool", pools.ipv6, group), v.profilePool("pd-pool", pools.pd, group)}
	} else {
		names = []string{res.IPv4Pool, v.profilePool("ipv4-pool", pools.ipv4, group)}
	}
	for _, name := range names {
		if name != "" {
			return v.poolInstance[name]
		}
	}
	// No pool: the instance the provider named, which a static address
	// is routed in (ADR 0151), and the default one when it named none.
	return v.instances[res.NetworkInstance]
}

// refusePools holds an Accept's or a local user's pools to the
// session's group (ADR 0065 point 5; rfc2869 5.18 Framed-Pool, RAD-62,
// and its IPv6 siblings of rfc6911): a pool bound to another group
// would put the subscriber behind a prefix another group's active
// member advertises, so it is refused by name, as an unknown pool is.
// A pool bound to no group serves any session.
func (v *profilesView) refusePools(group string, res *AuthResult) error {
	for _, named := range []struct{ kind, attr, name string }{
		{"ipv4-pool", "ipv4 pool", res.IPv4Pool},
		{"ipv6-pool", "ipv6 pool", res.IPv6Pool},
		{"pd-pool", "pd pool", res.PDPool},
		{"pd-pool", "slaac pool", res.SLAACPool},
	} {
		if named.name == "" {
			continue
		}
		if g := v.poolGroup[poolKey(named.kind, named.name)]; g != "" && g != group {
			return fmt.Errorf("%s %s is bound to resilience-group %s and the session is placed in %s", named.attr, named.name, g, group)
		}
	}
	return nil
}

// refuseInstance holds the provider's network instance to the pools
// the session draws from (ADR 0124 point 2; rule 8a): a session's
// instance is its address's, and a subscriber profile's pools share
// one instance (the pool-instances verifier), so the instance named
// is a check, never a selection. It must be configured, and every
// family that has a pool, the Accept's or the profile's for the
// session's group, must draw from one in it. A session with no pool
// at all is routed in the instance named when its address is a static
// one with its mask, and is refused otherwise.
func (v *profilesView) refuseInstance(subscriberProfile, group string, res *AuthResult) error {
	if res.NetworkInstance == "" {
		return nil
	}
	want, ok := v.instances[res.NetworkInstance]
	if !ok {
		return fmt.Errorf("network instance %s names no configured network instance", res.NetworkInstance)
	}
	profile := v.profilePools[subscriberProfile]
	any := false
	for _, fam := range []struct {
		family string
		names  []string
	}{
		{"ipv4", []string{res.IPv4Pool, v.profilePool("ipv4-pool", profile.ipv4, group)}},
		{"ipv6", []string{res.IPv6Pool, res.PDPool, res.SLAACPool, v.profilePool("ipv6-pool", profile.ipv6, group), v.profilePool("pd-pool", profile.pd, group)}},
	} {
		for _, name := range fam.names {
			if name == "" {
				continue
			}
			any = true
			if got := v.poolInstance[name]; got != want {
				return fmt.Errorf("network instance %s: the session's %s pool %s is in %s", res.NetworkInstance, fam.family, name, instanceName(got))
			}
			break
		}
	}
	// No pool to hold to the name: a static IPv4 address with its own
	// mask is routed in the instance the provider named (ADR 0124 point
	// 2 as amended by ADR 0151, osvbng #1076). The check exists so a
	// pool is never chosen by instance, and here there is none to
	// choose; refusing it made an operator whose addresses live in
	// RADIUS keep an unused pool a VRF. A session with neither a pool
	// nor such an address has nothing to route there.
	if !any && (res.IPv4Address == nil || res.IPv4Netmask == nil) {
		return fmt.Errorf("network instance %s: the session draws from no pool and has no static ipv4 address with its netmask, so it has no address in that instance", res.NetworkInstance)
	}
	return nil
}

// instanceName renders the vrf_id convention for a message.
func instanceName(vrf string) string {
	if vrf == "" {
		return "the default instance"
	}
	return "network instance " + vrf
}

// coverFramedRoutes is the cover rule (FR-8): every framed route of the
// Accept lies inside an advertised prefix of the session's group in the
// session's instance for its family. The error names the route, the
// group and the instance, for the log line and the frontend's refusal.
func (v *profilesView) coverFramedRoutes(pl placement, profile string, res *AuthResult) error {
	// The placement always names a group: a circuit outside one does
	// not commit (ADR 0149).
	if v.subscriberRoutes[pl.group] {
		// The group hands its sessions' routes to the members' routing
		// stacks, which advertise each route by the operator's policy
		// (FR-13, ADR 0118): an uncovered route attracts its traffic.
		return nil
	}
	for _, r := range res.FramedRoutes {
		pfx, err := netip.ParsePrefix(r)
		if err != nil {
			return fmt.Errorf("framed route %q: %w", r, err)
		}
		instance := v.sessionInstance(profile, pl.group, res, pfx.Addr().Is6())
		covered := false
		for _, a := range v.advertised[pl.group] {
			if a.instance == instance && a.prefix.Bits() <= pfx.Bits() && a.prefix.Contains(pfx.Addr()) {
				covered = true
				break
			}
		}
		if !covered {
			name := instance
			if name == "" {
				name = "the default instance"
			}
			return fmt.Errorf("framed route %s is covered by no advertised prefix of group %s in %s (ADR 0038 point 4)", r, pl.group, name)
		}
	}
	return nil
}

// framedRouteHeld is the one-owner rule (FR-12): a framed route a live
// session of another subscriber holds refuses this one. The same key
// re-admitted (a re-authentication) keeps its own routes.
func (p *Pipeline) framedRouteHeld(key string, routes []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if s.key == key {
			continue
		}
		for _, held := range s.sc.GetFramedRoutes() {
			for _, want := range routes {
				if held == want {
					return fmt.Errorf("framed route %s is held by session %s", want, SessionID(s.key))
				}
			}
		}
	}
	return nil
}

// refuseFramedRoutes applies both rules to an Accept at Admit, counting
// and logging a refusal by name; an Accept without framed routes costs
// nothing here.
func (p *Pipeline) refuseFramedRoutes(key, acID string, pl placement, profile string, res *AuthResult) error {
	if len(res.FramedRoutes) == 0 {
		return nil
	}
	err := p.view().coverFramedRoutes(pl, profile, res)
	if err == nil {
		err = p.framedRouteHeld(key, res.FramedRoutes)
	}
	if err != nil {
		p.count("framed-routes-refused")
		p.sample.Warn("framed route refused", "key", key, "ac", acID, "err", err)
	}
	return err
}

// poolEntry is a pool of any kind as the view reads it: the prefix a
// group bound to it advertises, in the pool's instance.
type poolEntry struct {
	Config struct {
		Name            string `json:"name"`
		Prefix          string `json:"prefix"`
		NetworkInstance string `json:"network-instance"`
		ResilienceGroup string `json:"resilience-group"`
	} `json:"config"`
}

// isDefaultInstance reports whether a network instance's type lexical
// names the DEFAULT_INSTANCE identity, prefixed by its module or not.
func isDefaultInstance(typ string) bool {
	return strings.HasSuffix(typ, "DEFAULT_INSTANCE")
}
