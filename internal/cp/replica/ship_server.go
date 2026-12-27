// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shipv1 "github.com/veesix-networks/osvbng/gen/ship/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The leader's shipper (ADR 0055 point 3; design/cp-takeover.md "The
// leader's shipper"). One Ship stream per follower: the feed decision
// on its Open, then the log from its next generation in batches with
// every metadata write in its place, at most ShipWindow batches
// unacknowledged, or a snapshot first when the log cannot feed it.
//
// The journal on disk is the queue: a batch is read from the committed
// log when the window has room, so nothing is buffered per follower
// and no append waits for one (CPT-9), which is the SCi's apply window
// without its in-memory queue. What a follower can fall behind on is
// the metadata it has not taken yet, held per stream in position
// order; ShipQueueMax bounds that, and a follower past it is ended
// with a reason and comes back for the log or a snapshot, as the SCi
// resyncs a UP over its bound (applyq.go).
const (
	// ShipBatch is the records per batch, the SCi's applyBatchMax.
	ShipBatch = 1000
	// ShipWindow is the batches sent and not yet acknowledged before
	// the shipper waits for an acknowledgement.
	ShipWindow = 32
	// ShipQueueMax is the metadata writes a follower may fall behind
	// by; past it the follower is ended.
	ShipQueueMax = 64
	// snapshotChunk is the entries per Snapshot message.
	snapshotChunk = 1000
)

// Follower is one follower as the leader sees it (ADR 0055 point 8):
// the watermark its acknowledgements set, its lag behind the committed
// log, and when it last acknowledged.
type Follower struct {
	Name      string
	Acked     uint64
	Lag       uint64
	LastAckAt time.Time
}

// Shipper serves the Ship RPC over the leader's journal.
type Shipper struct {
	shipv1.UnimplementedJournalShipServiceServer
	log *slog.Logger
	j   *journal.Journal

	mu        sync.Mutex
	followers map[string]*Follower
}

func NewShipper(log *slog.Logger, j *journal.Journal) *Shipper {
	return &Shipper{log: log, j: j, followers: make(map[string]*Follower)}
}

func (s *Shipper) Register(g *grpc.Server) { shipv1.RegisterJournalShipServiceServer(g, s) }

