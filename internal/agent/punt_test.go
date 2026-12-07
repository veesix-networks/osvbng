// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cpri"
)

// The punt leg end to end as cmd/osvbng-up wires it: driver channel to
// CPRi client to CP, and the injected frame back down into the same
// driver. Nothing in the path handles a punt transport, which is the
// whole point of the boundary (up-contract.md).
func TestDriverPuntsReachCpAndInjectsReturnToDriver(t *testing.T) {
	var (
		mu    sync.Mutex
		punts []*cpriv1.UpFrame
	)
	srv := cpri.NewServer(slog.Default(), func(logicalUP string, f *cpriv1.UpFrame) {
		mu.Lock()
		defer mu.Unlock()
		punts = append(punts, f)
	})

	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	srv.Register(g)
	go g.Serve(lis)
	defer g.Stop()

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	dp := NewMock()
	client := cpri.NewClient(slog.Default(), "up-test", dp.Punts(), dp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, conn) }()

	if !dp.PuntFrame(&cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port: "access0", OuterVlan: 100, InnerVlan: 200,
			}},
		},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  []byte{0x01, 0x02},
	}) {
		t.Fatal("driver punt buffer full on first frame")
	}

	waitFor(t, "driver punt at CP handler", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(punts) == 1 &&
			punts[0].GetProtocol() == cpriv1.Protocol_PROTOCOL_DHCPV4 &&
			punts[0].GetCircuit().GetVlan().GetOuterVlan() == 100
	})

	if err := srv.Inject("up-test", &cpriv1.CpFrame{
		Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{
			AcId:    "ac-1",
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}},
		}},
		Payload: []byte{0x03},
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "inject at driver", func() bool { return len(dp.Injected()) == 1 })
	if got := dp.Injected()[0].GetCircuit().GetAcId(); got != "ac-1" {
		t.Fatalf("injected ac = %q, want ac-1", got)
	}

	cancel()
	<-done
}

// A driver sheds rather than blocking: the punt path must never
// backpressure the dataplane (ADR 0010).
func TestMockPuntShedsWhenFull(t *testing.T) {
	dp := NewMock()
	full := false
	for i := 0; i < cap(dp.punts)+1; i++ {
		if !dp.PuntFrame(&cpriv1.UpFrame{}) {
			full = true
			break
		}
	}
	if !full {
		t.Fatal("punt buffer accepted more frames than its capacity")
	}
}
