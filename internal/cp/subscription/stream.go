// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package subscription

import (
	"context"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/latest"
)

// Sink is the frontend's side of a stream: it encodes what the stream
// decided to send. The calls come from the stream's goroutine, in
// order, so one subscription's records are never resequenced (rfc8639
// 2.1, rfc8641 3.11.1). An error ends the stream.
type Sink interface {
	// Initial carries the first view, before any trigger (gNMI's
	// initial updates and sync_response; YANG-push's sync-on-start).
	Initial(view *config.Tree) error
	// Changed carries what changed since the last record, and the view
	// those changes lead to, for an on-change subscription.
	Changed(changes []config.Change, fresh *config.Tree) error
	// Sampled carries a fresh read of the sampled paths on each tick,
	// and the whole view on a Resync.
	Sampled(fresh *config.Tree) error
	// Heartbeat carries a fresh read of every path on each heartbeat.
	Heartbeat(fresh *config.Tree) error
}

// Stream is one subscriber's terms and loop.
type Stream struct {
	// Paths are the subscribed prefixes: what the view assembles and
	// what a state.changed prefix is matched against.
	Paths []config.Path
	// SamplePaths are the prefixes a sample tick re-reads; nil is
	// Paths (gNMI samples only its SAMPLE wants).
	SamplePaths []config.Path
	// OnChange reacts to commits and state changes; Sample ticks at
	// the period, anchored at Anchor (rfc8641 4.2: the ticks fall on
	// multiples of the period from the anchor; zero anchors at the
	// first tick); Heartbeat ticks at its interval; each zero is off.
	OnChange  bool
	Sample    time.Duration
	Anchor    time.Time
	Heartbeat time.Duration
	// Dampening holds successive on-change records apart (rfc8641 3.3):
	// the changes of every trigger inside the period are accumulated
	// by path with the last operation seen and emitted once when it
	// ends, with the values then in effect; zero emits on every
	// trigger (gNMI's case).
	Dampening time.Duration
	// Stop ends the stream at that time (rfc8639's stop-time); zero is
	// never.
	Stop time.Time
	// Assemble reads the view under the paths: configuration and state
	// as the frontend serves them, through its own selection.
	Assemble func(ctx context.Context, paths []config.Path) (*config.Tree, error)
	Sink     Sink

	events *latest.Queue[Event]
	resync chan struct{}
}

// Resync asks the running stream for a fresh whole view through
// Sink.Sampled, which becomes the view the next changes are diffed
// against (rfc8641 4.4.4); pending dampened changes are dropped, the
// snapshot supersedes them. Before Run or after it, nothing happens.
func (st *Stream) Resync() {
	select {
	case st.resync <- struct{}{}:
	default:
	}
}

