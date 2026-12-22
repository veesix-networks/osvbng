// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package subscription

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/latest"
)

const testModule = `module t {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:t";
  prefix t;
  import osvbng-types { prefix vt; }
  revision 2026-11-20 { description "test"; }
  container system {
    leaf hostname { type vt:name; }
    leaf mtu { type uint16; }
  }
  container ports {
    list port {
      key "name";
      leaf name { type vt:name; }
      leaf vlan { type vt:vlan-id; }
      container counters { leaf pkts { type uint64; } }
    }
  }
}`

func schema(t *testing.T) *config.Schema {
	t.Helper()
	s, err := config.Load(append(config.BaseModules(), config.Module{Name: "t", YANG: testModule}))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// source is the frontend's side under test: the tree Assemble hands
// out (swapped by the test to play a change) and a recording sink.
type source struct {
	mu   sync.Mutex
	tree *config.Tree
	// calls records every sink call as "initial", "changed:<paths>",
	// "sampled" or "heartbeat".
	calls []string
	errAt string
}

func (s *source) set(tree *config.Tree) {
	s.mu.Lock()
	s.tree = tree
	s.mu.Unlock()
}

func (s *source) assemble(_ context.Context, paths []config.Path) (*config.Tree, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A real assembly of a narrower path hands back the subtree; the
	// whole tree carries it, which is what Graft reads.
	return s.tree.Clone(), nil
}

func (s *source) record(call string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
	if s.errAt != "" && strings.HasPrefix(call, s.errAt) {
		return context.Canceled
	}
	return nil
}

func (s *source) Initial(*config.Tree) error { return s.record("initial") }
func (s *source) Changed(changes []config.Change, _ *config.Tree) error {
	var parts []string
	for _, c := range changes {
		parts = append(parts, c.Op.String()+" "+c.Path.String()+"="+c.New)
	}
	return s.record("changed:" + strings.Join(parts, ","))
}
func (s *source) Sampled(*config.Tree) error   { return s.record("sampled") }
func (s *source) Heartbeat(*config.Tree) error { return s.record("heartbeat") }

func (s *source) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if len(s.calls) >= n {
			out := append([]string(nil), s.calls...)
			s.mu.Unlock()
			return out
		}
		s.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("%d sink calls, want %d: %v", len(s.calls), n, s.calls)
	return nil
}

func tree(t *testing.T, s *config.Schema, js string) *config.Tree {
	t.Helper()
	tr := config.NewTree(s)
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.MergeJSON(config.Path{}, v, false); err != nil {
		t.Fatal(err)
	}
	return tr
}

func run(t *testing.T, h *Hub, st *Stream) (context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		err := st.Run(ctx, h)
		close(finished)
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("the stream outlived its context")
		}
	})
	return cancel, done
}

// The hub fans a trigger to every registered stream, and one nobody
// reads holds up neither the publisher nor the others (OS-35; the bus
// rule of ADR 0016).
func TestAStreamNobodyReadsCostsTheOthersNothing(t *testing.T) {
	h := NewHub(slog.Default(), nil)
	defer h.Close()
	s := schema(t)
	src := &source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}
	st := &Stream{Paths: []config.Path{config.MustParsePath("/system")}, OnChange: true, Assemble: src.assemble, Sink: src}
	run(t, h, st)
	src.wait(t, 1)
	stuck := &Stream{events: latest.New[Event]()}
	h.register(stuck)
	defer h.unregister(stuck)
	src.set(tree(t, s, `{"system":{"hostname":"b"}}`))
	h.fan(Event{Commit: true})
	calls := src.wait(t, 2)
	if calls[1] != "changed:update /system/hostname=b" {
		t.Fatalf("fan-out: %v", calls)
	}
}

