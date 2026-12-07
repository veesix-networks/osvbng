// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package mock

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/settings"
)

func TestOpenRefusesUnknownAndMalformedSettings(t *testing.T) {
	if _, err := Open(slog.Default(), settings.Set{"launch": "true"}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "unknown dataplane setting") {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := Open(slog.Default(), settings.Set{"demo-punt": "soon"}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), `setting "demo-punt"`) {
		t.Fatalf("bad duration: %v", err)
	}
	if _, err := Open(slog.Default(), settings.Set{"demo-event": "soon"}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), `setting "demo-event"`) {
		t.Fatalf("bad event duration: %v", err)
	}
	if _, err := Open(slog.Default(), settings.Set{"demo-port": "soon"}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), `setting "demo-port"`) {
		t.Fatalf("bad port duration: %v", err)
	}
}

// The demo event is a keepalive timeout for a session no CP holds,
// reported through the hook the way a driver reports the plugin's;
// without a hook the tick is harmless.
func TestDemoEventsReachTheHook(t *testing.T) {
	events := make(chan *upv1.SessionEvent, 1)
	d, err := Open(slog.Default(), settings.Set{"demo-event": "2ms"}, nil, nil, nil, func(e *upv1.SessionEvent) {
		select {
		case events <- e:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case e := <-events:
		if e.GetSessionId() != "demo" || e.GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
			t.Fatalf("event %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no demo event")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run ended with %v", err)
	}

	quiet, err := Open(slog.Default(), settings.Set{"demo-event": "1ms"}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := quiet.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run without a hook ended with %v", err)
	}
}

// Without demo punts a mock has nothing to do but hold the epoch open
// until ctx ends; each Run is a new dataplane life.
func TestRunReportsAFreshEpochAndWaits(t *testing.T) {
	var epochs []string
	d, err := Open(slog.Default(), settings.Set{}, func(id string) { epochs = append(epochs, id) }, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := d.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if len(epochs) != 2 || epochs[0] == epochs[1] || !strings.HasPrefix(epochs[0], "mock:") {
		t.Fatalf("epochs %v", epochs)
	}
}

func TestDemoPuntsArriveOnTheDriverPuntChannel(t *testing.T) {
	d, err := Open(slog.Default(), settings.Set{"demo-punt": "2ms"}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	var frame *cpriv1.UpFrame
	select {
	case frame = <-d.Punts():
	case <-time.After(5 * time.Second):
		t.Fatal("no demo punt")
	}
	if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_DHCPV4 || frame.GetCircuit().GetVlan().GetPort() != "access0" {
		t.Fatalf("frame %v", frame)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run ended with %v", err)
	}
}

// The demo port flips its link at once and then on the interval, the
// port callback before the group one each time, and the staged status
// follows the flip; without callbacks the tick is harmless.
func TestDemoPortFlipsAndReportsInOrder(t *testing.T) {
	var order []string
	seen := make(chan struct{}, 8)
	d, err := Open(slog.Default(), settings.Set{"demo-port": "2ms"}, nil,
		func() {
			order = append(order, "group")
			select {
			case seen <- struct{}{}:
			default:
			}
		},
		func() { order = append(order, "port") }, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	for i := 0; i < 2; i++ {
		select {
		case <-seen:
		case <-time.After(5 * time.Second):
			t.Fatal("no demo port flip")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run ended with %v", err)
	}
	if len(order) < 4 || order[0] != "port" || order[1] != "group" {
		t.Fatalf("callback order %v", order)
	}
	if ps := d.PortStatuses(); len(ps) != 1 || ps[0].GetPort() != "access0" {
		t.Fatalf("port statuses %v", ps)
	}
	quiet, err := Open(slog.Default(), settings.Set{"demo-port": "1ms"}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := quiet.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quiet run ended with %v", err)
	}
}
