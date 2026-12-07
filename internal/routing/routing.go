// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package routing selects and constructs the UP's routing driver (ADR
// 0038 point 3), the way internal/dataplane selects the dataplane: the
// agent drives an agent.Routing and never learns which stack is under
// it. A routing stack is independent of the dataplane (research/
// routing.md, rule 9 question 3: a non-FRR UP that still runs VPP
// swaps this driver, not the dataplane's).
package routing

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/agent"
	"github.com/veesix-networks/osvbng/internal/routing/frr"
	"github.com/veesix-networks/osvbng/internal/settings"
)

// Driver is a routing stack the agent can drive, with the lifecycle of
// whatever it watches (the kernel RIB for FRR).
type Driver interface {
	agent.Routing
	// Run returns when ctx ends or the watch breaks; the caller
	// retries.
	Run(ctx context.Context) error
}

// Open builds the named driver from "k=v,k=v" settings; "none" is a UP
// with no routing stack, which advertises no protocol and so receives
// no routing entity (nil, nil). onChange fires when a group's prefix
// condition or an instance's connectivity changed, so the agent
// reports at once (R-36, R-119).
//
// frr keys: conf (the integrated frr.conf), vtysh, reload
// (frr-reload.py), netns (the dataplane namespace). mock keys:
// demo-daemons (see mock).
func Open(log *slog.Logger, name, config string, onChange func()) (Driver, error) {
	kv, err := settings.Parse(config)
	if err != nil {
		return nil, err
	}
	switch name {
	case "none":
		return nil, kv.Check()
	case "mock":
		if err := kv.Check("demo-daemons"); err != nil {
			return nil, err
		}
		every, err := kv.Duration("demo-daemons", 0)
		if err != nil {
			return nil, err
		}
		m := newMock()
		m.onChange, m.demoDaemons = onChange, every
		if every > 0 {
			// bgpd starts down, as a Hello sent during its restart
			// sees it.
			m.setBGP(false)
		}
		return m, nil
	case "frr":
		if err := kv.Check("conf", "vtysh", "reload", "netns"); err != nil {
			return nil, err
		}
		cfg := frr.DefaultConfig()
		cfg.ConfPath = kv.String("conf", cfg.ConfPath)
		cfg.Vtysh = kv.String("vtysh", cfg.Vtysh)
		cfg.Reload = kv.String("reload", cfg.Reload)
		cfg.Netns = kv.String("netns", cfg.Netns)
		return frr.New(log, cfg, onChange), nil
	default:
		return nil, fmt.Errorf("unknown routing stack %q (none, mock, frr)", name)
	}
}

// mock is the compose rig's stack: it holds what the agent hands it and
// advertises every protocol, so the rig places the routing entities.
// With demo-daemons=<duration> it starts with BGP down, then restores
// and drops it at that interval and calls back each time, a daemon
// restarting as watchfrr does it, so the agent's re-association on a
// protocol its Hello left out runs with no stack behind it.
type mock struct {
	*agent.MockRouting
	onChange    func()
	demoDaemons time.Duration
	bgp         bool
}

var mockProtocols = []upv1.RoutingProtocol{
	upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC, upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP,
	upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPFV3,
	upv1.RoutingProtocol_ROUTING_PROTOCOL_ISIS, upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP}

func newMock() *mock {
	m := &mock{MockRouting: agent.NewMockRouting()}
	m.setBGP(true)
	return m
}

func (m *mock) setBGP(on bool) {
	m.bgp = on
	protos := slices.Clone(mockProtocols)
	if !on {
		protos = slices.DeleteFunc(protos, func(p upv1.RoutingProtocol) bool {
			return p == upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP
		})
	}
	m.SetProtocols(protos)
}

// Run reports once, as a real stack's watch does after its first
// listing, then waits, toggling BGP under demo-daemons.
func (m *mock) Run(ctx context.Context) error {
	m.report()
	var ticks <-chan time.Time
	if m.demoDaemons > 0 {
		t := time.NewTicker(m.demoDaemons)
		defer t.Stop()
		ticks = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			m.setBGP(!m.bgp)
			m.report()
		}
	}
}

func (m *mock) report() {
	if m.onChange != nil {
		m.onChange()
	}
}