// #866: every session's entry moves in one stats wave. Each notice
// names one entry and the stream re-reads that entry alone, so each
// must reach it, however far behind it is: with a queue of 256 on the
// bus and 64 on the stream, the entries past them stayed as they were,
// for good where an entry had gone.
func TestEveryEntryOfAWaveReachesASlowStream(t *testing.T) {
	const entries = 1000
	b := bus.NewLocal(slog.Default(), 256)
	defer b.Close()
	h := NewHub(slog.Default(), b)
	defer h.Close()
	s := schema(t)
	ports := func(vlan int, last int) *config.Tree {
		var sb strings.Builder
		for i := range last {
			fmt.Fprintf(&sb, `,{"name":"p%d","vlan":%d}`, i, vlan)
		}
		return tree(t, s, `{"ports":{"port":[`+strings.TrimPrefix(sb.String(), ",")+`]}}`)
	}
	src := &source{tree: ports(1, entries)}
	gate := &gatedSink{source: src, open: make(chan struct{}), seen: map[string]string{}}
	run(t, h, &Stream{Paths: []config.Path{config.MustParsePath("/ports")}, OnChange: true, Assemble: func(_ context.Context, paths []config.Path) (*config.Tree, error) {
		src.mu.Lock()
		defer src.mu.Unlock()
		return src.tree, nil
	}, Sink: gate})
	src.wait(t, 1)
	// The last hundred are gone, the rest moved.
	src.set(ports(2, entries-100))
	for i := range entries {
		b.Publish(bus.StateChanged("t", fmt.Sprintf("/ports/port[name=p%d]", i)))
	}
	close(gate.open)
	deadline := time.Now().Add(20 * time.Second)
	for {
		gate.mu2.Lock()
		n := len(gate.seen)
		gate.mu2.Unlock()
		if n == entries {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d entries reached the stream, bus %+v", n, entries, b.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if d := b.Stats().Dropped; d != 0 {
		t.Fatalf("%d notices dropped", d)
	}
}

// gatedSink holds its first record until open closes, a client that
// does not read, and records which entries changed.
type gatedSink struct {
	*source
	open chan struct{}
	mu2  sync.Mutex
	seen map[string]string
}

func (g *gatedSink) Changed(changes []config.Change, _ *config.Tree) error {
	<-g.open
	g.mu2.Lock()
	defer g.mu2.Unlock()
	for _, c := range changes {
		g.seen[c.Path[1].Keys["name"]] = c.Op.String()
	}
	return nil
}

// A stream diffs its view against a fresh read on a commit, re-reads
// the narrower prefix on a state change and grafts it, ticks its
// sample and its heartbeat, and ends on the sink's error.
func TestStreamOnChangeSampleAndHeartbeat(t *testing.T) {
	h := NewHub(slog.Default(), nil)
	s := schema(t)
	src := &source{tree: tree(t, s, `{"ports":{"port":[{"name":"a","vlan":1,"counters":{"pkts":1}}]}}`)}
	ports := config.MustParsePath("/ports")
	st := &Stream{Paths: []config.Path{ports, config.MustParsePath("/system")}, OnChange: true,
		Sample: 30 * time.Millisecond, Heartbeat: 45 * time.Millisecond, Assemble: src.assemble, Sink: src}
	run(t, h, st)
	src.wait(t, 1)
	// A state change under a subscribed path: the entry's counter.
	src.set(tree(t, s, `{"ports":{"port":[{"name":"a","vlan":1,"counters":{"pkts":2}}]}}`))
	h.fan(Event{Prefix: config.MustParsePath("/ports/port[name=a]")})
	calls := src.wait(t, 2)
	if calls[1] != "changed:update /ports/port[name=a]/counters/pkts=2" {
		t.Fatalf("state change: %v", calls)
	}
	// A state change outside every subscribed path is nothing; a
	// commit diffs the whole view, so the grafted counter is not
	// reported twice.
	h.fan(Event{Prefix: config.MustParsePath("/nowhere")})
	src.set(tree(t, s, `{"ports":{"port":[{"name":"a","vlan":2,"counters":{"pkts":2}}]},"system":{"mtu":9000}}`))
	h.fan(Event{Commit: true})
	calls = src.wait(t, 3)
	if calls[2] != "changed:update /ports/port[name=a]/vlan=2,create /system/mtu=9000" {
		t.Fatalf("commit: %v", calls)
	}
	// Sample and heartbeat ticks arrive on their own.
	calls = src.wait(t, 6)
	sampled, beats := 0, 0
	for _, c := range calls[3:] {
		switch c {
		case "sampled":
			sampled++
		case "heartbeat":
			beats++
		}
	}
	if sampled == 0 || beats == 0 {
		t.Fatalf("ticks: %v", calls)
	}
	// The sink's error ends the stream.
	src.mu.Lock()
	src.errAt = "sampled"
	src.mu.Unlock()
	src.wait(t, len(calls)+1)
}

func TestStreamEndsOnSinkError(t *testing.T) {
	h := NewHub(slog.Default(), nil)
	s := schema(t)
	src := &source{tree: tree(t, s, `{"system":{"hostname":"a"}}`), errAt: "initial"}
	st := &Stream{Paths: []config.Path{config.MustParsePath("/system")}, Assemble: src.assemble, Sink: src}
	_, done := run(t, h, st)
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its sink's error")
	}
}

