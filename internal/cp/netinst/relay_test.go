// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netinst_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// An external test package: the relaying set is read from the ipoe
// and access modules' leaves, which the netinst package must never
// import (access imports netinst), so the schema here is assembled as
// main assembles it.

type placer struct {
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
}

func (p *placer) PlacedEntities(up string) []*upv1.Entity {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range p.placed[up] {
		out = append(out, e)
	}
	return out
}

func (p *placer) PlacedUPs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for up := range p.placed {
		if up != "" {
			out = append(out, up)
		}
	}
	return out
}

func (p *placer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.placed[up] == nil {
		p.placed[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		t, id, _ := contract.EntityKey(e)
		p.placed[up][t+"/"+id] = e
	}
	for _, d := range dels {
		delete(p.placed[up], d.GetEntityType()+"/"+d.GetEntityId())
	}
	return 1, nil
}

func (p *placer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

func (p *placer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }

func (p *placer) has(up, id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.placed[up]["core_interface/"+id] != nil
}

func (p *placer) punts(up, id string) []upv1.PuntProtocol {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.placed[up]["core_interface/"+id]
	if e == nil {
		return nil
	}
	return e.GetCoreInterface().GetPuntProtocols()
}

const relayDoc = `{
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
      {"config": {"id": "lo-def", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
      {"config": {"id": "up-def", "user-plane": "up1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}}
    ]}},
    {"config": {"name": "served", "type": "L3VRF"}, "interfaces": {"interface": [
      {"config": {"id": "lo-srv", "type": "LOOPBACK", "ipv4-address": ["10.2.1.1/24"]}},
      {"config": {"id": "up-srv", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 20, "ipv4-address": ["10.100.2.1/24"]}}
    ]}},
    {"config": {"name": "bare", "type": "L3VRF"}, "interfaces": {"interface": [
      {"config": {"id": "lo-bare", "type": "LOOPBACK", "ipv4-address": ["10.3.1.1/24"]}},
      {"config": {"id": "up-bare", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 30, "ipv4-address": ["10.100.3.1/24"]}}
    ]}}
  ]},
  "subscriber-management": {"ipoe": {"profiles": {"profile": [
    {"config": {"name": "relay", "mode": "RELAY"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}, "servers": {"server": [{"config": {"address": "10.9.9.9"}}]}}},
    {"config": {"name": "serve", "mode": "SERVER"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}}}
  ]}}},
  "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]},
    "circuits": {"circuit": [
    {"config": {"id": "ac-relayed", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-def", "ipoe-profile": "relay"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}},
    {"config": {"id": "ac-served", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-srv", "ipoe-profile": "serve"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}},
    {"config": {"id": "ac-unbound", "punt-protocol": ["DHCPV4"], "unnumbered-interface": "lo-bare"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}}
  ]}}
}`

func startAll(t *testing.T) (*config.Component, *placer) {
	t.Helper()
	p := &placer{placed: map[string]map[string]*upv1.Entity{}}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(p), access.Registration(p), pipeline.Registration(), ipoe.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp, p
}

func commitJSON(t *testing.T, ds *config.Datastore, js string) {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ADR 0039 point 3 (TR-459 R-55, R-56): DHCPV4 is redirected from
// every uplink of an instance in which a circuit is bound to a RELAY
// or PROXY profile, never from a loopback, never from an instance
// whose circuits are served or bound to nothing; a mode change moves
// the rule as an upsert.
func TestRelayPuntsOnlyTheUplinksOfRelayingInstances(t *testing.T) {
	comp, p := startAll(t)
	commitJSON(t, comp.Datastore(), relayDoc)
	// The network-instances component's own placements, not the whole
	// datastore's convergence: the access reconciler also runs here and
	// reads a pools subtree the ipam module alone defines.
	waitUntil(t, "placements", func() bool {
		return len(p.punts("up1", "up-def")) == 1 && p.has("up1", "up-bare")
	})
	dhcp := []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4}
	cases := []struct {
		up, id string
		want   []upv1.PuntProtocol
	}{
		{"up1", "up-def", dhcp},
		{"", "lo-def", nil},
		{"up1", "up-srv", nil},
		{"", "lo-srv", nil},
		{"up1", "up-bare", nil},
		{"", "lo-bare", nil},
	}
	for _, tc := range cases {
		if got := p.punts(tc.up, tc.id); len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
			t.Fatalf("%s punts %v, want %v", tc.id, got, tc.want)
		}
	}

	// The served instance's profile turns PROXY: its uplink gains the
	// rule; the default instance's circuit turns SERVER: its uplink
	// loses it.
	flip, err := config.DecodeJSON([]byte(`{"subscriber-management": {"ipoe": {"profiles": {"profile": [
	  {"config": {"name": "relay", "mode": "SERVER"}},
	  {"config": {"name": "serve", "mode": "PROXY"}, "ipv4": {"config": {"client-lease": 120}, "servers": {"server": [{"config": {"address": "10.9.9.9"}}]}}}
	]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		// A merge leaves a list alone; the servers a SERVER profile may
		// not name are deleted in the same transaction.
		if err := tree.Delete(config.MustParsePath("/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers")); err != nil {
			return err
		}
		return tree.MergeJSON(config.Path{}, flip, false)
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the rule moved", func() bool {
		return len(p.punts("up1", "up-srv")) == 1 && len(p.punts("up1", "up-def")) == 0
	})
	if got := p.punts("", "lo-srv"); len(got) != 0 {
		t.Fatalf("loopback gained punts %v", got)
	}
}

// ADR 0040 point 11 (TR-459 R-55, R-56, 6.2.4: one redirect per
// instance for both families): the redirect is per family. A RELAY
// profile serving IPv6 alone puts DHCPV6 on its instance's uplink;
// one serving both puts both on the one entity; a profile whose ipv6
// is disabled puts none for it.
func TestRelay6PuntsOnlyTheUplinksOfRelayingInstances(t *testing.T) {
	comp, p := startAll(t)
	commitJSON(t, comp.Datastore(), relayDoc)
	waitUntil(t, "placements", func() bool { return len(p.punts("up1", "up-def")) == 1 })
	// The served instance's profile turns RELAY for IPv6 alone (its
	// ipv4 disabled); the default instance's profile serves both.
	commitJSON(t, comp.Datastore(), `{"network-instances": {"network-instance": [
	  {"config": {"name": "default"}, "interfaces": {"interface": [{"config": {"id": "lo-def", "ipv6-address": ["2001:db8:1::1/64"]}}]}},
	  {"config": {"name": "served"}, "interfaces": {"interface": [{"config": {"id": "lo-srv", "ipv6-address": ["2001:db8:2::1/64"]}}]}}]},
	  "subscriber-management": {"ipoe": {"profiles": {"profile": [
	  {"config": {"name": "relay", "mode": "RELAY"}, "ipv6": {"config": {"enabled": true, "server-duid": "x"}, "servers": {"server": [{"config": {"address": "2001:db8:fe::9"}}]}}},
	  {"config": {"name": "serve", "mode": "RELAY"}, "ipv4": {"config": {"enabled": false}}, "ipv6": {"config": {"enabled": true, "server-duid": "x"}, "servers": {"server": [{"config": {"address": "2001:db8:fe::9"}}]}}}
	]}}},
	  "access": {"circuits": {"circuit": [
	  {"config": {"id": "ac-relayed", "punt-protocol": ["DHCPV4", "DHCPV6"]}},
	  {"config": {"id": "ac-served", "punt-protocol": ["DHCPV4", "DHCPV6"]}}
	]}}}`)
	both := []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6}
	waitUntil(t, "the per-family rules", func() bool {
		def, srv := p.punts("up1", "up-def"), p.punts("up1", "up-srv")
		return len(def) == 2 && def[0] == both[0] && def[1] == both[1] && len(srv) == 1 && srv[0] == upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6
	})
	if got := p.punts("up1", "up-bare"); len(got) != 0 {
		t.Fatalf("the bare instance gained punts %v", got)
	}
}
