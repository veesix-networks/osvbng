// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Voter is one of a pair's three votes (ADR 0090 point 2): both CPs
// and the witness run one. Per lease it grants one candidate at a time
// for the duration the candidate asked, counted from the instant the
// vote arrived on this voter's own clock, which is never earlier in
// real time than the candidate's own count from before it sent
// (CPP-4). Majorities of three share a voter and a voter promises one
// candidate at a time, so two candidates never both hold a majority
// (CPP-1).
//
// The grants live in memory only, as PaxosLease's acceptor's do
// (research/specs/other/paxoslease.md section 3, the note after step
// 5): a voter that starts refuses everything for its LeaseDuration, so
// a grant it forgot in a restart has expired before it grants again
// (CPP-5). The highest term it has seen is the one durable thing,
// written before the answer that raised it (CPP-6).
type Voter struct {
	leasev1.UnimplementedLeaseVoteServiceServer

	log *slog.Logger
	// path is the voter's file; max the longest lease it grants;
	// silence how long it refuses after start (PaxosLease's M), the
	// longest lease it has ever granted under any -lease-duration, so a
	// voter restarted with a shorter one still outlasts its old grants.
	path    string
	max     time.Duration
	silence time.Duration
	now     func() time.Time
	started time.Time

	mu     sync.Mutex
	grants map[string]grant
	state  voterState
}

// voterState is the voter's file: the highest term per lease and the
// longest lease duration it has been started with.
type voterState struct {
	Terms      map[string]int32 `json:"terms"`
	MaxLeaseMs int64            `json:"max_lease_ms"`
}

type grant struct {
	holder, instance string
	expires          time.Time
}

// TermsFile is the voter's file under the data directory.
const TermsFile = "lease-terms.json"

// NewVoter opens the voter's file at path, if any, records a longer
// lease duration than it held, and starts the silence. leaseDuration
// is the deployment's -lease-duration: a request for longer is
// refused, since the silence must outlast every grant this voter could
// have given before it started.
func NewVoter(log *slog.Logger, path string, leaseDuration time.Duration) (*Voter, error) {
	if leaseDuration <= 0 {
		return nil, errors.New("voter: lease duration must be greater than zero")
	}
	v := &Voter{log: log, path: path, max: leaseDuration, now: time.Now, grants: map[string]grant{}, state: voterState{Terms: map[string]int32{}}}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("voter terms: %w", err)
	default:
		// Into the state made above: a file without terms keeps the
		// empty map.
		if err := json.Unmarshal(raw, &v.state); err != nil {
			return nil, fmt.Errorf("voter terms %s: %w", path, err)
		}
	}
	if ms := leaseDuration.Milliseconds(); ms > v.state.MaxLeaseMs {
		next := v.state
		next.MaxLeaseMs = ms
		if err := v.write(next); err != nil {
			return nil, fmt.Errorf("voter terms: %w", err)
		}
	}
	v.silence = time.Duration(v.state.MaxLeaseMs) * time.Millisecond
	v.started = v.now()
	return v, nil
}

// Register serves the vote on g.
func (v *Voter) Register(g *grpc.Server) { leasev1.RegisterLeaseVoteServiceServer(g, v) }

// Vote grants the lease when nobody holds it, the holder's grant has
// expired, or the candidate is the holder; otherwise it names the
// holder. A request's term above the stored one is stored first.
func (v *Voter) Vote(ctx context.Context, req *leasev1.VoteRequest) (*leasev1.VoteReply, error) {
	if req.GetLease() == "" || req.GetCandidate() == "" || req.GetDurationMs() == 0 {
		return nil, status.Error(codes.InvalidArgument, "lease, candidate and duration are required")
	}
	dur := time.Duration(req.GetDurationMs()) * time.Millisecond
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	// CPP-7: a vote whose round has ended grants nothing. A round ends
	// at its majority or its wait and cancels the votes still on their
	// way before the candidate releases, so a vote that takes the lock
	// after that release finds its context ended; one that took it
	// before is given back by the release. Read under the lock, or a
	// vote could pass the check, wait behind the release and grant
	// after it: the grant then holds this voter for a whole lease with
	// no candidate behind it (osvbng #782, the peer refused for
	// LeaseDuration after a short second round).
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	cur := v.grants[req.GetLease()]
	if cur.holder != "" && !now.Before(cur.expires) {
		cur = grant{}
	}
	refuse := func(reason string) (*leasev1.VoteReply, error) {
		v.log.Debug("vote refused", "lease", req.GetLease(), "candidate", req.GetCandidate(), "reason", reason, "holder", cur.holder)
		return &leasev1.VoteReply{Holder: cur.holder, Term: v.state.Terms[req.GetLease()]}, nil
	}
	switch {
	case now.Before(v.started.Add(v.silence)):
		return refuse("silent after start")
	case dur > v.max:
		return refuse("longer than this voter's lease duration")
	case cur.holder != "" && cur.holder != req.GetCandidate():
		return refuse("held")
	case cur.holder != "" && cur.instance != req.GetInstance():
		// The same name from another process: one of two CPs started
		// under one -replica-name, or the holder's next life before its
		// last grant ran out. Either way not this one's yet.
		return refuse("held by another instance of the name")
	}
	if req.GetTerm() > v.state.Terms[req.GetLease()] {
		if err := v.storeLocked(req.GetLease(), req.GetTerm()); err != nil {
			v.log.Error("vote refused, terms file", "lease", req.GetLease(), "err", err)
			return nil, status.Error(codes.Unavailable, "terms file")
		}
	}
	v.grants[req.GetLease()] = grant{holder: req.GetCandidate(), instance: req.GetInstance(), expires: now.Add(dur)}
	return &leasev1.VoteReply{Granted: true, Holder: req.GetCandidate(), Term: v.state.Terms[req.GetLease()]}, nil
}

// Release clears the lease when the candidate's instance holds it.
func (v *Voter) Release(_ context.Context, req *leasev1.ReleaseRequest) (*leasev1.ReleaseReply, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if g := v.grants[req.GetLease()]; g.holder == req.GetCandidate() && g.instance == req.GetInstance() {
		delete(v.grants, req.GetLease())
	}
	return &leasev1.ReleaseReply{}, nil
}

// storeLocked writes the state with the new term and keeps it.
func (v *Voter) storeLocked(lease string, term int32) error {
	next := voterState{Terms: make(map[string]int32, len(v.state.Terms)+1), MaxLeaseMs: v.state.MaxLeaseMs}
	for k, t := range v.state.Terms {
		next.Terms[k] = t
	}
	next.Terms[lease] = term
	return v.write(next)
}

// write puts the state through a temporary file, a sync and a rename,
// so a crash leaves the old file or the new one, then keeps it.
func (v *Voter) write(next voterState) error {
	raw, _ := json.Marshal(next)
	tmp := v.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil { // covskip: a write to a file just opened fails only on a full or failed disk
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil { // covskip: as above
		f.Close()
		return err
	}
	if err := f.Close(); err != nil { // covskip: as above
		return err
	}
	if err := os.Rename(tmp, v.path); err != nil { // covskip: a rename within one directory just written fails only on a failed disk
		return err
	}
	if d, err := os.Open(filepath.Dir(v.path)); err == nil { // covskip: the directory the rename just wrote into opens
		_ = d.Sync()
		d.Close()
	}
	v.state = next
	return nil
}
