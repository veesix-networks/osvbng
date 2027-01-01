// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

var (
	t0   = time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	hold = t0.Add(10 * time.Second)
)

// Two pools, one of three addresses with DNS servers, one with a range
// inside a wider prefix; a profile per pool and one with no pool.
const labPools = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}, {"config": {"name": "blue", "type": "L3VRF"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "small", "prefix": "10.0.0.0/29", "range-start": "10.0.0.1", "range-end": "10.0.0.3", "dns-server": ["9.9.9.9"]}},
      {"config": {"name": "wide", "prefix": "10.1.0.0/16", "range-start": "10.1.5.1", "range-end": "10.1.5.2", "network-instance": "blue"}}
    ]},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "service-profile": "basic", "ipv4-pool": ["small"]}},
      {"config": {"name": "biz", "service-profile": "basic", "ipv4-pool": ["wide"]}},
      {"config": {"name": "poolless", "service-profile": "basic"}}
    ]}
  }
}`

func ip(s string) net.IP { return net.ParseIP(s).To4() }

func req(key, profile string) pipeline.AddressRequest {
	return pipeline.AddressRequest{Key: key, Circuit: "ac-1", ClientIdentity: strings.TrimPrefix(key, "ac-1/"), SubscriberProfile: profile}
}

type rig struct {
	a  *Allocator
	ds *config.Datastore
	j  *journal.Journal
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, labPools); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return &rig{a: New(slog.Default(), ds, j), ds: ds, j: j}
}

// records is the live lease kind as the journal replays it, by key.
func (r *rig) records(t *testing.T) map[string]*journalv1.Lease {
	t.Helper()
	out := map[string]*journalv1.Lease{}
	if err := r.j.Replay(journalv1.Kind_KIND_LEASE, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(out, rec.GetKey())
		} else {
			out[rec.GetKey()] = rec.GetLease()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// rfc2131 4.3.1 (DH4-2): the current binding first, then the client's
// previous address if free, then the requested address if valid and
// free, then a new one from the profile's pool; and the pool is
// bounded by its range, not its prefix.
func TestOfferFollowsTheSelectionOrder(t *testing.T) {
	r := newRig(t)
	a := r.a
	b, err := a.Offer(req("k1", "homes"), nil, hold)
	if err != nil || !b.Address.Equal(ip("10.0.0.1")) || b.Bound || b.Pool != "small" || b.Network.String() != "10.0.0.0/29" || !b.DNS[0].Equal(ip("9.9.9.9")) {
		t.Fatalf("first offer %+v %v", b, err)
	}
	// Current binding: the same address, re-reserved.
	again, _ := a.Offer(req("k1", "homes"), ip("10.0.0.3"), hold.Add(time.Second))
	if !again.Address.Equal(b.Address) || !again.ReleaseAt.Equal(hold.Add(time.Second)) {
		t.Fatalf("retransmitted discover changed the offer: %+v", again)
	}
	// A bound binding is returned unchanged.
	a.Bind("k1", t0.Add(time.Hour), t0.Add(time.Hour), t0, t0)
	bound, _ := a.Offer(req("k1", "homes"), nil, hold)
	if !bound.Bound || !bound.ExpiresAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("bound binding disturbed by a discover: %+v", bound)
	}
	// The requested address, when valid and free.
	h, _ := a.Offer(req("k2", "homes"), ip("10.0.0.3"), hold)
	if !h.Address.Equal(ip("10.0.0.3")) {
		t.Fatalf("free hint ignored: %v", h.Address)
	}
	// Held, outside the range, or a bad hint: the next free address.
	n, _ := a.Offer(req("k3", "homes"), ip("10.0.0.3"), hold)
	if !n.Address.Equal(ip("10.0.0.2")) {
		t.Fatalf("held hint honoured: %v", n.Address)
	}
	if _, err := a.Offer(req("k4", "homes"), ip("10.0.0.5"), hold); err == nil || !strings.Contains(err.Error(), "pool small exhausted") {
		t.Fatalf("pool of 3 issued a 4th address: %v", err)
	}
	// Released addresses are found by the sweep once the cursor has
	// run off the end.
	a.Release("k3")
	s, err := a.Offer(req("k5", "homes"), ip("::1"), hold)
	if err != nil || !s.Address.Equal(ip("10.0.0.2")) {
		t.Fatalf("released address not reused: %+v %v", s, err)
	}
	// Another profile allocates from its own pool's range, in that
	// pool's instance; the default instance is the entity's empty
	// vrf_id.
	w, err := a.Offer(req("k6", "biz"), nil, hold)
	if err != nil || !w.Address.Equal(ip("10.1.5.1")) || w.Pool != "wide" || len(w.DNS) != 0 || w.NetworkInstance != "blue" || b.NetworkInstance != "" {
		t.Fatalf("second pool %+v %v", w, err)
	}
}

// The precedence of design/subscriber-management.md: the user's
// static address inside the selected pool's prefix, else the user's
// pool, else the subscriber profile's pool, else refused with the
// reason; a static address outside the pool, held by another client
// or in a pool nothing defines is refused too.
func TestAddressPrecedence(t *testing.T) {
	r := newRig(t)
	a := r.a
	// The user's pool over the profile's.
	b, err := a.Offer(pipeline.AddressRequest{Key: "u1", SubscriberProfile: "homes", Pool: "wide"}, nil, hold)
	if err != nil || b.Pool != "wide" || !b.Address.Equal(ip("10.1.5.1")) {
		t.Fatalf("user pool %+v %v", b, err)
	}
	// A static address inside the user's pool, outside its range, with
	// that pool's prefix and no DNS.
	s, err := a.Offer(pipeline.AddressRequest{Key: "u2", SubscriberProfile: "homes", Pool: "wide", Address: ip("10.1.200.9")}, nil, hold)
	if err != nil || !s.Address.Equal(ip("10.1.200.9")) || s.Pool != "wide" || s.Network.String() != "10.1.0.0/16" {
		t.Fatalf("static %+v %v", s, err)
	}
	// A static address with the profile's pool when the user names no
	// pool: the pool's mask and DNS servers are the defaults.
	s, err = a.Offer(pipeline.AddressRequest{Key: "u3", SubscriberProfile: "homes", Address: ip("10.0.0.6")}, nil, hold)
	if err != nil || s.Pool != "small" || !s.DNS[0].Equal(ip("9.9.9.9")) || s.Network.String() != "10.0.0.0/29" {
		t.Fatalf("static in the profile's pool %+v %v", s, err)
	}
	// A static address outside the pool's prefix is the user's to
	// give (Brandon, 2026-10-18): the pool's mask applies to its own
	// subnet, the pool's DNS servers and instance apply.
	s, err = a.Offer(pipeline.AddressRequest{Key: "u4", SubscriberProfile: "homes", Address: ip("192.168.1.1")}, nil, hold)
	if err != nil || s.Pool != "small" || s.Network.String() != "192.168.1.0/29" || !s.DNS[0].Equal(ip("9.9.9.9")) {
		t.Fatalf("static outside the pool %+v %v", s, err)
	}
	// The user's own mask and DNS servers override the pool's.
	s, err = a.Offer(pipeline.AddressRequest{Key: "u5", SubscriberProfile: "homes", Address: ip("10.0.0.7"), Netmask: net.CIDRMask(24, 32), DNS: []net.IP{ip("8.8.8.8")}}, nil, hold)
	if err != nil || s.Network.String() != "10.0.0.0/24" || len(s.DNS) != 1 || !s.DNS[0].Equal(ip("8.8.8.8")) || s.Pool != "small" {
		t.Fatalf("static with overrides %+v %v", s, err)
	}
	// With no pool at all a static address stands on its own mask, in
	// the default instance, and is refused without one.
	s, err = a.Offer(pipeline.AddressRequest{Key: "u6", SubscriberProfile: "poolless", Address: ip("172.16.0.9"), Netmask: net.CIDRMask(30, 32)}, nil, hold)
	if err != nil || s.Pool != "" || s.Network.String() != "172.16.0.8/30" || s.DNS != nil || s.NetworkInstance != "" {
		t.Fatalf("static without a pool %+v %v", s, err)
	}
	// ADR 0151, osvbng #1076: the same in the instance the provider
	// named, which a pool's lease never takes: the pool's is its own.
	s, err = a.Offer(pipeline.AddressRequest{Key: "u7", SubscriberProfile: "poolless", Address: ip("172.16.1.9"), Netmask: net.CIDRMask(32, 32), NetworkInstance: "blue"}, nil, hold)
	if err != nil || s.Pool != "" || s.NetworkInstance != "blue" {
		t.Fatalf("static without a pool in a named instance %+v %v", s, err)
	}
	if got, ok := a.Lookup("u7"); !ok || got.NetworkInstance != "blue" {
		t.Fatalf("the lease's instance %+v %v", got, ok)
	}
	s, err = a.Offer(pipeline.AddressRequest{Key: "u8", SubscriberProfile: "homes", Address: ip("10.0.0.4"), NetworkInstance: "blue"}, nil, hold)
	if err != nil || s.Pool != "small" || s.NetworkInstance != "" {
		t.Fatalf("a pool's static address took the named instance %+v %v", s, err)
	}
	refused := []struct {
		req  pipeline.AddressRequest
		want string
	}{
		{pipeline.AddressRequest{Key: "r1", SubscriberProfile: "poolless", Address: ip("172.16.0.10")}, "has no netmask and subscriber profile poolless has no ipv4-pool"},
		{pipeline.AddressRequest{Key: "r2", SubscriberProfile: "homes", Address: ip("10.0.0.6")}, "held by another client"},
		{pipeline.AddressRequest{Key: "r3", SubscriberProfile: "poolless"}, "subscriber profile poolless has no ipv4-pool"},
		{pipeline.AddressRequest{Key: "r4", SubscriberProfile: "ghost"}, "subscriber profile ghost has no ipv4-pool"},
		{pipeline.AddressRequest{Key: "r5", SubscriberProfile: "homes", Pool: "ghost"}, "ipv4 pool ghost is not configured"},
		{pipeline.AddressRequest{Key: "r6", SubscriberProfile: "poolless", Address: ip("172.16.0.9"), Netmask: net.CIDRMask(30, 32)}, "held by another client"},
	}
	for _, tc := range refused {
		if _, err := a.Offer(tc.req, nil, hold); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.req.Key, err, tc.want)
		}
		if _, held := a.Lookup(tc.req.Key); held {
			t.Errorf("%s: a refused request holds an address", tc.req.Key)
		}
	}
}

// rfc2131 4.3.1, 4.3.2 (DH4-3): an offered address is held until the
// instant given and freed by the sweep after it, with no session to
// end.
func TestOfferHoldsTheAddressUntilTheTimeout(t *testing.T) {
	a := newRig(t).a
	o, _ := a.Offer(req("k1", "homes"), nil, hold)
	if got, ok := a.Lookup("k1"); !ok || !got.Address.Equal(o.Address) || !got.ExpiresAt.Equal(hold) {
		t.Fatalf("lookup %+v %v", got, ok)
	}
	if exp := a.Expire(hold.Add(-time.Second)); len(exp) != 0 {
		t.Fatalf("offer freed early: %+v", exp)
	}
	exp := a.Expire(hold)
	if len(exp) != 1 || exp[0].Key != "k1" || exp[0].WasBound || exp[0].Remaining.Held() {
		t.Fatalf("offer not freed at its timeout: %+v", exp)
	}
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("binding survived its timeout")
	}
	if _, err := a.Bind("k1", t0, t0, t0, t0); err == nil {
		t.Fatal("bound a key with no offer")
	}
}

// rfc2131 4.3.4 (DH4-14): a released address returns to the pool and
// the client gets it again next time, ahead of a fresh one.
func TestReleaseRetainsThePreviousAddress(t *testing.T) {
	a := newRig(t).a
	a.Offer(req("k1", "homes"), nil, hold)
	a.Bind("k1", t0.Add(time.Hour), t0.Add(time.Hour), t0, t0)
	a.Release("k1")
	a.Release("k1") // a second release is nothing
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("released binding still held")
	}
	a.Offer(req("k2", "homes"), nil, hold) // takes .2, since .1 is free but not k2's
	back, _ := a.Offer(req("k1", "homes"), nil, hold)
	if !back.Address.Equal(ip("10.0.0.1")) {
		t.Fatalf("previous address not reused: %v", back.Address)
	}
}

// rfc2131 4.3.3 (DH4-13): a declined address is withheld from every
// client until the hold passes, and is not the decliner's previous
// address.
func TestDeclineWithholdsTheAddressForTheHold(t *testing.T) {
	a := newRig(t).a
	o, _ := a.Offer(req("k1", "homes"), nil, hold)
	a.Decline("k1", o.Address, t0.Add(10*time.Minute))
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("declined binding still held")
	}
	next, _ := a.Offer(req("k1", "homes"), o.Address, hold)
	if next.Address.Equal(o.Address) {
		t.Fatal("declined address reissued to the decliner")
	}
	a.Release("k1")
	other, _ := a.Offer(req("k2", "homes"), nil, hold)
	if other.Address.Equal(o.Address) {
		t.Fatal("declined address reissued to another client")
	}
	// A decline naming an address the key does not hold withholds it
	// without touching the binding.
	a.Decline("k2", ip("10.0.0.2"), t0.Add(10*time.Minute))
	if _, ok := a.Lookup("k2"); !ok {
		t.Fatal("decline of another address dropped the binding")
	}
	a.Expire(t0.Add(10 * time.Minute))
	a.Release("k2")
	freed, _ := a.Offer(req("k3", "homes"), o.Address, hold)
	if !freed.Address.Equal(o.Address) {
		t.Fatalf("hold not lifted: %v", freed.Address)
	}
}

// DH4-17: a bound binding is freed at its release instant, the lease
// expiry plus the grace, and reported bound so the session ends.
func TestExpireFreesPastReleaseInstant(t *testing.T) {
	a := newRig(t).a
	a.Offer(req("k1", "homes"), nil, hold)
	expires := t0.Add(5 * time.Minute)
	b, _ := a.Bind("k1", expires, expires.Add(time.Minute), t0.Add(150*time.Second), t0.Add(262*time.Second))
	if !b.Bound || !b.RenewalAt.Equal(t0.Add(150*time.Second)) || !b.RebindingAt.Equal(t0.Add(262*time.Second)) {
		t.Fatalf("bind %+v", b)
	}
	if exp := a.Expire(expires); len(exp) != 0 {
		t.Fatal("freed inside the grace")
	}
	exp := a.Expire(expires.Add(time.Minute))
	if len(exp) != 1 || !exp[0].WasBound || exp[0].Key != "k1" || exp[0].Arm != pipeline.ArmIPv4 {
		t.Fatalf("expiry %+v", exp)
	}
}

// RS-2, DH4-27: every binding change is a lease record before the
// allocator returns, offered and bound with their instants, the
// session id once bound, and a withdrawal on release, decline and
// expiry.
func TestEveryBindingChangeIsALeaseRecord(t *testing.T) {
	r := newRig(t)
	a := r.a
	a.Offer(req("ac-1/02:00:00:00:00:07", "homes"), nil, hold)
	rec := r.records(t)["ac-1/02:00:00:00:00:07"]
	if rec == nil || rec.GetStatus() != journalv1.LeaseStatus_LEASE_STATUS_OFFERED || rec.GetAddress() != "10.0.0.1" || rec.GetPool() != "small" ||
		rec.GetCircuit() != "ac-1" || rec.GetClientIdentity() != "02:00:00:00:00:07" || !rec.GetReleaseAt().AsTime().Equal(hold) || rec.GetSessionId() != "" || rec.GetRenewalAt() != nil {
		t.Fatalf("offer record %+v", rec)
	}
	expires := t0.Add(5 * time.Minute)
	a.Bind("ac-1/02:00:00:00:00:07", expires, expires.Add(30*time.Second), t0.Add(150*time.Second), t0.Add(262*time.Second))
	rec = r.records(t)["ac-1/02:00:00:00:00:07"]
	if rec.GetStatus() != journalv1.LeaseStatus_LEASE_STATUS_BOUND || rec.GetSessionId() != "sess-ac-1-020000000007" ||
		!rec.GetExpiresAt().AsTime().Equal(expires) || !rec.GetReleaseAt().AsTime().Equal(expires.Add(30*time.Second)) ||
		!rec.GetRenewalAt().AsTime().Equal(t0.Add(150*time.Second)) || !rec.GetRebindingAt().AsTime().Equal(t0.Add(262*time.Second)) {
		t.Fatalf("bound record %+v", rec)
	}
	a.Release("ac-1/02:00:00:00:00:07")
	a.Offer(req("k2", "homes"), nil, hold)
	a.Decline("k2", ip("10.0.0.2"), hold)
	a.Offer(req("k3", "homes"), nil, hold)
	a.Expire(hold)
	if live := r.records(t); len(live) != 0 {
		t.Fatalf("withdrawn leases still live: %v", live)
	}
}

// RS-3, DH4-27: a restart replays the lease kind into bindings with
// their instants, so a renewal is answered from the same record, an
// expired lease found on restart still ends its session, an address
// the journal holds is never reissued, and a withdrawal in the log
// after a snapshot entry wins.
func TestRestoreReplaysLeasesWithTheirInstants(t *testing.T) {
	r := newRig(t)
	a := r.a
	expires := t0.Add(5 * time.Minute)
	a.Offer(req("ac-1/aa", "homes"), nil, hold)
	a.Bind("ac-1/aa", expires, expires.Add(time.Minute), t0.Add(150*time.Second), t0.Add(262*time.Second))
	a.Offer(req("ac-1/bb", "homes"), nil, hold)
	a.Offer(req("ac-1/cc", "homes"), nil, hold)
	a.Release("ac-1/cc")
	// A static address with its own mask and DNS servers keeps them
	// across the restart: they ride the record, not the tree.
	a.Offer(pipeline.AddressRequest{Key: "ac-1/ss", SubscriberProfile: "homes", Address: ip("192.168.7.7"), Netmask: net.CIDRMask(25, 32), DNS: []net.IP{ip("8.8.8.8")}}, nil, hold)
	if err := r.j.Compact(); err != nil {
		t.Fatal(err)
	}
	a.Offer(req("ac-1/dd", "homes"), nil, hold)
	a.Release("ac-1/dd")

	again := New(slog.Default(), r.ds, r.j)
	n, err := again.Restore()
	if err != nil || n != 3 {
		t.Fatalf("restored %d %v", n, err)
	}
	if s, ok := again.Lookup("ac-1/ss"); !ok || s.Network.String() != "192.168.7.0/25" || len(s.DNS) != 1 || !s.DNS[0].Equal(ip("8.8.8.8")) || s.Pool != "small" {
		t.Fatalf("restored static overrides %+v %v", s, ok)
	}
	got, ok := again.Lookup("ac-1/aa")
	if !ok || !got.Bound || !got.Address.Equal(ip("10.0.0.1")) || !got.ExpiresAt.Equal(expires) || !got.ReleaseAt.Equal(expires.Add(time.Minute)) ||
		!got.RenewalAt.Equal(t0.Add(150*time.Second)) || got.Network.String() != "10.0.0.0/29" || len(got.DNS) != 1 {
		t.Fatalf("restored lease %+v", got)
	}
	if o, ok := again.Lookup("ac-1/bb"); !ok || o.Bound || !o.ReleaseAt.Equal(hold) {
		t.Fatalf("restored offer %+v", o)
	}
	for _, gone := range []string{"ac-1/cc", "ac-1/dd"} {
		if _, ok := again.Lookup(gone); ok {
			t.Fatalf("withdrawn lease %s restored", gone)
		}
	}
	if fresh, _ := again.Offer(req("ac-1/ee", "homes"), ip("10.0.0.1"), hold); !fresh.Address.Equal(ip("10.0.0.3")) {
		t.Fatalf("restored address reissued: %v", fresh.Address)
	}
	// The restored lease is renewed in place and expires on its own
	// clock.
	if _, err := again.Bind("ac-1/aa", expires.Add(time.Hour), expires.Add(time.Hour), t0, t0); err != nil {
		t.Fatal(err)
	}
	exp := again.Expire(expires.Add(time.Minute))
	if len(exp) != 3 || exp[0].Key == "ac-1/aa" || exp[1].Key == "ac-1/aa" || exp[2].Key == "ac-1/aa" {
		t.Fatalf("expiry after restore %+v", exp)
	}
	if exp := again.Expire(expires.Add(2 * time.Hour)); len(exp) != 1 || exp[0].Key != "ac-1/aa" {
		t.Fatalf("renewed lease did not expire on its new instant: %+v", exp)
	}
	// A record this build cannot read stops the replay.
	bad := &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: "x", Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{Address: "nope"}}}
	if _, err := r.j.Append(bad); err != nil {
		t.Fatal(err)
	}
	if _, err := New(slog.Default(), r.ds, r.j).Restore(); err == nil || !strings.Contains(err.Error(), "bad address") {
		t.Fatalf("corrupt record: %v", err)
	}
}

// A lease whose pool the operator removed resolves with no prefix and
// no DNS and still holds its address until its own instants end it.
func TestLeaseOutlivesItsPoolUntilExpiry(t *testing.T) {
	r := newRig(t)
	a := r.a
	a.Offer(req("k1", "biz"), nil, hold)
	a.Bind("k1", t0.Add(time.Hour), t0.Add(time.Hour), t0, t0)
	v, err := config.DecodeJSON([]byte(labPools))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		if err := tree.MergeJSON(config.Path{}, v, false); err != nil {
			return err
		}
		if err := tree.Delete(config.MustParsePath("/subscriber-management/subscriber-profiles/subscriber-profile[name=biz]/config/ipv4-pool")); err != nil {
			return err
		}
		return tree.Delete(config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=wide]"))
	}); err != nil {
		t.Fatal(err)
	}
	b, ok := a.Lookup("k1")
	if !ok || b.Network != nil || b.DNS != nil || !b.Address.Equal(ip("10.1.5.1")) {
		t.Fatalf("lease after its pool went: %+v %v", b, ok)
	}
	if exp := a.Expire(t0.Add(time.Hour)); len(exp) != 1 || exp[0].Arm != pipeline.ArmIPv4 || !exp[0].WasBound {
		t.Fatalf("expiry %+v", exp)
	}
}

// failingJournal refuses what it is asked to write.
type failingJournal struct {
	appendErr, deleteErr error
}

func (f failingJournal) Append(*journalv1.Record) (uint64, error)      { return 0, f.appendErr }
func (f failingJournal) Delete(journalv1.Kind, string) (uint64, error) { return 0, f.deleteErr }
func (f failingJournal) Replay(journalv1.Kind, func(*journalv1.Record) error) error {
	return f.appendErr
}

// RS-2: a lease the journal refuses is not held and not announced; a
// refused withdrawal is logged and the address is free in memory; a
// replay that fails is the allocator's error.
func TestJournalRefusalsLeaveNothingAnnounced(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, labPools); err != nil {
		t.Fatal(err)
	}
	a := New(slog.Default(), ds, failingJournal{appendErr: errors.New("disk full")})
	if _, err := a.Offer(req("k1", "homes"), nil, hold); err == nil || !strings.Contains(err.Error(), "lease record: disk full") {
		t.Fatalf("offer: %v", err)
	}
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("a refused offer is held")
	}
	if _, err := a.Restore(); err == nil {
		t.Fatal("failed replay not reported")
	}

	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	flaky := &switchJournal{Journal: j}
	a = New(slog.Default(), ds, flaky)
	o, _ := a.Offer(req("k1", "homes"), nil, hold)
	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	if _, err := a.Bind("k1", t0, t0, t0, t0); err == nil {
		t.Fatal("bind with a refused record succeeded")
	}
	if b, _ := a.Lookup("k1"); b.Bound || !b.Address.Equal(o.Address) {
		t.Fatalf("refused bind changed the binding: %+v", b)
	}
	if _, err := a.Offer(req("k1", "homes"), nil, hold.Add(time.Second)); err == nil {
		t.Fatal("re-reservation with a refused record succeeded")
	}
	a.Release("k1")
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("release with a refused deletion kept the binding")
	}
}

// switchJournal is a real journal whose writes can be made to fail.
type switchJournal struct {
	*journal.Journal
	fail *failingJournal
}

func (s *switchJournal) Append(rec *journalv1.Record) (uint64, error) {
	if s.fail != nil {
		return s.fail.Append(rec)
	}
	return s.Journal.Append(rec)
}

func (s *switchJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if s.fail != nil {
		return s.fail.Delete(kind, key)
	}
	return s.Journal.Delete(kind, key)
}

// DH4-59 (ADR 0039 points 4 and 7): a grant is the key's lease record
// with the upstream arm, offered until the instant given and bound by
// Bind with the client's instants; a grant of the same address to a
// bound lease keeps it bound and moves the arm (a renewal's ACK); a
// grant of another address replaces the lease; the arm and the
// circuit's instance replay on restore. The address is indexed under
// no pool and nothing checks the pools for it.
func TestGrantIsALeaseRecordWithTheUpstreamArm(t *testing.T) {
	r := newRig(t)
	g := pipeline.Grant{Address: ip("10.9.9.100"), Netmask: net.CIDRMask(24, 32), DNS: []net.IP{ip("9.9.9.9")}, NetworkInstance: "blue",
		Server: ip("10.100.9.1"), ExpiresAt: t0.Add(180 * time.Second), RenewalAt: t0.Add(60 * time.Second)}
	b, err := r.a.Grant(req("ac-1/c1", "poolless"), g, hold)
	if err != nil {
		t.Fatal(err)
	}
	if b.Bound || !b.Address.Equal(ip("10.9.9.100")) || b.Network.String() != "10.9.9.0/24" || b.NetworkInstance != "blue" || !b.UpstreamServer.Equal(ip("10.100.9.1")) ||
		!b.UpstreamExpiresAt.Equal(g.ExpiresAt) || !b.UpstreamRenewalAt.Equal(g.RenewalAt) || !b.ReleaseAt.Equal(hold) || b.Pool != "" {
		t.Fatalf("granted %+v", b)
	}
	rec := r.records(t)["ac-1/c1"]
	if rec.GetUpstreamServer() != "10.100.9.1" || rec.GetNetworkInstance() != "blue" || rec.GetStatus() != journalv1.LeaseStatus_LEASE_STATUS_OFFERED || rec.GetUpstreamRenewalAt().AsTime() != g.RenewalAt {
		t.Fatalf("record %v", rec)
	}
	if _, err := r.a.Bind("ac-1/c1", t0.Add(60*time.Second), t0.Add(90*time.Second), t0.Add(15*time.Second), t0.Add(45*time.Second)); err != nil {
		t.Fatal(err)
	}
	// The same address again: bound stays, the arm moves.
	g2 := g
	g2.ExpiresAt, g2.RenewalAt = t0.Add(300*time.Second), t0.Add(120*time.Second)
	b, err = r.a.Grant(req("ac-1/c1", "poolless"), g2, hold)
	if err != nil || !b.Bound || !b.UpstreamExpiresAt.Equal(g2.ExpiresAt) || !b.ExpiresAt.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("regrant %+v %v", b, err)
	}
	// Another address: the lease is replaced, offered.
	g3 := g
	g3.Address = ip("10.9.9.101")
	b, err = r.a.Grant(req("ac-1/c1", "poolless"), g3, hold)
	if err != nil || b.Bound || !b.Address.Equal(ip("10.9.9.101")) {
		t.Fatalf("moved grant %+v %v", b, err)
	}
	if r.a.held("", "10.9.9.100") {
		t.Fatal("the replaced address is still indexed")
	}
	if _, err := r.a.Grant(req("ac-1/c2", "poolless"), pipeline.Grant{}, hold); err == nil || !strings.Contains(err.Error(), "no ipv4 address") {
		t.Fatalf("a grant without an address: %v", err)
	}
	// Restore replays the arm and the instance.
	a2 := New(slog.Default(), r.ds, r.j)
	if n, err := a2.Restore(); err != nil || n != 1 {
		t.Fatalf("restore %d %v", n, err)
	}
	b, _ = a2.Lookup("ac-1/c1")
	if !b.UpstreamServer.Equal(ip("10.100.9.1")) || b.NetworkInstance != "blue" || !b.UpstreamRenewalAt.Equal(g.RenewalAt) || b.Network.String() != "10.9.9.0/24" {
		t.Fatalf("restored %+v", b)
	}
}

func TestAGrantTheJournalRefusesIsNotHeld(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, labPools); err != nil {
		t.Fatal(err)
	}
	a := New(slog.Default(), ds, failingJournal{appendErr: errors.New("disk full")})
	g := pipeline.Grant{Address: ip("10.9.9.100"), Netmask: net.CIDRMask(24, 32), Server: ip("10.100.9.1"), ExpiresAt: t0.Add(time.Minute)}
	if _, err := a.Grant(req("k1", "poolless"), g, hold); err == nil || !strings.Contains(err.Error(), "lease record: disk full") {
		t.Fatalf("grant: %v", err)
	}
	if _, ok := a.Lookup("k1"); ok {
		t.Fatal("a refused grant is held")
	}
}

// A caller that waited on viewMu behind another's render takes that
// view instead of rendering the generation again.
func TestRenderTakesTheViewRenderedWhileItWaited(t *testing.T) {
	r := newRig(t)
	first := r.a.refresh()
	r.a.viewMu.Lock()
	again := r.a.render()
	r.a.viewMu.Unlock()
	if again != first {
		t.Fatal("render built a second view of the same generation")
	}
}
