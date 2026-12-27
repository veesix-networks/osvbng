// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"encoding/binary"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"testing"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
	"layeh.com/radius/rfc6911"
	"layeh.com/radius/vendors/microsoft"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

func reader() (*Provider, names) {
	return &Provider{log: slog.Default(), sample: logging.NewSampler(slog.Default()), counts: map[string]uint64{}, drops: map[string]uint64{}}, names{pools: map[string]bool{"homes": true}, pools6: map[string]bool{"homes6": true}, pdPools: map[string]bool{"pd": true, "slaac": true}, profiles: map[string]bool{"gold": true, "silver": true}, natPools: map[string]bool{"cgn-1": true},
		instances: map[string]bool{"default": true, "biz": true}, policers: map[string]bool{"pol-up": true, "pol-down": true}, schedulers: map[string]bool{"shaper": true}}
}

// ADR 0062 point 10: Veesix-Nat-Pool names a configured CGNAT pool for
// the session over the profile's; one the configuration lacks is an
// Accept treated as a reject by name, as an unknown profile is.
func TestReadAcceptNatPool(t *testing.T) {
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixNatPool, "cgn-1"))
	}), nil, n, nil, 0)
	if err != nil || res.NatPool != "cgn-1" {
		t.Fatalf("pool %q err %v", res.NatPool, err)
	}
	if res, err := pr.readAccept(acceptPacket(), nil, n, nil, 0); err != nil || res.NatPool != "" {
		t.Fatalf("no attribute: %q %v", res.NatPool, err)
	}
	if _, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixNatPool, "cgn-9"))
	}), nil, n, nil, 0); err == nil || !strings.Contains(err.Error(), `Veesix-Nat-Pool "cgn-9"`) {
		t.Fatalf("an unknown pool: %v", err)
	}
}

