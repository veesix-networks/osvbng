// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Mirror is the UP's durable copy of the desired state the CP has
// asserted (ADR 0022, research/up-intended-state.md UPS-5 to UPS-9):
// every entity with the generation and association epoch it arrived
// in, plus the applied generation and the dataplane identity. It is
// what lets a VPP that restarted while the CP was unreachable be
// reprogrammed at once, and what makes an agent restart a no-op for
// the dataplane. The CP's journal stays the record; this is v0's opdb
// moved to the side of the CUPS split where it is useful.
//
// Rule 5: the values are contract entities. No sw_if_index, table
// number or VPP name is ever written here; adoption rebuilds every
// handle from the dataplane.
//
// An acknowledged entity is on disk (UPS-5; v0's fire-and-forget
// checkpoint lost sessions): a batch stages its writes and flushes them
// with one fsync before its statuses and its ack leave (ADR 0010's
// batches). One fsync per entity, as the first cut did, held the agent
// to about 135 entities a second on a loaded box (vbng #279's storm).
type Mirror struct {
	log *slog.Logger
	// mu guards closed: pebble panics on a closed database, and the
	// agent's stream goroutine can outlive the mirror by a few calls
	// during shutdown. A write after Close is an error, not a crash.
	mu     sync.RWMutex
	closed bool
	db     *pebble.DB
	// top is Generation's value (see there).
	top atomic.Uint64
}

var errMirrorClosed = errors.New("mirror is closed")

// do runs fn against the open database or reports closed.
func (m *Mirror) do(fn func(db *pebble.DB) error) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return errMirrorClosed
	}
	return fn(m.db)
}

// Record is one mirrored entity.
type Record struct {
	Type       string
	ID         string
	Entity     *upv1.Entity
	Generation uint64
	Epoch      uint64
}

// Key layout. Type and id are separated by NUL, which no contract id
// contains, so a '/' in an id cannot split a key.
const (
	entityPrefix   = "e/"
	metaApplied    = "m/applied"
	metaAssocEpoch = "m/assoc-epoch"
	metaDpIdentity = "m/dp/identity"
	metaDpEpoch    = "m/dp/epoch"
	// The UP's state epoch (TR-459 Recovery Time Stamp role, ADR 0026)
	// is created with the store and the CP's is the one last synced.
	metaStateEpoch   = "m/state-epoch"
	metaCpStateEpoch = "m/cp-state-epoch"
	envelopeHeader   = 16 // generation then epoch, big endian
	entitySeparator  = "\x00"
)

// OpenMirror opens or creates the mirror under dir. A store pebble
// cannot open is moved aside and a fresh one is created (UPS-19): the
// agent must start, adopt the dataplane and let the CP's full sync
// rebuild the mirror, rather than refuse to run with subscribers
// forwarding underneath it. The move keeps the evidence.
func OpenMirror(log *slog.Logger, dir string) (*Mirror, error) {
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		aside := fmt.Sprintf("%s.corrupt-%d", dir, time.Now().Unix())
		log.Error("mirror unreadable, starting empty", "dir", dir, "moved_to", aside, "err", err)
		if mvErr := os.Rename(dir, aside); mvErr != nil && !errors.Is(mvErr, os.ErrNotExist) {
			return nil, fmt.Errorf("open mirror: %w (and could not move it aside: %v)", err, mvErr)
		}
		if db, err = pebble.Open(dir, &pebble.Options{}); err != nil { // covskip: a parent that allowed the move aside allows the create
			return nil, fmt.Errorf("open mirror: %w", err)
		}
	}
	m := &Mirror{log: log, db: db}
	if recs, _, err := m.List(); err == nil {
		for _, r := range recs {
			m.noteGeneration(r.Generation)
		}
	}
	// What was applied had been mirrored first, deletions included,
	// which leave no record to scan (Generation).
	m.noteGeneration(m.Applied())
	// A store without an epoch is a new UP state (fresh or moved
	// aside): the CP sees a changed epoch and treats the sessions it
	// placed here as lost (R-174).
	if m.StateEpoch() == 0 {
		if err := m.setUint(metaStateEpoch, uint64(time.Now().UnixNano())); err != nil { // covskip: pebble treats a WAL failure as fatal and the store was just opened
			db.Close()
			return nil, fmt.Errorf("open mirror: %w", err)
		}
	}
	return m, nil
}

// StateEpoch is this UP's state epoch, advertised in Hello.
func (m *Mirror) StateEpoch() uint64 { return m.getUint(metaStateEpoch) }

