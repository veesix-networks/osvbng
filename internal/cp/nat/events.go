// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Events is the export log (ADR 0062 point 12; design/cgnat.md, the
// fourth section's "The event record and the exporter"): one
// KIND_NAT_EVENT record per IPFIX event, written by the allocator
// beside the mapping record and the log line, by the pipeline's
// exhaustion handlers and by the recorder, keyed by a zero-padded
// sequence so replay order is key order. Nothing is written while the
// tree holds no collector: a deployment without IPFIX pays no journal
// write for it. A record is deleted by the exporter's sweep once every
// collector's cursor has passed it or it aged out of retention.
//
// The exhaustion and quota kinds are rate limited here, before they are
// written (rfc8158 5.2's SHOULD; Brandon 2026-11-24: one per key per
// RateLimitInterval, fixed): the pool for Addresses Exhausted, the
// outside address and protocol for Ports Exhausted, the instance and
// inside address for the quota. The suppressed count is every
// collector's, since the limit is the CP's.
type Events struct {
	log *slog.Logger
	j   Journal
	now func() time.Time

	mu         sync.Mutex
	enabled    bool
	seq        uint64
	last       map[rateKey]time.Time
	suppressed uint64
	// changed is closed and replaced on every append: the exporters'
	// wake-up (Changed).
	changed chan struct{}
}

// RateLimitInterval is the CP's limit on the exhaustion and quota
// records: one per key per interval, the logging sampler's interval
// (reading 6 of design/cgnat.md's fourth section).
const RateLimitInterval = logging.SampleInterval

type rateKey struct {
	kind                   journalv1.NatEventRecord_Kind
	pool, instance, inside string
	outside                string
	protocol               uint32
}

func NewEvents(log *slog.Logger, j Journal) *Events {
	return &Events{log: log, j: j, now: time.Now, last: map[rateKey]time.Time{}, changed: make(chan struct{})}
}

// Restore replays the kind on start to find the next sequence: the
// highest key plus one, so a record written after a restart sorts after
// every record before it.
func (e *Events) Restore() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.j.Replay(journalv1.Kind_KIND_NAT_EVENT, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			return nil
		}
		n, err := strconv.ParseUint(rec.GetKey(), 10, 64)
		if err != nil {
			return fmt.Errorf("nat event record %q: not a sequence", rec.GetKey())
		}
		if n >= e.seq {
			e.seq = n + 1
		}
		return nil
	})
}

// SetEnabled says whether a collector is configured: events are written
// only then (the reconciler calls it on every commit).
func (e *Events) SetEnabled(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enabled = on
}

// Enabled reports whether events are being written.
func (e *Events) Enabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enabled
}

// Changed is closed when an event is appended; a reader takes a new one
// after each wake.
func (e *Events) Changed() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.changed
}

// Suppressed is how many exhaustion and quota records the rate limit
// held back.
func (e *Events) Suppressed() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.suppressed
}

// Record appends the event when a collector is configured; the instant
// is the CP's clock now unless the caller set it. An exhaustion or
// quota record inside its key's interval is counted and dropped. A
// refused append is logged: the mapping record and the log line stand,
// the collector misses one record (the journal's own failure is the
// shard's, not this exporter's to retry).
func (e *Events) Record(rec *journalv1.NatEventRecord) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.enabled {
		return
	}
	now := e.now()
	if rec.GetAt() == nil {
		rec.At = timestamppb.New(now)
	}
	if k, limited := rateKeyOf(rec); limited {
		if last, ok := e.last[k]; ok && now.Sub(last) < RateLimitInterval {
			e.suppressed++
			return
		}
		e.last[k] = now
		// Keys are bounded by the live mappings and pools; an entry
		// older than the interval is dead weight, so the map is pruned
		// as it grows.
		if len(e.last) > 4096 {
			for k, t := range e.last {
				if now.Sub(t) >= RateLimitInterval {
					delete(e.last, k)
				}
			}
		}
	}
	key := fmt.Sprintf("%020d", e.seq)
	if _, err := e.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_EVENT, Key: key,
		Body: &journalv1.Record_NatEvent{NatEvent: rec}}); err != nil {
		e.log.Error("nat event record failed", "kind", rec.GetKind().String(), "err", err)
		return
	}
	e.seq++
	close(e.changed)
	e.changed = make(chan struct{})
}

// rateKeyOf is the rate limit's key for the kinds it applies to.
func rateKeyOf(rec *journalv1.NatEventRecord) (rateKey, bool) {
	switch rec.GetKind() {
	case journalv1.NatEventRecord_KIND_ADDRESSES_EXHAUSTED:
		return rateKey{kind: rec.GetKind(), pool: rec.GetPool()}, true
	case journalv1.NatEventRecord_KIND_PORTS_EXHAUSTED:
		return rateKey{kind: rec.GetKind(), outside: rec.GetOutsideAddress(), protocol: rec.GetProtocol()}, true
	case journalv1.NatEventRecord_KIND_QUOTA:
		return rateKey{kind: rec.GetKind(), instance: rec.GetNetworkInstance(), inside: rec.GetInsideAddress()}, true
	}
	return rateKey{}, false
}

// After is the exporter's read: the live events after a key, in key
// order, at most limit.
func (e *Events) After(after string, limit int, fn func(key string, rec *journalv1.NatEventRecord) error) error {
	return e.j.ReplayAfter(journalv1.Kind_KIND_NAT_EVENT, after, limit, func(r *journalv1.Record) error {
		return fn(r.GetKey(), r.GetNatEvent())
	})
}

// Forget deletes one event record: the sweep's, once every collector
// has it or it aged out.
func (e *Events) Forget(key string) error {
	_, err := e.j.Delete(journalv1.Kind_KIND_NAT_EVENT, key)
	return err
}

// blockEvent is the allocation or de-allocation record of one block
// (rfc8158 4.6.10), the allocator's two call sites.
func blockEvent(kind journalv1.NatEventRecord_Kind, p *Pool, m *mapping, b block) *journalv1.NatEventRecord {
	return &journalv1.NatEventRecord{Kind: kind, Pool: m.pool, PoolId: p.Entity.GetNatInstanceId(),
		NetworkInstance: m.instance, InsideAddress: m.inside,
		OutsideAddress: b.addr.String(), PortStart: uint32(b.start), PortEnd: uint32(b.end)}
}
