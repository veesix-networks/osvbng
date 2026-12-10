// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package journal is the ADR 0011 per-shard journal: the typed record
// log of ADR 0031 in embedded pebble. It is simultaneously the
// desired-state log the SCi streams from, the durability record of
// every lease, session context and admission, and (later) the
// replication stream shipped to follower CP instances.
//
// Layout, one keyspace per journal:
//
//	r<kind><generation>  the log: one Record per append, in order
//	s<kind><key>         the snapshot: the live value of a key, folded
//	                     from the log by compaction
//	m<name>              metadata (epochs, the compaction floor)
//
// Records are typed by kind (api/proto/osvbng/journal/v1) and every kind
// is replayed on its own, in generation order, snapshot first and then
// the log, to the component that owns it: the CP server replays apply,
// the ipam component lease, the pipeline core session-context and
// admission. A kind's records are independent of every other kind's,
// which is what lets each owner restore itself without a central
// switch (ADR 0031 point 1). The generation is allocated here, across
// kinds, so one sequence orders the whole shard; a record keeps the
// generation it was written at through compaction (RS-8).
//
// Compaction (RS-13) folds the log into the snapshot: a keyed kind's
// record sets or, when deleted, removes its key; an apply record sets
// one snapshot entry per upserted entity and removes one per deletion,
// per placement, which is the fold cp.Server.applyToState performs in
// memory. The log below the floor is then dropped, so the store is
// bounded by the live records plus at most CompactAfter log records,
// never by history. It runs here on the leader at the threshold and on
// demand; a follower compacts on the leader's instruction alone
// (CompactThrough, shipped as the compacted_through metadata in its
// place), so both stores hold the same floor and the same fold (ADR
// 0055 point 3, CPT-11). There is no partial replay yet: generation
// resume for the SCi needs the log above the floor and lands with it.
//
// Shipping (ADR 0055 point 3; context/design/cp-takeover.md) reads
// the committed log: Records returns what the writer has committed
// above a generation, in generation order across kinds, and Committed
// is the wake for more; the log on disk is the shipper's queue, so no
// record is ever buffered for a follower and no append waits for one
// (CPT-9). Metadata writes are rare and overwrite their key, so a
// follower cannot read them from the log: WatchMeta hands each one to
// the shipper with its position, the last generation allocated before
// it, which is where the follower writes it (CPT-7). The follower's
// side is WriteAt (a record at the leader's generation), CompactThrough
// and the restore of a snapshot (BeginRestore, RestoreEntries,
// EndRestore): a snapshot is marked in metadata while it is applied
// and a journal opened with the mark is emptied first (CPT-10).
//
// Durability model (cp-performance-and-logging.md, v0 evidence):
// appends write the WAL WITHOUT fsync and a background syncer
// group-commits at most every syncInterval. fsync-per-record was
// exactly v0's checkpointSession disease; the accepted trade is a
// few-millisecond durability window on CP-only context, which loses
// nothing the UP holds and nothing a re-establishment cannot rebuild.
// Metadata writes (association epoch) and compactions stay
// synchronous: they are rare and ordering-critical.
//
// Appends never wait on a Pebble commit (vbng #298). An append
// validates and marshals its record on its caller, takes the next
// generation and its place in the write queue under amu, and returns;
// one writer goroutine commits the queue in order, as groups of one
// Pebble batch each. Under a lock held across Set, the storm's 32
// punt workers queued behind each other's memtable insert and behind
// every commit Pebble stalled: a memtable rotation or a compaction's
// batch closes the old WAL with an fsync inside the commit (233 ms in
// the storm's trace). Appenders waiting on a group commit instead were
// measured and lost: a parked appender's wake made the median append
// 131 us against the lock's 2 us. What can refuse an append (the
// record's validation, its marshalling, a closed journal) refuses it
// before the caller moves memory (RS-2); a commit the writer cannot
// make is fatal, as a WAL failure is inside Pebble. The window above
// gains the queue's delay, which a stalled commit widens to the stall,
// and the queue's bound is the backpressure that caps it. One writer
// committing in generation order keeps the visible log a contiguous
// prefix (RS-4: a replica ships it, a restart replays it, and neither
// can tell a hole from a lost record).
package journal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

