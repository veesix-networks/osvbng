// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	shipv1 "github.com/veesix-networks/osvbng/gen/ship/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// Journal shipping between two journals in one process (ADR 0055
// point 3; design/cp-takeover.md "The follower", "The leader's
// shipper"): the real shipper over a loopback listener, fed by the
// real client or by a stream the test drives itself.

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func logger(t *testing.T) (*slog.Logger, *logBuf) {
	t.Helper()
	buf := &logBuf{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

func openJ(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func epoch(t *testing.T, j *journal.Journal, e uint64) {
	t.Helper()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], e)
	if err := j.SetMeta(journal.StateEpochMetaKey, b[:]); err != nil {
		t.Fatal(err)
	}
}

func lease(key string) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: key,
		Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{Address: "10.0.0.2", ClientIdentity: key}}}
}

func apply(id string) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_APPLY, Body: &journalv1.Record_Apply{Apply: &upv1.Apply{LogicalUp: "up1",
		Upserts: []*upv1.Entity{{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: "ac-1"}}}}}}}
}

func appendN(t *testing.T, j *journal.Journal, n int, prefix string) {
	t.Helper()
	for i := 0; i < n; i++ {
		var rec *journalv1.Record
		if i%3 == 0 {
			rec = apply(fmt.Sprintf("%s-%d", prefix, i))
		} else {
			rec = lease(fmt.Sprintf("%s-%d", prefix, i))
		}
		if _, err := j.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
}

// serve runs a shipper over j on a loopback port; the port is what a
// client dials the holder 127.0.0.1 on.
func serve(t *testing.T, log *slog.Logger, j *journal.Journal) (*Shipper, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := NewShipper(log, j)
	g := grpc.NewServer()
	s.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	return s, port
}

// follow runs the real client for j against the port until the test
// ends or stop is called.
func follow(t *testing.T, log *slog.Logger, j *journal.Journal, name, port string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c := NewClient(log, j, name, port, func() string { return "127.0.0.1" }, 50*time.Millisecond)
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// raw is a stream the test drives: it opens and reads, acknowledging
// only when told. One goroutine receives, because a stream's Recv is
// not for concurrent use.
type raw struct {
	stream shipv1.JournalShipService_ShipClient
	cancel context.CancelFunc
	in     chan rawMsg
}

type rawMsg struct {
	msg *shipv1.LeaderMessage
	err error
}

func dialRaw(t *testing.T, port string, open *shipv1.Open) *raw {
	t.Helper()
	conn, err := grpc.NewClient("127.0.0.1:"+port, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := shipv1.NewJournalShipServiceClient(conn).Ship(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Open{Open: open}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		conn.Close()
	})
	r := &raw{stream: stream, cancel: cancel, in: make(chan rawMsg, 1024)}
	go func() {
		for {
			m, err := stream.Recv()
			r.in <- rawMsg{m, err}
			if err != nil {
				return
			}
		}
	}()
	return r
}

// next reads one message within the wait, nil when none arrives.
func (r *raw) next(t *testing.T, wait time.Duration) *shipv1.LeaderMessage {
	t.Helper()
	select {
	case out := <-r.in:
		if out.err != nil {
			t.Fatalf("recv: %v", out.err)
		}
		return out.msg
	case <-time.After(wait):
		return nil
	}
}

func (r *raw) ack(t *testing.T, gen uint64) {
	t.Helper()
	if err := r.stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Ack{Ack: &shipv1.Ack{Generation: gen}}}); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("waiting for %s", what)
}

func waitLog(t *testing.T, buf *logBuf, fragment string) {
	t.Helper()
	waitFor(t, "log line "+fragment, func() bool { return strings.Contains(buf.String(), fragment) })
}

