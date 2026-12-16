// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"google.golang.org/grpc"
)

// Leader is what main runs a replica's lead through, whichever lock
// names the leader: the Lease candidate (ADR 0055) or the pair's
// (ADR 0090). The gate, the takeover, the shipping and the deposed
// leader's exit are the same for both.
type Leader interface {
	Acquire(ctx context.Context) error
	Renew(ctx context.Context) error
	Release(ctx context.Context) error
	State() State
	Followers() []Follower
	Collector() prometheus.Collector
	SetShipper(s *Shipper)
}

// SetShipper hands the candidate the leader's shipper, whose followers
// the state shows (ADR 0055 point 8).
func (c *Candidate) SetShipper(s *Shipper) { c.Shipper = s }

// majority of the pair's three voters (ADR 0090 point 1).
const majority = 2

// Pair is a pair's candidate (ADR 0090 point 3; design/cp-takeover.md
// "The pair without Kubernetes"): it leads while two of the three
// voters, its own among them, have granted it a lease it still holds
// by its own clock. A grant is counted from the instant before the
// round was sent and a voter counts it from its receipt, so the voter
// holds it at least as long in real time (CPP-4).
type Pair struct {
	log    *slog.Logger
	voters []leasev1.LeaseVoteServiceClient
	opts   Options
	now    func() time.Time
	// shipper is the leader's, set by main before the leader serves.
	shipper *Shipper

	// instance tells this process from another under the same name: a
	// voter grants a name to one instance at a time, so two processes
	// started with one -replica-name never both hold it.
	instance string

	// asking counts the requests of rounds still out. An acquisition's
	// round returns at a majority with the last voter's request in
	// flight, and an in-process voter goes on to store its answer: a
	// test waits for it here before its voters' directories are
	// removed (the removal failed about once in a few hundred runs).
	asking sync.WaitGroup

	mu         sync.Mutex
	leading    bool
	term       int32
	acquiredAt time.Time
	// heldFrom is the start of the last granted round: the voters count
	// their grants from after it, so it is what the lead is measured
	// from.
	heldFrom time.Time
	// holder is the last holder a vote named; highest the highest term
	// any voter answered; votes the grants of the last round.
	holder  string
	highest int32
	votes   int
}

// maxLeaseDuration bounds -lease-duration for the vote, whose duration
// travels in milliseconds as a uint32.
const maxLeaseDuration = time.Hour

// NewPair validates the options as the Lease candidate's are (the
// reference's durations, CPP-4) and builds the candidate over its
// three voters. The pair asks one more of them: a RetryPeriod between
// the renew deadline and the lease's end, the time the deposed leader
// has to cut its streams before any voter can grant another.
func NewPair(log *slog.Logger, voters []leasev1.LeaseVoteServiceClient, opts Options) (*Pair, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if opts.LeaseDuration < opts.RenewDeadline+opts.RetryPeriod {
		return nil, fmt.Errorf("lease duration %s must be at least the renew deadline %s plus the retry period %s on a pair", opts.LeaseDuration, opts.RenewDeadline, opts.RetryPeriod)
	}
	if opts.LeaseDuration > maxLeaseDuration || opts.LeaseDuration < time.Millisecond {
		return nil, fmt.Errorf("lease duration %s must be between 1ms and %s on a pair", opts.LeaseDuration, maxLeaseDuration)
	}
	var raw [8]byte
	if _, err := crand.Read(raw[:]); err != nil { // covskip: the kernel's random source does not fail
		return nil, err
	}
	return &Pair{log: log, voters: voters, opts: opts, now: time.Now, instance: hex.EncodeToString(raw[:])}, nil
}

// LocalVoter is this CP's own voter as a client, called in process.
func LocalVoter(v *Voter) leasev1.LeaseVoteServiceClient { return local{v} }

type local struct{ v *Voter }

func (l local) Vote(ctx context.Context, in *leasev1.VoteRequest, _ ...grpc.CallOption) (*leasev1.VoteReply, error) {
	return l.v.Vote(ctx, in)
}

func (l local) Release(ctx context.Context, in *leasev1.ReleaseRequest, _ ...grpc.CallOption) (*leasev1.ReleaseReply, error) {
	return l.v.Release(ctx, in)
}