// Run drives the stream until the context ends, the sink or the
// assembly errs, or the stop time passes (nil then). A stream with
// OnChange registers with the hub before the first view is taken, so a
// change landing between the snapshot and the first record is delivered
// after it instead of lost (gNMI 3.5.1.4: the collector must see every
// change after the snapshot).
func (st *Stream) Run(ctx context.Context, h *Hub) error {
	st.resync = make(chan struct{}, 1)
	var triggered <-chan struct{}
	if st.OnChange {
		st.events = latest.New[Event]()
		triggered = st.events.Ready()
		h.register(st)
		defer h.unregister(st)
	}
	view, err := st.Assemble(ctx, st.Paths)
	if err != nil {
		return err
	}
	if err := st.Sink.Initial(view); err != nil {
		return err
	}
	samplePaths := st.SamplePaths
	if samplePaths == nil {
		samplePaths = st.Paths
	}
	var sampleTimer, heartbeatTimer, stopTimer *time.Timer
	var sampleTick, heartbeatTick, stopTick, dampTick <-chan time.Time
	if st.Sample > 0 {
		sampleTimer = time.NewTimer(st.nextSample(time.Now()))
		defer sampleTimer.Stop()
		sampleTick = sampleTimer.C
	}
	if st.Heartbeat > 0 {
		heartbeatTimer = time.NewTimer(st.Heartbeat)
		defer heartbeatTimer.Stop()
		heartbeatTick = heartbeatTimer.C
	}
	if !st.Stop.IsZero() {
		stopTimer = time.NewTimer(time.Until(st.Stop))
		defer stopTimer.Stop()
		stopTick = stopTimer.C
	}
	// The dampening window: pending holds the accumulated changes by
	// path in first-seen order while a window is open; dampTick fires
	// at its end.
	var pending []config.Change
	pendingAt := map[string]int{}
	var dampTimer *time.Timer
	emit := func(changes []config.Change) error {
		if len(changes) == 0 {
			return nil
		}
		if err := st.Sink.Changed(changes, view); err != nil {
			return err
		}
		if st.Dampening > 0 {
			// The window opens when a record is assembled (rfc8641
			// 3.3: "goes into effect every time the assembly of an
			// update record is completed").
			dampTimer = time.NewTimer(st.Dampening)
			dampTick = dampTimer.C
		}
		return nil
	}
	accumulate := func(changes []config.Change) {
		for _, c := range changes {
			key := c.Path.String()
			if i, ok := pendingAt[key]; ok {
				// The last operation wins and the value is the one in
				// effect now (3.3 step 4: a create then a delete is a
				// delete; a changed and restored value is still sent).
				pending[i] = c
				continue
			}
			pendingAt[key] = len(pending)
			pending = append(pending, c)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-stopTick:
			return nil
		case <-triggered:
			ev, ok := st.events.Take()
			if !ok { // covskip: a wake left behind by an event an earlier Take or the Clear below already took; whether one is left is timing
				continue
			}
			var changes []config.Change
			if ev.Commit {
				// A commit is an operator's act and rare: the whole
				// view is rebuilt and diffed, which answers every
				// prefix that waits behind it as well.
				st.events.Clear()
				fresh, err := st.Assemble(ctx, st.Paths)
				if err != nil {
					return err
				}
				changes = view.Diff(fresh)
				view = fresh
			} else {
				// An owner's state.changed: re-read the narrower of the
				// event's prefix and each subscribed path it relates
				// to, diff that subtree alone and take it into the
				// view (OS-16: one entry's cost for one entry's change).
				seen := map[string]bool{}
				for _, p := range st.Paths {
					var at config.Path
					switch {
					case ev.Prefix.HasPrefix(p):
						at = ev.Prefix
					case p.HasPrefix(ev.Prefix):
						at = p
					default:
						continue
					}
					if seen[at.String()] {
						continue
					}
					seen[at.String()] = true
					if _, err := view.Schema().Resolve(at); err != nil {
						// An owner's prefix the schema does not know
						// (a module not loaded in this process) names
						// nothing a view holds.
						continue
					}
					fresh, err := st.Assemble(ctx, []config.Path{at})
					if err != nil {
						return err
					}
					more, err := view.DiffAt(fresh, at)
					if err != nil { // covskip: at resolved against the schema above
						return err
					}
					changes = append(changes, more...)
					if err := view.Graft(at, fresh); err != nil { // covskip: as above
						return err
					}
				}
			}
			if dampTick != nil {
				accumulate(changes)
				continue
			}
			if err := emit(changes); err != nil {
				return err
			}
		case <-dampTick:
			dampTick = nil
			changes := pending
			pending, pendingAt = nil, map[string]int{}
			if err := emit(changes); err != nil {
				return err
			}
		case <-st.resync:
			fresh, err := st.Assemble(ctx, st.Paths)
			if err != nil {
				return err
			}
			view = fresh
			pending, pendingAt = nil, map[string]int{}
			if err := st.Sink.Sampled(fresh); err != nil {
				return err
			}
		case <-sampleTick:
			fresh, err := st.Assemble(ctx, samplePaths)
			if err != nil {
				return err
			}
			if err := st.Sink.Sampled(fresh); err != nil {
				return err
			}
			sampleTimer.Reset(st.nextSample(time.Now()))
		case <-heartbeatTick:
			fresh, err := st.Assemble(ctx, st.Paths)
			if err != nil {
				return err
			}
			if err := st.Sink.Heartbeat(fresh); err != nil {
				return err
			}
			heartbeatTimer.Reset(st.Heartbeat)
		}
	}
}

// nextSample is the wait until the next tick: the next multiple of the
// period from the anchor after now (rfc8641 4.2), or one period from
// now without an anchor, so a tick is never early and never skipped.
func (st *Stream) nextSample(now time.Time) time.Duration {
	if st.Anchor.IsZero() {
		return st.Sample
	}
	since := now.Sub(st.Anchor)
	n := since / st.Sample
	if since < 0 || since%st.Sample != 0 {
		n++
	}
	if since < 0 {
		n = 0
	}
	next := st.Anchor.Add(n * st.Sample)
	if !next.After(now) {
		next = next.Add(st.Sample)
	}
	return next.Sub(now)
}
