// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// File keeps generations as one JSON file each under a directory, the
// store outside Kubernetes (the compose rig, the containerlab suites,
// bare metal; Kubernetes is the cluster's, ADR 0050). It exists because configuration
// now drives placed entities: a CP that restarted on Memory came back
// with an empty running tree and swept every circuit and group off its
// UPs (tests/02-recovery cp_kill). Each generation is written to a
// temporary file, fsynced and renamed, so a crash mid-write leaves
// either the previous set or the new one, never a torn record.
type File struct {
	log    *slog.Logger
	mu     sync.Mutex
	dir    string
	retain int
}

func NewFile(log *slog.Logger, dir string, retain int) (*File, error) {
	if retain < 1 {
		retain = 1
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &File{log: log, dir: dir, retain: retain}, nil
}

func (f *File) path(number uint64) string {
	return filepath.Join(f.dir, fmt.Sprintf("gen-%020d.json", number))
}

func (f *File) write(r Record) error {
	data, err := json.Marshal(r)
	if err != nil { // covskip: a Record is plain data that always marshals
		return err
	}
	tmp, err := os.CreateTemp(f.dir, "gen-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, f.path(r.Number))
	}
	if err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// Save writes the generation, then removes the oldest past the
// retention. The renamed file is the commit; the removal is
// housekeeping, as the Kubernetes store's prune is (Kubernetes.Save): a
// listing or a removal refused there is logged and the next save trims
// to the retention again. Failing the save on it would refuse a commit
// whose generation is on disk already, which a restart then runs.
func (f *File) Save(r Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.write(r); err != nil {
		return err
	}
	names, err := filepath.Glob(filepath.Join(f.dir, "gen-*.json"))
	if err != nil {
		f.log.Warn("config generation not pruned, retrying at the next commit", "saved", r.Number, "err", err)
		return nil
	}
	sort.Strings(names)
	for len(names) > f.retain {
		if err := os.Remove(names[0]); err != nil {
			f.log.Warn("config generation not pruned, retrying at the next commit", "file", filepath.Base(names[0]), "err", err)
			break
		}
		names = names[1:]
	}
	return nil
}

func (f *File) Confirm(number uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.read(f.path(number))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	r.Unconfirmed = false
	return f.write(r)
}

func (f *File) read(name string) (Record, error) {
	var r Record
	data, err := os.ReadFile(name)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("%s: %w", filepath.Base(name), err)
	}
	return r, nil
}

// Load returns the retained generations in ascending order; the zero
// padded file names sort that way on their own.
func (f *File) Load() ([]Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	names, err := filepath.Glob(filepath.Join(f.dir, "gen-*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	records := make([]Record, 0, len(names))
	for _, name := range names {
		r, err := f.read(name)
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, nil
}
