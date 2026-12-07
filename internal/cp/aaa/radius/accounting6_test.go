// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"net"
	"testing"

	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
	"layeh.com/radius/rfc6911"
)

// RAD-73, RAD-74 (rfc6911 3.1, rfc3162 2.3, rfc4818 3): an accounting
// request for a session with IPv6 addressing carries the IA_NA address
// as Framed-IPv6-Address and as a /128 Framed-IPv6-Prefix and the
// delegated prefix as Delegated-IPv6-Prefix; a session without them
// carries none.
func TestAccountingCarriesTheIPv6Addresses(t *testing.T) {
	pr, _ := reader()
	sc := acctContext()
	sc.Ipv6Address = "2001:db8:1::10"
	sc.DelegatedPrefix = "2001:db8:100::/56"
	p := encodeWithView(t, pr, sc, rfc2866.AcctStatusType_Value_Stop, nil, sc.GetTerminatedAt().AsTime(), 0)
	if ip := rfc6911.FramedIPv6Address_Get(p); !ip.Equal(net.ParseIP("2001:db8:1::10")) {
		t.Fatalf("Framed-IPv6-Address %v", ip)
	}
	if pfx := rfc3162.FramedIPv6Prefix_Get(p); pfx == nil || pfx.String() != "2001:db8:1::10/128" {
		t.Fatalf("Framed-IPv6-Prefix %v", pfx)
	}
	if pfx := rfc4818.DelegatedIPv6Prefix_Get(p); pfx == nil || pfx.String() != "2001:db8:100::/56" {
		t.Fatalf("Delegated-IPv6-Prefix %v", pfx)
	}
	v4 := encodeWithView(t, pr, acctContext(), rfc2866.AcctStatusType_Value_Start, nil, sc.GetEstablishedAt().AsTime(), 0)
	if c := counts(v4); c[rfc6911.FramedIPv6Address_Type] != 0 || c[rfc3162.FramedIPv6Prefix_Type] != 0 || c[rfc4818.DelegatedIPv6Prefix_Type] != 0 {
		t.Fatalf("an IPv4 session carried IPv6 attributes: %v", v4.Attributes)
	}
	// A PPP link's SLAAC /64 is the Framed-IPv6-Prefix of its records
	// (rfc6911 2.1, PP-108), beside the delegated prefix and with no
	// IA_NA address.
	ppp := acctContext()
	ppp.SlaacPrefix = "2001:db8:3:1::/64"
	ppp.DelegatedPrefix = "2001:db8:300:100::/56"
	p = encodeWithView(t, pr, ppp, rfc2866.AcctStatusType_Value_Start, nil, ppp.GetEstablishedAt().AsTime(), 0)
	if pfx := rfc3162.FramedIPv6Prefix_Get(p); pfx == nil || pfx.String() != "2001:db8:3:1::/64" {
		t.Fatalf("Framed-IPv6-Prefix of a PPP link %v", pfx)
	}
	if c := counts(p); c[rfc6911.FramedIPv6Address_Type] != 0 || c[rfc3162.FramedIPv6Prefix_Type] != 1 || c[rfc4818.DelegatedIPv6Prefix_Type] != 1 {
		t.Fatalf("a PPP link's records: %v", p.Attributes)
	}
}
