// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"bytes"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The IPv6 lab: an ipv6-pool of a /126 (four identifiers, one of them
// the reserved zero) beside an IPv4 pool, a pd-pool of two /57s inside
// a /56, both in the default instance; a dual-stack profile, a PD-only
// profile and one with no IPv6 pools.
const lab6 = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}, {"config": {"name": "blue", "type": "L3VRF"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "small", "prefix": "10.0.0.0/29"}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:1::/126"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/56", "delegated-length": 57}}]},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "dual", "service-profile": "basic", "ipv4-pool": ["small"], "ipv6-pool": ["na"], "pd-pool": ["pd"]}},
      {"config": {"name": "pdonly", "service-profile": "basic", "pd-pool": ["pd"]}},
      {"config": {"name": "v4", "service-profile": "basic", "ipv4-pool": ["small"]}}
    ]}
  }
}`

var duid1 = []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}

func ip6(s string) net.IP { return net.ParseIP(s) }

func cidr(s string) *net.IPNet {
	_, p, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return p
}

func newRig6(t *testing.T) *rig {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, lab6); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return &rig{a: New(slog.Default(), ds, j), ds: ds, j: j}
}

func want6(na, pd bool) pipeline.IA6Want {
	return pipeline.IA6Want{DUID: duid1, NA: na, NAIAID: 1, PD: pd, PDIAID: 2}
}

var life6 = pipeline.Lifetimes6{PreferredUntil: t0.Add(time.Hour), ExpiresAt: t0.Add(2 * time.Hour), ReleaseAt: t0.Add(2 * time.Hour), RenewalAt: t0.Add(30 * time.Minute), RebindingAt: t0.Add(48 * time.Minute)}

// ADR 0040 point 7; DH6-14, DH6-17, DH6-204, DH6-205, DH6-282: an
// ipv6-pool hands out /128s sequentially from the first identifier,
// never the zero identifier, exhausts, and a bound arm keeps its
// address across a Solicit while a new IAID takes the binding over;
// the arms are journaled and restored with their instants; Release of
// one arm keeps the other.
func TestIpv6PoolAllocatesAndRestores(t *testing.T) {
	r := newRig6(t)
	a := r.a
	b, res, err := a.Offer6(req("ac-1/k1", "dual"), want6(true, true), hold)
	if err != nil || res.NA != pipeline.IA6Reserved || res.PD != pipeline.IA6Reserved {
		t.Fatalf("offer6 %+v %v", res, err)
	}
	if !b.NA.Address.Equal(ip6("2001:db8:1::1")) || b.PD.Prefix.String() != "2001:db8:100::/57" || b.NA.Bound || b.NA.IAID != 1 || b.PD.IAID != 2 {
		t.Fatalf("first allocation %+v %+v", b.NA, b.PD)
	}
	if b.NetworkInstance != "" || b.Address != nil {
		t.Fatalf("instance %q address %v", b.NetworkInstance, b.Address)
	}
	if _, err := a.Bind6("ac-1/k1", true, true, life6); err != nil {
		t.Fatal(err)
	}
	// A second client takes the next identifier and the second /57;
	// a third exhausts the pd-pool and gets the third address.
	b2, res2, _ := a.Offer6(req("ac-1/k2", "dual"), want6(true, true), hold)
	if res2.NA != pipeline.IA6Reserved || !b2.NA.Address.Equal(ip6("2001:db8:1::2")) || b2.PD.Prefix.String() != "2001:db8:100:80::/57" {
		t.Fatalf("second allocation %+v %+v %+v", res2, b2.NA, b2.PD)
	}
	b3, res3, _ := a.Offer6(req("ac-1/k3", "dual"), want6(true, true), hold)
	if res3.PD != pipeline.IA6Exhausted || b3.PD != nil || res3.NA != pipeline.IA6Reserved || !b3.NA.Address.Equal(ip6("2001:db8:1::3")) {
		t.Fatalf("third allocation %+v %+v", res3, b3)
	}
	if _, res4, _ := a.Offer6(req("ac-1/k4", "dual"), want6(true, false), hold); res4.NA != pipeline.IA6Exhausted {
		t.Fatalf("the pool did not exhaust: %+v", res4)
	}
	// A Solicit from the bound client with a new IAID keeps its
	// address and takes the IAID (bngblaster's counter).
	w := want6(true, true)
	w.NAIAID, w.PDIAID = 7, 8
	b, res, _ = a.Offer6(req("ac-1/k1", "dual"), w, hold)
	if res.NA != pipeline.IA6Reserved || !b.NA.Bound || !b.NA.Address.Equal(ip6("2001:db8:1::1")) || b.NA.IAID != 7 || b.PD.IAID != 8 {
		t.Fatalf("re-solicit %+v %+v", res, b.NA)
	}
	// Restore from the journal: the arms with their instants and the
	// addresses still held.
	a2 := New(slog.Default(), r.ds, r.j)
	if n, err := a2.Restore(); err != nil || n != 3 {
		t.Fatalf("restore %d %v", n, err)
	}
	got, ok := a2.Lookup("ac-1/k1")
	if !ok || !got.NA.Bound || !got.NA.Address.Equal(ip6("2001:db8:1::1")) || got.NA.IAID != 7 || !got.NA.ExpiresAt.Equal(life6.ExpiresAt) || !got.NA.RenewalAt.Equal(life6.RenewalAt) || got.PD.Prefix.String() != "2001:db8:100::/57" || string(got.NA.DUID) != string(duid1) {
		t.Fatalf("restored %+v %+v", got.NA, got.PD)
	}
	if _, res5, _ := a2.Offer6(req("ac-1/k5", "dual"), want6(false, true), hold); res5.PD != pipeline.IA6Exhausted {
		t.Fatalf("restored prefixes not held: %+v", res5)
	}
	// Release of the PD arm keeps the NA arm; the prefix is free again.
	a2.ReleaseArm("ac-1/k1", pipeline.ArmPD)
	got, ok = a2.Lookup("ac-1/k1")
	if !ok || got.PD != nil || got.NA == nil {
		t.Fatalf("after releasing the pd arm %+v", got)
	}
	b5, res5, _ := a2.Offer6(req("ac-1/k5", "dual"), want6(false, true), hold)
	if res5.PD != pipeline.IA6Reserved || b5.PD.Prefix.String() != "2001:db8:100::/57" {
		t.Fatalf("released prefix not reused: %+v %+v", res5, b5.PD)
	}
	a2.ReleaseArm("ac-1/k1", pipeline.ArmNA)
	if _, ok := a2.Lookup("ac-1/k1"); ok {
		t.Fatal("a binding with no arm survived")
	}
	if recs := r.records(t); recs["ac-1/k1"] != nil {
		t.Fatal("the record outlived its arms")
	}
}

// DH6-14, DH6-128, DH6-116, DH6-117, DH6-211, DH6-218: a hint inside
// the pool and free is honoured, outside it ignored (a fresh address),
// and under Exact the Rebind's verdicts come back by name; a static
// delegated prefix outside the pool stands alone in the pools'
// instance; the PD-only profile has no IA_NA pool; a profile with no
// IPv6 pool and no static address refuses with NoPool; the pd-pool's
// prefixes restore.
func TestPdPoolAllocatesAndRestores(t *testing.T) {
	r := newRig6(t)
	a := r.a
	w := want6(true, true)
	w.NAHint, w.PDHint = ip6("2001:db8:1::2"), cidr("2001:db8:100:80::/57")
	b, res, _ := a.Offer6(req("ac-1/k1", "dual"), w, hold)
	if res.NA != pipeline.IA6Reserved || !b.NA.Address.Equal(w.NAHint) || b.PD.Prefix.String() != "2001:db8:100:80::/57" {
		t.Fatalf("hints not honoured %+v %+v %+v", res, b.NA, b.PD)
	}
	w2 := want6(true, true)
	w2.NAHint, w2.PDHint = ip6("2001:db8:9::2"), cidr("2001:db8:100:80::/57")
	b2, res2, _ := a.Offer6(req("ac-1/k2", "dual"), w2, hold)
	if res2.NA != pipeline.IA6Reserved || !b2.NA.Address.Equal(ip6("2001:db8:1::1")) || b2.PD.Prefix.String() != "2001:db8:100::/57" {
		t.Fatalf("bad hints not ignored %+v %+v %+v", res2, b2.NA, b2.PD)
	}
	// Exact (the Rebind): outside the pool is NotOnLink, held is Held,
	// the address the key had back is Reserved.
	a.ReleaseArm("ac-1/k2", pipeline.ArmNA)
	a.ReleaseArm("ac-1/k2", pipeline.ArmPD)
	for _, c := range []struct {
		hint net.IP
		want pipeline.IA6Status
	}{{ip6("2001:db8:9::2"), pipeline.IA6NotOnLink}, {ip6("2001:db8:1::2"), pipeline.IA6Held}, {ip6("2001:db8:1::1"), pipeline.IA6Reserved}} {
		w := pipeline.IA6Want{DUID: duid1, NA: true, NAIAID: 1, NAHint: c.hint, Exact: true}
		_, res, _ := a.Offer6(req("ac-1/k2", "dual"), w, hold)
		if res.NA != c.want {
			t.Fatalf("exact %s: %v, want %v", c.hint, res.NA, c.want)
		}
	}
	// OnLink6 is the Confirm test: the pool's prefix, and a static
	// address the key holds.
	if on, known := a.OnLink6(req("ac-1/k9", "dual"), ip6("2001:db8:1::3")); !on || !known {
		t.Fatal("pool address not on link")
	}
	if on, known := a.OnLink6(req("ac-1/k9", "dual"), ip6("2001:db8:9::3")); on || !known {
		t.Fatal("foreign address on link")
	}
	if _, known := a.OnLink6(req("ac-1/k9", "pdonly"), ip6("2001:db8:1::3")); known {
		t.Fatal("a profile with no IA_NA pool can test the link")
	}
	// A static delegated prefix (Delegated-IPv6-Prefix) outside the
	// pool, standing alone; the PD-only profile answers IA_NA NoPool.
	rq := req("ac-1/k3", "pdonly")
	rq.DelegatedPrefix = cidr("2001:db8:200::/48")
	b3, res3, _ := a.Offer6(rq, want6(true, true), hold)
	if res3.NA != pipeline.IA6NoPool || res3.PD != pipeline.IA6Reserved || b3.PD.Prefix.String() != "2001:db8:200::/48" || b3.PD.Pool != "" {
		t.Fatalf("static prefix %+v %+v", res3, b3.PD)
	}
	if _, res4, _ := a.Offer6(req("ac-1/k4", "v4"), want6(true, true), hold); res4.NA != pipeline.IA6NoPool || res4.PD != pipeline.IA6NoPool {
		t.Fatalf("a profile with no IPv6 pools: %+v", res4)
	}
	// A static address with no pool anywhere to name the instance is
	// refused (rule 8a).
	rq5 := req("ac-1/k5", "nopools")
	rq5.IPv6Address = ip6("2001:db8:7::1")
	if _, res5, _ := a.Offer6(rq5, want6(true, false), hold); res5.NA != pipeline.IA6NoPool {
		t.Fatalf("static address with no instance: %+v", res5)
	}
	if _, err := a.Bind6("ac-1/k3", false, true, life6); err != nil {
		t.Fatal(err)
	}
	a2 := New(slog.Default(), r.ds, r.j)
	if _, err := a2.Restore(); err != nil {
		t.Fatal(err)
	}
	got, ok := a2.Lookup("ac-1/k3")
	if !ok || got.PD == nil || !got.PD.Bound || got.PD.Prefix.String() != "2001:db8:200::/48" {
		t.Fatalf("restored static prefix %+v", got)
	}
	// Expire frees each arm on its own instant and reports what
	// remains; Decline6 withholds the address.
	a2.Decline6("ac-1/k1", ip6("2001:db8:1::2"), hold.Add(time.Hour))
	if got, _ := a2.Lookup("ac-1/k1"); got.NA != nil || got.PD == nil {
		t.Fatalf("decline6 %+v", got)
	}
	w6 := want6(true, false)
	w6.NAHint = ip6("2001:db8:1::2")
	if b6, res6, _ := a2.Offer6(req("ac-1/k6", "dual"), w6, hold); res6.NA != pipeline.IA6Reserved || b6.NA.Address.Equal(ip6("2001:db8:1::2")) {
		t.Fatalf("declined address handed out again: %+v %+v", res6, b6.NA)
	}
	exp := a2.Expire(hold)
	keys := map[string]int{}
	for _, e := range exp {
		keys[e.Key+"/"+e.Arm.String()]++
	}
	if keys["ac-1/k1/ia-pd"] != 1 || keys["ac-1/k6/ia-na"] != 1 || keys["ac-1/k3/ia-pd"] != 0 {
		t.Fatalf("expiry %+v", keys)
	}
	if n := len(r.records(t)); n != 1 {
		t.Fatalf("%d records after the expiries, want k3 alone", n)
	}
	// The retired arm: unbound, kept, freed by the lifetimes-0 answer.
	a2.RetireArm("ac-1/k3", pipeline.ArmPD)
	got, _ = a2.Lookup("ac-1/k3")
	if got.PD == nil || got.PD.Bound || !got.PD.Retired {
		t.Fatalf("retired %+v", got.PD)
	}
	a3 := New(slog.Default(), r.ds, r.j)
	if _, err := a3.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, _ := a3.Lookup("ac-1/k3"); got.PD == nil || !got.PD.Retired {
		t.Fatalf("retirement not restored %+v", got.PD)
	}
}

// The IPv4 arm joins a lease that already holds IPv6 arms, and a
// DHCPv4 release keeps them (the unified session's lease, ADR 0040
// point 2).
func TestIPv4ArmJoinsAnIPv6Lease(t *testing.T) {
	r := newRig6(t)
	a := r.a
	if _, _, err := a.Offer6(req("ac-1/k1", "dual"), want6(true, true), hold); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Bind6("ac-1/k1", true, true, life6); err != nil {
		t.Fatal(err)
	}
	b, err := a.Offer(req("ac-1/k1", "dual"), nil, hold)
	if err != nil || b.Address == nil || b.NA == nil || b.PD == nil {
		t.Fatalf("offer onto an ipv6 lease %+v %v", b, err)
	}
	if _, err := a.Bind("ac-1/k1", life6.ExpiresAt, life6.ExpiresAt, life6.RenewalAt, life6.RebindingAt); err != nil {
		t.Fatal(err)
	}
	rec := r.records(t)["ac-1/k1"]
	if rec.GetAddress() != "10.0.0.1" || rec.GetIaNa().GetAddress() != "2001:db8:1::1" || rec.GetIaPd().GetAddress() != "2001:db8:100::/57" || rec.GetIaNa().GetStatus() != journalv1.LeaseStatus_LEASE_STATUS_BOUND {
		t.Fatalf("record %+v", rec)
	}
	a.ReleaseArm("ac-1/k1", pipeline.ArmIPv4)
	b, ok := a.Lookup("ac-1/k1")
	if !ok || b.Address != nil || b.NA == nil || !b.HasIPv6() {
		t.Fatalf("after the ipv4 release %+v", b)
	}
	if b2, err := a.Offer(req("ac-1/k1", "dual"), nil, hold); err != nil || !b2.Address.Equal(ip("10.0.0.1")) {
		t.Fatalf("the previous address not offered back %+v %v", b2, err)
	}
	a.Release("ac-1/k1")
	if _, ok := a.Lookup("ac-1/k1"); ok {
		t.Fatal("release left an arm")
	}
}

// The verifiers (design/dhcpv6-ipoe.md): a pd-pool's delegated length
// longer than its prefix by at most 64, no overlap within an instance
// across the IPv6 kinds, no interface address inside an ipv6-pool, a
// profile's pools in one instance, and the group binding for every
// kind.
func TestIpv6PoolVerifiers(t *testing.T) {
	doc := func(v6, pd, profiles string) string {
		return `{"network-instances": {"network-instance": [
		  {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [{"config": {"id": "lo", "type": "LOOPBACK", "ipv6-address": ["2001:db8:1::1/64"]}}]}},
		  {"config": {"name": "blue", "type": "L3VRF"}}]},
		  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
		  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "v4blue", "prefix": "10.0.0.0/24", "network-instance": "blue"}}]},
		  "ipv6-pools": {"ipv6-pool": [` + v6 + `]}, "pd-pools": {"pd-pool": [` + pd + `]},
		  "subscriber-profiles": {"subscriber-profile": [` + profiles + `]}}}`
	}
	cases := []struct{ name, doc, want string }{
		{"consistent", doc(`{"config": {"name": "na", "prefix": "2001:db8:2::/64"}}`, `{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}`, `{"config": {"name": "p", "service-profile": "basic", "ipv6-pool": ["na"], "pd-pool": ["pd"]}}`), ""},
		{"delegated length not longer", doc(``, `{"config": {"name": "pd", "prefix": "2001:db8:100::/56", "delegated-length": 56}}`, ``), "delegated-length 56 is not longer than prefix"},
		{"too many prefixes", doc(``, `{"config": {"name": "pd", "prefix": "2001:db8::/32", "delegated-length": 100}}`, ``), "carves more than 2^64"},
		{"overlap across kinds", doc(`{"config": {"name": "na", "prefix": "2001:db8:100:5::/64"}}`, `{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}`, ``), "overlaps"},
		{"overlap in another instance is fine", doc(`{"config": {"name": "na", "prefix": "2001:db8:100:5::/64", "network-instance": "blue"}}`, `{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}`, ``), ""},
		{"interface inside the pool is allowed, the allocator skips it", doc(`{"config": {"name": "na", "prefix": "2001:db8:1::/64"}}`, ``, ``), ""},
		{"pools in two instances", doc(`{"config": {"name": "na", "prefix": "2001:db8:2::/64"}}`, ``, `{"config": {"name": "p", "service-profile": "basic", "ipv4-pool": ["v4blue"], "ipv6-pool": ["na"]}}`), "a session is routed in one"},
		{"policy without a group", doc(`{"config": {"name": "na", "prefix": "2001:db8:2::/64", "active-policy": "x"}}`, ``, ``), "ipv6-pool na: a policy without a resilience-group"},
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
	for _, s := range []string{"prefix", "delegated-length", "network-instance"} {
		if impact, _ := classify(config.Change{Path: config.MustParsePath("/subscriber-management/pd-pools/pd-pool[name=a]/config/" + s), Op: config.ChangeUpdate}); impact != config.EntityDisruptive {
			t.Fatalf("pd-pool %s classified %v", s, impact)
		}
	}
	if impact, _ := classify(config.Change{Path: config.MustParsePath("/subscriber-management/ipv6-pools/ipv6-pool[name=a]"), Op: config.ChangeDelete}); impact != config.EntityDisruptive {
		t.Fatalf("ipv6-pool delete classified %v", impact)
	}
}

// The pool-instances verifier runs on a tree the schema rules already
// refused (ValidateTree joins both), so it meets a profile naming a
// pool that is not configured: it skips that name, "a leafref the
// commit validated", leaves the refusal to the leafref, and still
// compares the pools that are configured (design/subscriber-management.md;
// ADR 0065 point 5 for the lists).
func TestInstanceVerifierLeavesAMissingPoolToTheLeafref(t *testing.T) {
	doc := func(profile string) string {
		return `{"network-instances": {"network-instance": [
		  {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}},
		  {"config": {"name": "blue", "type": "L3VRF"}}]},
		  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
		  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "v4blue", "prefix": "10.0.0.0/24", "network-instance": "blue"}}]},
		  "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:2::/64"}}, {"config": {"name": "nablue", "prefix": "2001:db8:3::/64", "network-instance": "blue"}}]},
		  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "p", "service-profile": "basic", ` + profile + `}}]}}}`
	}
	// The missing pool alone: the leafref refuses, the verifier adds nothing.
	err := commit(t, start(t), doc(`"ipv4-pool": ["ghost", "v4blue"], "ipv6-pool": ["nablue"]`))
	if err == nil || !strings.Contains(err.Error(), `"ghost" refers to no existing`) {
		t.Fatalf("a profile naming a missing pool: %v", err)
	}
	if strings.Contains(err.Error(), "pool-instances") {
		t.Fatalf("the verifier judged a pool that is not there: %v", err)
	}
	// The missing pool sorts first and does not become the instance the
	// rest are held to, nor hide that the configured ones disagree.
	err = commit(t, start(t), doc(`"ipv4-pool": ["ghost", "v4blue"], "ipv6-pool": ["na"]`))
	if err == nil || !strings.Contains(err.Error(), `"ghost" refers to no existing`) ||
		!strings.Contains(err.Error(), `ipv4-pool v4blue is in network instance "blue" and ipv6-pool na in "default", a session is routed in one`) {
		t.Fatalf("a missing pool beside pools in two instances: %v", err)
	}
}

// The group's IPv6 gateway lives inside the ipv6-pool that rides the
// group (ADR 0040 point 8; design/dhcpv6-ipoe.md, "The group's gateway
// inside the pool prefix"): the allocator steps over the instance's
// interface addresses, as a hint and in the sweep, and the sequential
// allocation continues past them.
func TestIpv6PoolSkipsInterfaceAddresses(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, `{
	  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
	    {"config": {"id": "lo", "type": "LOOPBACK", "ipv6-address": ["2001:db8:1::1/64", "2001:db8:1::3/64"]}}]}}]},
	  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
	    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:1::/125"}}]},
	    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "p", "service-profile": "basic", "ipv6-pool": ["na"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	a := New(slog.Default(), ds, j)
	var got []string
	for _, k := range []string{"k1", "k2", "k3", "k4", "k5"} {
		b, res, _ := a.Offer6(req("ac-1/"+k, "p"), want6(true, false), hold)
		if res.NA == pipeline.IA6Reserved {
			got = append(got, b.NA.Address.String())
		}
	}
	if strings.Join(got, " ") != "2001:db8:1::2 2001:db8:1::4 2001:db8:1::5 2001:db8:1::6 2001:db8:1::7" {
		t.Fatalf("allocated %v", got)
	}
	// A hint naming the gateway is not honoured; the client gets the
	// next free address instead.
	a.ReleaseArm("ac-1/k2", pipeline.ArmNA)
	w := want6(true, false)
	w.NAHint = ip6("2001:db8:1::1")
	b, res, _ := a.Offer6(req("ac-1/k6", "p"), w, hold)
	if res.NA != pipeline.IA6Reserved || !b.NA.Address.Equal(ip6("2001:db8:1::4")) {
		t.Fatalf("the gateway hint: %+v %+v", res, b.NA)
	}
}

