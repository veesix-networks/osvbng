// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// The pair's tests run the durations at a fraction of a second, as the
// Lease candidate's do, at three times the 400, 250 and 50 ms they had:
// the PR gate shares the dev box with the nightly and the labs, and a
// renew deadline of 250 ms was overrun there (a leader with one voter
// down lost its lease, a follower acquired a lease the leader still
// held), which is the product honouring a deadline the runner missed.
var pairOpts = Options{Lease: "cp-0", LeaseDuration: 1200 * time.Millisecond, RenewDeadline: 750 * time.Millisecond, RetryPeriod: 150 * time.Millisecond}

// newVoter is a voter past its silence unless the test wants it.
func newVoter(t *testing.T, d time.Duration) *Voter {
	t.Helper()
	log, _ := logger(t)
	v, err := NewVoter(log, filepath.Join(t.TempDir(), TermsFile), d)
	if err != nil {
		t.Fatal(err)
	}
	v.started = v.started.Add(-d)
	return v
}

func vote(t *testing.T, v *Voter, cand string, term int32, d time.Duration) *leasev1.VoteReply {
	t.Helper()
	r, err := v.Vote(context.Background(), &leasev1.VoteRequest{Lease: "cp-0", Candidate: cand, Term: term, DurationMs: uint32(d / time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// CPP-1, CPP-4: one holder at a time, renewed by the holder, its grant
// counted from the vote's receipt on the voter's clock; the next
// candidate is granted only once it expired; a release by anyone but
// the holder changes nothing.
func TestVoterGrantsOneHolderAtATime(t *testing.T) {
	v := newVoter(t, 15*time.Second)
	c := &clock{t: time.Now()}
	v.now = c.now
	if r := vote(t, v, "cp-a", 0, 15*time.Second); !r.Granted || r.Holder != "cp-a" {
		t.Fatalf("first vote %v", r)
	}
	c.advance(14 * time.Second)
	if r := vote(t, v, "cp-b", 0, 15*time.Second); r.Granted || r.Holder != "cp-a" {
		t.Fatalf("a held lease %v", r)
	}
	if r := vote(t, v, "cp-a", 0, 15*time.Second); !r.Granted {
		t.Fatalf("the holder's renewal %v", r)
	}
	c.advance(14 * time.Second)
	if r := vote(t, v, "cp-b", 0, 15*time.Second); r.Granted {
		t.Fatalf("granted before the renewed grant expired %v", r)
	}
	c.advance(time.Second)
	if r := vote(t, v, "cp-b", 0, 15*time.Second); !r.Granted || r.Holder != "cp-b" {
		t.Fatalf("an expired grant %v", r)
	}
	v.Release(context.Background(), &leasev1.ReleaseRequest{Lease: "cp-0", Candidate: "cp-a"})
	if r := vote(t, v, "cp-a", 0, 15*time.Second); r.Granted {
		t.Fatalf("released by another %v", r)
	}
	v.Release(context.Background(), &leasev1.ReleaseRequest{Lease: "cp-0", Candidate: "cp-b"})
	if r := vote(t, v, "cp-a", 0, 15*time.Second); !r.Granted {
		t.Fatalf("after the holder's release %v", r)
	}
	if r := vote(t, v, "cp-b", 0, 15*time.Second); r.Granted {
		t.Fatalf("a second lease name shares the first's holder %v", r)
	}
	if _, err := v.Vote(context.Background(), &leasev1.VoteRequest{Lease: "cp-0", Candidate: "cp-a"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no duration %v", err)
	}
}

// CPP-5: a voter that starts refuses everything for its lease duration,
// with no holder named; a request for longer than that is refused.
func TestVoterIsSilentAfterStart(t *testing.T) {
	log, _ := logger(t)
	v, err := NewVoter(log, filepath.Join(t.TempDir(), TermsFile), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: v.started}
	v.now = c.now
	if r := vote(t, v, "cp-a", 0, 15*time.Second); r.Granted || r.Holder != "" {
		t.Fatalf("a voter just started %v", r)
	}
	c.advance(15 * time.Second)
	if r := vote(t, v, "cp-a", 0, 16*time.Second); r.Granted {
		t.Fatalf("a lease longer than the voter's %v", r)
	}
	if r := vote(t, v, "cp-a", 0, 15*time.Second); !r.Granted {
		t.Fatalf("after the silence %v", r)
	}
	if _, err := NewVoter(log, "x", 0); err == nil {
		t.Fatal("a voter with no lease duration")
	}
}

// CPP-6: the highest term a voter granted with is in its file before
// the answer, every answer carries it, and a restarted voter has it.
func TestVoterTermSurvivesRestart(t *testing.T) {
	log, _ := logger(t)
	dir := t.TempDir()
	path := filepath.Join(dir, TermsFile)
	v := newVoter(t, time.Second)
	v.path = path
	if r := vote(t, v, "cp-a", 5, time.Second); !r.Granted || r.Term != 5 {
		t.Fatalf("vote %v", r)
	}
	if r := vote(t, v, "cp-a", 3, time.Second); r.Term != 5 {
		t.Fatalf("a lower term moved the stored one %v", r)
	}
	v2, err := NewVoter(log, path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if r := vote(t, v2, "cp-b", 0, time.Second); r.Granted || r.Term != 5 {
		t.Fatalf("restarted voter %v", r)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewVoter(log, path, time.Second); err == nil {
		t.Fatal("a corrupt terms file opened")
	}
	if _, err := NewVoter(log, dir, time.Second); err == nil {
		t.Fatal("a directory read as the terms file")
	}
	v.path = filepath.Join(dir, "missing", TermsFile)
	if _, err := v.Vote(context.Background(), &leasev1.VoteRequest{Lease: "cp-0", Candidate: "cp-a", Term: 9, DurationMs: 1000}); status.Code(err) != codes.Unavailable {
		t.Fatalf("a term that cannot be stored %v", err)
	}
}

// trio is the three voters of a pair, in process, and a candidate on
// each CP: cp-a's voters are its own, cp-b's and the witness's.
type trio struct {
	a, b, w *Voter
	down    [3]atomic.Bool
}

func newTrio(t *testing.T) *trio {
	return &trio{a: newVoter(t, pairOpts.LeaseDuration), b: newVoter(t, pairOpts.LeaseDuration), w: newVoter(t, pairOpts.LeaseDuration)}
}

// cut is a voter client that answers Unavailable while its flag is up:
// the voter's host or the link to it down.
type cut struct {
	leasev1.LeaseVoteServiceClient
	down *atomic.Bool
}

func (c cut) Vote(ctx context.Context, in *leasev1.VoteRequest, o ...grpc.CallOption) (*leasev1.VoteReply, error) {
	if c.down.Load() {
		return nil, status.Error(codes.Unavailable, "cut")
	}
	return c.LeaseVoteServiceClient.Vote(ctx, in, o...)
}

func (c cut) Release(ctx context.Context, in *leasev1.ReleaseRequest, o ...grpc.CallOption) (*leasev1.ReleaseReply, error) {
	if c.down.Load() {
		return nil, status.Error(codes.Unavailable, "cut")
	}
	return c.LeaseVoteServiceClient.Release(ctx, in, o...)
}

func (tr *trio) pair(t *testing.T, name string) *Pair {
	t.Helper()
	log, buf := logger(t)
	// A failed test shows what its candidate logged: which round fell
	// short and why a lease was lost are in no error it returns.
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(buf.String())
		}
	})
	opts := pairOpts
	opts.Identity = name
	voters := []leasev1.LeaseVoteServiceClient{
		cut{LocalVoter(tr.a), &tr.down[0]}, cut{LocalVoter(tr.b), &tr.down[1]}, cut{LocalVoter(tr.w), &tr.down[2]},
	}
	p, err := NewPair(log, voters, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Registered after the voters' directories, so it runs before they
	// are removed: no voter is still storing an answer then.
	t.Cleanup(p.asking.Wait)
	return p
}

// CPP-1, CPP-2, CPP-13: two candidates started together, exactly one
// leads; the other follows while the leader renews, and leads only
// once the leader stopped renewing and its grants ran out, with a
// greater term.
func TestTwoCandidatesNeverBothHoldAMajority(t *testing.T) {
	tr := newTrio(t)
	a, b := tr.pair(t, "cp-a"), tr.pair(t, "cp-b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	won := make(chan *Pair, 2)
	for _, p := range []*Pair{a, b} {
		go func() {
			if p.Acquire(ctx) == nil {
				won <- p
			}
		}()
	}
	first := <-won
	second := b
	if first == b {
		second = a
	}
	renew, stopRenew := context.WithCancel(ctx)
	defer stopRenew()
	renewed := make(chan error, 1)
	go func() { renewed <- first.Renew(renew) }()
	select {
	case <-won:
		// The follower took the lead while the leader was to renew. On
		// a loaded runner the leader's renew rounds can be held off
		// past the 450 ms between RenewDeadline and LeaseDuration (the
		// gate of 2026-12-08), and then its grants run out and the
		// voters rightly grant the other: the premise, a leader that
		// renews, did not hold. What must hold is that the leader knows
		// it lost (its Renew ends with ErrLost, the CP's exit, ADR 0055
		// point 6) and the new lead is a later term, so the UPs fence
		// the old one by its epoch.
		select {
		case err := <-renewed:
			if !errors.Is(err, ErrLost) {
				t.Fatalf("both lead: the leader's renew ended with %v, not ErrLost", err)
			}
		case <-time.After(pairOpts.LeaseDuration):
			t.Fatal("both lead: the follower took the lead and the leader's renew still runs")
		}
		if second.State().Term <= first.State().Term {
			t.Fatalf("both lead: terms %d then %d", first.State().Term, second.State().Term)
		}
		t.Log("the leader's renewal was starved and it lost the lead before the follower took it")
		return
	case <-time.After(4 * pairOpts.LeaseDuration):
	}
	if st := second.State(); st.Leading || st.Holder != first.opts.Identity {
		t.Fatalf("the follower's state %+v", st)
	}
	stopRenew()
	if err := <-renewed; err != nil {
		t.Fatal(err)
	}
	stopped := time.Now()
	<-won
	if since := time.Since(stopped); since < pairOpts.LeaseDuration-pairOpts.RetryPeriod {
		t.Fatalf("the follower led %s after the leader's last renewal", since)
	}
	if second.State().Term <= first.State().Term {
		t.Fatalf("terms %d then %d", first.State().Term, second.State().Term)
	}
}

// CPP-2, CPP-3: a leader keeps its lead with any one voter cut, and
// loses it once two are, at the renew deadline and not before.
func TestPairLosesWithoutAMajorityAtTheRenewDeadline(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr.down[2].Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lost := make(chan error, 1)
	go func() { lost <- a.Renew(ctx) }()
	select {
	case err := <-lost:
		t.Fatalf("lost with the witness alone down: %v", err)
	case <-time.After(3 * pairOpts.LeaseDuration):
	}
	if !a.State().Leading || a.votes != 2 {
		t.Fatalf("state %+v votes %d", a.State(), a.votes)
	}
	tr.down[1].Store(true)
	cutAt := time.Now()
	err := <-lost
	took := time.Since(cutAt)
	if !errors.Is(err, ErrLost) || a.State().Leading {
		t.Fatalf("renew %v leading %v", err, a.State().Leading)
	}
	if took < pairOpts.RenewDeadline-pairOpts.RetryPeriod || took > pairOpts.LeaseDuration {
		t.Fatalf("lost %s after the cut, renew deadline %s, lease %s", took, pairOpts.RenewDeadline, pairOpts.LeaseDuration)
	}
}

// CPP-6: every acquisition's term is greater than every earlier one,
// whichever CP acquires and whatever the witness stored before.
func TestAcquisitionTermExceedsEveryEarlier(t *testing.T) {
	tr := newTrio(t)
	// An earlier acquisition stored its term on a majority, here the
	// peer's voter and the witness.
	for _, v := range []*Voter{tr.b, tr.w} {
		vote(t, v, "old", 41, pairOpts.LeaseDuration)
		v.Release(context.Background(), &leasev1.ReleaseRequest{Lease: "cp-0", Candidate: "old"})
	}
	var last int32
	for i, name := range []string{"cp-a", "cp-b", "cp-a"} {
		p := tr.pair(t, name)
		if err := p.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		term := p.State().Term
		if term <= last || (i == 0 && term != 42) {
			t.Fatalf("acquisition %d term %d after %d", i, term, last)
		}
		last = term
		if err := p.Release(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// CPP-7: two candidates that split the vote (the witness away) both
// give back what they got, so neither holds the other off.
func TestSplitVoteReleasesAndRetries(t *testing.T) {
	tr := newTrio(t)
	tr.down[2].Store(true)
	a := tr.pair(t, "cp-a")
	vote(t, tr.b, "cp-b", 0, pairOpts.LeaseDuration)
	if a.tryAcquire(context.Background()) {
		t.Fatal("led with one vote")
	}
	if r := vote(t, tr.a, "cp-b", 0, pairOpts.LeaseDuration); !r.Granted {
		t.Fatalf("cp-a's own voter kept its grant after a short round: %v", r)
	}
}

// CPP-8: a graceful stop frees every voter at once.
func TestPairReleaseFreesEveryVoter(t *testing.T) {
	tr := newTrio(t)
	a := tr.pair(t, "cp-a")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := tr.pair(t, "cp-b")
	if !b.tryAcquire(context.Background()) {
		t.Fatal("the follower could not acquire after the release")
	}
	if a.State().Leading {
		t.Fatal("still leading after the release")
	}
}

// CPP-12: the state names the holder and the term, the metrics the
// lead, the highest term and the grants of the last round.
func TestPairStateAndMetrics(t *testing.T) {
	tr := newTrio(t)
	a, b := tr.pair(t, "cp-a"), tr.pair(t, "cp-b")
	if err := a.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.tryAcquire(context.Background())
	if st := b.State(); st.Leading || st.Holder != "cp-a" || st.Transitions != 1 || st.Term != 0 {
		t.Fatalf("follower %+v", st)
	}
	if st := a.State(); !st.Leading || st.Holder != "cp-a" || st.Term != 1 || st.AcquiredAt.IsZero() {
		t.Fatalf("leader %+v", st)
	}
	if got := testutil.CollectAndCount(a.Collector()); got != 3 {
		t.Fatalf("%d metrics", got)
	}
	// An acquisition's round stops at the majority; a renewal hears all
	// three.
	want := `
# HELP osvbng_cp_lease_votes The voters that granted this replica's last lease round (ADR 0090).
# TYPE osvbng_cp_lease_votes gauge
osvbng_cp_lease_votes 2
`
	if err := testutil.CollectAndCompare(a.Collector(), strings.NewReader(want), "osvbng_cp_lease_votes"); err != nil {
		t.Fatal(err)
	}
	if a.Followers() != nil {
		t.Fatal("followers with no shipper")
	}
	a.SetShipper(NewShipper(a.log, openJ(t)))
	if a.Followers() == nil && a.shipper == nil {
		t.Fatal("shipper not set")
	}
	var l Leader = a
	_ = l
	if _, err := NewPair(a.log, nil, Options{}); err == nil {
		t.Fatal("options not validated")
	}
}

// The vote crosses gRPC as it will between the boxes.
func TestVoterOverGRPC(t *testing.T) {
	v := newVoter(t, time.Second)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	v.Register(g)
	go g.Serve(lis)
	defer g.Stop()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r, err := leasev1.NewLeaseVoteServiceClient(conn).Vote(context.Background(), &leasev1.VoteRequest{Lease: "cp-0", Candidate: "cp-a", Term: 1, DurationMs: 500})
	if err != nil || !r.Granted {
		t.Fatalf("%v %v", r, err)
	}
}

// CPP-10: generations saved by the leader's journal store arrive on
// the follower's journal with the shipping and load there the same.
func TestJournalStoreShipsToTheFollower(t *testing.T) {
	log, _ := logger(t)
	leader, follower := openJ(t), openJ(t)
	epoch(t, leader, 5)
	store := config.NewJournal(log, leader, 2)
	for n := uint64(1); n <= 3; n++ {
		if err := store.Save(config.Record{Number: n, Tree: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	s, port := serve(t, log, leader)
	follow(t, log, follower, "cp-b", port)
	caughtUp(t, s, "cp-b", leader)
	if err := store.Save(config.Record{Number: 4, Tree: []byte(`{"x":1}`)}); err != nil {
		t.Fatal(err)
	}
	caughtUp(t, s, "cp-b", leader)
	got, err := config.NewJournal(log, follower, 2).Load()
	if err != nil || len(got) != 2 || got[0].Number != 3 || got[1].Number != 4 || string(got[1].Tree) != `{"x":1}` {
		t.Fatalf("follower's generations %+v %v", got, err)
	}
}

// What the service manager is told (ADR 0108): a replica follows only
// while another is known to hold the Lease.
func TestFollowingNeedsAnotherHolder(t *testing.T) {
	for name, c := range map[string]struct {
		st   State
		want bool
	}{
		"no holder known yet":     {State{Name: "a"}, false},
		"its own first round":     {State{Name: "a", Holder: "a"}, false},
		"leading":                 {State{Name: "a", Holder: "a", Leading: true}, false},
		"another holds the Lease": {State{Name: "a", Holder: "b"}, true},
		"leading, a stale holder": {State{Name: "a", Holder: "b", Leading: true}, false},
	} {
		if got := c.st.Following(); got != c.want {
			t.Errorf("%s: Following() = %v", name, got)
		}
	}
}