// same fails unless the follower's journal replays as the leader's,
// kind by kind with the same generations, holds the same metadata and
// the same floor. The last metadata of a catch-up lands moments after
// the acknowledgement the test waited on, so the check retries.
func same(t *testing.T, leader, follower *journal.Journal) {
	t.Helper()
	if err := leader.Sync(); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 0; i < 300; i++ {
		if err = differ(leader, follower); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(err)
}

func differ(leader, follower *journal.Journal) error {
	for kind := journalv1.Kind_KIND_APPLY; kind <= journalv1.Kind_KIND_ADMISSION; kind++ {
		var a, b []*journalv1.Record
		leader.Replay(kind, func(r *journalv1.Record) error { a = append(a, r); return nil })
		follower.Replay(kind, func(r *journalv1.Record) error { b = append(b, r); return nil })
		if len(a) != len(b) {
			return fmt.Errorf("%s: %d records on the leader, %d on the follower", kind, len(a), len(b))
		}
		for i := range a {
			if !proto.Equal(a[i], b[i]) {
				return fmt.Errorf("%s record %d: leader %v follower %v", kind, i, a[i], b[i])
			}
		}
	}
	ma, _ := leader.Metas()
	mb, _ := follower.Metas()
	if len(ma) != len(mb) {
		return fmt.Errorf("metadata: %v on the leader, %v on the follower", ma, mb)
	}
	for i := range ma {
		if ma[i].Name != mb[i].Name || !bytes.Equal(ma[i].Val, mb[i].Val) {
			return fmt.Errorf("metadata %s differs: %q against %q", ma[i].Name, ma[i].Val, mb[i].Val)
		}
	}
	if leader.Last() != follower.Last() || leader.Compacted() != follower.Compacted() {
		return fmt.Errorf("leader at %d floor %d, follower at %d floor %d", leader.Last(), leader.Compacted(), follower.Last(), follower.Compacted())
	}
	return nil
}

// caughtUp fails only when the follower's acknowledgements stop
// advancing for waitFor's span, not when a backlog takes longer than
// it: each acknowledgement is a durable write, and on a loaded runner
// 3000 of them outlasted a fixed 5 s while still moving (vbng #653's
// gate, TestAckOnlyOnceDurable).
func caughtUp(t *testing.T, s *Shipper, name string, j *journal.Journal) {
	t.Helper()
	acked := func() (uint64, bool) {
		for _, f := range s.Followers() {
			if f.Name == name {
				return f.Acked, f.Acked == j.Last() && f.Lag == 0
			}
		}
		return 0, false
	}
	for {
		start, done := acked()
		if done {
			return
		}
		waitFor(t, name+" caught up", func() bool {
			now, done := acked()
			return done || now != start
		})
	}
}

// CPT-7: an empty follower takes a snapshot then the log; what the
// leader appends while it follows arrives in order; a follower that
// comes back is fed from the log alone; every kind replays the same
// with the same generations and the metadata is the leader's.
func TestShippedLogIsAPrefixWithTheSameGenerations(t *testing.T) {
	log, buf := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 77)
	if err := WriteTerm(leader, 3); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 20, "a")
	if _, err := leader.Delete(journalv1.Kind_KIND_LEASE, "a-1"); err != nil {
		t.Fatal(err)
	}
	s, port := serve(t, log, leader)
	stop := follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, `reason="no state epoch"`)
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	terms, err := Terms(follower)
	if err != nil || len(terms) != 1 || terms[0].Term != 3 || terms[0].Start != 0 {
		t.Fatalf("shipped terms %v %v", terms, err)
	}
	appendN(t, leader, 30, "b")
	if err := leader.SetMeta("association_epoch", []byte{9}); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 5, "c")
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	waitLog(t, buf, "follower caught up")

	stop()
	waitFor(t, "the follower gone from the list", func() bool { return len(s.Followers()) == 0 })
	appendN(t, leader, 7, "d")
	follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, "feeding the log")
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	if strings.Count(buf.String(), "feeding a snapshot") != 1 {
		t.Fatalf("snapshots:\n%s", buf.String())
	}
	f := s.Followers()[0]
	if f.Name != "cp-1" || f.Acked != leader.Last() || f.LastAckAt.IsZero() {
		t.Fatalf("follower %+v", f)
	}
	if got := testutil.CollectAndCount(s.Collector()); got != 1 {
		t.Fatalf("%d lag metrics", got)
	}
}

