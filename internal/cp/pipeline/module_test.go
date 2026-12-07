// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/system"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// productModules is every module the CP loads, in main's order.
func productModules() []config.Module {
	return append(config.BaseModules(), system.Module, userplanes.Module, netinst.Module, access.Module,
		routing.PolicyModule, routing.Module, pipeline.Module, ipam.Module, aaa.Module, ipoe.Module)
}

// A second access protocol is one new module: its identity, its
// profile list, its binding on the circuit and its session state, all
// by augment of the fixed roots, loading under the conventions with
// no existing module changed (ADR 0030, YM-20). The stand-in is shaped
// as the step 4 PPPoE module will be (its identity, a profile with the
// MRU, the binding, the session id on the session); when the real
// osvbng-pppoe lands it replaces this literal and the test keeps proving
// the same thing against it.
func TestASecondProtocolIsOneAugmentingModule(t *testing.T) {
	pppoe := `module osvbng-pppoe { yang-version 1.1; namespace "urn:v6n:osvbng:pppoe"; prefix osvbng-pppoe;
	  import osvbng-types { prefix vt; } import osvbng-extensions { prefix osvbng; }
	  import osvbng-access { prefix osvbng-access; } import osvbng-subscriber-management { prefix osvbng-sm; }
	  organization "t"; contact "t"; description "PPPoE as a test stand-in (rfc2516)."; osvbng:version "0.1.0";
	  revision 2026-10-17 { description "t"; reference "t"; }
	  identity PPPOE { base osvbng-sm:ACCESS_PROTOCOL; description "PPP over Ethernet."; }
	  grouping profile-config { description "p"; leaf name { type vt:name; description "n"; } leaf mru { type uint16; description "The PPP MRU."; } }
	  grouping binding { description "b"; leaf pppoe-profile { type leafref { path "/osvbng-sm:subscriber-management/osvbng-pppoe:pppoe/osvbng-pppoe:profiles/osvbng-pppoe:profile/osvbng-pppoe:config/osvbng-pppoe:name"; } description "the profile"; } }
	  augment "/osvbng-sm:subscriber-management" { description "a"; container pppoe { description "s"; container profiles { description "p"; list profile { key "name"; description "p";
	    leaf name { type leafref { path "../config/name"; } description "n"; }
	    container config { description "c"; uses profile-config; } container state { config false; description "s"; uses profile-config; } } } } }
	  augment "/osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit/osvbng-access:config" { description "b"; uses binding; }
	  augment "/osvbng-access:access/osvbng-access:circuits/osvbng-access:circuit/osvbng-access:state" { description "b"; uses binding; }
	  augment "/osvbng-sm:subscriber-management/osvbng-sm:subscribers/osvbng-sm:subscriber/osvbng-sm:state" { description "s"; container pppoe { description "s"; leaf session-id { type uint16; description "The PPPoE session id (rfc2516 5.4)."; } } } }`
	mods := append(productModules(), config.Module{Name: "osvbng-pppoe", YANG: pppoe})
	s, err := config.Load(mods, config.WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/access/circuits/circuit[id=ac-1]/config/pppoe-profile",
		"/subscriber-management/pppoe/profiles/profile[name=p]/config/mru",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/pppoe/session-id",
	} {
		if _, err := s.Resolve(config.MustParsePath(p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// The subscriber profile is the protocol-neutral hub: the circuit binds
// one, and the aaa and ipam modules add their selection to it by
// augment, so a PPPoE and an IPoE session on one circuit share who
// admits them, what they get and where their address comes from.
func TestSubscriberProfileIsTheProtocolNeutralHub(t *testing.T) {
	s, err := config.Load(productModules(), config.WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/access/circuits/circuit[id=ac-1]/config/subscriber-profile",
		"/subscriber-management/subscriber-profiles/subscriber-profile[name=p]/config/service-profile",
		"/subscriber-management/subscriber-profiles/subscriber-profile[name=p]/config/aaa-policy",
		"/subscriber-management/subscriber-profiles/subscriber-profile[name=p]/config/ipv4-pool",
		"/subscriber-management/ipv4-pools/ipv4-pool[name=p]/config/dns-server",
	} {
		if _, err := s.Resolve(config.MustParsePath(p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"aaa-policy", "service-profile", "ipv4-pool", "dns-server"} {
		if _, err := s.Resolve(config.MustParsePath("/subscriber-management/ipoe/profiles/profile[name=p]/config/" + p)); err == nil {
			t.Errorf("the dhcpv4 profile carries %s, which is subscriber-generic", p)
		}
	}
}

// The subscribers tree is state the journal fills, never
// configuration: it names the session's group and forwarding member
// (TR-459 4.4, rule 10, YM-22), carries the lease and the protocol
// evidence by augment, and refuses a write.
func TestSubscriberStateCarriesTheResilienceGroup(t *testing.T) {
	s, err := config.Load(productModules(), config.WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/subscriber-management/subscribers/subscriber[id=s1]/state/subscriber-profile",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/resilience-group",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/forwarding-member",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/circuit",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/counters/in-octets",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/ipv4-lease/expires-at",
		"/subscriber-management/subscribers/subscriber[id=s1]/state/dhcpv4/agent-circuit-id",
	} {
		e, err := s.Resolve(config.MustParsePath(p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if s.IsConfig(e) {
			t.Errorf("%s is configuration", p)
		}
	}
	tree := config.NewTree(s)
	err = tree.SetLexical(config.MustParsePath("/subscriber-management/subscribers/subscriber[id=s1]/state/circuit"), "ac-1")
	if err == nil || !strings.Contains(err.Error(), "state, not configuration") {
		t.Fatalf("write to the subscribers tree accepted: %v", err)
	}
}

// noPlacer satisfies the access and network-instances reconcilers,
// loaded for their modules (the root augments the circuit) and never
// driven.
type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

// A service profile is captured at admission, so changing one needs
// no acknowledgement: the commit goes through as hitless.
func TestServiceProfileChangesAreHitless(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), pipeline.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	for _, js := range []string{
		`{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "res", "session-timeout": 86400}}]}}}`,
		`{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "res", "session-timeout": 3600, "install-timing": "IMMEDIATE"}}]}}}`,
	} {
		v, err := config.DecodeJSON([]byte(js))
		if err != nil {
			t.Fatal(err)
		}
		_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
			return tree.MergeJSON(config.Path{}, v, false)
		})
		if err != nil {
			t.Fatalf("hitless commit refused: %v", err)
		}
	}
}