// round asks every voter at once, each bounded by wait, and returns
// the grants, the highest term answered and the instant before the
// first request left.
func (p *Pair) round(ctx context.Context, term int32, wait time.Duration, early bool) (granted int, highest int32, start time.Time) {
	start = p.now()
	rctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	type answer struct {
		i   int
		r   *leasev1.VoteReply
		err error
	}
	answers := make(chan answer, len(p.voters))
	req := &leasev1.VoteRequest{Lease: p.opts.Lease, Candidate: p.opts.Identity, Instance: p.instance, Term: term, DurationMs: uint32(p.opts.LeaseDuration / time.Millisecond)}
	for i, v := range p.voters {
		p.asking.Add(1)
		go func() {
			defer p.asking.Done()
			r, err := v.Vote(rctx, req)
			answers <- answer{i, r, err}
		}()
	}
	why := make([]any, 0, 2*len(p.voters))
	holder := ""
	// An acquisition's round ends once its outcome is known: a majority
	// granted, or too few voters left to make one. A voter that is down
	// (its box dead, its address unreachable) would otherwise hold
	// every round to its full wait, and an acquisition is two rounds: a
	// takeover measured 21.4 s after a kill against a 15 s lease on
	// tests/50. Any majority of grants holds a voter that stored every
	// earlier acquisition's term (CPP-6), so the terms of the rest are
	// not needed; an answer that comes after is dropped into the
	// buffer. A renewal hears every voter, so its grants are the
	// metric's (CPP-12) and a later term anywhere ends the lead.
	for n := range p.voters {
		if early && (granted >= majority || granted+len(p.voters)-n < majority) {
			break
		}
		a := <-answers
		switch {
		case a.err != nil:
			why = append(why, voterKey(a.i), a.err.Error())
			continue
		case a.r.GetGranted():
			granted++
			why = append(why, voterKey(a.i), "granted")
		default:
			why = append(why, voterKey(a.i), "refused, holder "+a.r.GetHolder())
			if holder == "" {
				holder = a.r.GetHolder()
			}
		}
		highest = max(highest, a.r.GetTerm())
	}
	p.mu.Lock()
	p.votes, p.highest = granted, max(p.highest, highest)
	if granted >= majority {
		p.holder = p.opts.Identity
	} else if holder != "" {
		p.holder = holder
	}
	p.mu.Unlock()
	if granted < majority {
		p.log.Debug("lease round short of a majority", append([]any{"lease", p.opts.Lease, "term", term, "granted", granted}, why...)...)
	}
	return granted, highest, start
}

func voterKey(i int) string { return "voter" + string(rune('0'+i)) }

// tryAcquire is the two rounds of ADR 0090 point 3: the first gathers
// grants and the terms the voters stored, the second proposes the
// highest plus one and leads once a majority stored it (CPP-6). A
// round short of a majority gives back what it got (CPP-7).
func (p *Pair) tryAcquire(ctx context.Context) bool {
	granted, highest, _ := p.round(ctx, 0, p.opts.RetryPeriod, true)
	if granted < majority {
		p.release(ctx)
		return false
	}
	term := highest + 1
	granted, _, start := p.round(ctx, term, p.opts.RetryPeriod, true)
	if granted < majority {
		p.release(ctx)
		return false
	}
	p.mu.Lock()
	p.leading, p.term, p.acquiredAt, p.heldFrom = true, term, p.now(), start
	p.mu.Unlock()
	p.log.Info("lease acquired", "lease", p.opts.Lease, "term", term, "backend", "pair")
	return true
}