const (
	logPrefix      = 'r'
	snapshotPrefix = 's'
	metaPrefix     = 'm'

	// CompactedMetaKey holds the compaction floor: every log record at
	// or below it has been folded into the snapshot and dropped. It is
	// the one metadata a follower acts on instead of storing: shipped,
	// it is the instruction to compact through the same generation.
	CompactedMetaKey = "compacted_through"
	// StateEpochMetaKey holds the shard's state epoch (ADR 0026), minted
	// by the CP server when the journal has none and shipped to every
	// replica, so a takeover's Welcome carries the epoch the UPs hold
	// (CPT-12). Named here because the server writes it and the
	// shipper reads it.
	StateEpochMetaKey = "state_epoch"
	// restoringMetaKey marks a snapshot being applied: set with the
	// keyspace cleared, removed when the last entry is in. A journal
	// opened with it holds half a snapshot nobody may lead from, and
	// is emptied (ADR 0055 point 3, CPT-10).
	restoringMetaKey = "snapshot_in_progress"

	// ShipBatchBytes bounds one Records read: a batch of shipped
	// records stays well inside grpc's 4 MB receive limit whatever the
	// apply records hold.
	ShipBatchBytes = 1 << 20

	syncInterval = 2 * time.Millisecond

	// DefaultCompactAfter is the log length that triggers a compaction:
	// large enough that a storm of appends amortizes the fold, small
	// enough that a restart replays seconds of history, not days.
	DefaultCompactAfter = 10000

	// maxGroupBytes bounds one group commit. Pebble turns a batch over
	// half its memtable (2 MB by default) into a flushable batch, which
	// rotates the WAL with an fsync inside the commit.
	maxGroupBytes = 1 << 20

	// writeQueue is the backpressure budget: appends queued behind a
	// stalled commit before an appender waits. The storm at 3000 a
	// second appends about 36000 records a second, so a 233 ms stall
	// queues 8400; this holds twice that, about 5 MB of records.
	writeQueue = 1 << 14
)

// ErrClosed refuses an append to a closed journal.
var ErrClosed = errors.New("journal: closed")

// ErrBelowFloor is Records' answer when the generation after the one
// asked for has been folded into the snapshot: the log cannot feed
// from there and a follower takes a snapshot instead (CPT-10).
var ErrBelowFloor = errors.New("journal: below the compaction floor")

// MetaWrite is one metadata write as a watcher receives it: the name
// and value, and the position it followed, the last generation
// allocated before it. A follower holding the records through Gen
// writes it next, which is "in its place" (CPT-7).
type MetaWrite struct {
	Gen  uint64
	Name string
	Val  []byte
}

// Entry is one raw key and value of a snapshot, the store's own
// layout: the follower writes it as it is.
type Entry struct {
	Key, Val []byte
}

// generationField is the Record field Append adds to a record
// marshalled without it: a protobuf decoder merges a field that
// follows the rest, so the stored value is the record at its
// generation, byte for byte what marshalling it whole would decode to.
var generationField = (&journalv1.Record{}).ProtoReflect().Descriptor().Fields().ByName("generation").Number()

// write is one queued log record, its key carrying its generation.
type write struct {
	key, val []byte
}

type Journal struct {
	db *pebble.DB

	// Logger receives what the background compaction cannot return.
	Logger *slog.Logger
	// CompactAfter is the log length at which the journal compacts in
	// the background; set before the first append. Zero never compacts
	// on the threshold: a follower compacts on instruction alone.
	CompactAfter int

	// amu orders allocation with the queue: a generation is taken and
	// its record queued in one critical section, so the queue, and the
	// writer's commits, are in generation order. It is held across the
	// send, which waits only when the queue is full (the backpressure).
	amu     sync.Mutex
	nextGen uint64
	closed  bool
	writes  chan write

	// mu covers the fields below and is never held across a Pebble
	// call. lastGen is the last committed generation; only the writer
	// moves it, so a compaction that reads it reads committed records.
	mu      sync.Mutex
	lastGen uint64
	// floor is the compaction floor; logLen counts the log records
	// above it, the compaction trigger.
	floor  uint64
	logLen int
	// committed wakes what waits for the writer to reach a generation;
	// changed is the same wake as a channel, closed and replaced on
	// every commit, for a shipper that also waits on a context.
	committed *sync.Cond
	changed   chan struct{}
	// watchers receive every metadata write with its position; one
	// that cannot keep up is closed, never waited for (CPT-9).
	watchers map[*metaWatcher]struct{}
	// restoring is set between BeginRestore and EndRestore.
	restoring bool

	writerDone chan struct{}
	syncReq    chan struct{}
	compactReq chan struct{}
	stop       chan struct{}
	done       sync.WaitGroup
}

func Open(dir string) (*Journal, error) {
	return open(dir, vfs.Default)
}