// CPT-7: every metadata write lands in the stream after the records
// it followed and before the ones after it; a follower opening on the
// log is first brought level with the metadata as it stands.
func TestMetadataArrivesInItsPlace(t *testing.T) {
	log, _ := logger(t)
	leader := openJ(t)
	epoch(t, leader, 5)
	_, port := serve(t, log, leader)
	r := dialRaw(t, port, &shipv1.Open{Replica: "cp-1", StateEpoch: 5})
	// The metadata as it stands, before any record.
	first := r.next(t, 2*time.Second)
	if m := first.GetMeta(); m == nil || m.GetName() != journal.StateEpochMetaKey {
		t.Fatalf("first message %v", first)
	}
	appendN(t, leader, 3, "a")
	if err := leader.SetMeta("association_epoch", []byte{1}); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 2, "b")
	if err := leader.SetMeta("up_last_seen", []byte{2}); err != nil {
		t.Fatal(err)
	}
	leader.Sync()
	var sent uint64
	placed := map[string]uint64{}
	var order []string
	read := func(metas int) {
		t.Helper()
		for len(placed) < metas {
			msg := r.next(t, 2*time.Second)
			if msg == nil {
				t.Fatalf("stream went quiet after %v", order)
			}
			switch b := msg.GetBody().(type) {
			case *shipv1.LeaderMessage_Records:
				for _, rec := range b.Records.GetRecords() {
					if rec.GetGeneration() != sent+1 {
						t.Fatalf("record %d after %d", rec.GetGeneration(), sent)
					}
					sent = rec.GetGeneration()
				}
				order = append(order, fmt.Sprintf("records..%d", sent))
				r.ack(t, sent)
			case *shipv1.LeaderMessage_Meta:
				placed[b.Meta.GetName()] = sent
				order = append(order, b.Meta.GetName())
			default:
				t.Fatalf("unexpected %v", msg)
			}
		}
	}
	// The follower holds the five records before the leader compacts
	// them: a compaction that overtakes the stream ends it below the
	// floor, which is the snapshot's case and not this one's. The test
	// compacted at once and lost that race on a loaded box.
	read(2)
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 1, "c")
	read(3)
	if placed["association_epoch"] != 3 || placed["up_last_seen"] != 5 || placed[journal.CompactedMetaKey] != 5 {
		t.Fatalf("placed %v in %v", placed, order)
	}
	if msg := r.next(t, 2*time.Second); msg == nil || msg.GetRecords() == nil || msg.GetRecords().GetRecords()[0].GetGeneration() != 6 {
		t.Fatalf("after the compaction: %v", msg)
	}
}

// CPT-8: the client acknowledges a batch only once its journal has it
// committed and synced; the leader's watermark never passes what the
// follower holds, and the lag is the difference to the committed log.
func TestAckOnlyOnceDurable(t *testing.T) {
	log, _ := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 1)
	s, port := serve(t, log, leader)
	follow(t, log, follower, "cp-1", port)
	caughtUp(t, s, "cp-1", leader)
	// A fixed number of appends, watched until they end: appending flat
	// out for a time made the backlog the follower must catch up on
	// grow with the machine's speed, and a loaded runner's backlog
	// outlasted caughtUp's wait.
	const appends = 3000
	appended := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(appended)
		for i := 0; i < appends; i++ {
			leader.Append(lease(fmt.Sprintf("k-%d", i)))
			if i%100 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	for done := false; !done; {
		select {
		case <-appended:
			done = true
		default:
		}
		for _, f := range s.Followers() {
			if f.Acked > follower.Last() {
				t.Fatalf("acknowledged %d, the follower holds %d", f.Acked, follower.Last())
			}
		}
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	if lag := testutil.ToFloat64(s.Collector()); lag != 0 {
		t.Fatalf("lag %v", lag)
	}
}

// CPT-8: at most ShipWindow batches are sent unacknowledged; an
// acknowledgement of an earlier batch releases as many.
func TestWindowBoundsTheUnacknowledged(t *testing.T) {
	log, _ := logger(t)
	leader := openJ(t)
	leader.CompactAfter = 0
	epoch(t, leader, 1)
	appendN(t, leader, 40*ShipBatch, "a")
	leader.Sync()
	_, port := serve(t, log, leader)
	r := dialRaw(t, port, &shipv1.Open{Replica: "cp-1", StateEpoch: 1})
	var ends []uint64
	for {
		msg := r.next(t, 500*time.Millisecond)
		if msg == nil {
			break
		}
		if recs := msg.GetRecords(); recs != nil {
			if n := len(recs.GetRecords()); n != ShipBatch {
				t.Fatalf("a batch of %d", n)
			}
			ends = append(ends, recs.GetRecords()[ShipBatch-1].GetGeneration())
		}
	}
	if len(ends) != ShipWindow || ends[ShipWindow-1] != ShipWindow*ShipBatch {
		t.Fatalf("%d batches sent unacknowledged, last ending at %d", len(ends), ends[len(ends)-1])
	}
	r.ack(t, ends[9])
	var more int
	for {
		msg := r.next(t, 500*time.Millisecond)
		if msg == nil {
			break
		}
		if msg.GetRecords() != nil {
			more++
		}
	}
	if more != 8 {
		t.Fatalf("an acknowledgement of 10 batches released %d (40 batches in all)", more)
	}
}

// CPT-9: a follower that never reads holds nothing up: the leader
// appends at full speed with the stream stuck, and the follower's lag
// says how far behind it is.
func TestAppendNeverWaitsForAFollower(t *testing.T) {
	log, _ := logger(t)
	leader := openJ(t)
	leader.CompactAfter = 0
	epoch(t, leader, 1)
	s, port := serve(t, log, leader)
	dialRaw(t, port, &shipv1.Open{Replica: "stuck", StateEpoch: 1})
	waitFor(t, "the stuck follower listed", func() bool { return len(s.Followers()) == 1 })
	started := time.Now()
	appendN(t, leader, 50000, "a")
	leader.Sync()
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("50000 appends took %s with a stuck follower", took)
	}
	if f := s.Followers()[0]; f.Acked != 0 || f.Lag != 50000 {
		t.Fatalf("stuck follower %+v", f)
	}
}