// Under a dampening period the changes of every trigger are one record
// at the period's end, with the last operation and the value then in
// effect: a leaf changed twice is reported once with its last value, a
// leaf changed and restored is still reported (rfc8641 3.3), a leaf
// created and deleted is a delete.
func TestStreamDampeningCoalesces(t *testing.T) {
	h := NewHub(slog.Default(), nil)
	s := schema(t)
	src := &source{tree: tree(t, s, `{"system":{"hostname":"a","mtu":1500}}`)}
	st := &Stream{Paths: []config.Path{config.MustParsePath("/system")}, OnChange: true,
		Dampening: 80 * time.Millisecond, Assemble: src.assemble, Sink: src}
	run(t, h, st)
	src.wait(t, 1)
	// The first change after the initial view goes out at once and
	// opens the window.
	src.set(tree(t, s, `{"system":{"hostname":"b","mtu":1500}}`))
	h.fan(Event{Commit: true})
	calls := src.wait(t, 2)
	if calls[1] != "changed:update /system/hostname=b" {
		t.Fatalf("first change: %v", calls)
	}
	// Inside the window: hostname c then d, mtu changed and restored, a
	// created then deleted leaf is not in the module, so a leaf created
	// then changed stands for it.
	src.set(tree(t, s, `{"system":{"hostname":"c","mtu":9000}}`))
	h.fan(Event{Commit: true})
	time.Sleep(5 * time.Millisecond)
	src.set(tree(t, s, `{"system":{"hostname":"d","mtu":1500}}`))
	h.fan(Event{Commit: true})
	calls = src.wait(t, 3)
	if calls[2] != "changed:update /system/hostname=d,update /system/mtu=1500" {
		t.Fatalf("coalesced record: %v", calls)
	}
	// A window with nothing in it emits nothing; the next change after
	// it is immediate again.
	time.Sleep(100 * time.Millisecond)
	src.set(tree(t, s, `{"system":{"hostname":"d"}}`))
	h.fan(Event{Commit: true})
	calls = src.wait(t, 4)
	if calls[3] != "changed:delete /system/mtu=" {
		t.Fatalf("after the window: %v", calls)
	}
}

// The sample ticks fall on multiples of the period from the anchor
// (rfc8641 4.2), and the stop time ends the stream (rfc8639 2.4.1).
func TestStreamAnchorAndStopTime(t *testing.T) {
	st := &Stream{Sample: time.Minute, Anchor: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	now := time.Date(2026, 1, 1, 0, 0, 20, 0, time.UTC)
	if d := st.nextSample(now); d != 40*time.Second {
		t.Fatalf("next sample after the anchor: %s", d)
	}
	if d := st.nextSample(st.Anchor); d != time.Minute {
		t.Fatalf("next sample on the anchor: %s", d)
	}
	if d := st.nextSample(st.Anchor.Add(-90 * time.Second)); d != 90*time.Second {
		t.Fatalf("next sample before the anchor: %s", d)
	}
	st = &Stream{Sample: time.Minute}
	if d := st.nextSample(now); d != time.Minute {
		t.Fatalf("next sample without an anchor: %s", d)
	}

	h := NewHub(slog.Default(), nil)
	s := schema(t)
	src := &source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}
	st = &Stream{Paths: []config.Path{config.MustParsePath("/system")}, OnChange: true,
		Stop: time.Now().Add(50 * time.Millisecond), Assemble: src.assemble, Sink: src}
	_, done := run(t, h, st)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stop time: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its stop time")
	}
	h.mu.Lock()
	n := len(h.streams)
	h.mu.Unlock()
	if n != 0 {
		t.Fatal("the stopped stream stayed registered")
	}
}