// open takes the filesystem so tests can inject disk failures (pebble
// panics rather than erroring on a closed database, so a failing
// filesystem is the only way to reach the error paths below).
func open(dir string, fs vfs.FS) (*Journal, error) {
	// Pebble's defaults (a 4 MB memtable, writes stopped while two wait
	// to flush) suit a read-mostly store. The journal is the CP's
	// write path: every admission, lease and apply is a record, and at
	// a thousand setups a second the memtable filled every few seconds.
	// On a disk whose fsync takes 20 ms (a VM's virtual disk) each
	// flush stalled the writer, the writer's queue filled, every punt
	// worker waited on Append, and the punt queues dropped frames: a
	// million in tests/55-scale-mlx5's RADIUS run, DHCPRELEASEs among
	// them, which are never resent. A memtable eight times larger with
	// four allowed to wait for their flush rides out the disk at most
	// 128 MB of memory, a tenth of the CP's at 100,000 subscribers.
	db, err := pebble.Open(dir, &pebble.Options{
		FS:                          fs,
		MemTableSize:                32 << 20,
		MemTableStopWritesThreshold: 4,
	})
	if err != nil {
		return nil, fmt.Errorf("open journal: %w", err)
	}
	j := &Journal{
		db:           db,
		Logger:       slog.Default(),
		CompactAfter: DefaultCompactAfter,
		writes:       make(chan write, writeQueue),
		writerDone:   make(chan struct{}),
		syncReq:      make(chan struct{}, 1),
		compactReq:   make(chan struct{}, 1),
		stop:         make(chan struct{}),
		changed:      make(chan struct{}),
		watchers:     make(map[*metaWatcher]struct{}),
	}
	j.committed = sync.NewCond(&j.mu)
	// Half a snapshot is no journal to lead from (CPT-10): the mark
	// outlived the restore, so the store is emptied before anything
	// reads it, and the replica comes back for a whole one.
	if _, marked, err := j.GetMeta(restoringMetaKey); err != nil { // covskip: as below
		db.Close()
		return nil, err
	} else if marked {
		j.Logger.Warn("journal holds an incomplete snapshot, opening empty")
		if err := j.clear(nil); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
			db.Close()
			return nil, err
		}
	}
	if err := j.loadLastGeneration(); err != nil { // covskip: pebble panics on a closed database and a fresh open has nothing to fail on
		db.Close()
		return nil, err
	}
	j.nextGen = j.lastGen
	j.done.Add(2)
	go j.writeLoop()
	go j.syncLoop()
	go j.compactLoop()
	return j, nil
}

// loadLastGeneration recovers the allocation point: the newest log
// record of any kind, or the compaction floor when the log is empty,
// so a generation is never reused after a restart.
func (j *Journal) loadLastGeneration() error {
	raw, ok, err := j.GetMeta(CompactedMetaKey)
	if err != nil { // covskip: pebble panics on a closed database and a fresh open has nothing to fail on
		return err
	}
	j.floor, j.lastGen, j.logLen = 0, 0, 0
	if ok {
		j.floor = binary.BigEndian.Uint64(raw)
		j.lastGen = j.floor
	}
	return j.scan(logKey(0, 0), []byte{logPrefix + 1}, func(key, _ []byte) error {
		j.lastGen = max(j.lastGen, binary.BigEndian.Uint64(key[2:]))
		j.logLen++
		return nil
	})
}

// writeLoop is the log's one writer: it takes the first queued record,
// then every record already queued up to maxGroupBytes, and commits
// them as one batch. The queue is in generation order, so the commits
// are too. It ends when Close closes the queue, after committing all
// of it.
func (j *Journal) writeLoop() {
	defer close(j.writerDone)
	for w := range j.writes {
		batch := j.db.NewBatch()
		batch.Set(w.key, w.val, nil)
		n, size := 1, len(w.val)
	drain:
		for size < maxGroupBytes {
			select {
			case w, ok := <-j.writes:
				if !ok {
					break drain
				}
				batch.Set(w.key, w.val, nil)
				n++
				size += len(w.val)
			default:
				break drain
			}
		}
		if err := batch.Commit(pebble.NoSync); err != nil { // covskip: pebble treats a WAL write failure as fatal and never returns it
			// The appends were acknowledged when queued; nothing can
			// carry this to them, and a hole in the log is what RS-4
			// forbids, so the writer stops the CP as Pebble would.
			panic(fmt.Sprintf("journal: commit of acknowledged records failed: %v", err))
		}
		batch.Close()
		j.mu.Lock()
		j.lastGen += uint64(n)
		j.logLen += n
		compact := j.CompactAfter > 0 && j.logLen >= j.CompactAfter
		j.committed.Broadcast()
		close(j.changed)
		j.changed = make(chan struct{})
		j.mu.Unlock()
		request(j.syncReq)
		if compact {
			request(j.compactReq)
		}
	}
}

// caughtUp waits until the writer has committed every record appended
// before the call, so a read after an append sees it.
func (j *Journal) caughtUp() {
	j.amu.Lock()
	target := j.nextGen
	j.amu.Unlock()
	j.mu.Lock()
	for j.lastGen < target {
		j.committed.Wait()
	}
	j.mu.Unlock()
}

// syncLoop is the group-commit engine: coalesces sync requests so a
// storm of appends costs one WAL fsync per interval, not one per
// session.
func (j *Journal) syncLoop() {
	defer j.done.Done()
	for {
		select {
		case <-j.stop:
			return
		case <-j.syncReq:
			time.Sleep(syncInterval)
			for {
				select {
				case <-j.syncReq:
					continue
				default:
				}
				break
			}
			j.db.LogData(nil, pebble.Sync)
		}
	}
}