// RAD-72 to RAD-74 (rfc3162 2.3, 2.6; rfc4818 3; rfc6911 3.1 to 3.6;
// ADR 0040 point 7): the IPv6 attributes land on the AuthResult by
// type: Framed-IPv6-Address and a /128 Framed-IPv6-Prefix as the IA_NA
// address, a shorter Framed-IPv6-Prefix as a framed route,
// Delegated-IPv6-Prefix masked to its length, Stateful-IPv6-Address-Pool
// ahead of Framed-IPv6-Pool for the IPv6 pool, Delegated-IPv6-Prefix-
// Pool for the PD pool, DNS-Server-IPv6-Address in order; a pool the
// configuration lacks is a reject by name.
func TestAcceptReadsTheIPv6Attributes(t *testing.T) {
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:1::50"), Mask: net.CIDRMask(128, 128)})
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:9::"), Mask: net.CIDRMask(64, 128)})
		rfc4818.DelegatedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:200::1"), Mask: net.CIDRMask(48, 128)})
		rfc6911.StatefulIPv6AddressPool_AddString(p, "homes6")
		rfc3162.FramedIPv6Pool_AddString(p, "slaac")
		rfc6911.DelegatedIPv6PrefixPool_AddString(p, "pd")
		rfc3162.FramedInterfaceID_Add(p, net.HardwareAddr{0, 0x11, 0x22, 0xff, 0xfe, 0x33, 0x44, 0x55})
		rfc6911.DNSServerIPv6Address_Add(p, net.ParseIP("2001:db8::53"))
		rfc6911.DNSServerIPv6Address_Add(p, net.ParseIP("2001:db8::54"))
	}), nil, n, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IPv6Address.Equal(net.ParseIP("2001:db8:1::50")) || res.IPv6Pool != "homes6" || res.PDPool != "pd" || res.DelegatedPrefix.String() != "2001:db8:200::/48" {
		t.Fatalf("ipv6 arm %+v", res)
	}
	// rfc6911 2.1 and 2.4 (PP-108, PP-109): a Framed-IPv6-Prefix below
	// /128 is the SLAAC prefix, never a framed route; Framed-IPv6-Pool
	// names the SLAAC pool (a pd-pool); Framed-Interface-Id is the
	// IPv6CP suggestion (PP-107).
	if res.SLAACPrefix == nil || res.SLAACPrefix.String() != "2001:db8:9::/64" || res.SLAACPool != "slaac" || len(res.FramedRoutes) != 0 {
		t.Fatalf("slaac arm %v %q routes %v", res.SLAACPrefix, res.SLAACPool, res.FramedRoutes)
	}
	if string(res.InterfaceID) != string([]byte{0, 0x11, 0x22, 0xff, 0xfe, 0x33, 0x44, 0x55}) {
		t.Fatalf("interface id %x", res.InterfaceID)
	}
	if len(res.DNS6) != 2 || !res.DNS6[0].Equal(net.ParseIP("2001:db8::53")) || !res.DNS6[1].Equal(net.ParseIP("2001:db8::54")) {
		t.Fatalf("dns6 %v", res.DNS6)
	}
	// Framed-IPv6-Address wins over a /128 prefix that differs, counted;
	// Framed-IPv6-Pool never stands in for the IA_NA pool (rfc6911 2.5:
	// that is Stateful-IPv6-Address-Pool's alone); a second SLAAC prefix
	// is counted and ignored.
	res, err = pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc6911.FramedIPv6Address_Add(p, net.ParseIP("2001:db8:1::60"))
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:1::50"), Mask: net.CIDRMask(128, 128)})
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:9::"), Mask: net.CIDRMask(64, 128)})
		rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:a::"), Mask: net.CIDRMask(64, 128)})
		rfc3162.FramedIPv6Pool_AddString(p, "slaac")
	}), nil, n, nil, 0)
	if err != nil || !res.IPv6Address.Equal(net.ParseIP("2001:db8:1::60")) || res.IPv6Pool != "" || res.SLAACPrefix.String() != "2001:db8:9::/64" ||
		pr.drops["framed-ipv6-prefix /128 shadowed by framed-ipv6-address"] != 1 || pr.drops["framed-ipv6-prefix beyond the first ignored"] != 1 {
		t.Fatalf("precedence %+v %v %v", res, err, pr.drops)
	}
	for _, c := range []struct {
		name string
		fill func(*radius.Packet)
	}{
		{"Stateful-IPv6-Address-Pool", func(p *radius.Packet) { rfc6911.StatefulIPv6AddressPool_AddString(p, "nope") }},
		{"Framed-IPv6-Pool", func(p *radius.Packet) { rfc3162.FramedIPv6Pool_AddString(p, "nope") }},
		{"Delegated-IPv6-Prefix-Pool", func(p *radius.Packet) { rfc6911.DelegatedIPv6PrefixPool_AddString(p, "nope") }},
	} {
		if _, err := pr.readAccept(acceptPacket(c.fill), nil, n, nil, 0); err == nil || !strings.Contains(err.Error(), c.name) {
			t.Errorf("%s naming no pool: %v", c.name, err)
		}
	}
	for _, typ := range []radius.Type{rfc3162.FramedIPv6Prefix_Type, rfc3162.FramedIPv6Pool_Type, rfc3162.FramedInterfaceID_Type, rfc4818.DelegatedIPv6Prefix_Type, rfc6911.FramedIPv6Address_Type, rfc6911.DNSServerIPv6Address_Type, rfc6911.DelegatedIPv6PrefixPool_Type, rfc6911.StatefulIPv6AddressPool_Type} {
		if !acceptKnown[typ] {
			t.Errorf("attribute %d is counted unknown", typ)
		}
	}
}

func acceptPacket(fill ...func(*radius.Packet)) *radius.Packet {
	p := radius.New(radius.CodeAccessAccept, []byte("s"))
	for _, f := range fill {
		f(p)
	}
	return p
}

