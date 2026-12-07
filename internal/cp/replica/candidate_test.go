// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/veesix-networks/osvbng/internal/kube"
)

// scriptedAPI is the Lease as the API server keeps it: one object or
// none, a resourceVersion that moves on every write and conflicts a
// stale update, and failures the test injects per verb.
type scriptedAPI struct {
	mu           sync.Mutex
	lease        *kube.Lease
	version      int
	calls        []string
	fail         map[string]error
	conflictOnce bool
}

func newScripted() *scriptedAPI { return &scriptedAPI{fail: map[string]error{}} }

func apiErr(code int) error {
	return &kube.Error{Method: "x", Path: "/leases/x", Code: code, Reason: http.StatusText(code), Message: "scripted"}
}

func (s *scriptedAPI) GetLease(_ context.Context, name string) (*kube.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "get")
	if err := s.fail["get"]; err != nil {
		return nil, err
	}
	if s.lease == nil || s.lease.Metadata.Name != name {
		return nil, apiErr(http.StatusNotFound)
	}
	l := *s.lease
	return &l, nil
}

func (s *scriptedAPI) CreateLease(_ context.Context, l *kube.Lease) (*kube.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "create")
	if err := s.fail["create"]; err != nil {
		return nil, err
	}
	if s.lease != nil {
		return nil, apiErr(http.StatusConflict)
	}
	return s.store(l), nil
}

func (s *scriptedAPI) UpdateLease(_ context.Context, l *kube.Lease) (*kube.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "update")
	if err := s.fail["update"]; err != nil {
		return nil, err
	}
	if s.lease == nil {
		return nil, apiErr(http.StatusNotFound)
	}
	if l.Metadata.ResourceVersion != s.lease.Metadata.ResourceVersion || s.conflictOnce {
		s.conflictOnce = false
		return nil, apiErr(http.StatusConflict)
	}
	return s.store(l), nil
}

// conflictNext makes the next update conflict as a write between the
// candidate's get and its update would.
func (s *scriptedAPI) conflictNext() {
	s.mu.Lock()
	s.conflictOnce = true
	s.mu.Unlock()
}

func (s *scriptedAPI) store(l *kube.Lease) *kube.Lease {
	cp := *l
	s.version++
	cp.Metadata.ResourceVersion = strconv.Itoa(s.version)
	s.lease = &cp
	out := cp
	return &out
}

// held writes the Lease as another holder would: a renew moves the
// renew time and the version, nothing else.
func (s *scriptedAPI) held(by string, at time.Time, transitions int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := &kube.Lease{Metadata: kube.Meta{Name: "cp-shard-0"}, Spec: kube.LeaseSpec{HolderIdentity: ptr(by), LeaseDurationSeconds: ptr(int32(15)),
		AcquireTime: &kube.MicroTime{Time: at}, RenewTime: &kube.MicroTime{Time: at}, LeaseTransitions: ptr(transitions)}}
	if s.lease != nil {
		l.Spec.AcquireTime = s.lease.Spec.AcquireTime
	}
	s.store(l)
}

func (s *scriptedAPI) holder() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease == nil {
		return "<none>"
	}
	return holder(s.lease)
}

func (s *scriptedAPI) count(verb string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == verb {
			n++
		}
	}
	return n
}

// clock is the candidate's local clock under the test's control: the
// reference measures LeaseDuration against it and reads nothing from
// the record's times.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var fast = Options{Lease: "cp-shard-0", Identity: "cp-0", LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Millisecond}

func candidate(t *testing.T, api LeaseAPI, opts Options) (*Candidate, *clock) {
	t.Helper()
	c, err := New(slog.Default(), api, opts)
	if err != nil {
		t.Fatal(err)
	}
	ck := &clock{t: time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}
	c.now = ck.now
	return c, ck
}

