// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
)

// Retry runs run until ctx ends. A run that ends is started again at
// once: the end of a stream or of a dataplane is the event that makes
// the next attempt possible, and nothing is waited for before it
// (CLAUDE.md rule 15; before this a dead VPP was relaunched a second
// after the agent knew, context
// research/dataplane-restart-without-interface-loss.md, DRI-3). The
// backoff is only for a loop that is already failing: it starts with
// the second run in a row that did not last, grows from base by
// doubling, is capped at thirty times base, and is forgotten after a
// run that lasted ten times base, since a stream that was up for a
// while and then ended is a fresh outage, not the continuation of the
// last one. Without that reset a few dial failures at boot left the
// next attempt tens of seconds out (seen as a flaky first sync in
// tests/02-recovery). The UP binary drives each of its streams with
// this.
//
// A run that ends with ErrResync is restarted at once at base: the UP
// itself ended a healthy stream to re-associate (Resyncable), and any
// backoff an earlier outage left would hold it away past the CP's
// declaration time, where it reads as a lost member and its groups are
// promoted away (ADR 0046 amendment; tests/12 saw an 8 s backoff do
// exactly that).
func Retry(ctx context.Context, log *slog.Logger, name string, base time.Duration, run func(context.Context) error) {
	RetryHealthy(ctx, log, name, base, 10*base, run)
}

// RetryHealthy is Retry with the run that counts as healthy named. The
// dataplane needs a longer one: a VPP that is launched, reprogrammed and
// then dies again lives tens of seconds, which ten times a second's base
// reads as healthy, so the backoff never grew while it died over and
// over (tests/55-scale-mlx5, a stats segment too small: eight lives in
// a minute, each reprogramming 46,000 sessions).
func RetryHealthy(ctx context.Context, log *slog.Logger, name string, base, healthy time.Duration, run func(context.Context) error) {
	// backoff is the wait owed before the next attempt: none until a
	// run has failed to last straight after another that ended.
	var backoff time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrResync) {
			// The UP asked for it on a healthy stream: again at once.
			log.Info("re-associating", "stream", name)
			backoff = 0
			continue
		}
		if time.Since(started) >= healthy {
			backoff = 0
		}
		log.Warn("stream ended, retrying", "stream", name, "err", err, "backoff", backoff)
		if backoff == 0 {
			backoff = base
			continue
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		if backoff < 30*base {
			backoff *= 2
		}
	}
}

// ErrResync ends a run the UP itself stopped to re-associate.
var ErrResync = errors.New("re-association requested")

// Resyncable wraps a stream's run for Retry with the means to end the
// current attempt on purpose: resync ends it, and the run returns
// ErrResync so Retry starts the next one at once. A dataplane epoch or
// a capability change since the Hello calls it (cmd/osvbng-up).
func Resyncable(run func(context.Context) error) (wrapped func(context.Context) error, resync func()) {
	var current atomic.Pointer[context.CancelFunc]
	wrapped = func(ctx context.Context) error {
		inner, cancel := context.WithCancel(ctx)
		defer cancel()
		current.Store(&cancel)
		err := run(inner)
		if inner.Err() != nil && ctx.Err() == nil {
			return ErrResync
		}
		return err
	}
	resync = func() {
		if cancel := current.Load(); cancel != nil {
			(*cancel)()
		}
	}
	return wrapped, resync
}
