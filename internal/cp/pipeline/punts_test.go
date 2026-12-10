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

// ADR 0010's amendment of 2026-12-10, point 17 (RLS-1): the replies a
// server sends for many clients arrive from the core side with one
// Ethernet source, the next hop's, and are spread over the workers by
// the hash of the whole packet; the same packet always takes the same
// worker.
func TestRepliesFromTheCoreSideAreSpreadOverTheWorkers(t *testing.T) {
	w := NewPuntWorkers(slog.Default(), func(string, *cpriv1.UpFrame) {}, 32, 1)
	reply := func(client byte) *cpriv1.UpFrame {
		// The core router's MAC as the source of every reply; only the
		// body, the client's hardware address in it, differs.
		payload := append([]byte{2, 0, 0x5e, 0, 1, 1, 0xaa, 0xc1, 0xab, 0, 0, 1, 0x08, 0x00}, make([]byte, 64)...)
		payload[50] = client
		return &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: payload,
			Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core0"}}}
	}
	used := map[uint32]bool{}
	for client := 0; client < 256; client++ {
		at := w.worker(reply(byte(client)))
		if again := w.worker(reply(byte(client))); again != at {
			t.Fatalf("client %d: worker %d then %d for the same packet", client, at, again)
		}
		used[at] = true
	}
	if len(used) < 24 {
		t.Fatalf("256 replies from one next hop took %d of 32 workers", len(used))
	}
	// The same frames from a port keep the source's worker: one.
	onPort := reply(1)
	onPort.Circuit = &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{}}}
	other := reply(2)
	other.Circuit = onPort.Circuit
	if w.worker(onPort) != w.worker(other) {
		t.Fatal("two frames of one Ethernet source on a port took two workers")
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
	if n := w.Drops()["punt queue full: frame without a class"]; n != 4 {
		t.Fatalf("dropped %d of 5 with a queue of one and no worker running", n)
	}
}

// ADR 0099 point 5 (OVL-3, OVL-4, OVL-10): a queue takes a new frame
// while it is under an eighth of its depth, a continuing one under a
// quarter and an ending one until it is full, so with more offered
// than a worker handles the frames that start an exchange are dropped
// first and the ones that end a session last; a frame with no class
// (a UP before contract v0.20) is taken until the queue is full; every
// drop is counted under its class's reason; and the frames taken are
// handled in the order they arrived.
func TestPuntWorkersDropNewBeforeContinuingBeforeEnding(t *testing.T) {
	classed := func(class cpriv1.PuntClass, seq byte) *cpriv1.UpFrame {
		f := frameFrom(1, seq)
		f.PuntClass = class
		return f
	}
	var mu sync.Mutex
	var got []byte
	w := NewPuntWorkers(slog.Default(), func(_ string, f *cpriv1.UpFrame) {
		mu.Lock()
		got = append(got, f.GetPayload()[13])
		mu.Unlock()
	}, 1, 16)
	// No worker runs yet, so the queue only fills. Sixteen deep: new
	// below 2, continuing below 4, ending and unclassed below 16.
	seq := byte(0)
	offer := func(class cpriv1.PuntClass, n int) {
		for i := 0; i < n; i++ {
			w.Handle("up-1", classed(class, seq))
			seq++
		}
	}
	offer(cpriv1.PuntClass_PUNT_CLASS_NEW, 5)         // 0, 1 taken; 2, 3, 4 dropped
	offer(cpriv1.PuntClass_PUNT_CLASS_CONTINUING, 5)  // 5, 6 taken; 7, 8, 9 dropped
	offer(cpriv1.PuntClass_PUNT_CLASS_ENDING, 5)      // 10 to 14 taken
	offer(cpriv1.PuntClass_PUNT_CLASS_NEW, 1)         // 15 dropped
	offer(cpriv1.PuntClass_PUNT_CLASS_UNSPECIFIED, 8) // 16 to 22 taken, 23 dropped
	offer(cpriv1.PuntClass_PUNT_CLASS_ENDING, 1)      // 24 dropped: the queue is full
	offer(cpriv1.PuntClass(99), 1)                    // 25 dropped as continuing
	want := map[string]uint64{
		"punt queue full: new":                   4,
		"punt queue full: continuing":            4,
		"punt queue full: ending":                1,
		"punt queue full: frame without a class": 1,
	}
	drops := w.Drops()
	if len(drops) != len(want) {
		t.Fatalf("drops %v, want %v", drops, want)
	}
	for reason, n := range want {
		if drops[reason] != n {
			t.Fatalf("drops %v, want %v", drops, want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 16 })
	mu.Lock()
	defer mu.Unlock()
	if string(got) != "\x00\x01\x05\x06\x0a\x0b\x0c\x0d\x0e\x10\x11\x12\x13\x14\x15\x16" {
		t.Fatalf("taken, in order: %v", got)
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
