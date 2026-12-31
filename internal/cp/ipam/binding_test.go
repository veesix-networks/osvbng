// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// ADR 0065 point 5 (LB-15; TR-459.2 3.3.3: a subnet is one group's):
// the Address stage allocates each kind from the profile's pool bound
// to the request's resilience group, so two sessions of one circuit
// placed in two groups draw from two prefixes, each the prefix its own
// group's active member advertises; a pool the user or the Accept
// named still goes ahead of the profile's.
func TestTheAllocatorTakesThePoolOfTheSessionsGroup(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "srg-1"}}`, "access0")); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}},
	  "subscriber-management": {
	    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "b", "prefix": "10.0.1.0/24", "resilience-group": "srg-2"}}]},
	    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "n1", "prefix": "2001:db8:1::/64", "resilience-group": "srg-1"}}, {"config": {"name": "n2", "prefix": "2001:db8:2::/64", "resilience-group": "srg-2"}}]},
	    "pd-pools": {"pd-pool": [
	      {"config": {"name": "p1", "prefix": "2001:db8:100::/40", "delegated-length": 56, "resilience-group": "srg-1"}},
	      {"config": {"name": "p2", "prefix": "2001:db8:200::/40", "delegated-length": 56, "resilience-group": "srg-2"}},
	      {"config": {"name": "s1", "prefix": "2001:db8:a::/48", "delegated-length": 64, "resilience-group": "srg-1"}},
	      {"config": {"name": "s2", "prefix": "2001:db8:b::/48", "delegated-length": 64, "resilience-group": "srg-2"}}]},
	    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes",
	      "ipv4-pool": ["a", "b"], "ipv6-pool": ["n1", "n2"], "pd-pool": ["p1", "p2"], "slaac-pool": ["s1", "s2"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	a := New(slog.Default(), ds, j)
	for _, c := range []struct{ key, group, v4, na, pd, slaac string }{
		{"ac-1/k1", "srg-1", "a", "n1", "p1", "s1"},
		{"ac-1/k2", "srg-2", "b", "n2", "p2", "s2"},
	} {
		req := pipeline.AddressRequest{Key: c.key, Circuit: "ac-1", SubscriberProfile: "homes", ResilienceGroup: c.group}
		b, err := a.Offer(req, nil, hold)
		if err != nil || b.Pool != c.v4 {
			t.Fatalf("%s: ipv4 from %q (%v), want %s", c.group, b.Pool, err, c.v4)
		}
		b, _, err = a.Offer6(req, pipeline.IA6Want{DUID: []byte{1, 2}, NA: true, NAIAID: 1, PD: true, PDIAID: 2}, hold)
		if err != nil || b.NA == nil || b.NA.Pool != c.na || b.PD == nil || b.PD.Pool != c.pd {
			t.Fatalf("%s: ipv6 arms %+v %+v (%v), want %s and %s", c.group, b.NA, b.PD, err, c.na, c.pd)
		}
		b, err = a.OfferSLAAC(req, hold)
		if err != nil || b.SLAAC == nil || b.SLAAC.Pool != c.slaac {
			t.Fatalf("%s: slaac %+v (%v), want %s", c.group, b.SLAAC, err, c.slaac)
		}
		if on, known := a.OnLink6(req, b.NA.Address); !on || !known {
			t.Fatalf("%s: the address of the group's pool is not on link (%v %v)", c.group, on, known)
		}
	}
	// A request with no group on a profile whose pools are all bound:
	// no pool of the kind, the answer of a profile without one.
	if _, err := a.Offer(pipeline.AddressRequest{Key: "ac-1/k3", SubscriberProfile: "homes"}, nil, hold); err == nil || !strings.Contains(err.Error(), "has no ipv4-pool") {
		t.Fatalf("no group: %v", err)
	}
	// The Accept's pool ahead of the profile's, whatever the group (the
	// core holds it to the session's group before the request is made).
	if b, err := a.Offer(pipeline.AddressRequest{Key: "ac-1/k4", SubscriberProfile: "homes", ResilienceGroup: "srg-1", Pool: "b"}, nil, hold); err != nil || b.Pool != "b" {
		t.Fatalf("a named pool: %q (%v)", b.Pool, err)
	}
}

// Two UPs, a group over access0 on both, BGP in the default instance
// on both members and in blue on up1 only, two policies, a subscriber
// profile allocating from the pool under test, and a circuit on
// access0 bound to that profile.
func bound(pool, extra string) string {
	return `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "routing-policy": {"policy-definitions": {"policy-definition": [{"config": {"name": "pref-high"}}, {"config": {"name": "pref-low"}}]}},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}, {"config": {"user-plane": "up2", "router-id": "10.254.0.2"}}]}}}]}},
    {"config": {"name": "blue", "type": "L3VRF"},
     "protocols": {"protocol": [{"config": {"identifier": "BGP", "name": "bgp"}, "bgp": {"global": {"config": {"as": 65000}},
       "user-planes": {"user-plane": [{"config": {"user-plane": "up1", "router-id": "10.254.0.1"}}]}}}]}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "service-profile": "basic", "ipv4-pool": ["a"]}}]},
    "ipv4-pools": {"ipv4-pool": [` + pool + `]}},
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-1", "subscriber-profile": "homes"}, "handover": {"config": {"parent-type": "PORT", "port": "` + extra + `"}}},
      {"config": {"id": "ac-2"}, "handover": {"config": {"parent-type": "PORT", "port": "core0"}}}]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
      {"config": {"name": "srg-c", "virtual-mac": "02:00:5e:00:01:0c", "active-member": "up1"},
       "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["core0"]}}, {"config": {"user-plane": "up2", "logical-port": ["core0"]}}]}}]}}
}`
}

// The binding verifier (ADR 0038 points 4 and 5): the group and the
// policies exist, the pool's instance runs BGP on every member, every
// circuit allocating from the pool sits on a port the group spans, and
// a policy without a group is refused.
func TestPoolBindingVerifier(t *testing.T) {
	cases := []struct{ name, doc, want string }{
		{"bound and consistent", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "srg-1", "active-policy": "pref-high", "backup-policy": "pref-low"}}`, "access0"), ""},
		{"unbound pool with a circuit anywhere", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`, "core0"), ""},
		{"unknown group", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "nope"}}`, "access0"), "unknown resilience-group"},
		{"unknown active policy", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "srg-1", "active-policy": "nope"}}`, "access0"), "unknown policy \"nope\""},
		{"unknown backup policy", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "srg-1", "backup-policy": "nope"}}`, "access0"), "unknown policy \"nope\""},
		{"policy without a group", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "active-policy": "pref-high"}}`, "access0"), "a policy without a resilience-group"},
		{"instance without bgp on a member", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "network-instance": "blue", "resilience-group": "srg-1"}}`, "access0"), "runs no bgp on member up2"},
		{"circuit outside the group", bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24", "resilience-group": "srg-1"}}`, "core0"), "a session of circuit ac-1 may be placed in resilience-group srg-c, for which the profile names no ipv4-pool"},
	}
	for _, c := range cases {
		ds := start(t)
		err := commit(t, ds, c.doc)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
}