// compactLoop runs the threshold compactions off the append path. A
// compaction that fails leaves the log as it was; the next append over
// the threshold asks again, and the failure is logged because nothing
// on the append path can carry it.
func (j *Journal) compactLoop() {
	defer j.done.Done()
	for {
		select {
		case <-j.stop:
			return
		case <-j.compactReq:
			if err := j.Compact(); err != nil {
				j.Logger.Error("journal compaction failed", "err", err)
			}
		}
	}
}

// request asks a background loop for a pass; one pending request is
// enough, so a storm of asks costs nothing.
func request(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Sync forces an immediate WAL fsync of every record appended before
// it; shutdown and tests.
func (j *Journal) Sync() error {
	j.caughtUp()
	return j.db.LogData(nil, pebble.Sync)
}

// Close refuses new appends, lets the writer commit what was queued
// before it, then stops the background loops and the database.
func (j *Journal) Close() error {
	j.amu.Lock()
	j.closed = true
	close(j.writes)
	j.amu.Unlock()
	<-j.writerDone
	close(j.stop)
	// The workers and every reader in flight (reader below): pebble
	// reads an sstable through file handles Close releases, so a
	// Records or Snapshot still iterating would fault.
	j.done.Wait()
	if err := j.Sync(); err != nil { // covskip: pebble treats a WAL sync failure as fatal and never returns it
		j.db.Close()
		return err
	}
	return j.db.Close()
}

// reader admits a read of the store that outlives the caller's locks
// (Records, Snapshot) and holds Close until it is released: the
// shipper's handler reads on a gRPC goroutine that Stop does not wait
// for, and a read on a closed pebble faults instead of failing (seen
// in hosted CI on vbng #397). A read after Close is refused by name.
func (j *Journal) reader() (func(), error) {
	j.amu.Lock()
	defer j.amu.Unlock()
	if j.closed {
		return nil, ErrClosed
	}
	j.done.Add(1)
	return j.done.Done, nil
}

func logKey(kind journalv1.Kind, gen uint64) []byte {
	k := make([]byte, 10)
	k[0] = logPrefix
	k[1] = byte(kind)
	binary.BigEndian.PutUint64(k[2:], gen)
	return k
}

func snapshotKey(kind journalv1.Kind, key string) []byte {
	return append([]byte{snapshotPrefix, byte(kind)}, key...)
}

// kindOf is the one place a body is tied to its kind: a record's kind
// must be the kind of its body, so a replay by kind never hands an
// owner another owner's message.
func kindOf(rec *journalv1.Record) journalv1.Kind {
	switch rec.GetBody().(type) {
	case *journalv1.Record_Apply:
		return journalv1.Kind_KIND_APPLY
	case *journalv1.Record_Lease:
		return journalv1.Kind_KIND_LEASE
	case *journalv1.Record_SessionContext:
		return journalv1.Kind_KIND_SESSION_CONTEXT
	case *journalv1.Record_Admission:
		return journalv1.Kind_KIND_ADMISSION
	case *journalv1.Record_NatPool:
		return journalv1.Kind_KIND_NAT_POOL
	case *journalv1.Record_NatMapping:
		return journalv1.Kind_KIND_NAT_MAPPING
	case *journalv1.Record_NatEvent:
		return journalv1.Kind_KIND_NAT_EVENT
	case *journalv1.Record_L2TpTunnel:
		return journalv1.Kind_KIND_L2TP_TUNNEL
	case *journalv1.Record_ConfigGeneration:
		return journalv1.Kind_KIND_CONFIG_GENERATION
	case *journalv1.Record_L2TpMessage:
		return journalv1.Kind_KIND_L2TP_MESSAGE
	case *journalv1.Record_L2TpCall:
		return journalv1.Kind_KIND_L2TP_CALL
	}
	return journalv1.Kind_KIND_UNSPECIFIED
}

// lastKind is the highest kind the store holds, the bound of a walk
// over every kind (the shipper's iterators); it moves with the enum.
const lastKind = journalv1.Kind_KIND_L2TP_CALL

func validate(rec *journalv1.Record) error {
	switch {
	case rec.GetKind() == journalv1.Kind_KIND_UNSPECIFIED:
		return errors.New("journal: record has no kind")
	case rec.GetKind() == journalv1.Kind_KIND_APPLY && (rec.GetDeleted() || rec.GetKey() != ""):
		return errors.New("journal: an apply record is never keyed or deleted")
	case rec.GetKind() != journalv1.Kind_KIND_APPLY && rec.GetKey() == "":
		return fmt.Errorf("journal: a %s record needs a key", rec.GetKind())
	case rec.GetDeleted() && rec.GetBody() != nil:
		return errors.New("journal: a deletion carries no body")
	case !rec.GetDeleted() && kindOf(rec) != rec.GetKind():
		return fmt.Errorf("journal: record kind %s does not match its body", rec.GetKind())
	}
	return nil
}

// Append queues one record at the next generation, which it sets on
// the record and returns. It returns once the record holds its place
// in the write queue: the writer commits it to the WAL behind the
// records before it, and the syncer makes it durable within
// syncInterval of that (the package's durability model). A refused
// record returns its error with nothing queued and its generation
// unset (RS-2).
func (j *Journal) Append(rec *journalv1.Record) (uint64, error) {
	if err := validate(rec); err != nil {
		return 0, err
	}
	rec.Generation = 0
	raw, err := proto.Marshal(rec)
	if err != nil { // covskip: a validated record always marshals
		return 0, err
	}
	j.amu.Lock()
	if j.closed {
		j.amu.Unlock()
		return 0, ErrClosed
	}
	j.nextGen++
	gen := j.nextGen
	j.writes <- write{key: logKey(rec.GetKind(), gen), val: protowire.AppendVarint(protowire.AppendTag(raw, generationField, protowire.VarintType), gen)}
	j.amu.Unlock()
	rec.Generation = gen
	return gen, nil
}

// Delete appends the deletion record of a key (ADR 0031: deletions are
// records, so a replica and a restart see the withdrawal in order).
func (j *Journal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	return j.Append(&journalv1.Record{Kind: kind, Key: key, Deleted: true})
}

// scan visits every key in [lower, upper) in order with a copy of its
// value; the one iterator path every read shares. A snapshot reads
// through its own reader (Snapshot).
func (j *Journal) scan(lower, upper []byte, fn func(key, val []byte) error) error {
	return scanIn(j.db, lower, upper, fn)
}

func scanIn(r pebble.Reader, lower, upper []byte, fn func(key, val []byte) error) error {
	iter, err := r.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil { // covskip: pebble panics on a closed database and NewIter has no other failure
		return err
	}
	defer iter.Close()
	for iter.First(); iter.Valid(); iter.Next() {
		val := make([]byte, len(iter.Value()))
		copy(val, iter.Value())
		if err := fn(iter.Key(), val); err != nil {
			return err
		}
	}
	return iter.Error()
}

// unmarshal decodes a stored record, naming the entry by generation
// for the log and by key for the snapshot when it cannot.
func unmarshal(key, val []byte) (*journalv1.Record, error) {
	rec := &journalv1.Record{}
	if err := proto.Unmarshal(val, rec); err != nil {
		if key[0] == logPrefix {
			return nil, fmt.Errorf("journal record %d: %w", binary.BigEndian.Uint64(key[2:]), err)
		}
		return nil, fmt.Errorf("journal snapshot %q: %w", key[2:], err)
	}
	return rec, nil
}

// Replay calls fn for every live record of one kind: the snapshot
// entries, then the log in generation order. This one primitive is
// how every owner restores itself on CP restart (RS-3) and how a
// follower catches up.
func (j *Journal) Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error {
	j.caughtUp()
	visit := func(key, val []byte) error {
		rec, err := unmarshal(key, val)
		if err != nil {
			return err
		}
		return fn(rec)
	}
	if err := j.scan(snapshotKey(kind, ""), []byte{snapshotPrefix, byte(kind) + 1}, visit); err != nil {
		return err
	}
	return j.scan(logKey(kind, 0), logKey(kind+1, 0), visit)
}

// ReplayAfter calls fn for the live records of one kind whose key sorts
// after `after` ("" for every key), in key order, at most limit of them
// (0 for all): the nat exporter's cursor read (ADR 0062 point 12). It
// is right for a kind whose keys sort as they were written (the nat
// events' zero-padded sequences): the log is read first for the keys
// it holds and the keys it withdraws above the cursor, then the
// snapshot from the cursor, skipping what the log withdrew, then the
// log's own live records; both halves are in key order and the
// snapshot's keys are below the log's for such a kind.
func (j *Journal) ReplayAfter(kind journalv1.Kind, after string, limit int, fn func(rec *journalv1.Record) error) error {
	j.caughtUp()
	withdrawn := map[string]bool{}
	var live []*journalv1.Record
	if err := j.scan(logKey(kind, 0), logKey(kind+1, 0), func(key, val []byte) error {
		rec, err := unmarshal(key, val)
		if err != nil {
			return err
		}
		if rec.GetKey() <= after {
			return nil
		}
		if rec.GetDeleted() {
			// The tombstone withdraws the snapshot's entry and any
			// earlier live record of the key in the log.
			withdrawn[rec.GetKey()] = true
			live = slices.DeleteFunc(live, func(r *journalv1.Record) bool { return r.GetKey() == rec.GetKey() })
			return nil
		}
		delete(withdrawn, rec.GetKey())
		live = append(live, rec)
		return nil
	}); err != nil {
		return err
	}
	n := 0
	emit := func(rec *journalv1.Record) error {
		if limit > 0 && n >= limit {
			return errReplayDone
		}
		n++
		return fn(rec)
	}
	lower := append(snapshotKey(kind, after), 0)
	err := j.scan(lower, []byte{snapshotPrefix, byte(kind) + 1}, func(key, val []byte) error {
		rec, err := unmarshal(key, val)
		if err != nil {
			return err
		}
		if withdrawn[rec.GetKey()] {
			return nil
		}
		return emit(rec)
	})
	for i := 0; err == nil && i < len(live); i++ {
		err = emit(live[i])
	}
	if errors.Is(err, errReplayDone) {
		return nil
	}
	return err
}

// errReplayDone stops a ReplayAfter at its limit.
var errReplayDone = errors.New("replay limit reached")

// Compact folds the log into the snapshot and drops it, in one
// synchronous batch so a crash leaves either the old log or the new
// snapshot, never both or neither. Records appended while it runs are
// above the floor and untouched.
func (j *Journal) Compact() error {
	j.mu.Lock()
	through := j.lastGen
	j.mu.Unlock()
	return j.compact(through)
}

// CompactThrough is the follower's compaction (CPT-11): the leader
// compacted through this generation and shipped the instruction in
// its place, so the records are committed here before the fold runs.
// The fold is a function of the records alone, so both stores hold
// the same snapshot after it. One at or below the floor is done.
func (j *Journal) CompactThrough(through uint64) error {
	j.mu.Lock()
	for j.lastGen < through {
		j.committed.Wait()
	}
	done := through <= j.floor
	j.mu.Unlock()
	if done {
		return nil
	}
	return j.compact(through)
}

func (j *Journal) compact(through uint64) error {
	batch := j.db.NewBatch()
	defer batch.Close()
	folded := 0
	err := j.scan(logKey(0, 0), []byte{logPrefix + 1}, func(key, val []byte) error {
		if binary.BigEndian.Uint64(key[2:]) > through {
			return nil
		}
		rec, err := unmarshal(key, val)
		if err != nil {
			return err
		}
		j.fold(batch, rec)
		folded++
		return batch.Delete(key, nil)
	})
	if err != nil {
		return err
	}
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], through)
	if err := batch.Set(metaKey(CompactedMetaKey), raw[:], nil); err != nil { // covskip: a batch write fails only on a closed batch
		return err
	}
	if err := batch.Commit(pebble.Sync); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
		return err
	}
	j.mu.Lock()
	j.floor = through
	j.logLen -= folded
	// The instruction's place is the generation it folded through: a
	// follower holding the records through it folds the same.
	j.publishLocked(MetaWrite{Gen: through, Name: CompactedMetaKey, Val: raw[:]})
	j.mu.Unlock()
	return nil
}

