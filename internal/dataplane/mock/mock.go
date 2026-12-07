// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mock is the dataplane driver that programs nothing. It wraps
// the agent's conformance double so the software-integration rig
// exercises the same interfaces a real dataplane does, including the
// punt path.
package mock

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/agent"
	"github.com/veesix-networks/osvbng/internal/settings"
)

// Driver adds a lifecycle and the demo punt generator to agent.Mock.
// The generator lives here rather than in the agent binary so that
// "emit fake punts" is a property of this dataplane, not a special case
// the agent has to carry.
type Driver struct {
	*agent.Mock

	log          *slog.Logger
	onEpoch      func(identity string)
	onSrgChange  func()
	onPortChange func()
	onEvent      func(*upv1.SessionEvent)
	demoPunt     time.Duration
	demoEvent    time.Duration
	demoPort     time.Duration
	demoFrame    *cpriv1.UpFrame
}

// Open accepts:
//
//	demo-punt=<duration>    emit a fake DHCPv4 discover at this interval
//	demo-event=<duration>   report a fake keepalive timeout at this
//	                        interval, exercising the SessionEvent path
//	                        of the SCi with no dataplane behind it
//	demo-port=<duration>    flip the link of a fake port "access0" at
//	                        this interval, the first flip at once, and
//	                        fire the port and group callbacks in the
//	                        order a driver does (the port first), so
//	                        the status path is exercised with no
//	                        dataplane behind it
func Open(log *slog.Logger, kv settings.Set, onEpoch func(identity string), onSrgChange, onPortChange func(), onEvent func(*upv1.SessionEvent)) (*Driver, error) {
	if err := kv.Check("demo-punt", "demo-event", "demo-port"); err != nil {
		return nil, err
	}
	demo, err := kv.Duration("demo-punt", 0)
	if err != nil {
		return nil, err
	}
	demoEvent, err := kv.Duration("demo-event", 0)
	if err != nil {
		return nil, err
	}
	demoPort, err := kv.Duration("demo-port", 0)
	if err != nil {
		return nil, err
	}

	return &Driver{
		Mock:         agent.NewMock(),
		log:          log,
		onEpoch:      onEpoch,
		onSrgChange:  onSrgChange,
		onPortChange: onPortChange,
		onEvent:      onEvent,
		demoPunt:     demo,
		demoEvent:    demoEvent,
		demoPort:     demoPort,
		demoFrame: &cpriv1.UpFrame{
			Circuit: &cpriv1.CircuitRef{
				Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
					Port: "access0", OuterVlan: 100, InnerVlan: 200,
				}},
			},
			Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
			Payload:  []byte{0x01},
		},
	}, nil
}

// Run emits demo punts if asked, and otherwise just waits: a mock has
// nothing to connect to, but the agent should not have to know that.
func (d *Driver) Run(ctx context.Context) error {
	// A mock is always attached and its state lives in this process,
	// so each Run is one whole epoch with a fresh identity: an agent
	// restart over a mock has nothing to adopt.
	if d.onEpoch != nil {
		d.onEpoch(fmt.Sprintf("mock:%d", time.Now().UnixNano()))
	}
	if d.demoPunt <= 0 && d.demoEvent <= 0 && d.demoPort <= 0 {
		<-ctx.Done()
		return ctx.Err()
	}

	// A disabled generator ticks never: a nil channel blocks forever.
	var punts, events, ports <-chan time.Time
	if d.demoPunt > 0 {
		d.log.Info("mock dataplane emitting demo punts", "interval", d.demoPunt)
		t := time.NewTicker(d.demoPunt)
		defer t.Stop()
		punts = t.C
	}
	if d.demoEvent > 0 {
		d.log.Info("mock dataplane reporting demo session events", "interval", d.demoEvent)
		t := time.NewTicker(d.demoEvent)
		defer t.Stop()
		events = t.C
	}
	up := false
	if d.demoPort > 0 {
		d.log.Info("mock dataplane flipping a demo port link", "interval", d.demoPort)
		d.flipPort(&up)
		t := time.NewTicker(d.demoPort)
		defer t.Stop()
		ports = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-punts:
			d.PuntFrame(d.demoFrame)
		case <-ports:
			d.flipPort(&up)
		case <-events:
			if d.onEvent != nil {
				d.onEvent(&upv1.SessionEvent{SessionId: "demo", Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT,
					Detail: "mock dataplane demo event", UpLocalTimeNs: uint64(time.Now().UnixNano())})
			}
		}
	}
}

// flipPort toggles the demo port's link and reports it the way a
// driver does: the port callback before the group one (TR-459 R-117;
// 4.4.7 has a member notify the CP before it acts on its port).
func (d *Driver) flipPort(up *bool) {
	*up = !*up
	d.SetPortStatuses([]*upv1.PortStatus{{Port: "access0", LinkUp: *up}})
	if d.onPortChange != nil {
		d.onPortChange()
	}
	if d.onSrgChange != nil {
		d.onSrgChange()
	}
}
