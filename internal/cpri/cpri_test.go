// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cpri

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

type recordingSink struct {
	mu     sync.Mutex
	frames []*cpriv1.CpFrame
}

func (r *recordingSink) Inject(f *cpriv1.CpFrame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, f)
	return nil
}

func (r *recordingSink) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.frames)
}

func TestPuntAndInjectRoundTrip(t *testing.T) {
	var (
		mu    sync.Mutex
		punts []*cpriv1.UpFrame
	)
	srv := NewServer(slog.Default(), func(logicalUP string, f *cpriv1.UpFrame) {
		if logicalUP != "up-test" {
			t.Errorf("wrong logical up %q", logicalUP)
		}
		mu.Lock()
		punts = append(punts, f)
		mu.Unlock()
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

	sink := &recordingSink{}
	punted := make(chan *cpriv1.UpFrame, 1)
	client := NewClient(slog.Default(), "up-test", punted, sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, conn) }()

	punted <- (&cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{
			Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
				Port: "access0", OuterVlan: 100, InnerVlan: 200,
			}},
		},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  []byte{0x01, 0x02},
	})

	waitFor(t, "punt at CP handler", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(punts) == 1 && punts[0].GetProtocol() == cpriv1.Protocol_PROTOCOL_DHCPV4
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
	waitFor(t, "inject at UP sink", func() bool { return sink.count() == 1 })

	if err := srv.Inject("up-unknown", &cpriv1.CpFrame{}); err == nil {
		t.Fatal("expected error injecting to unknown logical up")
	}

	cancel()
	<-done
}

func TestDropQueueShedsOldest(t *testing.T) {
	var drops atomic.Uint64
	q := newDropQueue[int](2, &drops)
	q.push(1)
	q.push(2)
	q.push(3)
	if n := drops.Load(); n != 1 {
		t.Fatalf("drops = %d, want 1", n)
	}
	if got := <-q.out(); got != 2 {
		t.Fatalf("head = %d, want 2 (oldest shed)", got)
	}
	if got := <-q.out(); got != 3 {
		t.Fatalf("next = %d, want 3", got)
	}
}

// ADR 0010 (CPRi discipline): the send queue toward a UP holds
// sendQueue frames while its stream takes none, sheds the oldest of
// any more, and the server counts what it shed past the stream's end.
func TestServerCountsTheFramesItsSendQueueShed(t *testing.T) {
	srv := NewServer(slog.Default(), func(string, *cpriv1.UpFrame) {})
	conn := &serverConn{out: newDropQueue[*cpriv1.CpFrame](sendQueue, &srv.dropped), cancel: func() {}}
	srv.conns["up-test"] = conn
	for i := 0; i < sendQueue+3; i++ {
		if err := srv.Inject("up-test", &cpriv1.CpFrame{Payload: []byte{byte(i), byte(i >> 8)}}); err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.Dropped(); n != 3 {
		t.Fatalf("dropped = %d, want 3", n)
	}
	// The oldest three went: the head is the fourth frame queued.
	if head := <-conn.out.out(); head.GetPayload()[0] != 3 || head.GetPayload()[1] != 0 {
		t.Fatalf("head = %v, want the fourth frame", head.GetPayload())
	}
	delete(srv.conns, "up-test")
	if n := srv.Dropped(); n != 3 {
		t.Fatalf("dropped = %d after the stream ended, want 3", n)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}