// SetCompactAfter changes the threshold on a journal in use and returns
// the previous one: a follower turns its own compaction off while it
// is fed and back on when it leads (CPT-11).
func (j *Journal) SetCompactAfter(n int) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	prev := j.CompactAfter
	j.CompactAfter = n
	return prev
}

// Last is the last committed generation, the point the visible log
// reaches.
func (j *Journal) Last() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.lastGen
}

// Committed is closed at the next commit: the wake for a Records
// reader that found nothing new.
func (j *Journal) Committed() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.changed
}

// Records reads the committed log above a generation in generation
// order across kinds, at most limit records and about ShipBatchBytes,
// and nothing when there is none yet. ErrBelowFloor says the record
// after the generation was folded away, which a compaction running
// beside the read can also do, so the result is checked for the
// contiguity the log guarantees rather than the floor alone.
func (j *Journal) Records(after uint64, limit int) ([]*journalv1.Record, error) {
	release, err := j.reader()
	if err != nil {
		return nil, err
	}
	defer release()
	j.mu.Lock()
	floor, last := j.floor, j.lastGen
	j.mu.Unlock()
	if after < floor {
		return nil, ErrBelowFloor
	}
	if after >= last || limit < 1 {
		return nil, nil
	}
	// One iterator per kind from the generation after, merged on the
	// generation: the keys order by kind first.
	var iters []*pebble.Iterator
	for kind := journalv1.Kind_KIND_APPLY; kind <= lastKind; kind++ {
		it, err := j.db.NewIter(&pebble.IterOptions{LowerBound: logKey(kind, after+1), UpperBound: logKey(kind+1, 0)})
		if err != nil { // covskip: pebble panics on a closed database and NewIter has no other failure
			return nil, err
		}
		it.First()
		iters = append(iters, it)
	}
	defer func() {
		for _, it := range iters {
			it.Close()
		}
	}()
	var out []*journalv1.Record
	size := 0
	for len(out) < limit && size < ShipBatchBytes {
		var next *pebble.Iterator
		var nextGen uint64
		for _, it := range iters {
			if !it.Valid() {
				continue
			}
			if gen := binary.BigEndian.Uint64(it.Key()[2:]); next == nil || gen < nextGen {
				next, nextGen = it, gen
			}
		}
		if next == nil || nextGen > last {
			break
		}
		rec, err := unmarshal(next.Key(), next.Value())
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
		size += len(next.Value())
		next.Next()
	}
	for i, rec := range out {
		if rec.GetGeneration() != after+uint64(i)+1 {
			return nil, ErrBelowFloor
		}
	}
	return out, nil
}

