// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// SeedPrincipal is who the seed's generation names in history.
const SeedPrincipal = "bootstrap"

// SeedFile commits the JSON_IETF tree in the file as generation 1 when
// the store holds no generation, and does nothing (nil, nil) when it
// holds one (ADR 0050 point 4, HLM-7). The seed goes through the one
// commit path, so a seed that would not validate fails the CP's start
// by name instead of running a tree no commit checked. gNMI is the only
// writer after it: a chart upgrade that changes the seed changes
// nothing running, which is the point (values as desired state would
// be a second writer).
//
// The seed acknowledges every impact class. On an empty store nothing
// exists for it to disrupt, and a dataplane-restart leaf it sets is
// staged exactly as a first gNMI commit would stage it (CFG-45).
//
// A seed is a stored document like a generation is, written once for a
// deployment and kept across upgrades, so it is read with the same
// upgrade of an earlier revision's form (MergeStored).
func (d *Datastore) SeedFile(path string) (*Generation, error) {
	d.mu.Lock()
	empty := d.gen == 0
	d.mu.Unlock()
	if !empty {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config seed: %w", err)
	}
	v, err := DecodeJSON(data)
	if err != nil {
		return nil, fmt.Errorf("config seed %s: %w", path, err)
	}
	g, err := d.Transaction(CommitRequest{
		Principal:   SeedPrincipal,
		Frontend:    "seed",
		Message:     "seed from " + filepath.Base(path),
		Acknowledge: []Impact{EntityDisruptive, DataplaneRestart},
	}, func(t *Tree) error { return t.MergeStored(v) })
	if err != nil {
		return nil, fmt.Errorf("config seed %s: %w", path, err)
	}
	return g, nil
}