// CpStateEpoch is the CP state epoch of the last sync, zero before the
// first.
func (m *Mirror) CpStateEpoch() uint64 { return m.getUint(metaCpStateEpoch) }

func (m *Mirror) SetCpStateEpoch(epoch uint64) error { return m.setUint(metaCpStateEpoch, epoch) }

func (m *Mirror) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	return m.db.Close()
}

func entityKey(typeName, id string) []byte {
	return []byte(entityPrefix + typeName + entitySeparator + id)
}

// Put records an entity as applied at gen in association epoch epoch,
// durable when it returns.
func (m *Mirror) Put(typeName, id string, e *upv1.Entity, gen, epoch uint64) error {
	return m.put(typeName, id, e, gen, epoch, pebble.Sync)
}

// Stage records an entity like Put without waiting for the disk: a
// batch stages each entity and makes them durable together with one
// Flush before anything is acknowledged (ADR 0010's batches; one fsync
// per entity held the agent to about 135 entities a second, vbng #279).
func (m *Mirror) Stage(typeName, id string, e *upv1.Entity, gen, epoch uint64) error {
	return m.put(typeName, id, e, gen, epoch, pebble.NoSync)
}

// Flush makes every staged write and deletion durable.
func (m *Mirror) Flush() error {
	err := m.do(func(db *pebble.DB) error { return db.LogData(nil, pebble.Sync) })
	if err != nil {
		return fmt.Errorf("mirror flush: %w", err)
	}
	return nil
}

func (m *Mirror) put(typeName, id string, e *upv1.Entity, gen, epoch uint64, opts *pebble.WriteOptions) error {
	body, err := proto.Marshal(e)
	if err != nil { // covskip: a generated message always marshals
		return fmt.Errorf("mirror put %s/%s: %w", typeName, id, err)
	}
	val := make([]byte, envelopeHeader, envelopeHeader+len(body))
	binary.BigEndian.PutUint64(val[0:8], gen)
	binary.BigEndian.PutUint64(val[8:16], epoch)
	val = append(val, body...)
	err = m.do(func(db *pebble.DB) error { return db.Set(entityKey(typeName, id), val, opts) })
	if err != nil {
		return fmt.Errorf("mirror put %s/%s: %w", typeName, id, err)
	}
	m.noteGeneration(gen)
	return nil
}

// Delete forgets an entity; deleting an absent one is not an error.
// Staged like Stage: durable at the next Flush or synced write. A
// deletion lost to a crash leaves a record the next life reprograms
// and the CP's audit then removes, never a lost session.
func (m *Mirror) Delete(typeName, id string) error {
	err := m.do(func(db *pebble.DB) error { return db.Delete(entityKey(typeName, id), pebble.NoSync) })
	if err != nil {
		return fmt.Errorf("mirror delete %s/%s: %w", typeName, id, err)
	}
	return nil
}

// Entity is one mirrored entity, nil when the mirror holds none or its
// record cannot be read: what orders a deletion, which carries no
// entity (deleteOrdered), where nil ranks as configuration.
func (m *Mirror) Entity(typeName, id string) *upv1.Entity {
	var e *upv1.Entity
	_ = m.do(func(db *pebble.DB) error {
		val, closer, err := db.Get(entityKey(typeName, id))
		if err != nil {
			return err
		}
		defer closer.Close()
		out := &upv1.Entity{}
		if len(val) >= envelopeHeader && proto.Unmarshal(val[envelopeHeader:], out) == nil {
			e = out
		}
		return nil
	})
	return e
}

// List returns every mirrored entity in key order. A record that does
// not decode is skipped and counted, never fatal: one bad record must
// not hide the rest of the desired state from a recovering dataplane.
func (m *Mirror) List() ([]Record, int, error) {
	var out []Record
	bad := 0
	err := m.do(func(db *pebble.DB) error {
		iter, err := db.NewIter(&pebble.IterOptions{
			LowerBound: []byte(entityPrefix),
			UpperBound: []byte(entityPrefix[:1] + string(entityPrefix[1]+1)),
		})
		if err != nil { // covskip: do refused a closed store already, and NewIter has no other failure
			return err
		}
		defer iter.Close()
		out, bad = decodeRecords(iter)
		return iter.Error()
	})
	return out, bad, err
}