// WriteAt queues a shipped record at its own generation (ADR 0055
// point 3): the follower's log is the leader's, so the generation is
// the record's and must be the next one, which keeps the log the
// contiguous prefix a replica can lead from (CPT-7). It commits and
// becomes durable as an append does.
func (j *Journal) WriteAt(rec *journalv1.Record) error {
	if err := validate(rec); err != nil {
		return err
	}
	gen := rec.GetGeneration()
	raw, err := proto.Marshal(rec)
	if err != nil { // covskip: a validated record always marshals
		return err
	}
	j.amu.Lock()
	defer j.amu.Unlock()
	if j.closed {
		return ErrClosed
	}
	j.mu.Lock()
	restoring := j.restoring
	j.mu.Unlock()
	if restoring {
		return errors.New("journal: a record shipped while a snapshot is being applied")
	}
	if gen != j.nextGen+1 {
		return fmt.Errorf("journal: shipped record %d after %d leaves a hole", gen, j.nextGen)
	}
	j.nextGen = gen
	j.writes <- write{key: logKey(rec.GetKind(), gen), val: raw}
	return nil
}

// metaWatcher is one WatchMeta subscription; a closed one has left
// the map, so it is never closed twice.
type metaWatcher struct {
	ch chan MetaWrite
}

// WatchMeta delivers every metadata write made after the call, with
// its position, on a channel of the given depth. A watcher that lets
// it fill is closed, because the journal never waits for a follower
// (CPT-9); the shipper reads the close as the follower lagging. Stop
// ends the watch.
func (j *Journal) WatchMeta(depth int) (<-chan MetaWrite, func()) {
	w := &metaWatcher{ch: make(chan MetaWrite, depth)}
	j.mu.Lock()
	j.watchers[w] = struct{}{}
	j.mu.Unlock()
	return w.ch, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.watchers, w)
	}
}

