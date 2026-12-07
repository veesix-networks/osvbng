// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package replica is the CP's place in a shard with more than one
// replica (ADR 0055; context/design/cp-takeover.md): the candidate
// for the shard's leader-election lock, a coordination.k8s.io Lease
// acquired and renewed by client-go's reference algorithm
// (research/specs/kubernetes/client-go-leaderelection.md,
// tryAcquireOrRenew) over the minimal client. The Lease is the lock of
// ADR 0011 and holds no subscriber data; IP leases stay journal records.
//
// What the reference guarantees and what it does not (its package
// doc): a client acts only on timestamps captured locally, reading the
// record's times for change and never for their value, so arbitrary
// clock skew is tolerated but not an arbitrary skew rate; and nothing
// here fences. The fence is the CP's own: a leader that loses the
// Lease exits (ADR 0055 point 6), and the association epoch floor in
// Associate keeps a deposed leader's streams from being believed
// (point 5).
//
// Resilience contract (rule 10): nothing here is projected to a UP and
// nothing changes on a group's state change; what survives a CP
// failover is the Lease itself, in the API server.
package replica

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/veesix-networks/osvbng/internal/kube"
)

// LeaseAPI is the slice of the API the candidate uses, the three calls
// the chart's Role grants on leases (ADR 0055 point 1).
type LeaseAPI interface {
	GetLease(ctx context.Context, name string) (*kube.Lease, error)
	CreateLease(ctx context.Context, l *kube.Lease) (*kube.Lease, error)
	UpdateLease(ctx context.Context, l *kube.Lease) (*kube.Lease, error)
}

// Options are the reference's LeaderElectionConfig durations, flags on
// the CP with the core components' defaults (15 s, 10 s, 2 s; rule
// 8a), the Lease's name and the replica's identity in it.
type Options struct {
	// Lease is the Lease's name, one per shard (Name).
	Lease string
	// Identity is this replica's holderIdentity, the name the Lease
	// shows and the name a follower dials (ADR 0055 point 3).
	Identity string
	// LeaseDuration is how long a candidate waits without an observed
	// change before it may acquire; RenewDeadline how long the leader
	// retries a renew before it gives up; RetryPeriod the wait between
	// attempts.
	LeaseDuration, RenewDeadline, RetryPeriod time.Duration
}

// jitterFactor is the reference's JitterFactor: the acquisition retry
// is RetryPeriod stretched by up to this, so candidates started
// together do not poll in step.
const jitterFactor = 1.2

// Validate is the reference's NewLeaderElector check: LeaseDuration
// greater than RenewDeadline, RenewDeadline greater than RetryPeriod
// times the jitter factor, every duration greater than zero.
func (o Options) Validate() error {
	if o.LeaseDuration <= o.RenewDeadline {
		return fmt.Errorf("lease duration %s must be greater than the renew deadline %s", o.LeaseDuration, o.RenewDeadline)
	}
	if o.RenewDeadline <= time.Duration(jitterFactor*float64(o.RetryPeriod)) {
		return fmt.Errorf("renew deadline %s must be greater than %.1f times the retry period %s", o.RenewDeadline, jitterFactor, o.RetryPeriod)
	}
	if o.RetryPeriod < 1 {
		return errors.New("retry period must be greater than zero")
	}
	if o.Identity == "" {
		return errors.New("replica name is empty")
	}
	if o.Lease == "" {
		return errors.New("lease name is empty")
	}
	return nil
}

// Name is the shard's Lease name, <instance>-<shard> (ADR 0055 point
// 1, CPT-24): a second shard is a second Lease and nothing else
// changes.
func Name(instance, shard string) string { return instance + "-" + shard }

// ErrLost ends Renew when the leader could not renew within
// RenewDeadline: it must stop leading at once (ADR 0055 point 6).
var ErrLost = errors.New("lease lost")

// Candidate is one replica's run at the Lease.
type Candidate struct {
	log  *slog.Logger
	api  LeaseAPI
	opts Options
	// now is the local clock the reference's isLeaseValid reads; a
	// test replaces it.
	now func() time.Time
	// Shipper is the leader's shipper, set by main before the leader
	// serves; the followers it feeds are the state's (ADR 0055 point 8).
	Shipper *Shipper

	mu sync.Mutex
	// observed is the last record read or written, with the
	// resourceVersion an update must carry; observedAt the local
	// instant its spec last changed, the only time acquisition is
	// measured against.
	observed   *kube.Lease
	observedAt time.Time
	leading    bool
	term       int32
	acquiredAt time.Time
}

