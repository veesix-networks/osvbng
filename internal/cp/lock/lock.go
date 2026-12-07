// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package lock is the per-subscriber-key lock of ADR 0031 point 5: one
// writer per key at a time across the shard, so two live CP replicas
// are harmless to each other the way the SCi epoch makes a deposed CP
// harmless to a UP. It lives in Redis, which ADR 0031 point 3 makes
// real in every deployment (the chart, the compose rig, the lab) with
// no in-process alternative; the unit tests drive this same client
// against an in-process Redis server, never a different code path.
//
// Redis unreachable is ADR 0016's stance: no new admissions and no
// endings until it returns, existing sessions keep forwarding, the
// client reconnects on its own. A lock the holder never released (a
// crashed CP) expires with its TTL.
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is the lock over one Redis. Keys are scoped by shard so two
// shards sharing a Redis never contend.
type Redis struct {
	c      *redis.Client
	prefix string
	// TTL bounds a holder's time: an admission or a teardown takes
	// milliseconds, so a lock older than this belongs to a CP that
	// died with it and may be taken over.
	TTL time.Duration
	// Acquire bounds the wait for a held key before the caller is told
	// to refuse the frame; protocols retransmit.
	Acquire time.Duration
	// Retry is the poll interval while a key is held elsewhere.
	Retry time.Duration
}

// New connects to addr for the shard. The connection is lazy and
// reconnects on its own; nothing is checked here, because Redis being
// away at start is the same case as Redis being away later.
func New(addr, shard string) *Redis {
	return &Redis{
		// A lock call must answer fast either way: a Redis that does
		// not answer in a second is away, and the client's own retries
		// would only stretch the refusal (-1 disables them; 0 is the
		// client's default of three).
		c:       redis.NewClient(&redis.Options{Addr: addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, MaxRetries: -1}),
		prefix:  "osvbng:" + shard + ":lock:",
		TTL:     30 * time.Second,
		Acquire: 5 * time.Second,
		Retry:   10 * time.Millisecond,
	}
}

// releaseScript deletes the key only while it still holds our token:
// a lock that expired and was taken by another holder is theirs.
var releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("del", KEYS[1])
end
return 0`)

// Lock takes the key, waiting up to Acquire for a holder elsewhere,
// and returns the release. An error means the key could not be taken
// in time or Redis could not be reached; the caller refuses its work
// and counts the reason.
func (r *Redis) Lock(ctx context.Context, key string) (func(), error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil { // covskip: the kernel's random source does not fail
		return nil, err
	}
	token := hex.EncodeToString(raw[:])
	name := r.prefix + key
	deadline := time.Now().Add(r.Acquire)
	for {
		ok, err := r.c.SetNX(ctx, name, token, r.TTL).Result()
		if err != nil {
			return nil, fmt.Errorf("lock %s: %w", key, err)
		}
		if ok {
			return func() {
				// Release is best effort: a release that cannot reach
				// Redis leaves the lock to its TTL, which is the crash
				// case and is bounded by design.
				_ = releaseScript.Run(context.Background(), r.c, []string{name}, token).Err()
			}, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("lock %s: held elsewhere for longer than %s", key, r.Acquire)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("lock %s: %w", key, ctx.Err())
		case <-time.After(r.Retry):
		}
	}
}

// Close releases the client's connections.
func (r *Redis) Close() error { return r.c.Close() }