func (j *Journal) publishLocked(mw MetaWrite) {
	for w := range j.watchers {
		select {
		case w.ch <- mw:
		default:
			close(w.ch)
			delete(j.watchers, w)
		}
	}
}

// Metas returns every metadata key and value, the current values a
// follower is brought level with once it holds the log to this point;
// the restore mark is the store's own and never ships.
func (j *Journal) Metas() ([]MetaWrite, error) {
	var out []MetaWrite
	err := j.scan([]byte{metaPrefix}, []byte{metaPrefix + 1}, func(key, val []byte) error {
		if name := string(key[1:]); name != restoringMetaKey {
			out = append(out, MetaWrite{Name: name, Val: val})
		}
		return nil
	})
	return out, err
}

// Snapshot visits every live snapshot entry and metadata key at one
// instant, in key order, and returns the compaction floor of that
// instant: the log above it is what follows (ADR 0055 point 3,
// CPT-10). The restore mark is left out; a leader never carries one.
func (j *Journal) Snapshot(fn func(e Entry) error) (uint64, error) {
	release, err := j.reader()
	if err != nil {
		return 0, err
	}
	defer release()
	snap := j.db.NewSnapshot()
	defer snap.Close()
	var floor uint64
	visit := func(key, val []byte) error {
		if key[0] == metaPrefix {
			switch string(key[1:]) {
			case restoringMetaKey:
				return nil
			case CompactedMetaKey:
				floor = binary.BigEndian.Uint64(val)
			}
		}
		// The iterator owns its key's memory; the value is scan's copy.
		return fn(Entry{Key: bytes.Clone(key), Val: val})
	}
	if err := scanIn(snap, []byte{snapshotPrefix}, []byte{snapshotPrefix + 1}, visit); err != nil {
		return 0, err
	}
	if err := scanIn(snap, []byte{metaPrefix}, []byte{metaPrefix + 1}, visit); err != nil {
		return 0, err
	}
	return floor, nil
}

// BeginRestore starts applying a snapshot: the writer is drained, the
// store is emptied and marked, so a crash before EndRestore opens
// empty (CPT-10). Nothing may be written through WriteAt or SetMeta
// until EndRestore.
func (j *Journal) BeginRestore() error {
	j.caughtUp()
	j.mu.Lock()
	j.restoring = true
	j.mu.Unlock()
	return j.clear([]byte{1})
}