// ADR 0040 point 8 (the Grant of DH4-59 for the IPv6 arms): a grant is
// the key's IPv6 arms with the upstream arm (the server's DUID, its
// lifetimes and T1), offered until the instant given, bound by Bind6
// with the client's instants; a grant of the same address to a bound
// arm keeps it bound and moves the upstream arm; a grant of another
// address replaces the arm; an arm the grant does not name is kept;
// the arms, the instance and the upstream arm replay on restore; a
// grant naming nothing is refused.
func TestGrant6RecordsTheUpstreamArmsAndRestores(t *testing.T) {
	r := newRig6(t)
	kea := []byte{0, 2, 0, 0, 0, 1, 'k', 'e', 'a'}
	g := pipeline.Grant6{Server: kea, NetworkInstance: "blue", DNS: []net.IP{ip6("2001:db8::9")},
		NA: &pipeline.Grant6Arm{Address: ip6("2001:db8:9::100"), IAID: 1, DUID: duid1, PreferredUntil: t0.Add(120 * time.Second), ExpiresAt: t0.Add(180 * time.Second), RenewalAt: t0.Add(60 * time.Second), RebindingAt: t0.Add(96 * time.Second)},
		PD: &pipeline.Grant6Arm{Prefix: cidr("2001:db8:900::/56"), IAID: 2, DUID: duid1, PreferredUntil: t0.Add(120 * time.Second), ExpiresAt: t0.Add(180 * time.Second), RenewalAt: t0.Add(60 * time.Second)}}
	b, err := r.a.Grant6(req("ac-1/c1", "v4"), g, hold)
	if err != nil {
		t.Fatal(err)
	}
	if b.NA == nil || b.NA.Bound || !b.NA.Address.Equal(ip6("2001:db8:9::100")) || b.NA.Pool != "" || !b.NA.ReleaseAt.Equal(hold) || !bytes.Equal(b.NA.UpstreamDUID, kea) ||
		!b.NA.UpstreamExpiresAt.Equal(g.NA.ExpiresAt) || !b.NA.UpstreamPreferredUntil.Equal(g.NA.PreferredUntil) || !b.NA.UpstreamRenewalAt.Equal(g.NA.RenewalAt) ||
		b.PD == nil || b.PD.Prefix.String() != "2001:db8:900::/56" || b.NetworkInstance != "blue" || len(b.DNS6) != 1 {
		t.Fatalf("granted %+v %+v %s", b.NA, b.PD, b.NetworkInstance)
	}
	rec := r.records(t)["ac-1/c1"]
	if !bytes.Equal(rec.GetIaNa().GetUpstreamDuid(), kea) || rec.GetIaNa().GetUpstreamPreferredUntil().AsTime() != g.NA.PreferredUntil || rec.GetNetworkInstance() != "blue" || rec.GetIaPd().GetAddress() != "2001:db8:900::/56" {
		t.Fatalf("record %v", rec)
	}
	if _, err := r.a.Bind6("ac-1/c1", true, true, life6); err != nil {
		t.Fatal(err)
	}
	// The same address again: bound stays, the upstream arm moves; the
	// PD alone is granted, the NA is kept.
	g2 := pipeline.Grant6{Server: kea, NetworkInstance: "blue", PD: &pipeline.Grant6Arm{Prefix: cidr("2001:db8:900::/56"), IAID: 2, DUID: duid1, ExpiresAt: t0.Add(400 * time.Second), RenewalAt: t0.Add(200 * time.Second)}}
	b, err = r.a.Grant6(req("ac-1/c1", "v4"), g2, hold)
	if err != nil || !b.PD.Bound || !b.PD.UpstreamExpiresAt.Equal(g2.PD.ExpiresAt) || !b.PD.ExpiresAt.Equal(life6.ExpiresAt) || b.NA == nil || !b.NA.Bound {
		t.Fatalf("regrant %+v %+v %v", b.NA, b.PD, err)
	}
	// Another address: the arm is replaced, offered; the old index goes.
	g3 := pipeline.Grant6{Server: kea, NetworkInstance: "blue", NA: &pipeline.Grant6Arm{Address: ip6("2001:db8:9::101"), IAID: 1, DUID: duid1, ExpiresAt: t0.Add(180 * time.Second)}}
	b, err = r.a.Grant6(req("ac-1/c1", "v4"), g3, hold)
	if err != nil || b.NA.Bound || !b.NA.Address.Equal(ip6("2001:db8:9::101")) || !b.PD.Bound {
		t.Fatalf("moved grant %+v %v", b.NA, err)
	}
	if r.a.held(key6, "2001:db8:9::100") {
		t.Fatal("the replaced address is still indexed")
	}
	if _, err := r.a.Grant6(req("ac-1/c2", "v4"), pipeline.Grant6{}, hold); err == nil || !strings.Contains(err.Error(), "no IA_NA or IA_PD") {
		t.Fatalf("an empty grant: %v", err)
	}
	if _, err := r.a.Grant6(req("ac-1/c2", "v4"), pipeline.Grant6{NA: &pipeline.Grant6Arm{Address: net.ParseIP("10.0.0.1")}}, hold); err == nil {
		t.Fatal("an ipv4 address granted as an IA_NA")
	}
	a2 := New(slog.Default(), r.ds, r.j)
	if n, err := a2.Restore(); err != nil || n != 1 {
		t.Fatalf("restore %d %v", n, err)
	}
	b, _ = a2.Lookup("ac-1/c1")
	if !bytes.Equal(b.PD.UpstreamDUID, kea) || !b.PD.UpstreamRenewalAt.Equal(g2.PD.RenewalAt) || b.NetworkInstance != "blue" || !b.NA.Address.Equal(ip6("2001:db8:9::101")) {
		t.Fatalf("restored %+v %+v", b.NA, b.PD)
	}
	if !a2.held(keyPD, "2001:db8:900::/56") {
		t.Fatal("the restored prefix is not indexed")
	}
}