// CPT-9: a follower that reads but never acknowledges fills its window
// and then the metadata it cannot be given; past the bound it is ended
// with the reason, not waited for.
func TestASlowFollowerIsEndedNotWaitedFor(t *testing.T) {
	log, buf := logger(t)
	leader := openJ(t)
	leader.CompactAfter = 0
	epoch(t, leader, 1)
	appendN(t, leader, (ShipWindow+2)*ShipBatch, "a")
	leader.Sync()
	_, port := serve(t, log, leader)
	r := dialRaw(t, port, &shipv1.Open{Replica: "slow", StateEpoch: 1})
	batches := 0
	for msg := r.next(t, 500*time.Millisecond); msg != nil; msg = r.next(t, 500*time.Millisecond) {
		if msg.GetRecords() != nil {
			batches++
		}
	}
	if batches != ShipWindow {
		t.Fatalf("%d batches before the window held", batches)
	}
	for i := 0; i < 2*ShipQueueMax+2; i++ {
		if err := leader.SetMeta("k", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	var end *shipv1.End
	for msg := r.next(t, 2*time.Second); msg != nil; msg = r.next(t, 2*time.Second) {
		if end = msg.GetEnd(); end != nil {
			break
		}
	}
	if end == nil || end.GetReason() != "lagging" {
		t.Fatalf("end %v\n%s", end, buf.String())
	}
}

// heldStream is a follower's stream the test holds a send on: it
// opens, never acknowledges, and its first send waits for release, so
// what the journal publishes meanwhile is all there when the shipper
// next looks.
type heldStream struct {
	grpc.ServerStream
	ctx     context.Context
	open    chan *shipv1.FollowerMessage
	entered chan struct{}
	release chan struct{}

	mu   sync.Mutex
	sent []*shipv1.LeaderMessage
}

func (h *heldStream) Context() context.Context { return h.ctx }

func (h *heldStream) Recv() (*shipv1.FollowerMessage, error) {
	select {
	case m := <-h.open:
		return m, nil
	case <-h.ctx.Done():
		return nil, h.ctx.Err()
	}
}

func (h *heldStream) Send(m *shipv1.LeaderMessage) error {
	h.mu.Lock()
	h.sent = append(h.sent, m)
	first := len(h.sent) == 1
	h.mu.Unlock()
	if first {
		close(h.entered)
		<-h.release
	}
	return nil
}

// CPT-9, CPT-7: a watch that filled while a send was blocked is found
// closed by the drain that precedes the next batch, and the follower
// is ended as lagging there: none of the writes it fell behind on is
// sent, and nothing waits for it. The send is held by the test, so the
// drain meets the full and closed watch on every run.
func TestAWatchThatFilledBehindABlockedSendEndsTheFollower(t *testing.T) {
	log, buf := logger(t)
	leader := openJ(t)
	epoch(t, leader, 1)
	s := NewShipper(log, leader)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &heldStream{ctx: ctx, open: make(chan *shipv1.FollowerMessage, 1), entered: make(chan struct{}), release: make(chan struct{})}
	h.open <- &shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Open{Open: &shipv1.Open{Replica: "held", StateEpoch: 1}}}
	done := make(chan error, 1)
	go func() { done <- s.Ship(h) }()
	// The follower is being brought level: the state epoch is in the send.
	<-h.entered
	if f := s.Followers(); len(f) != 1 || f[0].Name != "held" {
		t.Fatalf("followers while the send is held: %+v", f)
	}
	// One write more than the watch holds: the journal closes it rather
	// than wait (CPT-9).
	for i := 0; i <= ShipQueueMax; i++ {
		if err := leader.SetMeta("k", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	close(h.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ship: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the shipper waited for a lagging follower\n%s", buf.String())
	}
	h.mu.Lock()
	sent := h.sent
	h.mu.Unlock()
	if len(sent) != 2 || sent[0].GetMeta().GetName() != journal.StateEpochMetaKey || sent[1].GetEnd().GetReason() != "lagging" {
		t.Fatalf("sent %v", sent)
	}
	if !strings.Contains(buf.String(), `msg="shipping ended" follower=held reason=lagging`) {
		t.Fatalf("the end was not logged:\n%s", buf.String())
	}
	if f := s.Followers(); len(f) != 0 {
		t.Fatalf("followers after the end: %+v", f)
	}
}

// CPT-10: a follower whose last generation fell below the leader's
// floor is fed a snapshot and the log above it; it ends level.
func TestSnapshotWhenBelowTheFloor(t *testing.T) {
	log, buf := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 1)
	appendN(t, leader, 10, "a")
	s, port := serve(t, log, leader)
	stop := follow(t, log, follower, "cp-1", port)
	caughtUp(t, s, "cp-1", leader)
	stop()
	appendN(t, leader, 10, "b")
	leader.Sync()
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 3, "c")
	follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, `reason="below the floor"`)
	waitLog(t, buf, "snapshot applied")
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	if follower.Compacted() != 20 {
		t.Fatalf("follower floor %d", follower.Compacted())
	}
}

