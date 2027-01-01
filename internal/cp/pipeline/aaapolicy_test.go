// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"net"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// RAM-15 (ADR 0124 point 2; rule 8a): the provider's network instance
// is a check on the pools the session draws from, never a selection:
// the instance every family with a pool draws from admits, another
// refuses by name with the pool and its instance, an instance the
// configuration lacks refuses, and so does a session with no pool.
func TestNetworkInstanceIsACheckOnThePool(t *testing.T) {
	r, fe := framedRig(t)
	if _, _, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:41", AuthResult{NetworkInstance: "default"}); err != nil {
		t.Fatalf("the profile's pools are in the instance named: %v", err)
	}
	for _, tc := range []struct {
		name string
		res  AuthResult
		want string
	}{
		{"the profile's pool in another instance", AuthResult{NetworkInstance: "vrf-1"}, "ipv4 pool homes is in the default instance"},
		{"one family in it, the other not", AuthResult{NetworkInstance: "vrf-1", IPv4Pool: "vrf-pool"}, "ipv6 pool pd is in the default instance"},
		{"the accept's pool in another instance", AuthResult{NetworkInstance: "default", IPv4Pool: "vrf-pool"}, "ipv4 pool vrf-pool is in network instance vrf-1"},
		{"an instance the configuration lacks", AuthResult{NetworkInstance: "nope"}, "names no configured network instance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:42", tc.res); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
		})
	}
	if n := r.p.counted()["network-instance-refused"]; n != 4 {
		t.Fatalf("counted %d", n)
	}
	v := r.p.view()
	if err := v.refuseInstance("no-pools", "", &AuthResult{NetworkInstance: "vrf-1"}); err == nil || !strings.Contains(err.Error(), "draws from no pool") {
		t.Fatalf("no pool: %v", err)
	}
	// ADR 0151, osvbng #1076: with no pool to hold to the name, a
	// static address with its own mask is routed in the instance the
	// provider named; without the mask nothing says its subnet, and it
	// is refused as before.
	static := &AuthResult{NetworkInstance: "vrf-1", IPv4Address: net.IPv4(10, 9, 0, 7), IPv4Netmask: net.CIDRMask(32, 32)}
	if err := v.refuseInstance("no-pools", "", static); err != nil {
		t.Fatalf("a static address with its mask and no pool: %v", err)
	}
	if got := v.sessionInstance("no-pools", "", static, false); got != "vrf-1" {
		t.Fatalf("a framed route of that session is covered in %q", got)
	}
	static.IPv4Netmask = nil
	if err := v.refuseInstance("no-pools", "", static); err == nil || !strings.Contains(err.Error(), "no static ipv4 address with its netmask") {
		t.Fatalf("a static address with no mask: %v", err)
	}
	// The frame's allocator carries the name to the provider as the
	// entity's vrf_id: the attempt's Accept while it is in flight, the
	// session's record after, and nothing for a key it knows nothing of.
	r.p.mu.Lock()
	r.p.admissions["k-attempt"] = admission{result: &AuthResult{NetworkInstance: "vrf-1"}}
	r.p.admissions["k-default"] = admission{result: &AuthResult{NetworkInstance: "default"}}
	r.p.mu.Unlock()
	f, adm, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:44", AuthResult{IPv4Pool: "vrf-pool", PDPool: ""})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 2, 0, 44), Pool: "vrf-pool", NetworkInstance: "vrf-1", Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"k-attempt": "vrf-1", "k-default": "", "ac-g/02:00:00:00:00:44": "vrf-1", "k-unknown": ""} {
		r.alloc.offered = nil
		if _, err := f.Allocator().Offer(AddressRequest{Key: key}, nil, t0); err != nil || len(r.alloc.offered) != 1 || r.alloc.offered[0].NetworkInstance != want {
			t.Fatalf("%s: offered %+v %v, want instance %q", key, r.alloc.offered, err, want)
		}
	}
}