func veesixVSA(typ byte, value string) radius.Attribute {
	vendor := append([]byte{typ, byte(2 + len(value))}, value...)
	vsa, _ := radius.NewVendorSpecific(veesixVendorID, vendor)
	return vsa
}

// The reader table (research/radius.md): every row lands on its
// AuthResult field by type, order-free (rfc2865 sec 5), the Veesix VSA
// ahead of Filter-Id, the MS DNS pair primary first, Class every
// instance, the Accept's User-Name for accounting, and an Accept with
// no attributes is a plain accept.
func TestAcceptReaderTable(t *testing.T) {
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc2865.Class_Add(p, []byte("c1"))
		rfc2865.SessionTimeout_Add(p, 3600)
		rfc2865.FramedIPNetmask_Add(p, net.IPv4(255, 255, 255, 0))
		rfc2865.FramedIPAddress_Add(p, net.IPv4(10, 1, 1, 5))
		rfc2869.FramedPool_AddString(p, "homes")
		rfc2865.FilterID_AddString(p, "silver")
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixServiceProfile, "gold"))
		rfc2865.IdleTimeout_Add(p, 600)
		rfc2869.AcctInterimInterval_Add(p, 300)
		microsoft.MSSecondaryDNSServer_Add(p, net.IPv4(9, 9, 9, 10))
		microsoft.MSPrimaryDNSServer_Add(p, net.IPv4(9, 9, 9, 9))
		rfc2865.Class_Add(p, []byte("c2"))
		rfc2865.UserName_AddString(p, "nemo@isp")
		rfc2865.FramedRoute_AddString(p, "192.168.7.0/24 0.0.0.0 1")
		rfc2865.ServiceType_Add(p, rfc2865.ServiceType_Value_FramedUser)
		rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_PPP)
	}), nil, n, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := pipeline.AuthResult{ServiceProfile: "gold", IPv4Address: net.IPv4(10, 1, 1, 5).To4(), IPv4Pool: "homes",
		IPv4Netmask: net.IPMask(net.IPv4(255, 255, 255, 0).To4()), DNS: []net.IP{net.IPv4(9, 9, 9, 9).To4(), net.IPv4(9, 9, 9, 10).To4()},
		SessionTimeout: 3600, IdleTimeout: 600, AcctInterimInterval: 300, Class: [][]byte{[]byte("c1"), []byte("c2")},
		AccountingUsername: "nemo@isp", FramedRoutes: []string{"192.168.7.0/24"}}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("result\n got %+v\nwant %+v", res, want)
	}
	if pr.drops["filter-id shadowed by veesix-service-profile"] != 1 {
		t.Fatalf("counts %v", pr.counts)
	}
	// No Veesix VSA: Filter-Id names the profile; another vendor's VSA
	// and an unknown type are counted and skipped.
	other, _ := radius.NewVendorSpecific(9, []byte{1, 3, 'x'})
	broken, _ := radius.NewVendorSpecific(veesixVendorID, []byte{1, 9, 'x'})
	// The unknown type is the server's unknown-attributes leaf (rfc2865
	// sec 5), counted on the server that sent the Accept.
	from := &server{counters: map[string]uint64{}}
	res, err = pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc2865.FilterID_AddString(p, "silver")
		p.Add(rfc2865.VendorSpecific_Type, other)
		p.Add(rfc2865.VendorSpecific_Type, broken)
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(99, "not-a-profile"))
		p.Add(radius.Type(200), radius.Attribute("?"))
		rfc2865.ProxyState_Add(p, []byte("px"))
	}), from, n, nil, 0)
	if err != nil || res.ServiceProfile != "silver" || from.counters["unknown-attributes"] != 1 {
		t.Fatalf("filter-id: %+v %v %v", res, err, from.counters)
	}
	if res, err := pr.readAccept(acceptPacket(), nil, n, nil, 0); err != nil || !reflect.DeepEqual(res, pipeline.AuthResult{}) {
		t.Fatalf("empty accept: %+v %v", res, err)
	}
}