// waitCalls blocks until the API has seen n more of verb than before,
// so a "still not acquired" assertion is made after attempts, not
// after a sleep.
func waitCalls(t *testing.T, api *scriptedAPI, verb string, n int) {
	t.Helper()
	target := api.count(verb) + n
	for i := 0; i < 2000 && api.count(verb) < target; i++ {
		time.Sleep(time.Millisecond)
	}
	if api.count(verb) < target {
		t.Fatalf("no %d more %s calls", n, verb)
	}
}

// CPT-22: the flags validate as the reference's NewLeaderElector:
// LeaseDuration above RenewDeadline, RenewDeadline above 1.2 retry
// periods, every duration above zero, and the names present.
func TestLeaseFlagsValidateAsTheReference(t *testing.T) {
	good := Options{Lease: "cp-shard-0", Identity: "cp-0", LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		mod  func(*Options)
		want string
	}{
		{"duration equal to the deadline", func(o *Options) { o.LeaseDuration = o.RenewDeadline }, "greater than the renew deadline"},
		{"deadline at 1.2 retries", func(o *Options) { o.RenewDeadline = 2400 * time.Millisecond }, "1.2 times the retry period"},
		{"zero retry", func(o *Options) { o.RetryPeriod, o.RenewDeadline = 0, time.Second }, "retry period must be greater than zero"},
		{"no identity", func(o *Options) { o.Identity = "" }, "replica name is empty"},
		{"no lease", func(o *Options) { o.Lease = "" }, "lease name is empty"},
	} {
		o := good
		c.mod(&o)
		err := o.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
		if _, err := New(slog.Default(), newScripted(), o); err == nil {
			t.Fatalf("%s: New accepted it", c.name)
		}
	}
	if Name("osvbng-cp", "shard-0") != "osvbng-cp-shard-0" {
		t.Fatal("lease name")
	}
}

// CPT-3: with no Lease the candidate creates it with its identity and
// leads at once, at term 0 (the reference's step 2); a renew keeps the
// acquire time and the count.
func TestCreateWhenAbsent(t *testing.T) {
	api := newScripted()
	c, ck := candidate(t, api, fast)
	if err := c.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := c.State()
	if !st.Leading || st.Holder != "cp-0" || st.Term != 0 || st.AcquiredAt != ck.now() || api.holder() != "cp-0" {
		t.Fatalf("after create: %+v, api holder %s", st, api.holder())
	}
	if got := strings.Join(api.calls, " "); got != "get create" {
		t.Fatalf("calls %q", got)
	}
	acquired := api.lease.Spec.AcquireTime.Time
	ck.advance(3 * time.Second)
	if !c.tryAcquireOrRenew(context.Background()) {
		t.Fatal("renew")
	}
	if l := api.lease; !l.Spec.AcquireTime.Equal(acquired) || *l.Spec.LeaseTransitions != 0 || !l.Spec.RenewTime.Equal(ck.now()) {
		t.Fatalf("renew moved the wrong fields: %+v", l.Spec)
	}
	// A create that fails (the Role lacks the verb) is a retry, not a
	// crash: the next attempt finds whatever is there.
	api2 := newScripted()
	api2.fail["create"] = apiErr(http.StatusForbidden)
	c2, _ := candidate(t, api2, fast)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c2.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) || c2.State().Leading {
		t.Fatalf("forbidden create: %v %+v", err, c2.State())
	}
	if api2.count("create") < 2 {
		t.Fatalf("create retried %d times", api2.count("create"))
	}
}