// The SLAAC lab: lab6 plus a pd-pool of delegated-length 64 named by a
// profile's slaac-pool (issue #205).
const labSLAAC = `{
  "subscriber-management": {
    "pd-pools": {"pd-pool": [{"config": {"name": "slaac", "prefix": "2001:db8:3::/62", "delegated-length": 64}}]},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "ppp", "service-profile": "basic", "ipv4-pool": ["small"], "slaac-pool": ["slaac"], "pd-pool": ["pd"]}},
      {"config": {"name": "pppnoslaac", "service-profile": "basic", "ipv4-pool": ["small"]}}
    ]}
  }
}`

// PP-99 (rfc4862 5.5.3 d): a slaac-pool is a pd-pool of delegated-length
// 64, never the profile's pd-pool too; the ipv6-pool-range verifier
// holds both.
func TestSlaacPoolMustBeAPdPoolOfLength64(t *testing.T) {
	r := newRig6(t)
	if err := commit(t, r.ds, labSLAAC); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, r.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "bad", "service-profile": "basic", "slaac-pool": ["pd"]}}]}}}`); err == nil || !strings.Contains(err.Error(), "a SLAAC prefix is a /64") {
		t.Fatalf("a /57 pool accepted as a slaac-pool: %v", err)
	}
	if err := commit(t, r.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "bad", "service-profile": "basic", "slaac-pool": ["slaac"], "pd-pool": ["slaac"]}}]}}}`); err == nil || !strings.Contains(err.Error(), "one pool cannot serve both") {
		t.Fatalf("one pool as both kinds accepted: %v", err)
	}
}