// failing is a source whose assembly fails once armed.
type failing struct {
	source
	mu   sync.Mutex
	fail bool
}

func (f *failing) assemble(ctx context.Context, paths []config.Path) (*config.Tree, error) {
	f.mu.Lock()
	fail := f.fail
	f.mu.Unlock()
	if fail {
		return nil, context.DeadlineExceeded
	}
	return f.source.assemble(ctx, paths)
}

func (f *failing) arm() {
	f.mu.Lock()
	f.fail = true
	f.mu.Unlock()
}

// An assembly that fails ends the stream with its error: at the first
// view, on a commit, on a state change, on a resync, on a sample and on
// a heartbeat. Resync before Run is nothing.
func TestStreamAssembleErrors(t *testing.T) {
	(&Stream{}).Resync()
	s := schema(t)
	h := NewHub(slog.Default(), nil)
	system := config.MustParsePath("/system")
	expectErr := func(done chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != context.DeadlineExceeded {
				t.Fatalf("run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the stream outlived its assembly's failure")
		}
	}
	// At the first view.
	src := &failing{source: source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}}
	src.arm()
	_, done := run(t, h, &Stream{Paths: []config.Path{system}, Assemble: src.assemble, Sink: &src.source})
	expectErr(done)
	// On a commit, a state change and a resync.
	for i, trigger := range []func(st *Stream){
		func(*Stream) { h.fan(Event{Commit: true}) },
		func(*Stream) { h.fan(Event{Prefix: system}) },
		func(st *Stream) { st.Resync() },
	} {
		src := &failing{source: source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}}
		st := &Stream{Paths: []config.Path{system}, OnChange: true, Assemble: src.assemble, Sink: &src.source}
		_, done := run(t, h, st)
		src.source.wait(t, 1)
		src.arm()
		trigger(st)
		expectErr(done)
		_ = i
	}
	// On a sample and on a heartbeat.
	for _, st := range []*Stream{{Sample: 20 * time.Millisecond}, {Heartbeat: 20 * time.Millisecond}} {
		src := &failing{source: source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}}
		st.Paths, st.Assemble, st.Sink = []config.Path{system}, src.assemble, &src.source
		_, done := run(t, h, st)
		src.source.wait(t, 1)
		src.arm()
		expectErr(done)
	}
	// A sink that refuses the resync's snapshot ends the stream.
	src3 := &source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}
	st3 := &Stream{Paths: []config.Path{system}, OnChange: true, Assemble: src3.assemble, Sink: src3}
	_, done3 := run(t, h, st3)
	src3.wait(t, 1)
	src3.mu.Lock()
	src3.errAt = "sampled"
	src3.mu.Unlock()
	st3.Resync()
	select {
	case err := <-done3:
		if err != context.Canceled {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its sink's refusal of the resync")
	}
	// A sink that refuses the dampened record ends the stream too.
	src2 := &source{tree: tree(t, s, `{"system":{"hostname":"a"}}`)}
	st := &Stream{Paths: []config.Path{system}, OnChange: true, Dampening: 30 * time.Millisecond, Assemble: src2.assemble, Sink: src2}
	_, done = run(t, h, st)
	src2.wait(t, 1)
	src2.set(tree(t, s, `{"system":{"hostname":"b"}}`))
	h.fan(Event{Commit: true})
	src2.wait(t, 2) // immediate, opens the window
	src2.mu.Lock()
	src2.errAt = "changed"
	src2.mu.Unlock()
	src2.set(tree(t, s, `{"system":{"hostname":"c"}}`))
	h.fan(Event{Commit: true})
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its sink's refusal of the dampened record")
	}
}
