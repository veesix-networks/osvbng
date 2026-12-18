// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"net/netip"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// SubscriberRoute is one route a session hands the UP's routing stack
// in a group with subscriber routes (ADR 0118): the prefix in the
// session's network instance ("" the default), with the route tag
// RADIUS gave it, 0 for none.
type SubscriberRoute struct {
	Instance string
	Prefix   netip.Prefix
	Tag      uint32
}

// SubscriberRoutes is every route of a session entity's addressing, the
// same for every access protocol that carries one (rule 9): the IPv4
// address as a /32, the IPv6 address as a /128, the delegated prefix,
// the SLAAC prefix and the framed routes with their tags. Nil for an
// entity that is no session. A field the CP filled with something that
// does not parse is left out: the dataplane refuses such an entity by
// name, and the routing stack has nothing to advertise for it.
func SubscriberRoutes(e *upv1.Entity) []SubscriberRoute {
	a := sessionAddressing(e)
	if a == nil {
		return nil
	}
	var out []SubscriberRoute
	host := func(s string) {
		if addr, err := netip.ParseAddr(s); err == nil {
			out = append(out, SubscriberRoute{Instance: a.GetVrfId(), Prefix: netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen())})
		}
	}
	prefix := func(s string, tag uint32) {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, SubscriberRoute{Instance: a.GetVrfId(), Prefix: p.Masked(), Tag: tag})
		}
	}
	host(a.GetIpv4Address())
	host(a.GetIpv6Address())
	prefix(a.GetDelegatedPrefix(), 0)
	prefix(a.GetSlaacPrefix(), 0)
	for _, r := range a.GetFramedRoutes() {
		prefix(r, a.GetFramedRouteTags()[r])
	}
	return out
}