// CPT-10: a follower of another state epoch (a journal of its own
// lineage) is rebuilt by snapshot and carries the leader's epoch after.
func TestSnapshotOnAnotherStateEpoch(t *testing.T) {
	log, buf := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 1)
	epoch(t, follower, 2)
	appendN(t, follower, 5, "own")
	appendN(t, leader, 5, "a")
	s, port := serve(t, log, leader)
	follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, `reason="another state epoch"`)
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
	raw, _, _ := follower.GetMeta(journal.StateEpochMetaKey)
	if binary.BigEndian.Uint64(raw) != 1 {
		t.Fatalf("follower epoch %v", raw)
	}
}

// CPT-10, ADR 0055 point 4: the feed decision on the term. A tail
// written under a term the leader led feeds from the log; a tail
// above the start of a term the follower lacks is a deposed leader's
// window and takes a snapshot; a term the leader never saw does too.
// Then the stream: a deposed leader's journal is rebuilt.
func TestSnapshotOnAStaleTerm(t *testing.T) {
	l := leaderInfo{stateEpoch: 1, floor: 0, last: 20, terms: []Term{{1, 0}, {2, 10}}}
	for _, c := range []struct {
		term   int32
		last   uint64
		log    bool
		reason string
	}{
		{2, 15, true, ""},
		{1, 10, true, ""},
		{1, 12, false, "stale term"},
		{3, 5, false, "unknown term"},
		{2, 21, false, "ahead of the log"},
		{0, 0, true, ""},
	} {
		got, reason := feed(l, &shipv1.Open{StateEpoch: 1, LastGeneration: c.last, Term: c.term})
		if got != c.log || reason != c.reason {
			t.Errorf("term %d last %d: log %v reason %q", c.term, c.last, got, reason)
		}
	}
	if got, reason := feed(leaderInfo{stateEpoch: 1, floor: 5, last: 20}, &shipv1.Open{StateEpoch: 1, LastGeneration: 4}); got || reason != "below the floor" {
		t.Errorf("below the floor: %v %q", got, reason)
	}
	if got, reason := feed(leaderInfo{stateEpoch: 1}, &shipv1.Open{}); got || reason != "no state epoch" {
		t.Errorf("empty: %v %q", got, reason)
	}

	// The old leader (term 1) wrote 12 records; the new leader took
	// over from the 10 it had shipped and leads term 2.
	log, buf := logger(t)
	old, leader := openJ(t), openJ(t)
	epoch(t, old, 1)
	epoch(t, leader, 1)
	if err := WriteTerm(old, 1); err != nil {
		t.Fatal(err)
	}
	appendN(t, old, 10, "a")
	old.Sync()
	// What was shipped: the same ten records and the term.
	recs, _ := old.Records(0, 100)
	for _, rec := range recs {
		if err := leader.WriteAt(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteTerm(leader, 1); err != nil {
		t.Fatal(err)
	}
	appendN(t, old, 2, "window")
	if err := WriteTerm(leader, 2); err != nil {
		t.Fatal(err)
	}
	appendN(t, leader, 5, "b")
	s, port := serve(t, log, leader)
	follow(t, log, old, "old", port)
	waitLog(t, buf, `reason="stale term"`)
	caughtUp(t, s, "old", leader)
	same(t, leader, old)
	terms, _ := Terms(old)
	if len(terms) != 2 || terms[1].Term != 2 || terms[1].Start != 10 {
		t.Fatalf("terms after the rebuild %v", terms)
	}
	// The same old leader with nothing written in its window: the
	// log feeds it.
	stop := follow(t, log, old, "old", port)
	stop()
	quiet := openJ(t)
	epoch(t, quiet, 1)
	for _, rec := range recs {
		quiet.WriteAt(rec)
	}
	if err := WriteTerm(quiet, 1); err != nil {
		t.Fatal(err)
	}
	follow(t, log, quiet, "quiet", port)
	waitLog(t, buf, `msg="feeding the log" follower=quiet`)
	caughtUp(t, s, "quiet", leader)
	same(t, leader, quiet)
}

// cutLeader is a leader that sends one chunk of a snapshot and ends.
type cutLeader struct {
	shipv1.UnimplementedJournalShipServiceServer
	entries []*shipv1.Entry
}

func (c *cutLeader) Ship(stream grpc.BidiStreamingServer[shipv1.FollowerMessage, shipv1.LeaderMessage]) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Snapshot{Snapshot: &shipv1.Snapshot{Entries: c.entries}}})
}