// PP-99, PP-108, PP-109 and the SLAAC arm's lifecycle: OfferSLAAC hands
// out /64s sequentially from the profile's slaac-pool, a static prefix
// is served inside the pool or standalone, a key with no source gets
// no arm and no error, BindSLAAC binds with zero instants, the arm is
// journaled and restored, an unbound reservation expires at its hold
// and ReleaseArm frees a bound one; the pool's prefixes are shared with
// its PD use so none is handed out twice.
func TestOfferAndBindSlaac(t *testing.T) {
	r := newRig6(t)
	if err := commit(t, r.ds, labSLAAC); err != nil {
		t.Fatal(err)
	}
	a := r.a
	b, err := a.OfferSLAAC(req("ac-1/k1", "ppp"), hold)
	if err != nil || b.SLAAC == nil || b.SLAAC.Bound || b.SLAAC.Prefix.String() != "2001:db8:3::/64" || b.SLAAC.Pool != "slaac" {
		t.Fatalf("first offer %+v %v", b.SLAAC, err)
	}
	if again, _ := a.OfferSLAAC(req("ac-1/k1", "ppp"), hold); again.SLAAC.Prefix.String() != "2001:db8:3::/64" {
		t.Fatalf("a second offer moved the prefix: %+v", again.SLAAC)
	}
	b, err = a.BindSLAAC("ac-1/k1")
	if err != nil || !b.SLAAC.Bound || !b.SLAAC.ReleaseAt.IsZero() || !b.SLAAC.ExpiresAt.IsZero() {
		t.Fatalf("bind %+v %v", b.SLAAC, err)
	}
	if b2, _ := a.OfferSLAAC(req("ac-1/k2", "ppp"), hold); b2.SLAAC.Prefix.String() != "2001:db8:3:1::/64" {
		t.Fatalf("second key %+v", b2.SLAAC)
	}
	static := req("ac-1/k3", "ppp")
	static.SLAACPrefix = cidr("2001:db8:3:2::/64")
	if b3, err := a.OfferSLAAC(static, hold); err != nil || b3.SLAAC.Prefix.String() != "2001:db8:3:2::/64" || b3.SLAAC.Pool != "slaac" {
		t.Fatalf("static inside the pool %+v %v", b3.SLAAC, err)
	}
	if _, err := a.OfferSLAAC(static, hold); err != nil {
		t.Fatalf("the static key's second offer: %v", err)
	}
	held := req("ac-1/k4", "ppp")
	held.SLAACPrefix = cidr("2001:db8:3:2::/64")
	if _, err := a.OfferSLAAC(held, hold); err == nil || !strings.Contains(err.Error(), "held by another") {
		t.Fatalf("a held static prefix offered twice: %v", err)
	}
	notSlash64 := req("ac-1/k5", "ppp")
	notSlash64.SLAACPrefix = cidr("2001:db8:3:4::/60")
	if _, err := a.OfferSLAAC(notSlash64, hold); err == nil || !strings.Contains(err.Error(), "not a /64") {
		t.Fatalf("a /60 accepted as a SLAAC prefix: %v", err)
	}
	outside := req("ac-1/k6", "ppp")
	outside.SLAACPrefix = cidr("2001:db8:9:9::/64")
	if b6, err := a.OfferSLAAC(outside, hold); err != nil || b6.SLAAC.Pool != "" || b6.NetworkInstance != "" {
		t.Fatalf("standalone static prefix %+v %v", b6.SLAAC, err)
	}
	if b7, err := a.OfferSLAAC(req("ac-1/k7", "pppnoslaac"), hold); err != nil || b7.SLAAC != nil {
		t.Fatalf("no source %+v %v", b7, err)
	}
	if _, err := a.BindSLAAC("ac-1/k7"); err == nil {
		t.Fatal("bound a key with no reservation")
	}
	// The pool runs out at four /64s inside the /62 (one static among
	// them), and a PD request on the same pool would see the same
	// prefixes in use.
	if b8, err := a.OfferSLAAC(req("ac-1/k8", "ppp"), hold); err != nil || b8.SLAAC.Prefix.String() != "2001:db8:3:3::/64" {
		t.Fatalf("fourth prefix %+v %v", b8.SLAAC, err)
	}
	if _, err := a.OfferSLAAC(req("ac-1/k9", "ppp"), hold); err == nil || !strings.Contains(err.Error(), "exhausted") {
		t.Fatalf("exhaustion: %v", err)
	}
	// Restore from the journal keeps the bound arm and the reservations.
	fresh := New(slog.Default(), r.ds, r.j)
	if _, err := fresh.Restore(); err != nil {
		t.Fatal(err)
	}
	got, ok := fresh.Lookup("ac-1/k1")
	if !ok || got.SLAAC == nil || !got.SLAAC.Bound || got.SLAAC.Prefix.String() != "2001:db8:3::/64" {
		t.Fatalf("restored %+v", got.SLAAC)
	}
	if _, err := fresh.OfferSLAAC(req("ac-1/k9", "ppp"), hold); err == nil {
		t.Fatal("a restored allocator handed out a held prefix")
	}
	// Expiry frees the unbound reservations at their hold; the bound
	// arm has no instant to expire by; ReleaseArm frees it.
	expired := fresh.Expire(hold.Add(time.Second))
	n := 0
	for _, e := range expired {
		if e.Arm == pipeline.ArmSLAAC {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("%d slaac reservations expired, want 4: %+v", n, expired)
	}
	if got, _ = fresh.Lookup("ac-1/k1"); got.SLAAC == nil {
		t.Fatal("the bound arm expired")
	}
	fresh.ReleaseArm("ac-1/k1", pipeline.ArmSLAAC)
	if got, ok = fresh.Lookup("ac-1/k1"); ok && got.SLAAC != nil {
		t.Fatalf("released arm still held %+v", got)
	}
	if b10, err := fresh.OfferSLAAC(req("ac-1/k10", "ppp"), hold); err != nil || b10.SLAAC == nil {
		t.Fatalf("after the releases %+v %v", b10, err)
	}
}
