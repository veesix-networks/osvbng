// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0043 point 4; PP-111, PP-116: the clamp is the link MTU less the
// fixed headers (40 for IPv4, 60 for IPv6, rfc6691 sec 2), an explicit
// value beats the derivation per family, a disabled clamp is no clamp,
// and a link MTU of 0 (a protocol that negotiates none) leaves a family
// without an explicit value at 0.
func TestMssClampDerivesFromTheLinkMtu(t *testing.T) {
	on := mssPolicy{enabled: true}
	cases := []struct {
		name    string
		pol     mssPolicy
		linkMTU uint32
		want    *upv1.MssClamp
	}{
		{"pppoe 1492", on, 1492, &upv1.MssClamp{Enabled: true, Ipv4Mss: 1452, Ipv6Mss: 1432}},
		{"pppoe 1500 by rfc4638", on, 1500, &upv1.MssClamp{Enabled: true, Ipv4Mss: 1460, Ipv6Mss: 1440}},
		{"ipoe ethernet", on, 1500, &upv1.MssClamp{Enabled: true, Ipv4Mss: 1460, Ipv6Mss: 1440}},
		{"explicit ipv4 beats the derivation", mssPolicy{enabled: true, ipv4: 1400}, 1492, &upv1.MssClamp{Enabled: true, Ipv4Mss: 1400, Ipv6Mss: 1432}},
		{"explicit both", mssPolicy{enabled: true, ipv4: 1400, ipv6: 1380}, 1492, &upv1.MssClamp{Enabled: true, Ipv4Mss: 1400, Ipv6Mss: 1380}},
		{"no link mtu, nothing derived", on, 0, &upv1.MssClamp{Enabled: true}},
		{"no link mtu, explicit kept", mssPolicy{enabled: true, ipv6: 1380}, 0, &upv1.MssClamp{Enabled: true, Ipv6Mss: 1380}},
		{"disabled", mssPolicy{}, 1492, nil},
	}
	for _, c := range cases {
		if got := mssClamp(c.pol, c.linkMTU); !proto.Equal(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The profile's container as JSON renders it: absent is enabled with
// both values derived; enabled false is off; explicit values ride.
func TestMssConfigReadsAsThePolicy(t *testing.T) {
	f := false
	cases := []struct {
		cfg  mssConfig
		want mssPolicy
	}{
		{mssConfig{}, mssPolicy{enabled: true}},
		{mssConfig{Enabled: &f}, mssPolicy{}},
		{mssConfig{IPv4MSS: 1400, IPv6MSS: 1380}, mssPolicy{enabled: true, ipv4: 1400, ipv6: 1380}},
	}
	for _, c := range cases {
		if got := c.cfg.policy(); got != c.want {
			t.Errorf("%+v: %+v, want %+v", c.cfg, got, c.want)
		}
	}
}

// The bundle carries the stats period (ADR 0033 point 6, ADR 0044
// point 4) and the clamp (ADR 0043) side by side; the period has the
// profile's default behind it, so a disabled clamp still leaves a
// bundle with the push.
func TestServicesCarryTheClampBesideTheStatsInterval(t *testing.T) {
	sc := &journalv1.SessionContext{AcctInterimIntervalSeconds: 60}
	got := services(sc, serviceProfile{statsInterval: 60, mss: mssPolicy{enabled: true}}, 1492)
	want := &upv1.ServiceBundle{StatsIntervalSeconds: 60, MssClamp: &upv1.MssClamp{Enabled: true, Ipv4Mss: 1452, Ipv6Mss: 1432}}
	if !proto.Equal(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if got := services(&journalv1.SessionContext{}, serviceProfile{statsInterval: 30, mss: mssPolicy{enabled: true}}, 1500); got.GetStatsIntervalSeconds() != 30 || got.GetMssClamp().GetIpv4Mss() != 1460 {
		t.Fatalf("clamp beside the profile's push: %+v", got)
	}
	if got := services(&journalv1.SessionContext{}, serviceProfile{statsInterval: 30}, 1500); got.GetMssClamp() != nil || got.GetStatsIntervalSeconds() != 30 {
		t.Fatalf("the push without a clamp: %+v", got)
	}
}
