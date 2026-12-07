// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// SampleInterval is how often one storm-shaped message is logged at its
// own level. Ten thousand subscribers refused in one RADIUS outage are
// one line per message per interval with the count it stood for, not
// ten thousand lines that fill the ring and bury the rest.
const SampleInterval = 10 * time.Second

// Sampler is the one sampler for storm-shaped warnings and errors
// (design/cp-performance-and-logging.md logging rule 4). Its key is the
// message, a constant string at every call site, so the key space is
// bounded by the code and never by subscribers or addresses. The first
// occurrence of a message in an interval is logged at its level with
// the count suppressed since the last one; the rest are logged at
// debug, so a lab that runs debug still sees every event and
// production pays one Enabled check for each.
type Sampler struct {
	log      *slog.Logger
	interval time.Duration
	now      func() time.Time

	mu   sync.Mutex
	keys map[string]*sample
}

type sample struct {
	next       time.Time
	suppressed uint64
}

// NewSampler samples onto log at SampleInterval.
func NewSampler(log *slog.Logger) *Sampler {
	return &Sampler{log: log, interval: SampleInterval, now: time.Now, keys: map[string]*sample{}}
}

// Warn logs a storm-shaped warning through the sampler.
func (s *Sampler) Warn(msg string, args ...any) { s.Log(slog.LevelWarn, msg, args...) }

// Error logs a storm-shaped error through the sampler.
func (s *Sampler) Error(msg string, args ...any) { s.Log(slog.LevelError, msg, args...) }

// Log logs msg at level if it is the message's first in the interval,
// with "suppressed" set to what the interval before it held back, and
// otherwise at debug.
func (s *Sampler) Log(level slog.Level, msg string, args ...any) {
	now := s.now()
	s.mu.Lock()
	k := s.keys[msg]
	if k == nil {
		k = &sample{}
		s.keys[msg] = k
	}
	pass := !now.Before(k.next)
	var suppressed uint64
	if pass {
		suppressed, k.suppressed, k.next = k.suppressed, 0, now.Add(s.interval)
	} else {
		k.suppressed++
	}
	s.mu.Unlock()
	ctx := context.Background()
	if pass {
		if suppressed > 0 {
			args = append(args, "suppressed", suppressed)
		}
		s.log.Log(ctx, level, msg, args...)
		return
	}
	if s.log.Enabled(ctx, slog.LevelDebug) {
		s.log.Log(ctx, slog.LevelDebug, msg, args...)
	}
}