// CPT-3: a Lease held by another is acquired only after LeaseDuration
// on the local clock without an observed change; the other holder's
// renew resets the wait, and the acquisition is one more transition
// with a new acquire time. Then an empty holder (a release) is
// acquired at the next attempt.
func TestAcquireOnlyAfterLeaseDurationUnchanged(t *testing.T) {
	api := newScripted()
	c, ck := candidate(t, api, fast)
	api.held("cp-1", ck.now(), 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Acquire(ctx) }()
	waitCalls(t, api, "get", 3)
	if st := c.State(); st.Leading || st.Holder != "cp-1" || st.Transitions != 3 {
		t.Fatalf("following: %+v", st)
	}
	// 14 s later still theirs; their renew at 14 s starts the clock
	// again, so 16 s after the first observation is still theirs.
	ck.advance(14 * time.Second)
	api.held("cp-1", ck.now(), 3)
	waitCalls(t, api, "get", 3)
	ck.advance(2 * time.Second)
	waitCalls(t, api, "get", 3)
	if c.State().Leading || api.holder() != "cp-1" {
		t.Fatal("acquired inside the renewed lease duration")
	}
	// 15 s after the renew without a change: ours.
	ck.advance(14 * time.Second)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not acquired after the lease duration")
	}
	st := c.State()
	if !st.Leading || st.Term != 4 || st.Holder != "cp-0" || api.holder() != "cp-0" || !api.lease.Spec.AcquireTime.Equal(ck.now()) {
		t.Fatalf("acquired: %+v %+v", st, api.lease.Spec)
	}
	if api.count("create") != 0 {
		t.Fatal("created over a held lease")
	}

	// Released by its holder: no wait at all.
	api2 := newScripted()
	c2, ck2 := candidate(t, api2, fast)
	api2.held("", ck2.now(), 7)
	if err := c2.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := c2.State(); st.Term != 8 || api2.count("get") != 1 {
		t.Fatalf("released lease: %+v after %d gets", st, api2.count("get"))
	}
}

