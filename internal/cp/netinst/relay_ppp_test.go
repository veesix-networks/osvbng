// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netinst_test

import (
	"context"
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/l2tp"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// PPR-10 (ADR 0106 point 3, by the rule of ADR 0040 point 11): a
// circuit whose pppoe profile relays its sessions' DHCPv6 puts DHCPV6,
// and DHCPV6 alone, on every uplink of its unnumbered interface's
// instance; a pppoe profile that serves, or one whose ipv6 is
// disabled, puts nothing.
func TestAPppProfileThatRelaysPuntsDhcpv6OnItsInstancesUplinks(t *testing.T) {
	p := &placer{placed: map[string]map[string]*upv1.Entity{}}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(p), access.Registration(p), routing.Registration(p), pipeline.Registration(), ipam.Registration(),
		aaa.Registration(), ipoe.Registration(), ppp.Registration(), pppoe.Registration(), l2tp.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })

	commitJSON(t, comp.Datastore(), `{
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
      {"config": {"id": "lo-def", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/128"]}},
      {"config": {"id": "up-def", "user-plane": "up1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.1.1/24"]}}
    ]}},
    {"config": {"name": "served", "type": "L3VRF"}, "interfaces": {"interface": [
      {"config": {"id": "lo-srv", "type": "LOOPBACK", "ipv4-address": ["10.2.1.1/24"], "ipv6-address": ["2001:db8:2::1/128"]}},
      {"config": {"id": "up-srv", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 20, "ipv4-address": ["10.100.2.1/24"]}}
    ]}},
    {"config": {"name": "off", "type": "L3VRF"}, "interfaces": {"interface": [
      {"config": {"id": "lo-off", "type": "LOOPBACK", "ipv4-address": ["10.3.1.1/24"], "ipv6-address": ["2001:db8:3::1/128"]}},
      {"config": {"id": "up-off", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 30, "ipv4-address": ["10.100.3.1/24"]}}
    ]}}
  ]},
  "subscriber-management": {"pppoe": {"profiles": {"profile": [
    {"config": {"name": "relays", "ac-name": "x"}, "ipv6": {"config": {"enabled": true, "server-duid": "x", "mode": "RELAY", "dhcpv6-server": ["2001:db8:fe::9"]}}},
    {"config": {"name": "serves", "ac-name": "x"}, "ipv6": {"config": {"enabled": true, "server-duid": "x"}}},
    {"config": {"name": "disabled", "ac-name": "x"}, "ipv6": {"config": {"enabled": false, "mode": "PROXY", "dhcpv6-server": ["2001:db8:fe::9"], "client-lease": 600}}}
  ]}}},
  "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]},
    "circuits": {"circuit": [
    {"config": {"id": "ac-relays", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-def", "pppoe-profile": "relays"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}},
    {"config": {"id": "ac-serves", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-srv", "pppoe-profile": "serves"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}]}}},
    {"config": {"id": "ac-disabled", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo-off", "pppoe-profile": "disabled"},
     "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}}
  ]}}
}`)
	waitUntil(t, "the relaying instance's uplink", func() bool {
		def := p.punts("up1", "up-def")
		return len(def) == 1 && def[0] == upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6
	})
	if srv, off := p.punts("up1", "up-srv"), p.punts("up1", "up-off"); len(srv) != 0 || len(off) != 0 {
		t.Fatalf("a serving or disabled profile's instance gained punts: %v %v", srv, off)
	}
	// The serving profile turns PROXY: its instance's uplink follows.
	commitJSON(t, comp.Datastore(), `{"subscriber-management": {"pppoe": {"profiles": {"profile": [
	  {"config": {"name": "serves"}, "ipv6": {"config": {"mode": "PROXY", "dhcpv6-server": ["2001:db8:fe::9"], "client-lease": 600}}}]}}}}`)
	waitUntil(t, "the proxying instance's uplink", func() bool {
		srv := p.punts("up1", "up-srv")
		return len(srv) == 1 && srv[0] == upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6
	})
}
