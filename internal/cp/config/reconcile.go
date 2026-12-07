// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// Reconciler realizes one slice of committed configuration against a
// component's live state (ADR 0019, cp-config-and-reconcile.md
// "Reconcilers"). Reconcile observes what is running and applies the
// difference to the committed tree; it never caches what it applied
// last time as a substitute for observing, because the point is to
// repair drift, including drift from a restart, a crashed apply or a
// hand edit on the UP. The returned Applied count is the size of the
// diff it had to apply, so a converged component reports zero.
type Reconciler interface {
	Name() string
	// Priority orders reconcilers inside one component, lowest first.
	Priority() int
	Reconcile(ctx context.Context, committed *Tree) (applied int, err error)
}

// Driver runs a component's reconcilers against committed generations
// in the Cilium shape (research/config-model-prior-art.md): a one-slot
// signal coalesces commits so only the latest generation matters, a
// failed run retries with capped exponential backoff, and a periodic
// resync runs with no signal so drift is repaired without an operator
// noticing it first.
type Driver struct {
	log    *slog.Logger
	name   string
	recs   []Reconciler
	resync time.Duration

	signal chan struct{}
	mu     sync.Mutex
	latest *Tree
	gen    uint64
	status Status
	// onStatus is told after every run, outside the lock, with the
	// status before and after: the config component publishes the
	// component's state.changed from it (ADR 0044 point 3).
	onStatus func(prev, cur Status)
}

// Status is what a component reports into operational state (CFG-46).
type Status struct {
	Generation uint64 // generation of the last successful run
	Desired    uint64 // latest generation signalled
	LastDiff   int    // applies in the last successful run
	LastError  string
	LastRun    time.Time
	Runs       uint64
	Failures   uint64
}

// Converged is true when the last successful run applied the latest
// generation with nothing to change.
func (s Status) Converged() bool {
	return s.Generation == s.Desired && s.LastError == "" && s.LastDiff == 0 && s.Runs > 0
}

// NewDriver orders the reconcilers by priority. resync of zero
// disables the periodic run (tests); components use minutes.
func NewDriver(log *slog.Logger, name string, recs []Reconciler, resync time.Duration) *Driver {
	sorted := append([]Reconciler(nil), recs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Priority() < sorted[j].Priority() })
	return &Driver{log: log, name: name, recs: sorted, resync: resync, signal: make(chan struct{}, 1)}
}

// Signal hands the driver a committed generation. Only the latest is
// kept; a run in progress finishes, then one more happens.
func (d *Driver) Signal(gen uint64, committed *Tree) {
	d.mu.Lock()
	d.latest = committed
	d.gen = gen
	d.status.Desired = gen
	d.mu.Unlock()
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

// Kick asks for a run of the generation the driver already has, for a
// reconciler whose answer depends on something observed that just
// changed (the access reconciler's held switchover and a member's
// report): the capped backoff alone would find it up to thirty
// seconds later. Coalesced like a signal.
func (d *Driver) Kick() {
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

// Status returns a copy of the driver's state.
func (d *Driver) Status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status
}

// Run loops until ctx ends.
func (d *Driver) Run(ctx context.Context) {
	backoff := 100 * time.Millisecond
	const maxBackoff = 30 * time.Second
	var retry <-chan time.Time
	var resync <-chan time.Time
	if d.resync > 0 {
		t := time.NewTicker(d.resync)
		defer t.Stop()
		resync = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.signal:
		case <-retry:
			retry = nil
		case <-resync:
		}
		applied, err := d.runOnce(ctx)
		if err != nil {
			d.log.Warn("reconcile failed, will retry", "component", d.name, "err", err, "backoff", backoff)
			retry = time.After(backoff)
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		backoff = 100 * time.Millisecond
		if applied > 0 {
			// A run that changed something is not proof of
			// convergence: convergence is a run with an empty diff
			// (CFG-46), so run again now rather than at the next
			// resync. The signal slot is one deep, so a commit that
			// landed meanwhile is not lost, only coalesced.
			select {
			case d.signal <- struct{}{}:
			default:
			}
		}
	}
}

// RunOnce runs every reconciler against the latest generation once;
// exported for tests and for an operator-triggered resync.
func (d *Driver) RunOnce(ctx context.Context) error {
	_, err := d.runOnce(ctx)
	return err
}

func (d *Driver) runOnce(ctx context.Context) (int, error) {
	d.mu.Lock()
	tree, gen := d.latest, d.gen
	d.mu.Unlock()
	if tree == nil {
		return 0, nil
	}
	total := 0
	var firstErr error
	for _, r := range d.recs {
		n, err := r.Reconcile(ctx, tree)
		total += n
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	d.mu.Lock()
	prev := d.status
	wasConverged := prev.Converged()
	d.status.Runs++
	d.status.LastRun = time.Now()
	if firstErr != nil {
		d.status.Failures++
		d.status.LastError = firstErr.Error()
	} else {
		d.status.Generation = gen
		d.status.LastDiff = total
		d.status.LastError = ""
	}
	cur := d.status
	d.mu.Unlock()
	if cur.Converged() && !wasConverged {
		// The observable the lab asserts on (phase 1 step 1 exit):
		// every component at the running generation with nothing
		// left to apply.
		d.log.Info("component converged", "component", d.name, "generation", gen)
	}
	if d.onStatus != nil {
		d.onStatus(prev, cur)
	}
	return total, firstErr
}
