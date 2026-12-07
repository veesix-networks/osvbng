// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"log/slog"
	"time"

	"google.golang.org/grpc"

	shipv1 "github.com/veesix-networks/osvbng/gen/ship/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The snapshot (ADR 0055 point 3, CPT-10): the leader's live entries
// and metadata at one instant, sent in chunks, then the log above the
// snapshot's floor as records. The follower marks its store while the
// snapshot is applied and empties it if the stream ends first, so no
// replica ever leads from half a snapshot.

// sendSnapshot streams the leader's snapshot and returns its floor,
// the generation the log is fed from.
func (s *Shipper) sendSnapshot(stream grpc.BidiStreamingServer[shipv1.FollowerMessage, shipv1.LeaderMessage], log *slog.Logger) (uint64, error) {
	started := time.Now()
	var chunk []*shipv1.Entry
	size, entries := 0, 0
	send := func(done bool) error {
		msg := &shipv1.Snapshot{Entries: chunk, Done: done}
		chunk, size = nil, 0
		return stream.Send(&shipv1.LeaderMessage{Body: &shipv1.LeaderMessage_Snapshot{Snapshot: msg}})
	}
	floor, err := s.j.Snapshot(func(e journal.Entry) error {
		chunk = append(chunk, &shipv1.Entry{Key: e.Key, Value: e.Val})
		size += len(e.Key) + len(e.Val)
		entries++
		if len(chunk) == snapshotChunk || size >= journal.ShipBatchBytes {
			return send(false)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := send(true); err != nil { // covskip: a stream gone before the last chunk fails an earlier chunk's send first
		return 0, err
	}
	log.Info("snapshot sent", "entries", entries, "floor", floor, "duration", time.Since(started))
	return floor, nil
}

// restore applies the snapshot's chunks on the follower: the first
// marks and empties the store, the last clears the mark; a stream that
// ends in between ends with an empty store (journal.EndRestore).
type restore struct {
	log     *slog.Logger
	j       *journal.Journal
	open    bool
	entries int
	started time.Time
}

func (r *restore) apply(snap *shipv1.Snapshot) error {
	if !r.open {
		if err := r.j.BeginRestore(); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
			return err
		}
		r.open, r.started = true, time.Now()
	}
	entries := make([]journal.Entry, len(snap.GetEntries()))
	for i, e := range snap.GetEntries() {
		entries[i] = journal.Entry{Key: e.GetKey(), Val: e.GetValue()}
	}
	if err := r.j.RestoreEntries(entries); err != nil { // covskip: as above
		return err
	}
	r.entries += len(entries)
	if !snap.GetDone() {
		return nil
	}
	if err := r.j.EndRestore(true); err != nil { // covskip: as above
		return err
	}
	r.open = false
	r.log.Info("snapshot applied", "entries", r.entries, "generation", r.j.Last(), "duration", time.Since(r.started))
	return nil
}

// abandon empties the store when the stream ended mid-snapshot.
func (r *restore) abandon() error {
	if !r.open {
		return nil
	}
	r.open = false
	r.log.Warn("snapshot cut short, store emptied", "entries", r.entries)
	return r.j.EndRestore(false)
}