// CPT-10: a snapshot the stream cut short leaves the follower empty,
// not half restored, and the next leader rebuilds it whole.
func TestIncompleteSnapshotOpensEmpty(t *testing.T) {
	log, buf := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 1)
	appendN(t, leader, 6, "a")
	leader.Sync()
	leader.Compact()
	var entries []*shipv1.Entry
	leader.Snapshot(func(e journal.Entry) error {
		entries = append(entries, &shipv1.Entry{Key: e.Key, Value: e.Val})
		return nil
	})
	epoch(t, follower, 1)
	appendN(t, follower, 2, "own")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	shipv1.RegisterJournalShipServiceServer(g, &cutLeader{entries: entries[:3]})
	go g.Serve(lis)
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	stop := follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, "snapshot cut short")
	stop()
	g.Stop()
	if follower.Last() != 0 || follower.Compacted() != 0 {
		t.Fatalf("after the cut: last %d floor %d", follower.Last(), follower.Compacted())
	}
	if metas, _ := follower.Metas(); len(metas) != 0 {
		t.Fatalf("metadata after the cut: %v", metas)
	}
	s, port := serve(t, log, leader)
	follow(t, log, follower, "cp-1", port)
	waitLog(t, buf, `reason="no state epoch"`)
	caughtUp(t, s, "cp-1", leader)
	same(t, leader, follower)
}

// CPT-11: the leader's compaction reaches the follower as the
// instruction to compact through the same generation, and both stores
// hold the same floor and the same folded entries, byte for byte.
func TestFollowerCompactsOnInstructionToTheSameFold(t *testing.T) {
	log, _ := logger(t)
	leader, follower := openJ(t), openJ(t)
	leader.CompactAfter = 50
	follower.CompactAfter = 0
	epoch(t, leader, 1)
	s, port := serve(t, log, leader)
	follow(t, log, follower, "cp-1", port)
	for i := 0; i < 3; i++ {
		appendN(t, leader, 40, fmt.Sprintf("r%d", i))
		leader.Delete(journalv1.Kind_KIND_LEASE, fmt.Sprintf("r%d-1", i))
	}
	waitFor(t, "the leader's threshold compaction", func() bool { return leader.Compacted() > 0 })
	caughtUp(t, s, "cp-1", leader)
	waitFor(t, "the follower's compaction", func() bool { return follower.Compacted() == leader.Compacted() })
	same(t, leader, follower)
	var a, b []journal.Entry
	leader.Snapshot(func(e journal.Entry) error { a = append(a, e); return nil })
	follower.Snapshot(func(e journal.Entry) error { b = append(b, e); return nil })
	if len(a) != len(b) || len(a) == 0 {
		t.Fatalf("%d entries on the leader, %d on the follower", len(a), len(b))
	}
	for i := range a {
		if !bytes.Equal(a[i].Key, b[i].Key) || !bytes.Equal(a[i].Val, b[i].Val) {
			t.Fatalf("entry %d differs: %q", i, a[i].Key)
		}
	}
}