// rfc2865 1.1, 5.6, 5.7: a Service-Type other than Framed or a
// Framed-Protocol other than PPP is a service this NAS does not
// implement; the Accept is treated as a reject with the policy's
// counter.
func TestUnsupportedServiceIsARejectWithACounter(t *testing.T) {
	pr, n := reader()
	if _, err := pr.readAccept(acceptPacket(func(p *radius.Packet) { rfc2865.ServiceType_Add(p, rfc2865.ServiceType_Value_LoginUser) }), nil, n, nil, 0); err == nil || !strings.Contains(err.Error(), "Service-Type 1") {
		t.Fatalf("login user: %v", err)
	}
	if _, err := pr.readAccept(acceptPacket(func(p *radius.Packet) { rfc2865.FramedProtocol_Add(p, rfc2865.FramedProtocol_Value_SLIP) }), nil, n, nil, 0); err == nil || !strings.Contains(err.Error(), "Framed-Protocol 2") {
		t.Fatalf("slip: %v", err)
	}
}

// rfc2865 5.8: 0xFFFFFFFE (the NAS selects) and 0xFFFFFFFF (the user
// selects) both leave the allocator to decide from the pool; a mask
// without an address is ignored with a counter (5.9).
func TestSpecialFramedIpAddressValues(t *testing.T) {
	pr, n := reader()
	for _, special := range []net.IP{net.IPv4(255, 255, 255, 254), net.IPv4(255, 255, 255, 255)} {
		res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
			rfc2865.FramedIPAddress_Add(p, special)
			rfc2865.FramedIPNetmask_Add(p, net.IPv4(255, 255, 255, 0))
		}), nil, n, nil, 0)
		if err != nil || res.IPv4Address != nil || res.IPv4Netmask != nil {
			t.Fatalf("%v: %+v %v", special, res, err)
		}
	}
	if pr.drops["framed-ip-netmask without an address ignored"] != 2 {
		t.Fatalf("counts %v", pr.counts)
	}
}

// rfc2865 5.22: "prefix[/len] gateway metrics", the classful default
// length, a 0.0.0.0 gateway or the user's address both meaning the
// session; an unparsable text is counted and skipped and the session
// still comes up.
func TestFramedRouteParsing(t *testing.T) {
	cases := map[string]string{
		"192.168.1.0/24 192.168.1.1 1 2 -1 3 400": "192.168.1.0/24",
		"192.168.1.0 192.168.1.1 1":               "192.168.1.0/24",
		"10.0.0.0 0.0.0.0":                        "10.0.0.0/8",
		"172.16.0.0 0.0.0.0":                      "172.16.0.0/16",
		"10.9.8.7/32 10.1.1.5":                    "10.9.8.7/32",
		"10.9.8.7/30 10.1.1.5":                    "10.9.8.4/30",
	}
	for text, want := range cases {
		if got, _, err := framedRoute(text); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", text, got, err, want)
		}
	}
	for _, bad := range []string{"", "10.0.0.0", "nope 0.0.0.0", "10.0.0.0 gw", "10.0.0.0/33 0.0.0.0", "10.0.0.0/x 0.0.0.0", "2001:db8::/32 0.0.0.0"} {
		if _, _, err := framedRoute(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc2865.FramedRoute_AddString(p, "bad")
		rfc2865.FramedRoute_AddString(p, "10.0.0.0/8 0.0.0.0")
	}), nil, n, nil, 0)
	if err != nil || !reflect.DeepEqual(res.FramedRoutes, []string{"10.0.0.0/8"}) || pr.drops["framed-route not parseable"] != 1 {
		t.Fatalf("%+v %v %v", res, err, pr.counts)
	}
}