// RAM-16 (ADR 0124 point 3): the session's instance is on its context,
// and a dynamic authorization request that names an instance matches
// by it: the session's own, the default's name rendered as the empty
// vrf_id; another instance or a name no instance has matches nothing.
func TestARequestNamingAnInstanceMatchesByIt(t *testing.T) {
	r, fe := framedRig(t)
	f, adm, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:43", AuthResult{Username: "bob", IPv4Pool: "vrf-pool", PDPool: ""})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 2, 0, 43), Pool: "vrf-pool", NetworkInstance: "vrf-1", Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	sc, _ := f.Context("ac-g/02:00:00:00:00:43")
	if sc.GetNetworkInstance() != "vrf-1" {
		t.Fatalf("the context's instance %q", sc.GetNetworkInstance())
	}
	m := Match{UserName: "bob", Policies: scope(sc)}
	for _, tc := range []struct {
		instance string
		matches  bool
	}{{"vrf-1", true}, {"", true}, {"default", false}, {"nope", false}} {
		mm := m
		mm.NetworkInstance = tc.instance
		_, err := r.p.Change(mm, Change{Class: [][]byte{[]byte("c")}})
		if got := !errors.Is(err, ErrNoSession); got != tc.matches {
			t.Errorf("instance %q: %v", tc.instance, err)
		}
	}
	mm := m
	mm.NetworkInstance = "default"
	if _, err := r.p.Disconnect(mm, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("a disconnect in another instance: %v", err)
	}
	// An instance the configuration does not have matches no session.
	mm.NetworkInstance = "nope"
	if _, err := r.p.Disconnect(mm, nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("a disconnect in an instance nobody configured: %v", err)
	}
	mm.NetworkInstance = "vrf-1"
	if got, err := r.p.Disconnect(mm, nil); err != nil || got.Ended != 1 {
		t.Fatalf("a disconnect in the session's instance: %+v %v", got, err)
	}
}

// RAM-17 (ADR 0124 point 4): the provider's QoS policy by name over the
// profile's: an upstream policer replaces the profile's, a downstream
// scheduler replaces its downstream policer and shapes to the
// provider's rate; a CoA's downstream policer then replaces the
// scheduler, and the layer is on the context for every member and a
// CP that takes over.
func TestAaaQosPolicyReplacesTheProfiles(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	commit(t, r.ds, schedulerDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {QosPolicer: true, QosScheduler: true}}
	sc := r.bound(t, 1, "alice", AuthResult{ServiceProfile: "policed", UpstreamPolicer: "gold", DownstreamScheduler: "shaped", DownstreamRateBps: 7000000})
	last := func() *upv1.ServiceBundle {
		return r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetServices()
	}
	if b := last(); !proto.Equal(b.GetUpstreamPolicer(), gold()) || b.GetDownstreamPolicer() != nil ||
		b.GetDownstreamScheduler().GetProfileId() != "shaped" || b.GetDownstreamScheduler().GetRateBps() != 7000000 {
		t.Fatalf("at commit: %v", b)
	}
	if q := r.context(sc).GetAaaQos(); q.GetUpstreamPolicer() != "gold" || q.GetDownstreamScheduler() != "shaped" {
		t.Fatalf("the layer on the context: %v", q)
	}
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{DownstreamPolicer: "bronze"}); err != nil {
		t.Fatal(err)
	}
	if b := last(); !proto.Equal(b.GetDownstreamPolicer(), withRate(bronze(), 7000000)) || b.GetDownstreamScheduler() != nil || !proto.Equal(b.GetUpstreamPolicer(), gold()) {
		t.Fatalf("after the downstream policer: %v", b)
	}
	if q := r.context(sc).GetAaaQos(); q.GetDownstreamPolicer() != "bronze" || q.GetDownstreamScheduler() != "" || q.GetUpstreamPolicer() != "gold" {
		t.Fatalf("the layer after the change: %v", q)
	}
	for _, c := range []Change{{UpstreamPolicer: "nope"}, {DownstreamScheduler: "nope"}, {DownstreamPolicer: "gold", DownstreamScheduler: "shaped"}} {
		if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, c); !errors.Is(err, ErrUnknownQos) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// A scheduler needs a rate: the session's AAA rate gives one.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{DownstreamScheduler: "shaped"}); err != nil {
		t.Fatal(err)
	}
	bob := r.bound(t, 2, "bob", AuthResult{ServiceProfile: "policed"})
	if _, err := r.p.Change(Match{UserName: "bob", Policies: scope(bob)}, Change{DownstreamScheduler: "shaped"}); !errors.Is(err, ErrUnknownQos) || !strings.Contains(err.Error(), "no rate") {
		t.Fatalf("a scheduler with no rate: %v", err)
	}
	// The rate is looked for in the service profile the same change
	// names, where it names one.
	if _, err := r.p.Change(Match{UserName: "bob", Policies: scope(bob)}, Change{DownstreamScheduler: "shaped", ServiceProfile: "policed"}); !errors.Is(err, ErrUnknownQos) || !strings.Contains(err.Error(), "no rate") {
		t.Fatalf("a scheduler and a service profile with no rate: %v", err)
	}
	// An upstream policer alone replaces the layer's and leaves the
	// rest of it.
	if _, err := r.p.Change(Match{UserName: "alice", Policies: scope(sc)}, Change{UpstreamPolicer: "bronze"}); err != nil {
		t.Fatal(err)
	}
	if q := r.context(sc).GetAaaQos(); q.GetUpstreamPolicer() != "bronze" || q.GetDownstreamScheduler() != "shaped" {
		t.Fatalf("the layer after the upstream policer: %v", q)
	}
}