// ADR 0065 point 5 (LB-15; TR-459.2 3.3.3): a profile names one pool
// per resilience group per kind. With the circuit's port in two groups
// every candidate group needs its pool unless a pool bound to no group
// serves any; two pools of one group, or two bound to none, leave the
// choice to nothing and are refused; a circuit that names one group as
// its candidate needs that group's pool only.
func TestProfilePoolsCoverEveryCandidateGroup(t *testing.T) {
	second := `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}]}}}`
	pool := func(name, prefix, group string) string {
		g := ""
		if group != "" {
			g = `, "resilience-group": "` + group + `"`
		}
		return `{"config": {"name": "` + name + `", "prefix": "` + prefix + `"` + g + `}}`
	}
	profile := func(pools, circuit string) string {
		return `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "ipv4-pool": [` + pools + `]}}]}},
		  "access": {"circuits": {"circuit": [{"config": {"id": "ac-1"` + circuit + `}}]}}}`
	}
	cases := []struct{ name, pools, list, circuit, want string }{
		{"one pool per group", pool("a", "10.0.0.0/24", "srg-1") + "," + pool("b", "10.0.1.0/24", "srg-2"), `"a", "b"`, "", ""},
		{"a group without a pool", pool("a", "10.0.0.0/24", "srg-1") + "," + pool("b", "10.0.1.0/24", "srg-2"), `"a"`, "", "a session of circuit ac-1 may be placed in resilience-group srg-2, for which the profile names no ipv4-pool"},
		{"the circuit pinned to the group with a pool", pool("a", "10.0.0.0/24", "srg-1") + "," + pool("b", "10.0.1.0/24", "srg-2"), `"a"`, `, "resilience-groups": ["srg-1"]`, ""},
		{"a pool bound to no group serves the rest", pool("a", "10.0.0.0/24", "srg-1") + "," + pool("b", "10.0.1.0/24", ""), `"a", "b"`, "", ""},
		{"two pools of one group", pool("a", "10.0.0.0/24", "srg-1") + "," + pool("b", "10.0.1.0/24", "srg-1") + "," + pool("c", "10.0.2.0/24", "srg-2"), `"a", "b", "c"`, "", "ipv4-pool a and b are both bound to resilience-group srg-1"},
		{"two pools bound to no group", pool("a", "10.0.0.0/24", "") + "," + pool("b", "10.0.1.0/24", ""), `"a", "b"`, "", "ipv4-pool a and b are both bound to no resilience-group"},
	}
	for _, c := range cases {
		ds := start(t)
		// The rig with pool a alone, then the second group and the
		// case's pools and list.
		if err := commit(t, ds, bound(pool("a", "10.0.0.0/24", ""), "access0")); err != nil {
			t.Fatal(err)
		}
		if err := commit(t, ds, second); err != nil {
			t.Fatalf("%s: a second group on the port: %v", c.name, err)
		}
		doc := `{"subscriber-management": {"ipv4-pools": {"ipv4-pool": [` + c.pools + `]}}}`
		v1, err := config.DecodeJSON([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		v2, err := config.DecodeJSON([]byte(profile(c.list, c.circuit)))
		if err != nil {
			t.Fatal(err)
		}
		_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
			// The profile's list is replaced, not merged into.
			if err := tree.Delete(config.MustParsePath("/subscriber-management/subscriber-profiles/subscriber-profile[name=homes]/config/ipv4-pool")); err != nil {
				return err
			}
			if err := tree.MergeJSON(config.Path{}, v1, false); err != nil {
				return err
			}
			return tree.MergeJSON(config.Path{}, v2, false)
		})
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
}

// RT-15: binding a pool to a group and changing its policies are
// hitless (TR-459 6.7.7.1, a tag change is a modify); the instance
// change stays the disruptive delete and create of 6.7.7.2.
func TestPoolAdvertisementChangesAreHitless(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, bound(`{"config": {"name": "a", "prefix": "10.0.0.0/24"}}`, "access0")); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, ds, `{"subscriber-management": {"ipv4-pools": {"ipv4-pool": [{"config": {"name": "a", "resilience-group": "srg-1", "active-policy": "pref-high"}}]}}}`); err != nil {
		t.Fatalf("binding not hitless: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {"ipv4-pools": {"ipv4-pool": [{"config": {"name": "a", "active-policy": "pref-low", "backup-policy": "pref-high"}}]}}}`); err != nil {
		t.Fatalf("policy change not hitless: %v", err)
	}
	for _, s := range []string{"resilience-group", "active-policy", "backup-policy"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=a]/config/" + s), Op: config.ChangeUpdate}); impact != config.Hitless {
			t.Fatalf("%s classified %v", s, impact)
		}
	}
}