// FR-5 (rfc3162 2.5): Framed-IPv6-Route's text parses like
// Framed-Route's, the unspecified gateway in any form and the user's
// own address both making the session the next hop; a prefix with no
// length is unparsable (the section names no default), as is an IPv4
// text in the IPv6 attribute; the routes join the IPv4 ones on the one
// list, in the order received.
func TestFramedIPv6RouteParsing(t *testing.T) {
	cases := map[string]string{
		"2001:db8:3::/48 :: 1":                      "2001:db8:3::/48",
		"2001:db8:3::/48 0:0:0:0:0:0:0:0":           "2001:db8:3::/48",
		"2001:db8:3:1::/64 2001:db8:1::50 1 2 -1 3": "2001:db8:3:1::/64",
		"2001:db8:3::7/48 ::":                       "2001:db8:3::/48",
		"2001:DB8:3::/48 ::":                        "2001:db8:3::/48",
	}
	for text, want := range cases {
		if got, _, err := framedRoute6(text); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", text, got, err, want)
		}
	}
	for _, bad := range []string{"", "2001:db8:3::/48", "2001:db8:3:: ::", "nope ::", "2001:db8:3::/129 ::", "2001:db8:3::/48 gw", "2001:db8:3::/48 10.0.0.1", "10.0.0.0/8 ::", "::ffff:10.0.0.0/104 ::", "2001:db8:3::/48 :: metric"} {
		if _, _, err := framedRoute6(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc2865.FramedRoute_AddString(p, "10.0.0.0/8 0.0.0.0")
		rfc3162.FramedIPv6Route_AddString(p, "bad")
		rfc3162.FramedIPv6Route_AddString(p, "2001:db8:3::/48 :: 1")
	}), nil, n, nil, 0)
	if err != nil || !reflect.DeepEqual(res.FramedRoutes, []string{"10.0.0.0/8", "2001:db8:3::/48"}) || pr.drops["framed-ipv6-route not parseable"] != 1 {
		t.Fatalf("%+v %v %v", res, err, pr.drops)
	}
}

// FR-14: the metrics are numbers, read as metrics and used for nothing
// (FR-15), and "tag N" in the Cisco convention is the route tag, once;
// a token that is neither refuses the route, which the Accept skips
// and counts (FR-3). The tag rides the result keyed by the route as
// FramedRoutes holds it; a route without one has no entry.
func TestFramedRouteMetrics(t *testing.T) {
	cases := []struct {
		text, prefix string
		tag          uint32
	}{
		{"192.0.2.64/29 0.0.0.0 200 tag 100", "192.0.2.64/29", 100},
		{"192.0.2.64/29 0.0.0.0 tag 200", "192.0.2.64/29", 200},
		{"192.0.2.64/29 0.0.0.0 tag 7 200", "192.0.2.64/29", 7},
		{"192.168.1.0/24 192.168.1.1 1 2 -1 3 400", "192.168.1.0/24", 0},
		{"10.0.0.0 0.0.0.0", "10.0.0.0/8", 0},
	}
	for _, c := range cases {
		if got, tag, err := framedRoute(c.text); err != nil || got != c.prefix || tag != c.tag {
			t.Errorf("%q: %q %d %v, want %q %d", c.text, got, tag, err, c.prefix, c.tag)
		}
	}
	if got, tag, err := framedRoute6("2001:db8:3::/48 :: 200 tag 100"); err != nil || got != "2001:db8:3::/48" || tag != 100 {
		t.Errorf("ipv6: %q %d %v", got, tag, err)
	}
	for _, bad := range []string{
		"192.0.2.64/29 0.0.0.0 200 tag",
		"192.0.2.64/29 0.0.0.0 tag x",
		"192.0.2.64/29 0.0.0.0 tag 1 tag 2",
		"192.0.2.64/29 0.0.0.0 200 preference 5",
		"192.0.2.64/29 0.0.0.0 tag -1",
	} {
		if _, _, err := framedRoute(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		rfc2865.FramedRoute_AddString(p, "192.0.2.64/29 0.0.0.0 200 tag 100")
		rfc2865.FramedRoute_AddString(p, "198.51.100.0/24 0.0.0.0")
		rfc2865.FramedRoute_AddString(p, "203.0.113.0/24 0.0.0.0 200 color 5")
	}), nil, n, nil, 0)
	if err != nil || !reflect.DeepEqual(res.FramedRoutes, []string{"192.0.2.64/29", "198.51.100.0/24"}) ||
		!reflect.DeepEqual(res.FramedRouteTags, map[string]uint32{"192.0.2.64/29": 100}) || pr.drops["framed-route not parseable"] != 1 {
		t.Fatalf("%+v %v %v", res, err, pr.drops)
	}
}

