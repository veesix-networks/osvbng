// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"hash/fnv"
	"log/slog"
	"sync"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
)

// frameFrom is a punt whose Ethernet source is the MAC's last byte.
func frameFrom(mac, seq byte) *cpriv1.UpFrame {
	payload := make([]byte, 14)
	payload[11] = mac
	payload[13] = seq
	return &cpriv1.UpFrame{Payload: payload}
}

// One client's frames are handled in arrival order on one worker while
// other clients' run beside them: a client blocked in its exchange
// does not hold up another's.
func TestPuntWorkersOrderPerClientConcurrentAcross(t *testing.T) {
	var mu sync.Mutex
	got := map[byte][]byte{}
	release := make(chan struct{})
	w := NewPuntWorkers(slog.Default(), func(_ string, f *cpriv1.UpFrame) {
		mac, seq := f.GetPayload()[11], f.GetPayload()[13]
		if mac == 1 && seq == 0 {
			<-release // client 1's first exchange is slow
		}
		mu.Lock()
		got[mac] = append(got[mac], seq)
		mu.Unlock()
	}, 4, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	for seq := byte(0); seq < 3; seq++ {
		w.Handle("up-1", frameFrom(1, seq))
	}
	// A client on another worker (the hash of 2 differs from 1's for
	// four workers) completes while client 1 is held.
	for seq := byte(0); seq < 3; seq++ {
		w.Handle("up-1", frameFrom(2, seq))
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got[2]) == 3 })
	close(release)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got[1]) == 3 })
	mu.Lock()
	defer mu.Unlock()
	if string(got[1]) != "\x00\x01\x02" || string(got[2]) != "\x00\x01\x02" {
		t.Fatalf("order %v", got)
	}
}

// ADR 0087 point 3: a frame whose arrival names a session is queued by
// its tunnel and session, never by its payload. Two frames of one
// session take one worker whatever octets 6 to 12 of their payloads
// hold, and are handled in the order they arrived; the sessions of one
// tunnel are spread over the workers.
func TestASessionsPuntsTakeOneWorkerWhateverTheirPayload(t *testing.T) {
	inSession := func(session string, body byte) *cpriv1.UpFrame {
		payload := []byte{0xc0, 0x21, 1, body, 0, 12, body, body + 1, body + 2, body + 3, body + 4, body + 5}
		return &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: payload,
			Circuit: &cpriv1.CircuitRef{AcId: "ac-lns", Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: "t-1", SessionId: session}}}}
	}
	var mu sync.Mutex
	var got []byte
	w := NewPuntWorkers(slog.Default(), func(_ string, f *cpriv1.UpFrame) {
		mu.Lock()
		got = append(got, f.GetPayload()[3])
		mu.Unlock()
	}, 8, 64)
	want := w.worker(inSession("s-1", 0))
	byPayload := map[uint32]bool{}
	for body := byte(0); body < 32; body++ {
		f := inSession("s-1", body)
		if at := w.worker(f); at != want {
			t.Fatalf("payload %d of the session went to worker %d, the first to %d", body, at, want)
		}
		byPayload[w.worker(&cpriv1.UpFrame{Payload: f.GetPayload()})] = true
	}
	if len(byPayload) < 2 {
		t.Fatal("the payloads do not differ where the old rule hashed: the case proves nothing")
	}
	spread := map[uint32]bool{}
	for _, s := range []string{"s-1", "s-2", "s-3", "s-4", "s-5", "s-6", "s-7", "s-8"} {
		spread[w.worker(inSession(s, 0))] = true
	}
	if len(spread) < 2 {
		t.Fatalf("eight sessions of one tunnel share worker %v", spread)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	for body := byte(0); body < 32; body++ {
		w.Handle("up-1", inSession("s-1", body))
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 32 })
	mu.Lock()
	defer mu.Unlock()
	for i, body := range got {
		if body != byte(i) {
			t.Fatalf("the session's frames were handled out of order: %v", got)
		}
	}
}

// ADR 0087 point 3: every frame whose arrival names no session is
// queued as before, by octets 6 to 12 of its payload, the Ethernet
// source: the worker is the FNV-1a hash of those octets and nothing
// else, on a port's arrival, on a tunnel's control message, and with
// no circuit at all.
func TestAnEthernetHeadedPuntIsQueuedByItsSourceAsBefore(t *testing.T) {
	w := NewPuntWorkers(slog.Default(), func(string, *cpriv1.UpFrame) {}, 8, 1)
	for mac := byte(0); mac < 64; mac++ {
		payload := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, mac, mac ^ 0x5a, 0x88, 0x63, mac}
		h := fnv.New32a()
		h.Write(payload[6:12])
		want := h.Sum32() % 8
		for name, circuit := range map[string]*cpriv1.CircuitRef{
			"no circuit":         nil,
			"a port and vlans":   {AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{}}},
			"a tunnel's control": {Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: "t-1", PeerAddress: "192.0.2.1", PeerPort: 1701}}},
		} {
			if at := w.worker(&cpriv1.UpFrame{Payload: payload, Circuit: circuit}); at != want {
				t.Fatalf("%s, source %d: worker %d, by the source %d", name, mac, at, want)
			}
		}
	}
}

// A worker whose queue is full drops the frame and never blocks the
// CPRi receive loop; a frame too short to carry an Ethernet source
// still goes to a worker.
func TestPuntWorkersDropWhenFull(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	w := NewPuntWorkers(slog.Default(), func(string, *cpriv1.UpFrame) { <-block }, 1, 1)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5; i++ {
			w.Handle("up-1", &cpriv1.UpFrame{})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handle blocked on a full worker")
	}
	if n := w.dropped.Load(); n != 4 {
		t.Fatalf("dropped %d of 5 with a queue of one and no worker running", n)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}
