// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"net/netip"
	"slices"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0118 point 1: a session hands over its IPv4 address as a /32, its
// IPv6 address as a /128, its delegated and SLAAC prefixes and its
// framed routes with their tags, in its instance, the same for every
// access protocol; an entity that is no session hands over nothing.
func TestSubscriberRoutesOfASession(t *testing.T) {
	a := &upv1.SubscriberAddressing{
		VrfId: "cust", Ipv4Address: "198.51.100.7", Ipv6Address: "2001:db8:1::7",
		DelegatedPrefix: "2001:db8:200::/56", SlaacPrefix: "2001:db8:300:1::/64",
		FramedRoutes:    []string{"192.0.2.64/29", "2001:db8:9::/48"},
		FramedRouteTags: map[string]uint32{"192.0.2.64/29": 100},
	}
	want := []SubscriberRoute{
		{Instance: "cust", Prefix: netip.MustParsePrefix("198.51.100.7/32")},
		{Instance: "cust", Prefix: netip.MustParsePrefix("2001:db8:1::7/128")},
		{Instance: "cust", Prefix: netip.MustParsePrefix("2001:db8:200::/56")},
		{Instance: "cust", Prefix: netip.MustParsePrefix("2001:db8:300:1::/64")},
		{Instance: "cust", Prefix: netip.MustParsePrefix("192.0.2.64/29"), Tag: 100},
		{Instance: "cust", Prefix: netip.MustParsePrefix("2001:db8:9::/48")},
	}
	for _, e := range []*upv1.Entity{
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Addressing: a}}},
		{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Addressing: a}}},
		{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Addressing: a}}},
	} {
		if got := SubscriberRoutes(e); !slices.Equal(got, want) {
			t.Fatalf("%T: %v, want %v", e.GetKind(), got, want)
		}
	}
	if got := SubscriberRoutes(&upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1"}}}); got != nil {
		t.Fatalf("an srg handed over %v", got)
	}
	v4only := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.5"}}}}
	if got := SubscriberRoutes(v4only); !slices.Equal(got, []SubscriberRoute{{Prefix: netip.MustParsePrefix("10.1.1.5/32")}}) {
		t.Fatalf("an IPv4-only session in the default instance: %v", got)
	}
}
