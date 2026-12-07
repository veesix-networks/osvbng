// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// Journal is what the key store and the allocator need of the shard
// journal (ADR 0031): a pool's key is a KIND_NAT_POOL record and a
// session's blocks a KIND_NAT_MAPPING record, both written before the
// thing they describe is used and replayed on start.
type Journal interface {
	Append(rec *journalv1.Record) (uint64, error)
	Delete(kind journalv1.Kind, key string) (uint64, error)
	Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error
	// ReplayAfter is the exporter's cursor read (events.go): the live
	// records of a kind after a key, in key order, at most limit.
	ReplayAfter(kind journalv1.Kind, after string, limit int, fn func(rec *journalv1.Record) error) error
	// The exporter's cursors and sequence numbers ride the journal's
	// meta so a replica resumes where the leader stopped (ADR 0055).
	SetMeta(name string, val []byte) error
	GetMeta(name string) ([]byte, bool, error)
}

// Keys is the per-pool port choice key store (ADR 0062 point 7;
// design/cgnat.md "The key store"): 64 bits of crypto/rand generated
// at the first commit that holds the pool, journaled once, carried on
// the NatPool entity to every UP so a flow resumes with the same
// outside port on whichever member translates it (CGN-40, CGN-67). The
// key never appears in state, a log line, an error or a dump; Set says
// one exists.
type Keys struct {
	j    Journal
	mu   sync.Mutex
	keys map[string]uint64
}

func NewKeys(j Journal) *Keys {
	return &Keys{j: j, keys: map[string]uint64{}}
}

// Restore replays the pool kind on start; a replayed deletion drops
// the key, so a pool deleted and re-created gets a new one.
func (k *Keys) Restore() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.j.Replay(journalv1.Kind_KIND_NAT_POOL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(k.keys, rec.GetKey())
			return nil
		}
		k.keys[rec.GetKey()] = rec.GetNatPool().GetPortKey()
		return nil
	})
}

// Key is the pool's key, generated and journaled at the first ask. A
// refused append keeps nothing: the reconciler asks again on its next
// run, and no UP ever held a key the journal does not.
func (k *Keys) Key(pool string) (uint64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key, ok := k.keys[pool]; ok {
		return key, nil
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil { // covskip: crypto/rand never fails on a supported platform
		return 0, fmt.Errorf("pool %s: generate the port key: %w", pool, err)
	}
	key := binary.BigEndian.Uint64(b[:])
	_, err := k.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_POOL, Key: pool,
		Body: &journalv1.Record_NatPool{NatPool: &journalv1.NatPoolRecord{Name: pool, PortKey: key, CreatedAt: timestamppb.Now()}}})
	if err != nil {
		return 0, fmt.Errorf("pool %s: journal the port key: %w", pool, err)
	}
	k.keys[pool] = key
	return key, nil
}

// Forget drops a pool's key when the pool leaves the tree, in the
// journal first and then in memory: a refused deletion keeps the key
// known, so the reconciler reports it and forgets it on its next pass
// instead of leaving a record a restart would restore for a pool that
// is gone.
func (k *Keys) Forget(pool string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, err := k.j.Delete(journalv1.Kind_KIND_NAT_POOL, pool); err != nil {
		return err
	}
	delete(k.keys, pool)
	return nil
}

// Set reports whether the pool has a key, for state's port-key-set.
func (k *Keys) Set(pool string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.keys[pool]
	return ok
}

// known is every pool with a key, in name order, for the reconciler
// to forget the ones the tree no longer holds.
func (k *Keys) known() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]string, 0, len(k.keys))
	for name := range k.keys {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