// RAM-17: the policy the provider names is held to the configuration at
// admission, counted.
func TestAaaQosPolicyIsRefusedByName(t *testing.T) {
	r := newRig(t)
	commit(t, r.ds, qosDocument)
	commit(t, r.ds, schedulerDocument)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {QosPolicer: true, QosScheduler: true}}
	f := r.frame("ac-1")
	for i, tc := range []struct {
		res  AuthResult
		want string
	}{
		{AuthResult{UpstreamPolicer: "nope"}, "upstream policer nope names no configured policer"},
		{AuthResult{DownstreamPolicer: "nope"}, "downstream policer nope names no configured policer"},
		{AuthResult{DownstreamScheduler: "nope"}, "names no configured scheduler profile"},
		{AuthResult{DownstreamPolicer: "gold", DownstreamScheduler: "shaped", DownstreamRateBps: 1}, "two answers for one direction"},
		{AuthResult{ServiceProfile: "policed", DownstreamScheduler: "shaped"}, "has no rate"},
	} {
		r.auth.res = tc.res
		if _, err := f.Admit("ac-1/02:00:00:00:00:5"+string(rune('0'+i)), "02:00:00:00:00:50", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.res, err, tc.want)
		}
	}
	if n := r.p.counted()["aaa-qos-refused"]; n != 5 {
		t.Fatalf("counted %d", n)
	}
	// A scheduler under a profile with a downstream-rate needs no rate
	// from the provider.
	r.auth.res = AuthResult{ServiceProfile: "home", DownstreamScheduler: "shaped"}
	if _, err := f.Admit("ac-1/02:00:00:00:00:59", "02:00:00:00:00:59", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	if got := (&profilesView{}).sessionQos(nil, serviceProfile{scheduler: "s"}); got.scheduler != "s" {
		t.Fatal("no layer changed the profile")
	}
	if aaaQos(AuthResult{}) != nil || !proto.Equal(aaaQos(AuthResult{UpstreamPolicer: "a"}), &journalv1.AaaQos{UpstreamPolicer: "a"}) {
		t.Fatal("aaaQos")
	}
}
