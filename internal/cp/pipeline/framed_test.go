// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// testPools stands in for the ipam module, which this package cannot
// import: the pool lists with the leaves the cover rule reads (prefix,
// instance, group) and the profile's pool names.
const testPools = `module osvbng-test-pools { yang-version 1.1; namespace "urn:v6n:osvbng:test-pools"; prefix osvbng-tpl;
  import osvbng-extensions { prefix osvbng; } import osvbng-subscriber-management { prefix osvbng-sm; }
  organization "t"; contact "t"; description "The pools for the core's cover rule tests."; osvbng:version "0.1.0";
  revision 2026-11-11 { description "t"; reference "t"; }
  grouping pool { description "t";
    leaf name { type string; description "t"; } leaf prefix { type string; description "t"; }
    leaf network-instance { type string; description "t"; } leaf resilience-group { type string; description "t"; } }
  augment "/osvbng-sm:subscriber-management" { description "t";
    container ipv4-pools { description "t"; list ipv4-pool { key "name"; description "t";
      leaf name { type leafref { path "../config/name"; } description "t"; }
      container config { description "t"; uses pool; } container state { config false; description "t"; uses pool; } } }
    container pd-pools { description "t"; list pd-pool { key "name"; description "t";
      leaf name { type leafref { path "../config/name"; } description "t"; }
      container config { description "t"; uses pool; } container state { config false; description "t"; uses pool; } } }
  }
  augment "/osvbng-sm:subscriber-management/osvbng-sm:subscriber-profiles/osvbng-sm:subscriber-profile/osvbng-sm:config" { description "t";
    leaf-list ipv4-pool { type string; description "t"; } leaf-list pd-pool { type string; description "t"; }
  }
  augment "/osvbng-sm:subscriber-management/osvbng-sm:subscriber-profiles/osvbng-sm:subscriber-profile/osvbng-sm:state" { description "t";
    leaf-list ipv4-pool { type string; description "t"; } leaf-list pd-pool { type string; description "t"; }
  } }`

// framedDocument: a default instance and a VRF; three pools bound to
// srg-1 (one of them in the VRF) and one bound to nothing; the homes
// profile drawing from the homes pool and the pd pool.
const framedDocument = `{
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}},
    {"config": {"name": "vrf-1", "type": "L3VRF"}}]},
  "subscriber-management": {
    "ipv4-pools": {"ipv4-pool": [
      {"name": "homes", "config": {"name": "homes", "prefix": "10.1.1.0/24", "resilience-group": "srg-1"}},
      {"name": "routed", "config": {"name": "routed", "prefix": "10.1.3.0/24", "network-instance": "default", "resilience-group": "srg-1"}},
      {"name": "vrf-pool", "config": {"name": "vrf-pool", "prefix": "10.2.0.0/16", "network-instance": "vrf-1", "resilience-group": "srg-1"}},
      {"name": "loose", "config": {"name": "loose", "prefix": "198.51.100.0/24"}}]},
    "pd-pools": {"pd-pool": [{"name": "pd", "config": {"name": "pd", "prefix": "2001:db8:100::/40", "resilience-group": "srg-1"}}]},
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "ipv4-pool": ["homes"], "pd-pool": ["pd"]}}]}
  }
}`