// New validates the options and builds the candidate.
func New(log *slog.Logger, api LeaseAPI, opts Options) (*Candidate, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	return &Candidate{log: log, api: api, opts: opts, now: time.Now}, nil
}

// Acquire runs the candidate until the Lease is held or ctx ends: an
// attempt at once, then every RetryPeriod with jitter (the reference's
// acquire). While it waits the replica is a follower.
func (c *Candidate) Acquire(ctx context.Context) error {
	c.log.Info("lease candidate", "lease", c.opts.Lease, "replica", c.opts.Identity)
	for {
		if c.tryAcquireOrRenew(ctx) {
			return nil
		}
		wait := time.Duration(float64(c.opts.RetryPeriod) * (1 + rand.Float64()*(jitterFactor-1)))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Renew keeps the Lease: every RetryPeriod a renew round that retries
// until it succeeds or RenewDeadline passes (the reference's renew,
// the API call bounded by the same deadline). It returns ErrLost when
// a round fails, nil when ctx ends; either way the caller stops
// leading.
func (c *Candidate) Renew(ctx context.Context) error {
	for {
		select {
		case <-time.After(c.opts.RetryPeriod):
		case <-ctx.Done():
			return nil
		}
		if !c.renewRound(ctx) {
			if ctx.Err() != nil {
				return nil
			}
			c.mu.Lock()
			c.leading = false
			c.mu.Unlock()
			c.log.Error("lease lost", "lease", c.opts.Lease, "reason", "renewal failed for the renew deadline", "renew_deadline", c.opts.RenewDeadline)
			return ErrLost
		}
	}
}

func (c *Candidate) renewRound(ctx context.Context) bool {
	rctx, cancel := context.WithTimeout(ctx, c.opts.RenewDeadline)
	defer cancel()
	for {
		if rctx.Err() != nil {
			return false
		}
		if c.tryAcquireOrRenew(rctx) {
			return true
		}
		select {
		case <-time.After(c.opts.RetryPeriod):
		case <-rctx.Done():
			return false
		}
	}
}

// Release gives the Lease up (the reference's tryRelease): the holder
// is emptied and the duration set to a second so the follower acquires
// at its next retry instead of after LeaseDuration (ADR 0055 point 6,
// CPT-6). The caller ends the critical path first, which is
// ReleaseOnCancel's warning. A Lease another replica already holds is
// left alone.
func (c *Candidate) Release(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.opts.RenewDeadline)
	defer cancel()
	for {
		cur, err := c.api.GetLease(ctx, c.opts.Lease)
		if err != nil {
			return fmt.Errorf("release: %w", err)
		}
		c.mu.Lock()
		mine := c.leading && holder(cur) == c.opts.Identity
		c.mu.Unlock()
		if !mine {
			return nil
		}
		now := c.now()
		rel := &kube.Lease{Metadata: kube.Meta{Name: c.opts.Lease, ResourceVersion: cur.Metadata.ResourceVersion},
			Spec: kube.LeaseSpec{HolderIdentity: ptr(""), LeaseDurationSeconds: ptr(int32(1)),
				AcquireTime: &kube.MicroTime{Time: now}, RenewTime: &kube.MicroTime{Time: now}, LeaseTransitions: cur.Spec.LeaseTransitions}}
		out, err := c.api.UpdateLease(ctx, rel)
		if kube.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("release: %w", err)
		}
		c.mu.Lock()
		c.observed, c.observedAt, c.leading = out, now, false
		c.mu.Unlock()
		c.log.Info("lease released", "lease", c.opts.Lease)
		return nil
	}
}

