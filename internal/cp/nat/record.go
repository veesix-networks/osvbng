// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Recorder writes rfc7422 section 3's configuration record (CGN-72):
// a deterministic CGN MUST generate a record whenever its inside
// range, outside range, dynamic factor, maximum ports, algorithm or
// reserved ports change, SHOULD log it as a message and SHOULD repeat
// it once a day, with at minimum the timestamp, I, inside mask, O,
// outside mask, D, M, A and R. The line is the MUST record and the
// SHOULD message in one (the IPFIX options record is vbng #458's). The
// reconciler calls Commit on every committed generation and logs a
// pool whose rendering differs from the last one logged (the first
// commit after a start logs every deterministic pool, so a restart
// leaves a record in the new log); Run repeats every deterministic
// pool's line at 00:00 UTC. An operator reading the log at the time of
// a disclosure request finds the configuration that applied.
type Recorder struct {
	log  *slog.Logger
	mu   sync.Mutex
	last map[string]string
	// events is the IPFIX export log: the record goes out as an options
	// record (template 260) beside the line (vbng #458); nil before
	// main binds one.
	events *Events
	// pools is every deterministic pool of the last Commit and exported
	// says whose current record reached the export log; Export writes
	// the ones that did not once the log is on.
	pools    map[string]*Pool
	exported map[string]bool
}

func NewRecorder(log *slog.Logger) *Recorder {
	return &Recorder{log: log, last: map[string]string{}, pools: map[string]*Pool{}, exported: map[string]bool{}}
}

// SetEvents binds the export log the configuration record is written to
// beside its line.
func (r *Recorder) SetEvents(e *Events) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = e
}

// emit logs the record line and writes its options record when the
// export log is on. Caller holds mu.
func (r *Recorder) emit(p *Pool, reason string) {
	r.log.Info("nat deterministic configuration", "record", p.record(), "reason", reason)
	r.exported[p.Name] = r.events != nil && r.events.Enabled()
	if r.exported[p.Name] {
		r.events.Record(p.configurationEvent())
	}
}

// Export writes the options record of every deterministic pool whose
// current record has not reached the export log: the log was off when
// the pool was committed (the collectors reconcile after the pools in
// the same commit, and a collector may be added long after). The
// logging reconciler calls it after every configure; nothing is
// written twice.
func (r *Recorder) Export() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.events == nil || !r.events.Enabled() {
		return
	}
	for _, name := range sortedNames(r.pools) {
		if r.exported[name] {
			continue
		}
		r.events.Record(r.pools[name].configurationEvent())
		r.exported[name] = true
	}
}

// Commit logs the record of every deterministic pool whose variables
// changed since the last line, and forgets pools the tree no longer
// holds (a re-created pool is logged again).
func (r *Recorder) Commit(pools map[string]*Pool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.last {
		if p, ok := pools[name]; !ok || p.Det == nil {
			delete(r.last, name)
			delete(r.pools, name)
			delete(r.exported, name)
		}
	}
	for _, name := range sortedNames(pools) {
		p := pools[name]
		if p.Det == nil {
			continue
		}
		r.pools[name] = p
		line := p.record()
		if r.last[name] == line {
			continue
		}
		r.last[name] = line
		r.emit(p, "changed")
	}
}

// Run repeats the record of every deterministic pool at 00:00 UTC each
// day (rfc7422 3's SHOULD) from the running generation, until ctx ends.
// after is the wait until then, time.After in the product: a
// parameter because the body below it otherwise runs once a day at
// midnight, which no unit test reaches and a lab reaches only when its
// run crosses 00:00 UTC (the nightly of 2026-12-02 did and raised the
// coverage baseline to a figure no other run meets).
func (r *Recorder) Run(ctx context.Context, ds *config.Datastore, after func(time.Duration) <-chan time.Time) {
	for {
		now := time.Now().UTC()
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		select {
		case <-ctx.Done():
			return
		case <-after(next.Sub(now)):
		}
		tree, _ := ds.Running()
		pools, err := Pools(tree)
		if err != nil { // covskip: a running tree decodes
			continue
		}
		r.Daily(pools)
	}
}

// Daily is the once-a-day line for every deterministic pool, whatever
// changed; Run's body, callable by a test.
func (r *Recorder) Daily(pools map[string]*Pool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range sortedNames(pools) {
		p := pools[name]
		if p.Det == nil {
			continue
		}
		r.last[name] = p.record()
		r.emit(p, "daily")
	}
}

func sortedNames(pools map[string]*Pool) []string {
	names := make([]string, 0, len(pools))
	for name := range pools {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
