// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// serveCP is a CP's SCi on a loopback port, or a port nothing listens
// on when live is false.
func serveCP(t *testing.T, live bool) (string, *cp.Server) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !live {
		lis.Close()
		return lis.Addr().String(), nil
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	srv, err := cp.NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(grpc.WaitForHandlers(true), contract.ServerKeepalive())
	srv.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	return lis.Addr().String(), srv
}

// CPT-17: the agent tries each configured CP address in turn: with
// the first refusing it associates with the second at once; with both
// listening the first is the one; an empty entry is refused.
func TestAgentTriesEachAddressInTurn(t *testing.T) {
	dead, _ := serveCP(t, false)
	liveAddr, live := serveCP(t, true)
	conn, err := Dial(" " + dead + ", " + liveAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx, conn)
	waitFor(t, "association through the second address", func() bool { return live.Associated("up-lab-1") })
	if _, err := upv1.NewStateControlServiceClient(conn).Associate(ctx); err != nil {
		t.Fatalf("a second stream on the same connection: %v", err)
	}

	first, firstSrv := serveCP(t, true)
	second, secondSrv := serveCP(t, true)
	conn2, err := Dial(first + "," + second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	b := New(slog.Default(), "node-2", "up-lab-2", NewMock(), testMirror(t))
	go b.Run(ctx, conn2)
	waitFor(t, "association through the first address", func() bool { return firstSrv.Associated("up-lab-2") })
	time.Sleep(50 * time.Millisecond)
	if secondSrv.Associated("up-lab-2") {
		t.Fatal("the second address was dialled while the first listened")
	}

	for _, bad := range []string{"", "a:1,", ",a:1", "a:1,,b:1"} {
		if _, err := Dial(bad); err == nil || !strings.Contains(err.Error(), "empty CP address") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

// A CP away for longer than the connection's backoff would otherwise
// grow to is found within ReconnectCap of its return, and the stream
// open in flight is the one that associates (tests/12's race).
func TestAgentFindsAReturnedCPWithinTheReconnectCap(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	serve := func(l net.Listener) (*grpc.Server, *cp.Server) {
		j, err := journal.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { j.Close() })
		srv, err := cp.NewServer(slog.Default(), "shard-test", j)
		if err != nil {
			t.Fatal(err)
		}
		// Stopped before its journal closes (cleanups run last in,
		// first out), and Stop waits for the association handler,
		// whose end writes the last-seen instant to the journal.
		g := grpc.NewServer(grpc.WaitForHandlers(true))
		srv.Register(g)
		go g.Serve(l)
		t.Cleanup(g.Stop)
		return g, srv
	}
	g, srv := serve(lis)
	conn, err := Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Retry(ctx, slog.Default(), "sci", time.Second, func(ctx context.Context) error { return a.Run(ctx, conn) })
	waitFor(t, "the first association", func() bool { return srv.Associated("up-lab-1") })
	g.Stop()
	// Long enough for grpc's default growth to have passed the cap.
	time.Sleep(7 * time.Second)
	lis2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_, srv2 := serve(lis2)
	back := time.Now()
	waitFor(t, "the re-association", func() bool { return srv2.Associated("up-lab-1") })
	if took := time.Since(back); took > contract.ReconnectCap+2*time.Second {
		t.Fatalf("re-associated %s after the CP returned", took)
	}
}

// silentRelay forwards TCP to a CP until it is silenced, then keeps
// every connection open and carries nothing either way, and accepts no
// new one: what a CP's host is to its peers once it has lost power.
type silentRelay struct {
	lis    net.Listener
	silent atomic.Bool
}

func newSilentRelay(t *testing.T, backend string) *silentRelay {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &silentRelay{lis: lis}
	t.Cleanup(func() { lis.Close() })
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if r.silent.Load() {
				continue
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", backend)
			if err != nil {
				c.Close()
				continue
			}
			t.Cleanup(func() { c.Close(); b.Close() })
			go pipe(b, c)
			go pipe(c, b)
		}
	}()
	return r
}

func (r *silentRelay) silence() {
	r.silent.Store(true)
	r.lis.Close()
}

// ADR 0010, Heartbeats (the transport's keepalive): a CP whose host
// lost power closes nothing, and the agent must still leave it for the
// next address. Without the keepalive the stream waited in Recv until
// the kernel gave the connection up, and the UP of the surviving box
// never associated with the CP that took over (tests/60-acceptance
// ACC-11).
func TestAgentLeavesASilentCPForTheNextAddress(t *testing.T) {
	firstAddr, first := serveCP(t, true)
	relay := newSilentRelay(t, firstAddr)
	secondAddr, second := serveCP(t, true)
	conn, err := Dial(relay.lis.Addr().String() + "," + secondAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Retry(ctx, slog.Default(), "sci", time.Second, func(ctx context.Context) error { return a.Run(ctx, conn) })
	waitFor(t, "the association through the first address", func() bool { return first.Associated("up-lab-1") })
	if second.Associated("up-lab-1") {
		t.Fatal("the second address was dialled while the first answered")
	}
	relay.silence()
	gone := time.Now()
	waitFor(t, "the association with the second address", func() bool { return second.Associated("up-lab-1") })
	if took, most := time.Since(gone), contract.Keepalive.Time+contract.Keepalive.Timeout+contract.ReconnectCap+2*time.Second; took > most {
		t.Fatalf("left the silent CP after %s, want within %s", took, most)
	}
}