// CPT-3: the leader renews on the fast path (one update, no get) while
// the lease is valid on its clock; a conflict (another writer moved
// the object) falls to the slow path, which reads and renews when the
// holder is still us, or refuses when another took over, and that
// refusal for RenewDeadline is the loss.
func TestRenewFastPathAndConflict(t *testing.T) {
	api := newScripted()
	opts := fast
	opts.RenewDeadline = 30 * time.Millisecond
	c, ck := candidate(t, api, opts)
	if err := c.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ck.advance(2 * time.Second)
	gets := api.count("get")
	if !c.tryAcquireOrRenew(context.Background()) || api.count("get") != gets {
		t.Fatalf("fast path took %d gets", api.count("get")-gets)
	}
	// Someone bumped the object (a kubectl edit of a label): the
	// version moved, the holder did not. Slow path, still ours.
	api.mu.Lock()
	api.store(api.lease)
	api.mu.Unlock()
	if !c.tryAcquireOrRenew(context.Background()) || api.count("get") != gets+1 || api.holder() != "cp-0" {
		t.Fatalf("conflict with the holder unchanged: holder %s, %d gets", api.holder(), api.count("get")-gets)
	}
	if st := c.State(); !st.Leading || st.Term != 0 {
		t.Fatalf("still leading at term 0: %+v", st)
	}
	// Another replica force-acquired after our clock stalled: the
	// renew finds a valid holder that is not us and refuses until the
	// deadline, then Renew returns the loss and the state follows.
	api.held("cp-1", ck.now(), 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	err := c.Renew(ctx)
	if !errors.Is(err, ErrLost) {
		t.Fatalf("renew against a new holder: %v", err)
	}
	if took := time.Since(started); took < opts.RenewDeadline {
		t.Fatalf("lost after %s, before the renew deadline", took)
	}
	if st := c.State(); st.Leading || st.Holder != "cp-1" {
		t.Fatalf("after the loss: %+v", st)
	}
	if api.holder() != "cp-1" {
		t.Fatal("the deposed leader wrote the lease")
	}

	// A renew that fails at the API (unreachable) is the same loss;
	// one that succeeds within the round keeps leading, and a cancel
	// ends Renew with nothing lost.
	api2 := newScripted()
	c2, _ := candidate(t, api2, opts)
	if err := c2.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	api2.mu.Lock()
	api2.fail["update"], api2.fail["get"] = errors.New("dial tcp: connection refused"), errors.New("dial tcp: connection refused")
	api2.mu.Unlock()
	if err := c2.Renew(context.Background()); !errors.Is(err, ErrLost) || c2.State().Leading {
		t.Fatalf("api away: %v %+v", err, c2.State())
	}
	api3 := newScripted()
	c3, _ := candidate(t, api3, opts)
	if err := c3.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	api3.mu.Lock()
	api3.fail["update"] = errors.New("502")
	api3.mu.Unlock()
	// One try with the update failing, called directly: the fast path's
	// update fails, the slow path reads the record and its update fails
	// too, and the try reports no renewal. The round below reaches the
	// same branch only when its first try runs inside the 8 ms, which
	// a loaded box does not promise (the nightly of 2026-12-03 missed
	// it and the coverage ratchet named the branch).
	updates3, gets3 := api3.count("update"), api3.count("get")
	if c3.tryAcquireOrRenew(context.Background()) || api3.count("update") != updates3+2 || api3.count("get") != gets3+1 {
		t.Fatalf("a try with the update failing: %d updates, %d gets", api3.count("update")-updates3, api3.count("get")-gets3)
	}
	go func() {
		time.Sleep(8 * time.Millisecond)
		api3.mu.Lock()
		delete(api3.fail, "update")
		api3.mu.Unlock()
	}()
	ctx3, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel3()
	if err := c3.Renew(ctx3); err != nil || !c3.State().Leading {
		t.Fatalf("renew recovered inside the round: %v %+v", err, c3.State())
	}
	if n := api3.count("update") - updates3 - 2; n < 3 {
		t.Fatalf("%d updates for a recovered round", n)
	}
}

// CPT-6: Release empties the holder with a one second duration and
// keeps the count, retrying a conflict; a Lease another replica took
// meanwhile, or one this replica never held, is left alone; an API
// that cannot be read is the error.
func TestReleaseEmptiesTheHolder(t *testing.T) {
	api := newScripted()
	c, ck := candidate(t, api, fast)
	if err := c.Release(context.Background()); err == nil || !kube.IsNotFound(err) {
		t.Fatalf("release of nothing: %v", err)
	}
	if err := c.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	api.conflictNext()
	if err := c.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l := api.lease; holder(l) != "" || *l.Spec.LeaseDurationSeconds != 1 || *l.Spec.LeaseTransitions != 0 || !l.Spec.RenewTime.Equal(ck.now()) {
		t.Fatalf("released lease %+v", l.Spec)
	}
	if st := c.State(); st.Leading || st.Holder != "" {
		t.Fatalf("after release: %+v", st)
	}
	if api.count("update") != 2 {
		t.Fatalf("%d updates: the conflict and the release", api.count("update"))
	}
	// Released twice is a no-op; a Lease that moved to another holder
	// is theirs.
	if err := c.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	api.held("cp-1", ck.now(), 9)
	if err := c.Release(context.Background()); err != nil || api.holder() != "cp-1" {
		t.Fatalf("release over another holder: %v, holder %s", err, api.holder())
	}
	api.mu.Lock()
	api.fail["update"] = errors.New("502")
	api.mu.Unlock()
	c.mu.Lock()
	c.leading = true
	c.mu.Unlock()
	api.held("cp-0", ck.now(), 9)
	if err := c.Release(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("release with the API failing: %v", err)
	}
}

// A Lease written by hand (kubectl: a holder and nothing else) has no
// duration to be valid for, so it is acquired at once, its count read
// as zero; and a cancel during a failing renew round is a stop, not a
// loss.
func TestHandWrittenLeaseAndCancelledRenew(t *testing.T) {
	api := newScripted()
	c, ck := candidate(t, api, fast)
	api.mu.Lock()
	api.store(&kube.Lease{Metadata: kube.Meta{Name: "cp-shard-0"}, Spec: kube.LeaseSpec{HolderIdentity: ptr("someone")}})
	api.mu.Unlock()
	if !c.tryAcquireOrRenew(context.Background()) {
		t.Fatal("a lease with no duration held")
	}
	if st := c.State(); !st.Leading || st.Term != 1 || !api.lease.Spec.AcquireTime.Equal(ck.now()) {
		t.Fatalf("acquired over a hand-written lease: %+v", st)
	}
	// With a duration but no times it is held; the holder's first
	// renew (a time where there was none) is a change that restarts
	// the wait.
	api2 := newScripted()
	c2, ck2 := candidate(t, api2, fast)
	api2.mu.Lock()
	api2.store(&kube.Lease{Metadata: kube.Meta{Name: "cp-shard-0"}, Spec: kube.LeaseSpec{HolderIdentity: ptr("someone"), LeaseDurationSeconds: ptr(int32(15))}})
	api2.mu.Unlock()
	if c2.tryAcquireOrRenew(context.Background()) {
		t.Fatal("a held lease without times acquired")
	}
	ck2.advance(10 * time.Second)
	api2.held("someone", ck2.now(), 0)
	if c2.tryAcquireOrRenew(context.Background()) {
		t.Fatal("acquired at the holder's first renew")
	}
	ck2.advance(10 * time.Second)
	if c2.tryAcquireOrRenew(context.Background()) {
		t.Fatal("acquired 10 s after the renew")
	}
	ck2.advance(6 * time.Second)
	if !c2.tryAcquireOrRenew(context.Background()) || c2.State().Term != 1 {
		t.Fatalf("not acquired 16 s after the renew: %+v", c2.State())
	}
	// A round that starts on a dead context makes no call.
	dead, cancelDead := context.WithCancel(context.Background())
	cancelDead()
	calls := len(api2.calls)
	if c2.renewRound(dead) || len(api2.calls) != calls {
		t.Fatal("a round on a dead context called the API")
	}
	api.mu.Lock()
	api.fail["update"], api.fail["get"] = errors.New("away"), errors.New("away")
	api.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitCalls(t, api, "update", 2)
		cancel()
	}()
	if err := c.Renew(ctx); err != nil {
		t.Fatalf("cancelled renew: %v", err)
	}
}