// ADR 0055 point 4: the term list grows by one per acquisition at the
// journal's last generation, never repeats a term, and is bounded.
func TestTermsRecordEachAcquisition(t *testing.T) {
	j := openJ(t)
	if terms, err := Terms(j); err != nil || terms != nil {
		t.Fatalf("fresh: %v %v", terms, err)
	}
	if lastTerm(nil) != 0 {
		t.Fatal("last of none")
	}
	appendN(t, j, 3, "a")
	if err := WriteTerm(j, 4); err != nil {
		t.Fatal(err)
	}
	if err := WriteTerm(j, 4); err != nil {
		t.Fatal(err)
	}
	appendN(t, j, 2, "b")
	if err := WriteTerm(j, 5); err != nil {
		t.Fatal(err)
	}
	terms, err := Terms(j)
	if err != nil || len(terms) != 2 || terms[0] != (Term{4, 3}) || terms[1] != (Term{5, 5}) || lastTerm(terms) != 5 {
		t.Fatalf("terms %v %v", terms, err)
	}
	for i := int32(6); i < 6+maxTerms+5; i++ {
		if err := WriteTerm(j, i); err != nil {
			t.Fatal(err)
		}
	}
	terms, _ = Terms(j)
	if len(terms) != maxTerms || terms[0].Term != 6+5+2-2 {
		t.Fatalf("%d terms, first %v", len(terms), terms[0])
	}
	if err := j.SetMeta(TermMetaKey, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, err := Terms(j); err == nil {
		t.Fatal("a corrupt list read")
	}
	c := &Candidate{}
	if c.Followers() != nil {
		t.Fatal("followers without a shipper")
	}
}

// scriptedLeader sends a script to whoever opens, then ends the stream.
type scriptedLeader struct {
	shipv1.UnimplementedJournalShipServiceServer
	script []*shipv1.LeaderMessage
}

func (s *scriptedLeader) Ship(stream grpc.BidiStreamingServer[shipv1.FollowerMessage, shipv1.LeaderMessage]) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	for _, m := range s.script {
		if err := stream.Send(m); err != nil {
			return err
		}
	}
	return nil
}

func serveScript(t *testing.T, script ...*shipv1.LeaderMessage) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	shipv1.RegisterJournalShipServiceServer(g, &scriptedLeader{script: script})
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	return port
}

func recordsMsg(recs ...*journalv1.Record) *shipv1.LeaderMessage {
	return &shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Records{Records: &shipv1.Records{Records: recs}}}
}

func metaMsg(name string, val []byte) *shipv1.LeaderMessage {
	return &shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Meta{Meta: &shipv1.Meta{Name: name, Value: val}}}
}

// CPT-7, CPT-11: the client refuses what would break its log: a
// record that leaves a hole, a compaction instruction that is no
// generation; an empty batch is nothing; a leader's End is logged
// with its reason; a corrupt term list on the follower's own disk
// refuses to open a stream at all.
func TestClientRefusesWhatWouldBreakItsLog(t *testing.T) {
	log, buf := logger(t)
	hole := lease("x")
	hole.Generation = 7
	follower := openJ(t)
	stop := follow(t, log, follower, "cp-1", serveScript(t, recordsMsg(), recordsMsg(hole)))
	waitLog(t, buf, "leaves a hole")
	stop()
	if follower.Last() != 0 {
		t.Fatalf("the hole landed: last %d", follower.Last())
	}
	stop = follow(t, log, follower, "cp-1", serveScript(t, metaMsg(journal.CompactedMetaKey, []byte{1, 2})))
	waitLog(t, buf, "compacted_through of 2 bytes")
	stop()
	stop = follow(t, log, follower, "cp-1", serveScript(t, &shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_End{End: &shipv1.End{Reason: "scripted"}}}))
	waitLog(t, buf, `msg="shipping ended by the leader"`)
	waitLog(t, buf, `reason=scripted`)
	stop()
	if err := follower.SetMeta(TermMetaKey, []byte("{")); err != nil {
		t.Fatal(err)
	}
	follow(t, log, follower, "cp-1", serveScript(t))
	waitLog(t, buf, `msg="shipping stream ended"`)
	waitLog(t, buf, "ship_term")
}