// tryAcquireOrRenew is the reference's, step for step: the leader's
// optimistic update while the lease is valid on the local clock, else
// a get, a create when there is none, the refusal while another holder
// is within LeaseDuration of the last observed change, and the update
// that acquires or renews. The transitions count moves only when the
// holder changes.
func (c *Candidate) tryAcquireOrRenew(ctx context.Context) bool {
	now := c.now()
	want := &kube.Lease{Metadata: kube.Meta{Name: c.opts.Lease},
		Spec: kube.LeaseSpec{HolderIdentity: ptr(c.opts.Identity), LeaseDurationSeconds: ptr(int32(c.opts.LeaseDuration / time.Second)),
			AcquireTime: &kube.MicroTime{Time: now}, RenewTime: &kube.MicroTime{Time: now}, LeaseTransitions: ptr(int32(0))}}

	// 1. The fast path: the leader updates assuming the record it
	// observed last is current; a conflict falls through.
	c.mu.Lock()
	obs, obsAt, leader := c.observed, c.observedAt, c.isLeaderLocked()
	c.mu.Unlock()
	if leader && valid(obs, obsAt, now) {
		want.Spec.AcquireTime, want.Spec.LeaseTransitions = obs.Spec.AcquireTime, obs.Spec.LeaseTransitions
		want.Metadata.ResourceVersion = obs.Metadata.ResourceVersion
		out, err := c.api.UpdateLease(ctx, want)
		if err == nil {
			c.setObserved(out, now, true)
			return true
		}
		c.log.Debug("lease renew fell to the slow path", "lease", c.opts.Lease, "err", err)
	}

	// 2. Obtain or create the record.
	cur, err := c.api.GetLease(ctx, c.opts.Lease)
	if err != nil {
		if !kube.IsNotFound(err) {
			c.log.Warn("lease read failed", "lease", c.opts.Lease, "err", err)
			return false
		}
		out, err := c.api.CreateLease(ctx, want)
		if err != nil {
			c.log.Warn("lease create failed", "lease", c.opts.Lease, "err", err)
			return false
		}
		c.setObserved(out, now, true)
		return true
	}

	// 3. The record obtained: note a change and the local instant,
	// then refuse while another holder's lease is valid.
	c.mu.Lock()
	if c.observed == nil || !equal(c.observed.Spec, cur.Spec) {
		c.observedAt = now
	}
	c.observed = cur
	obsAt, leader = c.observedAt, c.isLeaderLocked()
	c.mu.Unlock()
	if holder(cur) != "" && valid(cur, obsAt, now) && !leader {
		c.log.Debug("lease held", "lease", c.opts.Lease, "holder", holder(cur))
		return false
	}

	// 4. Acquire or renew: the leader keeps its acquire time and
	// count, a new holder is one more transition.
	if leader {
		want.Spec.AcquireTime, want.Spec.LeaseTransitions = cur.Spec.AcquireTime, cur.Spec.LeaseTransitions
	} else {
		want.Spec.LeaseTransitions = ptr(transitions(cur) + 1)
	}
	want.Metadata.ResourceVersion = cur.Metadata.ResourceVersion
	out, err := c.api.UpdateLease(ctx, want)
	if err != nil {
		c.log.Warn("lease update failed", "lease", c.opts.Lease, "err", err)
		return false
	}
	c.setObserved(out, now, true)
	return true
}

// setObserved records a record this replica wrote: the spec changed
// (its renew time is now), so the instant moves; a write that makes
// us the holder is the acquisition, logged with its term.
func (c *Candidate) setObserved(l *kube.Lease, now time.Time, wrote bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observed, c.observedAt = l, now
	if wrote && !c.leading {
		c.leading, c.term, c.acquiredAt = true, transitions(l), now
		c.log.Info("lease acquired", "lease", c.opts.Lease, "term", c.term)
	}
}

// isLeaderLocked is the reference's IsLeader: the observed record
// names us. After a loss the record may still name us while the API is
// away, which is why leading is cleared on its own.
func (c *Candidate) isLeaderLocked() bool {
	return c.leading && c.observed != nil && holder(c.observed) == c.opts.Identity
}

// valid is the reference's isLeaseValid: the observed record's own
// duration, counted from the local instant it last changed.
func valid(l *kube.Lease, observedAt, now time.Time) bool {
	if l == nil || l.Spec.LeaseDurationSeconds == nil {
		return false
	}
	return observedAt.Add(time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second).After(now)
}

// equal is the record comparison of the reference's step 3, on the
// spec alone: the resourceVersion moves on every write, the spec only
// on a change of holder or time.
func equal(a, b kube.LeaseSpec) bool {
	return deref(a.HolderIdentity) == deref(b.HolderIdentity) &&
		deref(a.LeaseDurationSeconds) == deref(b.LeaseDurationSeconds) &&
		deref(a.LeaseTransitions) == deref(b.LeaseTransitions) &&
		sameTime(a.AcquireTime, b.AcquireTime) && sameTime(a.RenewTime, b.RenewTime)
}

func sameTime(a, b *kube.MicroTime) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b.Time)
}

func holder(l *kube.Lease) string     { return deref(l.Spec.HolderIdentity) }
func transitions(l *kube.Lease) int32 { return deref(l.Spec.LeaseTransitions) }

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