// CPT-21: the state names the role, the holder, the term and the
// acquisition instant, and the metrics are the same values: leader 0
// or 1, the transitions as observed.
func TestReplicaStateAndMetrics(t *testing.T) {
	api := newScripted()
	c, ck := candidate(t, api, fast)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c.Collector())
	api.held("cp-1", ck.now(), 5)
	c.tryAcquireOrRenew(context.Background())
	if st := c.State(); st.Leading || st.Name != "cp-0" || st.Holder != "cp-1" || st.Transitions != 5 || st.Term != 0 || !st.AcquiredAt.IsZero() {
		t.Fatalf("follower state %+v", st)
	}
	expect := func(leader, transitions string) {
		t.Helper()
		if err := testutil.GatherAndCompare(reg, strings.NewReader(`# HELP osvbng_cp_leader 1 while this replica holds the shard's Lease, else 0.
# TYPE osvbng_cp_leader gauge
osvbng_cp_leader `+leader+`
# HELP osvbng_cp_lease_transitions_total The Lease's transitions between holders, as last observed.
# TYPE osvbng_cp_lease_transitions_total counter
osvbng_cp_lease_transitions_total `+transitions+`
`)); err != nil {
			t.Fatal(err)
		}
	}
	expect("0", "5")
	ck.advance(16 * time.Second)
	if !c.tryAcquireOrRenew(context.Background()) {
		t.Fatal("acquire")
	}
	if st := c.State(); !st.Leading || st.Holder != "cp-0" || st.Term != 6 || st.Transitions != 6 || st.AcquiredAt != ck.now() {
		t.Fatalf("leader state %+v", st)
	}
	expect("1", "6")
}