func decodeRecords(iter *pebble.Iterator) ([]Record, int) {
	var out []Record
	bad := 0
	for iter.First(); iter.Valid(); iter.Next() {
		key := bytes.TrimPrefix(iter.Key(), []byte(entityPrefix))
		typeName, id, ok := bytes.Cut(key, []byte(entitySeparator))
		val := iter.Value()
		if !ok || len(val) < envelopeHeader {
			bad++
			continue
		}
		e := &upv1.Entity{}
		if err := proto.Unmarshal(val[envelopeHeader:], e); err != nil {
			bad++
			continue
		}
		out = append(out, Record{
			Type:       string(typeName),
			ID:         string(id),
			Entity:     e,
			Generation: binary.BigEndian.Uint64(val[0:8]),
			Epoch:      binary.BigEndian.Uint64(val[8:16]),
		})
	}
	return out, bad
}

// Generation is the generation the mirror has been brought to,
// reported as mirror_generation in StatusReport (UPS-15) after every
// batch: the highest an entity was mirrored at, or the highest applied
// when that is later. It is kept as the writes land (the store's scan
// at open, then each put) rather than read back: a decode of every
// record per report made each batch cost the whole mirror, two fifths
// of the agent's CPU at 4000 sessions in vbng #279's storm. A deletion
// writes no record to take a generation from, so the applied
// generation carries it: a batch is applied only once it was mirrored,
// its deletions with it. Left to the puts alone, the mirror's
// generation stayed below the applied one for good once sessions had
// gone, on a user plane that was converged, where an operator is told
// to read the two as equal (osvbng #965).
func (m *Mirror) Generation() uint64 { return m.top.Load() }

// noteGeneration raises the top generation to gen.
func (m *Mirror) noteGeneration(gen uint64) {
	for {
		cur := m.top.Load()
		if gen <= cur || m.top.CompareAndSwap(cur, gen) {
			return
		}
	}
}

func (m *Mirror) setUint(key string, v uint64) error { return m.putUint(key, v, pebble.Sync) }

func (m *Mirror) putUint(key string, v uint64, opts *pebble.WriteOptions) error {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], v)
	return m.do(func(db *pebble.DB) error { return db.Set([]byte(key), raw[:], opts) })
}

func (m *Mirror) getUint(key string) uint64 {
	var out uint64
	_ = m.do(func(db *pebble.DB) error {
		val, closer, err := db.Get([]byte(key))
		if err != nil {
			return err
		}
		defer closer.Close()
		if len(val) == 8 {
			out = binary.BigEndian.Uint64(val)
		}
		return nil
	})
	return out
}

func (m *Mirror) getString(key string) string {
	var out string
	_ = m.do(func(db *pebble.DB) error {
		val, closer, err := db.Get([]byte(key))
		if err != nil {
			return err
		}
		defer closer.Close()
		out = string(val)
		return nil
	})
	return out
}

// Applied is the generation the UP last fully applied, what Hello
// advertises (ADR 0010).
func (m *Mirror) Applied() uint64 { return m.getUint(metaApplied) }

func (m *Mirror) SetApplied(gen uint64) error {
	m.noteGeneration(gen)
	return m.setUint(metaApplied, gen)
}

// StageApplied records the applied generation like SetApplied without
// waiting for the disk; the Flush of the batches it covers makes it
// durable with them. A synced write of its own after every live batch
// was half of the agent's time in a release wave (vbng #287).
func (m *Mirror) StageApplied(gen uint64) error {
	m.noteGeneration(gen)
	return m.putUint(metaApplied, gen, pebble.NoSync)
}

// AssociationEpoch is the CP's epoch from the last Welcome.
func (m *Mirror) AssociationEpoch() uint64 { return m.getUint(metaAssocEpoch) }

func (m *Mirror) SetAssociationEpoch(epoch uint64) error { return m.setUint(metaAssocEpoch, epoch) }

// Dataplane returns the identity of the dataplane life the mirror was
// last programmed into and the UP's dataplane epoch counter. The
// identity is node-local (a VPP punt region's device and inode) and
// never crosses the SCi; only the counter does (rule 5, UPS-8).
func (m *Mirror) Dataplane() (identity string, epoch uint64) {
	return m.getString(metaDpIdentity), m.getUint(metaDpEpoch)
}

func (m *Mirror) SetDataplane(identity string, epoch uint64) error {
	return m.do(func(db *pebble.DB) error {
		b := db.NewBatch()
		defer b.Close()
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], epoch)
		if err := b.Set([]byte(metaDpIdentity), []byte(identity), nil); err != nil { // covskip: a batch set is an in-memory append that does not fail
			return err
		}
		if err := b.Set([]byte(metaDpEpoch), raw[:], nil); err != nil { // covskip: as above
			return err
		}
		return b.Commit(pebble.Sync)
	})
}