// rfc2869 5.18 and rfc2865 5.11 under rule 8a: a pool or a service
// profile the configuration lacks refuses the admission by name,
// whether the profile came as the Veesix VSA or Filter-Id.
func TestUnknownPoolOrServiceProfileRefuses(t *testing.T) {
	pr, n := reader()
	cases := []struct {
		fill func(*radius.Packet)
		want string
	}{
		{func(p *radius.Packet) { rfc2869.FramedPool_AddString(p, "vip") }, `Framed-Pool "vip"`},
		{func(p *radius.Packet) { rfc2865.FilterID_AddString(p, "bronze") }, `Filter-Id "bronze"`},
		{func(p *radius.Packet) { p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixServiceProfile, "bronze")) }, `Veesix-Service-Profile "bronze"`},
	}
	for _, c := range cases {
		if _, err := pr.readAccept(acceptPacket(c.fill), nil, n, nil, 0); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want %s, got %v", c.want, err)
		}
	}
}

// rfc2869 5.16: the Accept's Acct-Interim-Interval below 60 is floored
// with a counter; the precedence over the profile's leaf is Plan's
// (TestPlanDecidesAccountingPerPolicy).
func TestInterimIntervalPrecedenceAndFloor(t *testing.T) {
	pr, n := reader()
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) { rfc2869.AcctInterimInterval_Add(p, 30) }), nil, n, nil, 0)
	if err != nil || res.AcctInterimInterval != 60 || pr.drops["acct-interim-interval floored at 60"] != 1 {
		t.Fatalf("%+v %v %v", res, err, pr.counts)
	}
}

// rfc2865 5.18, 5.33: Reply-Message is rendered for the log in packet
// order and Proxy-State is never read; neither changes the outcome.
func TestReplyMessageAndProxyStateDoNotAffectOperation(t *testing.T) {
	p := acceptPacket(func(p *radius.Packet) {
		rfc2865.ReplyMessage_AddString(p, "welcome")
		rfc2865.ProxyState_Add(p, []byte("px"))
		rfc2865.ReplyMessage_AddString(p, "back")
	})
	if replyMessages(p) != "welcome | back" {
		t.Fatalf("reply messages %q", replyMessages(p))
	}
	pr, n := reader()
	if res, err := pr.readAccept(p, nil, n, nil, 0); err != nil || !reflect.DeepEqual(res, pipeline.AuthResult{}) {
		t.Fatalf("%+v %v", res, err)
	}
}

// ADR 0060 point 7 (QOS-36, research/qos.md option 7): the two Veesix
// rate attributes are 32-bit kbit/s on the wire and bits per second on
// the AuthResult, converted here once; a rate of another length is
// counted and applied to nothing; the profile VSA beside them still
// names the profile.
func TestReadAcceptRates(t *testing.T) {
	pr, n := reader()
	rate := func(sub byte, kbps uint32) radius.Attribute {
		return veesixVSA(sub, string([]byte{byte(kbps >> 24), byte(kbps >> 16), byte(kbps >> 8), byte(kbps)}))
	}
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, rate(veesixUpstreamRate, 20000))
		p.Add(rfc2865.VendorSpecific_Type, rate(veesixDownstreamRate, 100000))
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixServiceProfile, "gold"))
	}), nil, n, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.UpstreamRateBps != 20000000 || res.DownstreamRateBps != 100000000 || res.ServiceProfile != "gold" {
		t.Fatalf("rates %d %d profile %q", res.UpstreamRateBps, res.DownstreamRateBps, res.ServiceProfile)
	}
	res, err = pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixUpstreamRate, "xy"))
	}), nil, n, nil, 0)
	if err != nil || res.UpstreamRateBps != 0 || pr.drops["veesix-upstream-rate is not a 32 bit integer"] != 1 {
		t.Fatalf("a short rate: %v %d %v", err, res.UpstreamRateBps, pr.drops)
	}
}