// The leader's side of a stream that is not a follower's: a first
// message that is no Open is refused, a stream closed before its Open
// ends, a follower that half-closes ends with the failure logged, and
// a leader whose own term list is corrupt cannot feed anyone.
func TestShipperRefusesAStreamThatIsNoFollowers(t *testing.T) {
	log, buf := logger(t)
	leader := openJ(t)
	epoch(t, leader, 1)
	_, port := serve(t, log, leader)
	conn, err := grpc.NewClient("127.0.0.1:"+port, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := shipv1.NewJournalShipServiceClient(conn)
	stream, err := client.Ship(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stream.Send(&shipv1.FollowerMessage{Body: &shipv1.FollowerMessage_Ack{Ack: &shipv1.Ack{Generation: 1}}})
	if _, err := stream.Recv(); err == nil || !strings.Contains(err.Error(), "must open") {
		t.Fatalf("an ack first: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if stream, err = client.Ship(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := stream.Recv(); err == nil {
		t.Fatal("a cancelled stream answered")
	}
	// Open, then half-close: the receive loop ends with EOF while the
	// stream's context lives.
	r := dialRaw(t, port, &shipv1.Open{Replica: "half", StateEpoch: 1})
	if msg := r.next(t, 2*time.Second); msg.GetMeta() == nil {
		t.Fatalf("first %v", msg)
	}
	r.stream.CloseSend()
	waitLog(t, buf, `reason="stream failed"`)
	waitLog(t, buf, "follower=half")
	if err := leader.SetMeta(TermMetaKey, []byte("{")); err != nil {
		t.Fatal(err)
	}
	r = dialRaw(t, port, &shipv1.Open{Replica: "cp-1", StateEpoch: 1})
	select {
	case out := <-r.in:
		if out.err == nil || !strings.Contains(out.err.Error(), "ship_term") {
			t.Fatalf("a corrupt term list on the leader: %v %v", out.msg, out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no answer")
	}
}

// CPT-9, CPT-10: a follower that goes away in the middle of its
// snapshot ends the leader's stream at the chunk that cannot be sent;
// nothing waits for it.
func TestASnapshotCutByTheFollowerEndsTheStream(t *testing.T) {
	log, buf := logger(t)
	leader := openJ(t)
	leader.CompactAfter = 0
	epoch(t, leader, 1)
	// Enough live entries for the chunks to outrun grpc's window.
	for i := 0; i < 20000; i++ {
		leader.Append(lease(fmt.Sprintf("k-%05d-%s", i, strings.Repeat("x", 200))))
	}
	leader.Sync()
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	_, port := serve(t, log, leader)
	r := dialRaw(t, port, &shipv1.Open{Replica: "gone", StateEpoch: 1})
	if msg := r.next(t, 5*time.Second); msg.GetSnapshot() == nil {
		t.Fatalf("first %v", msg)
	}
	r.cancel()
	waitFor(t, "the stream to end", func() bool {
		return !strings.Contains(buf.String(), "snapshot sent") && strings.Contains(buf.String(), "feeding a snapshot")
	})
	time.Sleep(200 * time.Millisecond)
	if strings.Contains(buf.String(), "snapshot sent") {
		t.Fatalf("the cut snapshot was sent whole:\n%s", buf.String())
	}
}

// A term list that does not parse refuses the acquisition's write.
func TestWriteTermRefusesACorruptList(t *testing.T) {
	j := openJ(t)
	if err := j.SetMeta(TermMetaKey, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if err := WriteTerm(j, 1); err == nil || !strings.Contains(err.Error(), "ship_term") {
		t.Fatalf("corrupt list: %v", err)
	}
}

// CPT-10: a follower whose next record a compaction folded while it
// was fed is ended with "below the floor" and comes back for a
// snapshot.
func TestAFollowerBehindTheFloorIsEndedForASnapshot(t *testing.T) {
	log, buf := logger(t)
	leader := openJ(t)
	leader.CompactAfter = 0
	epoch(t, leader, 1)
	appendN(t, leader, (ShipWindow+1)*ShipBatch, "a")
	leader.Sync()
	_, port := serve(t, log, leader)
	r := dialRaw(t, port, &shipv1.Open{Replica: "behind", StateEpoch: 1})
	var last uint64
	for msg := r.next(t, 500*time.Millisecond); msg != nil; msg = r.next(t, 500*time.Millisecond) {
		if recs := msg.GetRecords(); recs != nil {
			last = recs.GetRecords()[len(recs.GetRecords())-1].GetGeneration()
		}
	}
	if last != ShipWindow*ShipBatch {
		t.Fatalf("the window held at %d", last)
	}
	// The leader folds everything, the follower's next record with it.
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	r.ack(t, last)
	var end *shipv1.End
	for msg := r.next(t, 2*time.Second); msg != nil; msg = r.next(t, 2*time.Second) {
		if end = msg.GetEnd(); end != nil {
			break
		}
	}
	if end == nil || end.GetReason() != "below the floor" {
		t.Fatalf("end %v\n%s", end, buf.String())
	}
}
