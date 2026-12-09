// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"testing"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func ipoe(mut func(*upv1.IpoeSession)) *upv1.Entity {
	s := &upv1.IpoeSession{Id: "s-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:01",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "100.64.0.9", Ipv6Address: "2001:db8::9",
			DelegatedPrefix: "2001:db8:100::/56", Ipv6NextHop: "fe80::1", FramedRoutes: []string{"192.0.2.0/24", "198.51.100.0/24"}}}
	if mut != nil {
		mut(s)
	}
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: s}}
}

// A session that gives up addresses and changes nothing else narrows;
// one that takes an address, changes one or changes anything else does
// not, nor does anything that is not a session with addressing.
func TestNarrows(t *testing.T) {
	prev := ipoe(nil)
	kept := proto.Clone(prev)
	for name, c := range map[string]struct {
		next *upv1.Entity
		want bool
	}{
		"unchanged":     {ipoe(nil), true},
		"ipv4 released": {ipoe(func(s *upv1.IpoeSession) { s.Addressing.Ipv4Address = "" }), true},
		"ipv6 family released": {ipoe(func(s *upv1.IpoeSession) {
			a := s.Addressing
			a.Ipv6Address, a.DelegatedPrefix, a.Ipv6NextHop = "", "", ""
		}), true},
		"a framed route gone": {ipoe(func(s *upv1.IpoeSession) { s.Addressing.FramedRoutes = s.Addressing.FramedRoutes[1:] }), true},
		"every address gone":  {ipoe(func(s *upv1.IpoeSession) { s.Addressing = &upv1.SubscriberAddressing{} }), true},
		"another ipv4":        {ipoe(func(s *upv1.IpoeSession) { s.Addressing.Ipv4Address = "100.64.0.10" }), false},
		"another prefix":      {ipoe(func(s *upv1.IpoeSession) { s.Addressing.DelegatedPrefix = "2001:db8:200::/56" }), false},
		"a framed route added": {ipoe(func(s *upv1.IpoeSession) {
			s.Addressing.FramedRoutes = append(s.Addressing.FramedRoutes, "203.0.113.0/24")
		}), false},
		"another vrf":     {ipoe(func(s *upv1.IpoeSession) { s.Addressing.VrfId = "vrf-2" }), false},
		"another mac":     {ipoe(func(s *upv1.IpoeSession) { s.ClientMac = "02:00:00:00:00:02" }), false},
		"another circuit": {ipoe(func(s *upv1.IpoeSession) { s.AcId = "ac-2" }), false},
		"a service changed": {ipoe(func(s *upv1.IpoeSession) {
			s.Addressing.Ipv4Address = ""
			s.Services = &upv1.ServiceBundle{MssClamp: &upv1.MssClamp{Enabled: true}}
		}), false},
		"not a session": {&upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "s-1"}}}, false},
	} {
		if got := Narrows(prev, c.next); got != c.want {
			t.Errorf("%s: Narrows is %v, want %v", name, got, c.want)
		}
	}
	// A family joining is the reverse and takes an address.
	v4 := ipoe(func(s *upv1.IpoeSession) {
		a := s.Addressing
		a.Ipv6Address, a.DelegatedPrefix, a.Ipv6NextHop = "", "", ""
	})
	if Narrows(v4, prev) {
		t.Error("a family joining narrows")
	}
	if Narrows(&upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "v"}}}, &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "v"}}}) {
		t.Error("a vrf narrows")
	}
	pppoe := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "p-1", PppoeSessionId: 7,
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "100.64.0.9", Ipv6Address: "2001:db8::9"}}}}
	narrowed := proto.Clone(pppoe).(*upv1.Entity)
	narrowed.GetPppoeSession().Addressing.Ipv6Address = ""
	if !Narrows(pppoe, narrowed) {
		t.Error("a pppoe session giving up its ipv6 address does not narrow")
	}
	if !proto.Equal(prev, kept) {
		t.Error("Narrows changed its argument")
	}
}