// ADR 0109 point 5: Veesix-BFD (26/66471/8) is a 32-bit integer, 0 for
// off and 1 for on, a tri-state on the AuthResult: an Accept without
// it leaves the service profile's leaf to decide, and one that is
// neither 0 nor 1, or not four octets, is counted and decides nothing,
// as a malformed rate is.
func TestReadAcceptBfd(t *testing.T) {
	on, off := true, false
	for name, c := range map[string]struct {
		body    string
		present bool
		want    *bool
		dropped uint64
	}{
		"absent":          {},
		"on":              {body: "\x00\x00\x00\x01", present: true, want: &on},
		"off":             {body: "\x00\x00\x00\x00", present: true, want: &off},
		"neither 0 nor 1": {body: "\x00\x00\x00\x02", present: true, dropped: 1},
		"not four octets": {body: "\x01", present: true, dropped: 1},
	} {
		pr, n := reader()
		res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
			if c.present {
				p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixBfd, c.body))
			}
		}), nil, n, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (res.Bfd == nil) != (c.want == nil) || (c.want != nil && *res.Bfd != *c.want) {
			t.Errorf("%s: bfd %v", name, res.Bfd)
		}
		if pr.drops["veesix-bfd is not the integer 0 or 1"] != c.dropped {
			t.Errorf("%s: drops %v", name, pr.drops)
		}
	}
}

// ADR 0091 point 5 (L2GW-4, L2GW-7): an Accept may say where a
// wholesale line leaves, its handoff group and egress S-VLAN and
// C-VLAN. A VLAN is a four-octet integer in 1 to 4094 (TR-459 R-138);
// anything else is an answer that cannot be used and is refused, not
// guessed (rule 8a).
func TestReadAcceptL2gwHandoff(t *testing.T) {
	pr, n := reader()
	vlan := func(sub byte, vid uint32) radius.Attribute {
		return veesixVSA(sub, string(binary.BigEndian.AppendUint32(nil, vid)))
	}
	res, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
		p.Add(rfc2865.VendorSpecific_Type, veesixVSA(veesixL2gwHandoffGroup, "isp-green"))
		p.Add(rfc2865.VendorSpecific_Type, vlan(veesixL2gwSvlan, 300))
		p.Add(rfc2865.VendorSpecific_Type, vlan(veesixL2gwCvlan, 42))
	}), nil, n, nil, 0)
	if err != nil || res.L2gwHandoffGroup != "isp-green" || res.L2gwSvlan != 300 || res.L2gwCvlan != 42 {
		t.Fatalf("the handoff: %v %+v", err, res)
	}
	for _, c := range []struct {
		name string
		attr radius.Attribute
		want string
	}{
		{"a short S-VLAN", veesixVSA(veesixL2gwSvlan, "xy"), "Veesix-L2GW-SVLAN is not a 32 bit integer"},
		{"a C-VLAN of 0", vlan(veesixL2gwCvlan, 0), "Veesix-L2GW-CVLAN 0 is not a VLAN id"},
		{"an S-VLAN of 4095", vlan(veesixL2gwSvlan, 4095), "Veesix-L2GW-SVLAN 4095 is not a VLAN id"},
	} {
		_, err := pr.readAccept(acceptPacket(func(p *radius.Packet) {
			p.Add(rfc2865.VendorSpecific_Type, c.attr)
		}), nil, n, nil, 0)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
