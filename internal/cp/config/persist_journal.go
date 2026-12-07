// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// JournalLog is the slice of the shard's journal the journal store
// uses (internal/journal).
type JournalLog interface {
	Append(rec *journalv1.Record) (uint64, error)
	Delete(kind journalv1.Kind, key string) (uint64, error)
	Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error
	Sync() error
}

// Journal keeps the generations in the shard's journal (ADR 0090
// point 6, CPP-10): one record of KIND_CONFIG_GENERATION per retained
// generation, keyed by its zero-padded number so a replay is in
// generation order, holding the same JSON the file store writes. A
// pair's follower receives them with the journal's shipping and a
// snapshot, so the CP that takes over loads the generations the leader
// committed. Retention is a deletion per generation dropped, which the
// shipping also carries.
type Journal struct {
	log    *slog.Logger
	j      JournalLog
	retain int
}

// NewJournal is the store over j keeping retain generations.
func NewJournal(log *slog.Logger, j JournalLog, retain int) *Journal {
	if retain < 1 {
		retain = 1
	}
	return &Journal{log: log, j: j, retain: retain}
}

func genKey(number uint64) string { return fmt.Sprintf("%020d", number) }

func (s *Journal) put(r Record) error {
	raw, err := json.Marshal(r)
	if err != nil { // covskip: a Record is plain data that always marshals
		return err
	}
	_, err = s.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_CONFIG_GENERATION, Key: genKey(r.Number),
		Body: &journalv1.Record_ConfigGeneration{ConfigGeneration: &journalv1.ConfigGeneration{Record: raw}}})
	return err
}

// Save writes the generation durably, then drops the oldest past the
// retention. The generation written is the commit; the drop is
// housekeeping, as the Kubernetes store's prune is (Kubernetes.Save): a
// read or a deletion the journal refuses there is logged and the next
// save trims to the retention again. Failing the save on it would
// refuse a commit whose generation is in the journal already, which a
// restart, or the follower that takes over, then runs.
func (s *Journal) Save(r Record) error {
	if err := s.put(r); err != nil {
		return err
	}
	if keys, err := s.keys(); err != nil {
		s.log.Warn("config generation not pruned, retrying at the next commit", "saved", r.Number, "err", err)
	} else {
		for len(keys) > s.retain {
			if _, err := s.j.Delete(journalv1.Kind_KIND_CONFIG_GENERATION, keys[0]); err != nil {
				s.log.Warn("config generation not pruned, retrying at the next commit", "generation", keys[0], "err", err)
				break
			}
			keys = keys[1:]
		}
	}
	return s.j.Sync()
}

// Confirm clears the generation's unconfirmed mark; a generation no
// longer retained is nothing to confirm.
func (s *Journal) Confirm(number uint64) error {
	records, err := s.Load()
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.Number == number {
			r.Unconfirmed = false
			if err := s.put(r); err != nil {
				return err
			}
			return s.j.Sync()
		}
	}
	return nil
}

// Load returns the retained generations in ascending order.
func (s *Journal) Load() ([]Record, error) {
	live, keys, err := s.fold()
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(keys))
	for _, k := range keys {
		var r Record
		if err := json.Unmarshal(live[k], &r); err != nil {
			return nil, fmt.Errorf("configuration generation %s: %w", k, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Journal) keys() ([]string, error) {
	_, keys, err := s.fold()
	return keys, err
}

// fold is the kind's live state: a replay hands every record not yet
// compacted, a rewrite and a deletion included, and the newest record
// of a key is its value (journal.proto, Record).
func (s *Journal) fold() (map[string][]byte, []string, error) {
	live := map[string][]byte{}
	err := s.j.Replay(journalv1.Kind_KIND_CONFIG_GENERATION, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(live, rec.GetKey())
		} else {
			live[rec.GetKey()] = rec.GetConfigGeneration().GetRecord()
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	keys := make([]string, 0, len(live))
	for k := range live {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return live, keys, nil
}
