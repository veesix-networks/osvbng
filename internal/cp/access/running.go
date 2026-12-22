// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"sync"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// runningGroups is the running configuration's resilience groups, read
// from the tree once a generation. The Promoter and the Balancer look
// at them on every StatusReport, and a UP reports after every group of
// batches it applies: copying the tree and decoding every circuit in
// it cost 47 ms a report at 4,000 circuits, so a login wave kept the
// report that says a port is down waiting behind the ones before it
// (#866).
type runningGroups struct {
	ds *config.Datastore

	mu     sync.Mutex
	read   bool
	gen    uint64
	groups []groupConfig
}

// get returns the groups; the caller must not change them.
func (r *runningGroups) get() ([]groupConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.read && r.gen == r.ds.RunningGeneration() {
		return r.groups, nil
	}
	tree, gen := r.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return nil, err
	}
	r.read, r.gen, r.groups = true, gen, cfg.ResilienceGroups.ResilienceGroup
	return r.groups, nil
}
