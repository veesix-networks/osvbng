// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"google.golang.org/grpc"
)

// CPP-3, CPP-4: a leader whose process stood still past its renew
// deadline (a pause, a migration) has lost, whatever a round after the
// pause would grant: the voters may have granted another meanwhile.
func TestPairLosesAfterAStall(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	var skew atomic.Int64
	a.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	skew.Store(int64(pairOpts.LeaseDuration))
	err := a.Renew(context.Background())
	if !errors.Is(err, ErrLost) || a.State().Leading {
		t.Fatalf("renew after a stall %v leading %v", err, a.State().Leading)
	}
}

// CPP-6: a voter that stored a later term than the held one has seen
// another acquisition; the lead is over, even with every vote granted.
func TestPairLosesOnALaterTerm(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Under the voter's lock: an acquisition's last vote may still be
	// arriving at this voter after the round ended at its majority.
	tr.w.mu.Lock()
	err := tr.w.storeLocked("cp-0", a.State().Term+1)
	tr.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Renew(context.Background()); !errors.Is(err, ErrLost) {
		t.Fatalf("renew under a later term %v", err)
	}
}

// CPP-1: two processes under one name are two candidates to a voter:
// the second instance is refused while the first holds, and a release
// by one never frees the other's grant.
func TestVoterTellsInstancesOfOneNameApart(t *testing.T) {
	v := newVoter(t, time.Minute)
	req := func(inst string) *leasev1.VoteRequest {
		return &leasev1.VoteRequest{Lease: "cp-0", Candidate: "cp", Instance: inst, DurationMs: 60000}
	}
	if r, _ := v.Vote(context.Background(), req("one")); !r.Granted {
		t.Fatalf("first instance %v", r)
	}
	if r, _ := v.Vote(context.Background(), req("two")); r.Granted || r.Holder != "cp" {
		t.Fatalf("second instance of the name %v", r)
	}
	v.Release(context.Background(), &leasev1.ReleaseRequest{Lease: "cp-0", Candidate: "cp", Instance: "two"})
	if r, _ := v.Vote(context.Background(), req("two")); r.Granted {
		t.Fatalf("freed by the other instance's release %v", r)
	}
	v.Release(context.Background(), &leasev1.ReleaseRequest{Lease: "cp-0", Candidate: "cp", Instance: "one"})
	if r, _ := v.Vote(context.Background(), req("two")); !r.Granted {
		t.Fatalf("after the holder's release %v", r)
	}
}