// clear empties the keyspace in one synchronous batch, leaving the
// restore mark set when mark is given and removed otherwise.
func (j *Journal) clear(mark []byte) error {
	batch := j.db.NewBatch()
	defer batch.Close()
	if err := batch.DeleteRange([]byte{0}, []byte{0xff}, nil); err != nil { // covskip: a batch write fails only on a closed batch
		return err
	}
	if mark != nil {
		if err := batch.Set(metaKey(restoringMetaKey), mark, nil); err != nil { // covskip: as above
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

// RestoreEntries writes one chunk of a snapshot as it is.
func (j *Journal) RestoreEntries(entries []Entry) error {
	batch := j.db.NewBatch()
	defer batch.Close()
	for _, e := range entries {
		if err := batch.Set(e.Key, e.Val, nil); err != nil { // covskip: a batch write fails only on a closed batch
			return err
		}
	}
	return batch.Commit(pebble.NoSync)
}

// EndRestore finishes a snapshot: complete removes the mark and the
// journal continues from the snapshot's floor; incomplete (the stream
// ended first) empties the store, which is what opening with the mark
// would do, so the replica comes back for a whole snapshot. Either way
// the positions are reloaded from the store.
func (j *Journal) EndRestore(complete bool) error {
	var err error
	if complete {
		err = j.db.Delete(metaKey(restoringMetaKey), pebble.Sync)
	} else {
		err = j.clear(nil)
	}
	if err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
		return err
	}
	j.amu.Lock()
	defer j.amu.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.restoring = false
	if err := j.loadLastGeneration(); err != nil { // covskip: pebble panics on a closed database and the restore just wrote the keys it reads
		return err
	}
	j.nextGen = j.lastGen
	return nil
}

// Compacted is the compaction floor: the generation the snapshot is
// current at. An owner's state after a replay is current at this
// generation even when its kind's newest records were folded away
// (a deletion leaves no snapshot entry), so the owner takes the
// larger of the floor and the last generation it replayed.
func (j *Journal) Compacted() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.floor
}

// fold applies one log record to the snapshot. A keyed kind replaces
// or withdraws its key; an apply record is a delta over entity keys
// per placement, the same rule the CP server applies in memory.
func (j *Journal) fold(batch *pebble.Batch, rec *journalv1.Record) {
	if rec.GetKind() != journalv1.Kind_KIND_APPLY {
		key := snapshotKey(rec.GetKind(), rec.GetKey())
		if rec.GetDeleted() {
			batch.Delete(key, nil)
			return
		}
		raw, _ := proto.Marshal(rec)
		batch.Set(key, raw, nil)
		return
	}
	apply := rec.GetApply()
	up := apply.GetLogicalUp()
	for _, e := range apply.GetUpserts() {
		typeName, id, err := contract.EntityKey(e)
		if err != nil {
			// A newer CP wrote an entity this build cannot key; the
			// server skips it on replay and the snapshot cannot hold it.
			j.Logger.Error("compaction skipping unknown entity", "err", err)
			continue
		}
		entry := &journalv1.Record{Kind: rec.GetKind(), Generation: rec.GetGeneration(),
			Body: &journalv1.Record_Apply{Apply: &upv1.Apply{LogicalUp: up, Upserts: []*upv1.Entity{e}}}}
		raw, _ := proto.Marshal(entry)
		batch.Set(applySnapshotKey(up, typeName, id), raw, nil)
	}
	for _, d := range apply.GetDeletions() {
		batch.Delete(applySnapshotKey(up, d.GetEntityType(), d.GetEntityId()), nil)
	}
}

// applySnapshotKey names one placed entity; NUL separates the parts
// because none of them may contain it (ids and placement names are
// configuration names).
func applySnapshotKey(logicalUP, typeName, id string) []byte {
	return snapshotKey(journalv1.Kind_KIND_APPLY, logicalUP+"\x00"+typeName+"\x00"+id)
}

func metaKey(name string) []byte {
	return append([]byte{metaPrefix}, name...)
}

// SetMeta is synchronous by design: metadata (association epoch) is
// rare and must never be reordered behind a crash. Its position for a
// watcher is the last generation allocated before it, taken under the
// allocation lock so an append in flight on another goroutine is on
// one side of it or the other, never both. It holds a reader's place
// so Close waits for it and a write after Close is refused, not a
// panic in a closed pebble: the CP's association handler records an
// ended stream while the process shuts down.
func (j *Journal) SetMeta(name string, val []byte) error {
	done, err := j.reader()
	if err != nil {
		return err
	}
	defer done()
	if err := j.db.Set(metaKey(name), val, pebble.Sync); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
		return err
	}
	j.amu.Lock()
	pos := j.nextGen
	j.amu.Unlock()
	j.mu.Lock()
	j.publishLocked(MetaWrite{Gen: pos, Name: name, Val: val})
	j.mu.Unlock()
	return nil
}

func (j *Journal) GetMeta(name string) ([]byte, bool, error) {
	val, closer, err := j.db.Get(metaKey(name))
	if err == pebble.ErrNotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, len(val))
	copy(out, val)
	closer.Close()
	return out, true, nil
}