// framedRig is the group rig over the test pools: ac-g on srg-1 with
// the three advertised prefixes, ac-1 on no group.
func framedRig(t *testing.T) (*rig, *pppoeFrontend) {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), Registration(), qos.Registration(noPlacer{}),
		config.Registration{Component: "test-protocols", Modules: []config.Module{{Name: "osvbng-test-protocols", YANG: protocolIdentities}}},
		config.Registration{Component: "test-pools", Modules: []config.Module{{Name: "osvbng-test-pools", YANG: testPools}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	commit(t, comp.Datastore(), document)
	commit(t, comp.Datastore(), groupDocument)
	commit(t, comp.Datastore(), framedDocument)
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	redis := miniredis.RunT(t)
	r := rigOver(t, comp.Datastore(), j, redis.Addr())
	fe := &pppoeFrontend{}
	r.p.Register(fe)
	return r, fe
}

func (r *rig) admitOn(t *testing.T, fe *pppoeFrontend, acID, key string, res AuthResult) (*FrameContext, *Admission, error) {
	t.Helper()
	r.auth.res = res
	r.p.HandlePunt("up1", pppoePunt(acID))
	f := fe.fctx
	adm, err := f.Admit(key, key[len(key)-17:], Evidence{}, Credentials{})
	return f, adm, err
}

// FR-8 (ADR 0038 point 4): a framed route inside a prefix a pool bound
// to the circuit's group advertises, in the instance the session's
// pool is routed in, is admitted and reaches the entity; the Accept's
// own pool decides the instance ahead of the profile's (RAD-62).
func TestFramedRouteCoveredByTheGroupsPrefix(t *testing.T) {
	r, fe := framedRig(t)
	f, adm, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:21", AuthResult{FramedRoutes: []string{"10.1.3.0/26", "2001:db8:100:aa00::/56"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 21), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	e := r.store.entities[len(r.store.entities)-1].GetPppoeSession()
	if got := e.GetAddressing().GetFramedRoutes(); len(got) != 2 || got[0] != "10.1.3.0/26" || got[1] != "2001:db8:100:aa00::/56" {
		t.Fatalf("entity routes %v", got)
	}
	// The VRF's aggregate covers a route of a session drawing from the
	// VRF's pool.
	if _, _, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:22", AuthResult{IPv4Pool: "vrf-pool", FramedRoutes: []string{"10.2.9.0/24"}}); err != nil {
		t.Fatal(err)
	}
	if n := r.p.counted()["framed-routes-refused"]; n != 0 {
		t.Fatalf("refused %d", n)
	}
}

// FR-8: a route no advertised prefix of the group covers in the
// session's instance refuses the admission by name, counted: outside
// every aggregate; inside an aggregate of another instance; inside a
// pool bound to no group; on a circuit in no group at all.
func TestFramedRouteUncoveredRefuses(t *testing.T) {
	r, fe := framedRig(t)
	cases := []struct{ ac, route, pool, want string }{
		{"ac-g", "192.0.2.0/24", "", "covered by no advertised prefix of group srg-1 in the default instance"},
		{"ac-g", "10.2.9.0/24", "", "covered by no advertised prefix of group srg-1 in the default instance"},
		{"ac-g", "10.1.3.0/26", "vrf-pool", "in vrf-1"},
		{"ac-g", "198.51.100.0/25", "", "covered by no advertised prefix"},
		{"ac-g", "2001:db8:200::/48", "", "covered by no advertised prefix"},
		{"ac-1", "10.1.3.0/26", "", "circuit ac-1 is in no resilience group"},
		{"ac-g", "bad", "", `framed route "bad"`},
	}
	for i, c := range cases {
		_, _, err := r.admitOn(t, fe, c.ac, c.ac+"/02:00:00:00:00:3"+string(rune('0'+i)), AuthResult{IPv4Pool: c.pool, FramedRoutes: []string{c.route}})
		named := strings.Contains(err.Error(), "framed route "+c.route) || c.route == "bad"
		if err == nil || !strings.Contains(err.Error(), c.want) || !named {
			t.Fatalf("%s on %s: %v, want %q", c.route, c.ac, err, c.want)
		}
	}
	if n := r.p.counted()["framed-routes-refused"]; n != uint64(len(cases)) {
		t.Fatalf("refused %d, want %d", n, len(cases))
	}
	if _, live := r.p.admissions["ac-g/02:00:00:00:00:30"]; live {
		t.Fatal("the refused admission stayed on record")
	}
	// A profile with no pool and an Accept naming none: the default
	// instance, where the aggregate of a plain deployment lives.
	v := r.p.view()
	if got := v.sessionInstance("nobody", "srg-1", &AuthResult{}, false); got != "" {
		t.Fatalf("instance %q", got)
	}
	if got := v.sessionInstance("homes", "srg-1", &AuthResult{IPv6Pool: "vrf-pool"}, true); got != "vrf-1" {
		t.Fatalf("instance %q", got)
	}
}