// Acquire runs the candidate until it leads or ctx ends, a try at once
// and then every RetryPeriod with the reference's jitter.
func (p *Pair) Acquire(ctx context.Context) error {
	p.log.Info("lease candidate", "lease", p.opts.Lease, "replica", p.opts.Identity, "backend", "pair", "voters", len(p.voters))
	for {
		if p.tryAcquire(ctx) {
			return nil
		}
		wait := time.Duration(float64(p.opts.RetryPeriod) * (1 + rand.Float64()*(jitterFactor-1)))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Renew keeps the lead: a round with the held term every RetryPeriod.
// The lead ends RenewDeadline after the start of the last granted
// round (ADR 0055 point 6), and the loop wakes at that instant rather
// than after it, so the leader stops at least LeaseDuration minus
// RenewDeadline before any voter's grant from that round runs out
// (CPP-3). The deadline is checked before every round as well as
// after: a process paused past it (a stop signal, a VM migration) has
// lost whatever a round after the pause grants, since the voters may
// have granted another in between. A voter that answers a term above
// the held one has stored another's acquisition, so the lead is over
// too; a candidate whose round 2 failed can leave such a term behind,
// which costs one needless takeover and never two leaders.
func (p *Pair) Renew(ctx context.Context) error {
	p.mu.Lock()
	last, term := p.heldFrom, p.term
	p.mu.Unlock()
	for {
		deadline := last.Add(p.opts.RenewDeadline)
		if wait := min(p.opts.RetryPeriod, deadline.Sub(p.now())); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		left := deadline.Sub(p.now())
		if left <= 0 {
			return p.lost("no majority for the renew deadline")
		}
		granted, highest, start := p.round(ctx, term, min(p.opts.RetryPeriod, left), false)
		if ctx.Err() != nil {
			return nil
		}
		if highest > term {
			return p.lost("a voter holds a later term")
		}
		if granted >= majority {
			last = start
		}
	}
}

func (p *Pair) lost(reason string) error {
	p.mu.Lock()
	p.leading = false
	p.mu.Unlock()
	p.log.Error("lease lost", "lease", p.opts.Lease, "reason", reason, "renew_deadline", p.opts.RenewDeadline)
	return ErrLost
}

// Release gives the lease up on every voter (CPP-8), after the caller
// has ended the critical path; a voter held by another is unchanged.
func (p *Pair) Release(ctx context.Context) error {
	p.release(ctx)
	p.mu.Lock()
	was := p.leading
	p.leading = false
	p.mu.Unlock()
	if was {
		p.log.Info("lease released", "lease", p.opts.Lease)
	}
	return nil
}

// release gives back what this instance holds, bounded by RetryPeriod
// and outliving ctx: an Acquire cancelled mid-round still frees the
// grants it got, or the peer would wait out a lease for nothing.
func (p *Pair) release(ctx context.Context) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.opts.RetryPeriod)
	defer cancel()
	var wg sync.WaitGroup
	for _, v := range p.voters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = v.Release(rctx, &leasev1.ReleaseRequest{Lease: p.opts.Lease, Candidate: p.opts.Identity, Instance: p.instance})
		}()
	}
	wg.Wait()
}

// State is the replica's state as the Lease candidate's: Transitions
// is the highest term a voter answered, the pair's count of
// acquisitions.
func (p *Pair) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := State{Leading: p.leading, Name: p.opts.Identity, Holder: p.holder, Transitions: p.highest}
	if p.leading {
		st.Term, st.AcquiredAt = p.term, p.acquiredAt
	}
	return st
}

// SetShipper hands the candidate the leader's shipper.
func (p *Pair) SetShipper(s *Shipper) {
	p.mu.Lock()
	p.shipper = s
	p.mu.Unlock()
}

// Followers is the leader's shipper's list, empty while following.
func (p *Pair) Followers() []Follower {
	p.mu.Lock()
	s := p.shipper
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.Followers()
}

var votesDesc = prometheus.NewDesc("osvbng_cp_lease_votes", "The voters that granted this replica's last lease round (ADR 0090).", nil, nil)

// Collector is the Lease candidate's two metrics and the grants of the
// last round (CPP-12).
func (p *Pair) Collector() prometheus.Collector { return pairCollector{p} }

type pairCollector struct{ p *Pair }

func (pairCollector) Describe(chan<- *prometheus.Desc) {}

func (m pairCollector) Collect(ch chan<- prometheus.Metric) {
	st := m.p.State()
	leader := 0.0
	if st.Leading {
		leader = 1
	}
	m.p.mu.Lock()
	votes := m.p.votes
	m.p.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(leaderDesc, prometheus.GaugeValue, leader)
	ch <- prometheus.MustNewConstMetric(transitionsDesc, prometheus.CounterValue, float64(st.Transitions))
	ch <- prometheus.MustNewConstMetric(votesDesc, prometheus.GaugeValue, float64(votes))
}