// Followers lists the followers with an open stream, by name.
func (s *Shipper) Followers() []Follower {
	last := s.j.Last()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Follower, 0, len(s.followers))
	for _, f := range s.followers {
		cp := *f
		if last > cp.Acked {
			cp.Lag = last - cp.Acked
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	return out
}

// leaderInfo is what the feed decision needs from the leader's journal.
type leaderInfo struct {
	stateEpoch  uint64
	floor, last uint64
	terms       []Term
}

func (s *Shipper) info() (leaderInfo, error) {
	var info leaderInfo
	raw, ok, err := s.j.GetMeta(journal.StateEpochMetaKey)
	if err != nil { // covskip: pebble panics rather than erroring on a closed journal and its disk cannot fail under a test
		return info, err
	}
	if ok && len(raw) == 8 {
		info.stateEpoch = binary.BigEndian.Uint64(raw)
	}
	if info.terms, err = Terms(s.j); err != nil {
		return info, err
	}
	info.floor, info.last = s.j.Compacted(), s.j.Last()
	return info, nil
}

// feed is the decision (ADR 0055 point 3, CPT-10): the log feeds a
// follower of the leader's state epoch whose last generation is at or
// above the floor and at or below the log's end, and whose tail was
// written under a term the leader led: its term is the leader's, or
// its last generation is at or below the start of the first term it
// lacks. Anything else is a snapshot, with the reason.
func feed(l leaderInfo, o *shipv1.Open) (bool, string) {
	switch {
	case o.GetStateEpoch() == 0:
		return false, "no state epoch"
	case o.GetStateEpoch() != l.stateEpoch:
		return false, "another state epoch"
	case o.GetLastGeneration() < l.floor:
		return false, "below the floor"
	case o.GetLastGeneration() > l.last:
		return false, "ahead of the log"
	case o.GetTerm() > lastTerm(l.terms):
		return false, "unknown term"
	}
	for _, t := range l.terms {
		if t.Term > o.GetTerm() {
			if o.GetLastGeneration() > t.Start {
				return false, "stale term"
			}
			break
		}
	}
	return true, ""
}

// Ship feeds one follower until it falls behind, its log falls below
// the floor, the stream fails or the leader stops.
func (s *Shipper) Ship(stream grpc.BidiStreamingServer[shipv1.FollowerMessage, shipv1.LeaderMessage]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return status.Error(codes.InvalidArgument, "the first message must open")
	}
	ctx := stream.Context()
	log := s.log.With("follower", open.GetReplica())
	// The watch precedes the decision and the snapshot, so a write made
	// during either is in the stream.
	metas, stopWatch := s.j.WatchMeta(ShipQueueMax)
	defer stopWatch()
	info, err := s.info()
	if err != nil { // covskip: pebble panics rather than erroring on a closed journal and its disk cannot fail under a test
		return err
	}
	from := open.GetLastGeneration()
	fromLog, reason := feed(info, open)
	if fromLog {
		log.Info("feeding the log", "from", from+1, "term", open.GetTerm())
	} else {
		log.Info("feeding a snapshot", "reason", reason, "last_generation", from, "term", open.GetTerm())
		if from, err = s.sendSnapshot(stream, log); err != nil {
			return err
		}
	}
	// The watermark starts at what the follower claimed when the log
	// feeds it; a follower being rebuilt holds nothing of this log
	// until it acknowledges the snapshot applied.
	f := &Follower{Name: open.GetReplica()}
	if fromLog {
		f.Acked = from
	}
	s.mu.Lock()
	s.followers[f.Name] = f
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.followers[f.Name] == f {
			delete(s.followers, f.Name)
		}
		s.mu.Unlock()
	}()
	// The follower is brought level with the metadata as it stands,
	// once it holds the log to here; what the watch has delivered by
	// then is older and lands first.
	level := s.j.Last()
	current, err := s.j.Metas()
	if err != nil { // covskip: as above
		return err
	}
	var pending []journal.MetaWrite
	for _, m := range current {
		m.Gen = level
		pending = append(pending, m)
	}

	acks := make(chan uint64, ShipWindow)
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			if ack := msg.GetAck(); ack != nil {
				acks <- ack.GetGeneration()
			}
		}
	}()

	sent := from
	var inflight []uint64
	caughtUp := false
	end := func(reason string) error {
		log.Info("shipping ended", "reason", reason, "acked", f.Acked)
		return stream.Send(&shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_End{End: &shipv1.End{Reason: reason}}})
	}
	for {
		// Every metadata write published so far, before the batch is
		// cut: a write positioned inside the batch would otherwise be
		// read from the watch only after the batch was sent and land
		// behind records past its place (CPT-7). The select below took
		// it only when no batch went out, and hosted CI on vbng #478
		// read association_epoch after records 4 and 5 with its place
		// at 3.
	drain:
		for {
			select {
			case m, ok := <-metas:
				if !ok || len(pending) >= ShipQueueMax {
					return end("lagging")
				}
				pending = append(pending, m)
			default:
				break drain
			}
		}
		// Metadata due: everything positioned at or before what was sent.
		for len(pending) > 0 && pending[0].Gen <= sent {
			m := pending[0]
			pending = pending[1:]
			if err := stream.Send(&shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Meta{Meta: &shipv1.Meta{Name: m.Name, Value: m.Val}}}); err != nil { // covskip: a send fails only on a stream that is gone, which the receive loop reports; which sees it first is timing
				return err
			}
		}
		// A batch, up to the next metadata's place, when the window has
		// room; the wake is taken before the read so a commit between
		// them is not missed.
		wake := s.j.Committed()
		if len(inflight) < ShipWindow {
			limit := ShipBatch
			if len(pending) > 0 && pending[0].Gen-sent < uint64(limit) {
				limit = int(pending[0].Gen - sent)
			}
			recs, err := s.j.Records(sent, limit)
			if errors.Is(err, journal.ErrBelowFloor) {
				return end("below the floor")
			}
			if err != nil { // covskip: a corrupt record on the leader's disk, the journal package's own test
				return err
			}
			if len(recs) > 0 {
				if err := stream.Send(&shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Records{Records: &shipv1.Records{Records: recs}}}); err != nil { // covskip: as for the metadata send above
					return err
				}
				sent = recs[len(recs)-1].GetGeneration()
				inflight = append(inflight, sent)
				continue
			}
		} else {
			wake = nil
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-recvErr:
			if ctx.Err() != nil { // covskip: the stream's context and its receive loop end together; which the select takes first is timing
				return nil
			}
			log.Info("shipping ended", "reason", "stream failed", "err", err, "acked", f.Acked)
			return err
		case <-wake:
		case m, ok := <-metas:
			// A write past the queue's bound, or a watch that filled
			// while a send blocked, is a follower too far behind.
			if !ok || len(pending) >= ShipQueueMax { // covskip: the drain above ends the same follower when the loop is not parked here; which of the two reads the watch is timing
				return end("lagging")
			}
			pending = append(pending, m)
		case g := <-acks:
			n := 0
			for n < len(inflight) && inflight[n] <= g {
				n++
			}
			inflight = inflight[n:]
			s.mu.Lock()
			f.Acked, f.LastAckAt = g, time.Now()
			s.mu.Unlock()
			if !caughtUp && len(inflight) == 0 && g >= s.j.Last() {
				caughtUp = true
				log.Info("follower caught up", "generation", g)
			}
		}
	}
}

var lagDesc = prometheus.NewDesc("osvbng_cp_ship_lag_generations", "Generations the follower has not acknowledged.", []string{"follower"}, nil)

// Collector is the shipper's metric (ADR 0055 point 8): the lag per
// follower with an open stream.
func (s *Shipper) Collector() prometheus.Collector { return lagCollector{s} }

type lagCollector struct{ s *Shipper }

func (lagCollector) Describe(chan<- *prometheus.Desc) {}

func (c lagCollector) Collect(ch chan<- prometheus.Metric) {
	for _, f := range c.s.Followers() {
		ch <- prometheus.MustNewConstMetric(lagDesc, prometheus.GaugeValue, float64(f.Lag), f.Name)
	}
}

// Followers is the state's list (ADR 0055 point 8), empty on a
// candidate that does not serve.
func (c *Candidate) Followers() []Follower {
	if c.Shipper == nil {
		return nil
	}
	return c.Shipper.Followers()
}
