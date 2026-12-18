// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// SubscriberRoute is a route of a session in a group whose subscriber
// routes go to FRR (ADR 0118): a blackhole in its instance's kernel
// table under SubscriberRouteProtocol, with the RADIUS tag as its
// realm, which osvbng's FRR (built with realms, ADR 0117) reads as the
// route tag. The blackhole is a carrier only: linux-cp skips the
// protocol, and VPP forwards the prefix through the session's own
// route.
type SubscriberRoute struct {
	Table  uint32
	Prefix netip.Prefix
	Tag    uint32
}

// SubscriberRoutes lists the subscriber routes of every table, what an
// earlier agent life or this one wrote.
func (k *Handle) SubscriberRoutes() ([]SubscriberRoute, error) {
	filter := &netlink.Route{Protocol: SubscriberRouteProtocol, Table: unix.RT_TABLE_UNSPEC}
	routes, err := dump(func() ([]netlink.Route, error) {
		return k.h.RouteListFiltered(netlink.FAMILY_ALL, filter, netlink.RT_FILTER_PROTOCOL|netlink.RT_FILTER_TABLE)
	})
	if err != nil {
		return nil, fmt.Errorf("subscriber routes: %w", err)
	}
	out := make([]SubscriberRoute, 0, len(routes))
	for _, r := range routes {
		if r.Dst == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(r.Dst.IP)
		if !ok {
			continue
		}
		bits, _ := r.Dst.Mask.Size()
		out = append(out, SubscriberRoute{
			Table: uint32(r.Table), Prefix: netip.PrefixFrom(addr.Unmap(), bits), Tag: uint32(r.Realm),
		})
	}
	return out, nil
}

func (r SubscriberRoute) netlink() *netlink.Route {
	return &netlink.Route{
		Dst:      &net.IPNet{IP: r.Prefix.Addr().AsSlice(), Mask: net.CIDRMask(r.Prefix.Bits(), r.Prefix.Addr().BitLen())},
		Type:     unix.RTN_BLACKHOLE,
		Protocol: SubscriberRouteProtocol,
		Table:    int(r.Table),
		Realm:    int(r.Tag),
	}
}

// SetSubscriberRoute writes the route, or rewrites it in place when its
// prefix is held with another tag: a replace, never a delete and an
// add, so FRR never sees the route leave (rule 12).
func (k *Handle) SetSubscriberRoute(r SubscriberRoute) error {
	if err := k.h.RouteReplace(r.netlink()); err != nil {
		return fmt.Errorf("subscriber route %s table %d: %w", r.Prefix, r.Table, err)
	}
	return nil
}

// DeleteSubscriberRoute removes the route; an absent one is removed
// already.
func (k *Handle) DeleteSubscriberRoute(r SubscriberRoute) error {
	err := k.h.RouteDel(r.netlink())
	if err == nil || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return fmt.Errorf("subscriber route %s table %d: %w", r.Prefix, r.Table, err)
}
