// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Record is one committed generation in its persisted form: the whole
// running tree as JSON_IETF plus the metadata history shows. Storing
// the full tree per generation is what makes rollback a forward commit
// of an earlier tree (ADR 0019); v0 stored change lists and its
// rollback never worked.
type Record struct {
	Number    uint64
	Principal string
	Frontend  string
	Message   string
	At        time.Time
	Tree      []byte
	// Unconfirmed marks a confirmed commit awaiting confirmation, and
	// RevertTo the generation to restore if it never comes. A restart
	// before confirmation restores RevertTo (RFC 6241 8.4.1, CFG-40).
	Unconfirmed bool
	RevertTo    uint64
}

// Persistence stores generations where every CP replica can read them:
// Secrets in the cluster under Kubernetes (ADR 0050 point 2), files
// under the data directory for the compose rig and the containerlab
// suites, memory in tests. Load returns records in ascending
// generation order.
type Persistence interface {
	Save(r Record) error
	Confirm(number uint64) error
	Load() ([]Record, error)
}

// OpenStore opens the store -config-store names (ADR 0050 point 4):
// "file" under dir, "kubernetes" as Secrets named for instance in the
// pod's namespace, "journal" as records in the shard's journal j (ADR
// 0090 point 6); each keeps retain generations.
func OpenStore(log *slog.Logger, kind, dir, instance string, retain int, j JournalLog) (Persistence, error) {
	switch kind {
	case "file":
		return NewFile(log, dir, retain)
	case "kubernetes":
		return NewKubernetes(log, instance, retain)
	case "journal":
		return NewJournal(log, j, retain), nil
	}
	return nil, fmt.Errorf("config store %q: file, kubernetes or journal", kind)
}

// Memory keeps the last Retain generations in process memory.
type Memory struct {
	mu      sync.Mutex
	Retain  int
	records []Record
}

func NewMemory(retain int) *Memory {
	if retain < 1 {
		retain = 1
	}
	return &Memory{Retain: retain}
}

func (m *Memory) Save(r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, r)
	if len(m.records) > m.Retain {
		m.records = m.records[len(m.records)-m.Retain:]
	}
	return nil
}

func (m *Memory) Confirm(number uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.records {
		if m.records[i].Number == number {
			m.records[i].Unconfirmed = false
		}
	}
	return nil
}

func (m *Memory) Load() ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Record(nil), m.records...), nil
}