// CPP-5: a voter restarted with a shorter lease duration stays silent
// for the longest it ever granted.
func TestVoterSilenceOutlastsAnEarlierLongerLease(t *testing.T) {
	log, _ := logger(t)
	path := filepath.Join(t.TempDir(), TermsFile)
	if _, err := NewVoter(log, path, time.Hour); err != nil {
		t.Fatal(err)
	}
	v, err := NewVoter(log, path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if v.silence != time.Hour {
		t.Fatalf("silence %s", v.silence)
	}
	c := &clock{t: v.started.Add(2 * time.Second)}
	v.now = c.now
	if r := vote(t, v, "cp-a", 0, time.Second); r.Granted {
		t.Fatalf("granted inside the old lease's silence %v", r)
	}
	if err := os.WriteFile(path, []byte(`{"max_lease_ms":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := NewVoter(log, path, time.Millisecond); err != nil || v.state.Terms == nil {
		t.Fatalf("a file with no terms %v", err)
	}
	if _, err := NewVoter(log, filepath.Join(t.TempDir(), "missing", TermsFile), time.Second); err == nil {
		t.Fatal("a voter whose file cannot be written started")
	}
}

// CPP-7: an Acquire cancelled mid-round still gives its grants back.
func TestCancelledAcquireReleases(t *testing.T) {
	tr := newTrio(t)
	tr.down[2].Store(true)
	a := tr.pair(t, "cp-a")
	vote(t, tr.b, "cp-b", 0, pairOpts.LeaseDuration)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire %v", err)
	}
	if r := vote(t, tr.a, "cp-b", 0, pairOpts.LeaseDuration); !r.Granted {
		t.Fatalf("cp-a's own voter kept a grant after a cancelled acquire: %v", r)
	}
}

// shaped is a voter client that refuses a proposal (a term above zero)
// or hangs every vote until its context ends.
type shaped struct {
	leasev1.LeaseVoteServiceClient
	refuseTerms, hang bool
	// ended receives how each hung vote's context ended, when set.
	ended chan error
	// entered receives once per hung vote as it starts, when set: a
	// round in flight, without guessing its timing.
	entered chan struct{}
}

func (s shaped) Vote(ctx context.Context, in *leasev1.VoteRequest, o ...grpc.CallOption) (*leasev1.VoteReply, error) {
	if s.hang {
		if s.entered != nil {
			s.entered <- struct{}{}
		}
		<-ctx.Done()
		if s.ended != nil {
			s.ended <- ctx.Err()
		}
		return nil, ctx.Err()
	}
	if s.refuseTerms && in.GetTerm() > 0 {
		return &leasev1.VoteReply{}, nil
	}
	return s.LeaseVoteServiceClient.Vote(ctx, in, o...)
}

// CPP-7: an acquisition whose second round falls short of a majority
// leads nothing and gives the first round's grants back.
func TestShortSecondRoundReleases(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	a.voters[1] = shaped{LeaseVoteServiceClient: a.voters[1], refuseTerms: true}
	a.voters[2] = shaped{LeaseVoteServiceClient: a.voters[2], refuseTerms: true}
	if a.tryAcquire(context.Background()) {
		t.Fatal("led on one vote of the second round")
	}
	if r := vote(t, tr.b, "cp-b", 0, pairOpts.LeaseDuration); !r.Granted {
		t.Fatalf("the peer's voter kept the first round's grant %v", r)
	}
}

// late is a voter client whose first-round vote reaches its voter only
// after the round has ended and the release that follows has been
// answered: the order a loaded host gave osvbng #782, where the vote's
// goroutine had not run when a majority of the others ended the round.
type late struct {
	leasev1.LeaseVoteServiceClient
	released chan struct{}
}

func (l late) Vote(ctx context.Context, in *leasev1.VoteRequest, o ...grpc.CallOption) (*leasev1.VoteReply, error) {
	if in.GetTerm() > 0 {
		return &leasev1.VoteReply{}, nil
	}
	<-ctx.Done()
	<-l.released
	return l.LeaseVoteServiceClient.Vote(ctx, in, o...)
}

func (l late) Release(ctx context.Context, in *leasev1.ReleaseRequest, o ...grpc.CallOption) (*leasev1.ReleaseReply, error) {
	r, err := l.LeaseVoteServiceClient.Release(ctx, in, o...)
	close(l.released)
	return r, err
}

// CPP-7: a first-round vote still on its way when the round ended at
// its majority grants nothing once it arrives. The release that
// followed the short second round found no grant on that voter to
// give back, so a vote granted after it would hold the peer's voter
// for a whole lease with no candidate behind it.
func TestAVoteThatArrivesAfterItsRoundGrantsNothing(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	a.voters[1] = late{LeaseVoteServiceClient: a.voters[1], released: make(chan struct{})}
	a.voters[2] = shaped{LeaseVoteServiceClient: a.voters[2], refuseTerms: true}
	if a.tryAcquire(context.Background()) {
		t.Fatal("led on one vote of the second round")
	}
	a.asking.Wait()
	if r := vote(t, tr.b, "cp-b", 0, pairOpts.LeaseDuration); !r.Granted {
		t.Fatalf("the peer's voter granted a vote that arrived after its round and the release: %v", r)
	}
}

// A stop is no loss: Renew returns nil when its context ends before a
// round, past the deadline or not, and when it ends during one.
func TestRenewStopsCleanly(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.now = func() time.Time { return time.Now().Add(pairOpts.LeaseDuration) }
	if err := a.Renew(ctx); err != nil {
		t.Fatalf("a stopped renew past the deadline %v", err)
	}
	// The pair's clock stands at the instant the lease is held from.
	// The renew deadline is 750 ms after that instant, the start of
	// the acquisition's second round, and that round's three voters
	// each sync a terms file before they answer. On a host whose disk
	// is busy (every package's tests at once, osvbng #782) the round
	// took 0.8 to 1.5 s, measured from the candidate's own log: the
	// lease was past its renew deadline when it was acquired, and
	// Renew rightly reported it lost in the same millisecond. The stop
	// is what is tested here, so no deadline runs beside it.
	a.mu.Lock()
	held := a.heldFrom
	a.mu.Unlock()
	a.now = func() time.Time { return held }
	// Stopped once a round's votes are in flight, not after a sleep: on
	// a loaded runner the sleeper woke past the renew deadline and the
	// renew had lost the lease by then, which is not a stop mid-round.
	entered := make(chan struct{}, 3*len(a.voters))
	for i := range a.voters {
		a.voters[i] = shaped{LeaseVoteServiceClient: a.voters[i], hang: true, entered: entered}
	}
	ctx, cancel = context.WithCancel(context.Background())
	go func() { <-entered; cancel() }()
	if err := a.Renew(ctx); err != nil {
		t.Fatalf("a renew stopped mid-round %v", err)
	}
}

// An acquisition does not wait on a voter that never answers (a dead
// box): each round ends at its majority and cancels the call still
// hanging, rather than running it out to the round's deadline.
func TestAcquisitionDoesNotWaitOnADeadVoter(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	// A round's wait far beyond the two answers the local voters give at
	// once: with the 50 ms of pairOpts a loaded runner let the deadline
	// fire between the majority and the round's cancel, and the hanging
	// call ended on the deadline though the round had ended at its
	// majority (1 run in 20 at -cpu 1). The assertion is about which
	// ended the call, so the deadline must not be able to come first.
	a.opts.RetryPeriod = 10 * time.Second
	ended := make(chan error, 2)
	a.voters[1] = shaped{LeaseVoteServiceClient: a.voters[1], hang: true, ended: ended}
	if !a.tryAcquire(context.Background()) {
		t.Fatal("no lead on the two voters that answer")
	}
	for round := 1; round <= 2; round++ {
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("round %d waited on the dead voter until %v", round, err)
		}
	}
}

// The pair's own duration bounds beside the reference's.
func TestPairOptionsBounds(t *testing.T) {
	log, _ := logger(t)
	for _, c := range []struct {
		opts Options
		want string
	}{
		{Options{Lease: "l", Identity: "i", LeaseDuration: 11 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second}, "plus the retry period"},
		{Options{Lease: "l", Identity: "i", LeaseDuration: 2 * time.Hour, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second}, "between 1ms"},
	} {
		if _, err := NewPair(log, nil, c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v: %v", c.opts, err)
		}
	}
}

// The voters a CP dials are two distinct processes other than itself.
func TestDialVotersRefusesACountedTwice(t *testing.T) {
	for list, want := range map[string]string{
		"w:9504,w:9504":     "named twice",
		"cp:9504,w:9504":    "named twice or is this CP's own vote",
		"p:9504":            "names 1 voters",
		"p:9504,w:9504,x:1": "names 3 voters",
		"p:9504, ,w":        "missing port",
	} {
		if _, err := DialVoters(list, "cp:9504"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v", list, err)
		}
	}
	if vs, err := DialVoters("p:9504, w:9504", "cp:9504"); err != nil || len(vs) != 2 {
		t.Fatalf("%d %v", len(vs), err)
	}
}

// The witness serves until its context ends; a data directory or a
// listener it cannot have is its error.
func TestRunWitness(t *testing.T) {
	log, buf := logger(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunWitness(ctx, log, "127.0.0.1:0", t.TempDir(), time.Second) }()
	waitLog(t, buf, "osvbng-cp witness")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if err := RunWitness(context.Background(), log, "127.0.0.1:0", filepath.Join(file, "data"), time.Second); err == nil {
		t.Fatal("a data directory under a file")
	}
	if err := RunWitness(context.Background(), log, "127.0.0.1:0", t.TempDir(), 0); err == nil {
		t.Fatal("no lease duration")
	}
	if err := RunWitness(context.Background(), log, "127.0.0.1:-1", t.TempDir(), time.Second); err == nil {
		t.Fatal("a listener with no port")
	}
	// A service manager that cannot be told is said and stops nothing:
	// the witness votes all the same.
	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "absent"))
	ctx, cancel = context.WithCancel(context.Background())
	go func() { done <- RunWitness(ctx, log, "127.0.0.1:0", t.TempDir(), time.Second) }()
	waitLog(t, buf, "telling the service manager")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The lease modes and the stores each needs.
func TestEnabledModes(t *testing.T) {
	for _, c := range []struct {
		mode, store string
		on          bool
		err         string
	}{
		{"none", "file", false, ""},
		{"kubernetes", "kubernetes", true, ""},
		{"kubernetes", "journal", false, "needs -config-store kubernetes"},
		{"pair", "journal", true, ""},
		{"pair", "kubernetes", false, "needs -config-store journal"},
		{"etcd", "file", false, "none, kubernetes or pair"},
	} {
		on, err := Enabled(c.mode, c.store)
		if on != c.on || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Fatalf("%s on %s: %v %v", c.mode, c.store, on, err)
		}
	}
}

// Both candidates hand main the shipper the same way, and the pair's
// collector describes nothing up front, as the Lease candidate's.
func TestSetShipperAndDescribe(t *testing.T) {
	log, _ := logger(t)
	s := NewShipper(log, openJ(t))
	c := &Candidate{}
	c.SetShipper(s)
	if c.Shipper != s {
		t.Fatal("candidate's shipper")
	}
	ch := make(chan *prometheus.Desc, 4)
	pairCollector{}.Describe(ch)
	if len(ch) != 0 {
		t.Fatal("described")
	}
}