// FR-13 (ADR 0118): a group with subscriber-routes set hands its
// sessions' routes to the members' routing stacks, so a framed route
// no prefix of the group covers is admitted there, in either family;
// the one-owner rule (FR-12) still holds; a circuit in no group has no
// setting and is refused as before.
func TestFramedRouteUncoveredAcceptedWithSubscriberRoutes(t *testing.T) {
	r, fe := framedRig(t)
	if _, _, err := r.admitOn(t, fe, "ac-g", "ac-g/02:00:00:00:00:51", AuthResult{FramedRoutes: []string{"192.0.2.64/29"}}); err == nil {
		t.Fatal("an uncovered route admitted with the setting off")
	}
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "subscriber-routes": true}}]}}}`)
	const a, b = "ac-g/02:00:00:00:00:52", "ac-g/02:00:00:00:00:53"
	res := AuthResult{FramedRoutes: []string{"192.0.2.64/29", "2001:db8:200::/48"}}
	res.SetFramedRouteTag("192.0.2.64/29", 100)
	f, adm, err := r.admitOn(t, fe, "ac-g", a, res)
	if err != nil {
		t.Fatalf("uncovered routes in a group with subscriber routes: %v", err)
	}
	if adm.FramedRouteTags["192.0.2.64/29"] != 100 {
		t.Fatalf("tags %v", adm.FramedRouteTags)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 52), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	// The record keeps the tag, so a restored CP renders the same entity.
	if sc, ok := f.Context(a); !ok || sc.GetFramedRouteTags()["192.0.2.64/29"] != 100 {
		t.Fatalf("record tags %v", sc.GetFramedRouteTags())
	}
	if _, _, err := r.admitOn(t, fe, "ac-g", b, AuthResult{FramedRoutes: []string{"192.0.2.64/29"}}); err == nil || !strings.Contains(err.Error(), "is held by session") {
		t.Fatalf("a held route admitted for another subscriber: %v", err)
	}
	if _, _, err := r.admitOn(t, fe, "ac-1", "ac-1/02:00:00:00:00:54", AuthResult{FramedRoutes: []string{"192.0.2.128/29"}}); err == nil || !strings.Contains(err.Error(), "in no resilience group") {
		t.Fatalf("a circuit in no group: %v", err)
	}
}

// FR-12: a framed route a live session holds refuses another
// subscriber's; the same key re-admitted keeps its own.
func TestFramedRouteHeldByAnotherSessionRefuses(t *testing.T) {
	r, fe := framedRig(t)
	const a, b = "ac-g/02:00:00:00:00:41", "ac-g/02:00:00:00:00:42"
	f, adm, err := r.admitOn(t, fe, "ac-g", a, AuthResult{FramedRoutes: []string{"10.1.3.0/26"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 41), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	_, _, err = r.admitOn(t, fe, "ac-g", b, AuthResult{FramedRoutes: []string{"10.1.3.0/26"}})
	if err == nil || !strings.Contains(err.Error(), "framed route 10.1.3.0/26 is held by session "+SessionID(a)) {
		t.Fatalf("held route admitted: %v", err)
	}
	if _, _, err := r.admitOn(t, fe, "ac-g", b, AuthResult{FramedRoutes: []string{"10.1.3.64/26"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.admitOn(t, fe, "ac-g", a, AuthResult{FramedRoutes: []string{"10.1.3.0/26"}}); err != nil {
		t.Fatalf("the holder's own re-admission refused: %v", err)
	}
	if n := r.p.counted()["framed-routes-refused"]; n != 1 {
		t.Fatalf("refused %d", n)
	}
}
