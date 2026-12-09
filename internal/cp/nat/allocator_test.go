// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

// The allocator's pools: "a" with two addresses of two blocks each and
// two blocks per subscriber, "small" with one address of two blocks
// and the default rest of 120 seconds, "quick" the same with no rest.
const allocPools = `{"nat": {"pools": {"pool": [
  {"config": {"name": "a", "id": 1, "outside-network-instance": "default", "block-size": 32256, "max-blocks-per-subscriber": 2, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/24", "network-instance": "default"}}]},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/31"}}]}},
  {"config": {"name": "small", "id": 2, "outside-network-instance": "default", "block-size": 32256, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "198.51.100.1/32"}}]}},
  {"config": {"name": "quick", "id": 3, "outside-network-instance": "default", "block-size": 32256, "port-reuse-timeout": 0, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "192.0.2.1/32"}}]}}
]}}}`

type rig struct {
	ds   *config.Datastore
	j    *memJournal
	keys *nat.Keys
	log  *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	// The keys take a journal of their own: the started component's
	// reconciler writes the pool records as it converges, and the tests
	// count the mapping journal's appends.
	r := &rig{j: newMemJournal(), log: &bytes.Buffer{}}
	r.keys = nat.NewKeys(newMemJournal())
	r.ds = startWith(t, noPlacer{}, r.keys).Datastore()
	mustCommit(t, r.ds, base)
	mustCommit(t, r.ds, allocPools)
	return r
}

func (r *rig) allocator() *nat.Allocator {
	return nat.NewAllocator(slog.New(slog.NewTextHandler(r.log, nil)), r.ds, r.j, r.keys)
}

func wantBlock(t *testing.T, m *upv1.NatMapping, i int, ip string, start, end uint32) {
	t.Helper()
	if len(m.GetBlocks()) <= i {
		t.Fatalf("mapping %v has no block %d", m, i)
	}
	b := m.GetBlocks()[i]
	if b.GetOutsideIp() != ip || b.GetPortStart() != start || b.GetPortEnd() != end {
		t.Fatalf("block %d is %v, want %s %d-%d", i, b, ip, start, end)
	}
}

// CGN-29, CGN-14 (rfc4787 REQ-2, TR-459.2 3.3.1): the first block of
// the first address, the second from the same address, the mapping as
// the contract carries it and the occupancy that follows.
func TestAllocatorPaired(t *testing.T) {
	a := newRig(t).allocator()
	m, err := a.Allocate("a", "", "100.64.0.1", "s1", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	if m.GetId() != "s1" || m.GetSessionId() != "s1" || m.GetPoolId() != "a" || m.GetInsideIp() != "100.64.0.1" || m.GetAcId() != "ac-1" || m.GetNetworkInstance() != "" || len(m.GetBlocks()) != 1 {
		t.Fatalf("mapping %v", m)
	}
	wantBlock(t, m, 0, "203.0.113.0", 1024, 33279)
	m, err = a.Extend("s1")
	if err != nil || len(m.GetBlocks()) != 2 {
		t.Fatalf("extend: %v %v", m, err)
	}
	wantBlock(t, m, 0, "203.0.113.0", 1024, 33279)
	wantBlock(t, m, 1, "203.0.113.0", 33280, 65535)
	if got, ok := a.Lookup("s1"); !ok || !proto.Equal(got, m) {
		t.Fatalf("lookup %v %v", got, ok)
	}
	if _, ok := a.Lookup("s2"); ok {
		t.Fatal("a mapping for a session that has none")
	}
	if o := a.Occupancy()["a"]; o != (nat.PoolOccupancy{Addresses: 2, BlocksTotal: 4, BlocksAllocated: 2, Subscribers: 1, UsagePercent: 50}) {
		t.Fatalf("occupancy %+v", o)
	}
}

// CGN-10, CGN-15, CGN-21 (TR-459.2 3.3.3): the next block comes from
// the subscriber's own address or not at all, the pool's maximum
// holds, and the subscriber is never moved to an address with room.
func TestAllocatorSecondBlockSameAddress(t *testing.T) {
	a := newRig(t).allocator()
	for _, s := range []string{"s1", "s2"} {
		if _, err := a.Allocate("a", "", "100.64.0."+s[1:], s, "ac-1"); err != nil {
			t.Fatal(err)
		}
	}
	// s2 took the first address's second block (address then block
	// order), so s1's address is full while the second address is
	// empty.
	_, err := a.Extend("s1")
	if !errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), "pool a") || !strings.Contains(err.Error(), "outside address 203.0.113.0 has no free block for session s1") {
		t.Fatalf("extend on a full address: %v", err)
	}
	if m, _ := a.Lookup("s1"); len(m.GetBlocks()) != 1 {
		t.Fatalf("s1 changed: %v", m)
	}
	m, err := a.Allocate("a", "", "100.64.0.3", "s3", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 0, "203.0.113.1", 1024, 33279)
	if m, err = a.Extend("s3"); err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 1, "203.0.113.1", 33280, 65535)
	_, err = a.Extend("s3")
	if !errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), "session s3 holds its maximum of 2 blocks") {
		t.Fatalf("extend at the maximum: %v", err)
	}
	if _, err := a.Extend("nobody"); err == nil || errors.Is(err, nat.ErrPoolExhausted) {
		t.Fatalf("extend without a mapping: %v", err)
	}
}

// CGN-7, CGN-12, CGN-23 (ADR 0022): the record with the session, the
// circuit, the instance, the inside address and the block's allocation
// time is appended before the mapping is returned, a retried Allocate
// returns it without a second record, a refused append drops the claim
// so the next ask takes the same block, and allocation and release are
// each one info line with the pool, the addresses, the ports and the
// session (TR-459.2 4.1.1 step 5, 4.1.3 step 5).
func TestAllocatorJournalsTheMapping(t *testing.T) {
	r := newRig(t)
	a := r.allocator()
	before := time.Now()
	m, err := a.Allocate("a", "default", "100.64.0.1", "s1", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	rec := r.j.live(journalv1.Kind_KIND_NAT_MAPPING)["s1"].GetNatMapping()
	if rec.GetPool() != "a" || rec.GetNetworkInstance() != "default" || rec.GetInsideAddress() != "100.64.0.1" || rec.GetCircuit() != "ac-1" || len(rec.GetBlocks()) != 1 {
		t.Fatalf("record %v", rec)
	}
	if b := rec.GetBlocks()[0]; b.GetOutsideAddress() != "203.0.113.0" || b.GetPortStart() != 1024 || b.GetPortEnd() != 33279 || b.GetAllocatedAt().AsTime().Before(before) || b.GetAllocatedAt().AsTime().After(time.Now()) {
		t.Fatalf("record block %v", b)
	}
	line := r.log.String()
	for _, want := range []string{`msg="nat block allocated"`, "pool=a", "network-instance=default", "inside=100.64.0.1", "outside=203.0.113.0", "port-start=1024", "port-end=33279", "session=s1", "circuit=ac-1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("allocation log %q lacks %q", line, want)
		}
	}
	appends := r.j.appends
	again, err := a.Allocate("a", "default", "100.64.0.1", "s1", "ac-1")
	if err != nil || !proto.Equal(again, m) || r.j.appends != appends {
		t.Fatalf("retried allocate: %v %v, appends %d", again, err, r.j.appends-appends)
	}
	// A refused append leaves nothing: no mapping, no bit, and the next
	// ask takes the block the refused one had claimed.
	r.j.refuse = errors.New("journal down")
	if _, err := a.Allocate("a", "", "100.64.0.2", "s2", "ac-1"); err == nil || !strings.Contains(err.Error(), "journal down") {
		t.Fatalf("refused append: %v", err)
	}
	if _, ok := a.Lookup("s2"); ok {
		t.Fatal("a mapping the journal refused")
	}
	r.j.refuse = nil
	m2, err := a.Allocate("a", "", "100.64.0.2", "s2", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m2, 0, "203.0.113.0", 33280, 65535)
	// Release: the record deleted, the line logged, the lookup empty.
	r.log.Reset()
	a.Release("s1")
	if _, ok := r.j.live(journalv1.Kind_KIND_NAT_MAPPING)["s1"]; ok {
		t.Fatal("the record outlived the release")
	}
	if _, ok := a.Lookup("s1"); ok {
		t.Fatal("the mapping outlived the release")
	}
	line = r.log.String()
	for _, want := range []string{`msg="nat block released"`, "pool=a", "outside=203.0.113.0", "port-start=1024", "port-end=33279", "session=s1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("release log %q lacks %q", line, want)
		}
	}
	// A release of a session without a mapping is nothing.
	a.Release("s1")
	if o := a.Occupancy()["a"]; o.BlocksAllocated != 1 || o.Subscribers != 1 {
		t.Fatalf("occupancy %+v", o)
	}
}

// CGN-102 (ADR 0022): a new allocator over the same journal restores
// the mappings and the bitmaps, so the next allocation skips what the
// records hold; a record of a pool the tree no longer has is kept as
// an orphan, in no bitmap and no occupancy, and released by Release.
func TestAllocatorRebuildsFromJournal(t *testing.T) {
	r := newRig(t)
	a := r.allocator()
	for _, s := range []string{"s1", "s2"} {
		if _, err := a.Allocate("a", "", "100.64.0."+s[1:], s, "ac-1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_MAPPING, Key: "orphan", Body: &journalv1.Record_NatMapping{NatMapping: &journalv1.NatMappingRecord{
		Pool: "gone", InsideAddress: "100.64.0.9", Circuit: "ac-1",
		Blocks: []*journalv1.NatMappingRecord_Block{{OutsideAddress: "203.0.113.77", PortStart: 1024, PortEnd: 33279, AllocatedAt: timestamppb.Now()}}}}}); err != nil {
		t.Fatal(err)
	}
	b := r.allocator()
	n, err := b.Restore()
	if err != nil || n != 3 {
		t.Fatalf("restored %d, %v", n, err)
	}
	want, _ := a.Lookup("s1")
	if got, ok := b.Lookup("s1"); !ok || !proto.Equal(got, want) {
		t.Fatalf("restored s1 %v, want %v", got, want)
	}
	m, err := b.Allocate("a", "", "100.64.0.3", "s3", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 0, "203.0.113.1", 1024, 33279)
	o := b.Occupancy()
	if o["a"].Subscribers != 3 || o["a"].BlocksAllocated != 3 || len(o) != 3 {
		t.Fatalf("occupancy %+v", o)
	}
	if orphan, ok := b.Lookup("orphan"); !ok || orphan.GetPoolId() != "gone" {
		t.Fatalf("orphan %v %v", orphan, ok)
	}
	if _, err := b.Extend("orphan"); err == nil || errors.Is(err, nat.ErrPoolExhausted) {
		t.Fatalf("extend of an orphan: %v", err)
	}
	b.Release("orphan")
	if _, ok := b.Lookup("orphan"); ok {
		t.Fatal("the orphan outlived its release")
	}
	if _, ok := r.j.live(journalv1.Kind_KIND_NAT_MAPPING)["orphan"]; ok {
		t.Fatal("the orphan's record outlived its release")
	}
	// A replayed deletion drops the mapping; a bad record is the error.
	c := r.allocator()
	if n, err := c.Restore(); err != nil || n != 3 {
		t.Fatalf("second restore %d, %v", n, err)
	}
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_MAPPING, Key: "bad", Body: &journalv1.Record_NatMapping{NatMapping: &journalv1.NatMappingRecord{
		Pool: "a", Blocks: []*journalv1.NatMappingRecord_Block{{OutsideAddress: "nope"}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.allocator().Restore(); err == nil || !strings.Contains(err.Error(), "bad outside address") {
		t.Fatalf("bad record: %v", err)
	}
}

// rfc6888 REQ-8 at the CP (CGN-35's rest, Brandon 2026-11-21): a block
// released now is not handed out again within the pool's
// port-reuse-timeout, so a pool whose only free block rests is
// exhausted; a pool with no rest reuses it at once.
func TestAllocatorRestsAReleasedBlock(t *testing.T) {
	a := newRig(t).allocator()
	for _, pool := range []string{"small", "quick"} {
		for _, s := range []string{"1", "2"} {
			if _, err := a.Allocate(pool, "", "100.64.0."+s, pool+s, "ac-1"); err != nil {
				t.Fatal(err)
			}
		}
		a.Release(pool + "1")
	}
	_, err := a.Allocate("small", "", "100.64.0.3", "small3", "ac-1")
	if !errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), "pool small") {
		t.Fatalf("a resting block was reused: %v", err)
	}
	m, err := a.Allocate("quick", "", "100.64.0.3", "quick3", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 0, "192.0.2.1", 1024, 33279)
	if o := a.Occupancy()["small"]; o != (nat.PoolOccupancy{Addresses: 1, BlocksTotal: 2, BlocksAllocated: 1, Subscribers: 1, UsagePercent: 50}) {
		t.Fatalf("small occupancy %+v", o)
	}
}

// rfc6888 REQ-11 (CGN-19, CGN-38): a pool with no free block refuses
// with ErrPoolExhausted naming the pool and evicts nobody; a pool the
// tree does not hold is its own error.
func TestAllocatorExhausted(t *testing.T) {
	a := newRig(t).allocator()
	for _, s := range []string{"s1", "s2"} {
		if _, err := a.Allocate("small", "", "100.64.0."+s[1:], s, "ac-1"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := a.Allocate("small", "", "100.64.0.3", "s3", "ac-1")
	if !errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), "pool small has no free block for 100.64.0.3") {
		t.Fatalf("exhausted: %v", err)
	}
	if _, ok := a.Lookup("s3"); ok {
		t.Fatal("a mapping from an exhausted pool")
	}
	if m, _ := a.Lookup("s1"); len(m.GetBlocks()) != 1 {
		t.Fatalf("s1 was touched: %v", m)
	}
	if o := a.Occupancy()["small"]; o.UsagePercent != 100 || o.BlocksAllocated != 2 {
		t.Fatalf("occupancy %+v", o)
	}
	if _, err := a.Allocate("nope", "", "100.64.0.3", "s4", "ac-1"); err == nil || errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), `nat pool "nope" is not configured`) {
		t.Fatalf("unknown pool: %v", err)
	}
}

// ADR 0062 point 10 (the CoA's pool change): the new pool's block is
// taken and journaled before the old one is released, a refusal
// leaves the old mapping untouched, the same pool is no move, and a
// session without a mapping is allocated.
func TestAllocatorReallocateMovesThePool(t *testing.T) {
	r := newRig(t)
	a := r.allocator()
	if _, err := a.Allocate("a", "", "100.64.0.1", "s1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	r.log.Reset()
	m, err := a.Reallocate("quick", "", "100.64.0.1", "s1", "ac-1")
	if err != nil || m.GetPoolId() != "quick" || m.GetId() != "s1" {
		t.Fatalf("reallocate: %v %v", m, err)
	}
	wantBlock(t, m, 0, "192.0.2.1", 1024, 33279)
	if rec := r.j.live(journalv1.Kind_KIND_NAT_MAPPING)["s1"].GetNatMapping(); rec.GetPool() != "quick" {
		t.Fatalf("record %v", rec)
	}
	if log := r.log.String(); !strings.Contains(log, `msg="nat block allocated"`) || !strings.Contains(log, `msg="nat block released"`) || !strings.Contains(log, "outside=203.0.113.0") {
		t.Fatalf("log %q", log)
	}
	o := a.Occupancy()
	if o["a"].BlocksAllocated != 0 || o["a"].Subscribers != 0 || o["quick"].BlocksAllocated != 1 {
		t.Fatalf("occupancy %+v", o)
	}
	appends := r.j.appends
	same, err := a.Reallocate("quick", "", "100.64.0.1", "s1", "ac-1")
	if err != nil || !proto.Equal(same, m) || r.j.appends != appends {
		t.Fatalf("same pool: %v %v, appends %d", same, err, r.j.appends-appends)
	}
	// The target is full: refused, the session keeps its mapping.
	for _, s := range []string{"s2", "s3"} {
		if _, err := a.Allocate("small", "", "100.64.0."+s[1:], s, "ac-1"); err != nil {
			t.Fatal(err)
		}
	}
	_, err = a.Reallocate("small", "", "100.64.0.1", "s1", "ac-1")
	if !errors.Is(err, nat.ErrPoolExhausted) {
		t.Fatalf("exhausted target: %v", err)
	}
	if kept, _ := a.Lookup("s1"); !proto.Equal(kept, m) || r.j.live(journalv1.Kind_KIND_NAT_MAPPING)["s1"].GetNatMapping().GetPool() != "quick" {
		t.Fatalf("s1 after the refusal %v", kept)
	}
	// No mapping yet: an allocation.
	fresh, err := a.Reallocate("a", "", "100.64.0.7", "s7", "ac-1")
	if err != nil || fresh.GetPoolId() != "a" {
		t.Fatalf("fresh: %v %v", fresh, err)
	}
}

// CGN-89, CGN-90 (rfc7659 3.3.6; design/cgnat.md "The tree"): the
// pool's state carries the allocator's occupancy, port-key-set and
// each UP's last report under user-planes, from the bus handler or
// RecordStatus; a UP whose stream ended (the typed nil) leaves.
func TestPoolStateFollowsTheStatus(t *testing.T) {
	j := newMemJournal()
	keys := nat.NewKeys(j)
	comp := startWith(t, noPlacer{}, keys)
	ds := comp.Datastore()
	a := nat.NewAllocator(slog.Default(), ds, j, keys)
	if err := comp.AddProviders(a.StateProvider()); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ds, base)
	mustCommit(t, ds, allocPools)
	_, gen := ds.Running()
	for deadline := time.Now().Add(3 * time.Second); comp.Statuses()["nat"].Generation != gen; {
		if time.Now().After(deadline) {
			t.Fatalf("the nat driver did not apply generation %d", gen)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := a.Allocate("a", "", "100.64.0.1", "s1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	a.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up1", Msg: &upv1.StatusReport{NatPools: []*upv1.NatPoolStatus{
		{PoolId: "a", Sessions: 5, MaxSessions: 100000, TranslationsIn2Out: 7, TranslationsOut2In: 6, SessionsCreated: 9, SessionsExpired: 4,
			PortExhaustionDrops: 1, SessionLimitDrops: 2, RateLimitDrops: 3, Handoffs: 8, HandoffCongestionDrops: 10, NoMappingDrops: 11}}}})
	a.RecordStatus("up2", []*upv1.NatPoolStatus{{PoolId: "a", Sessions: 2}})
	a.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up3", Msg: nil}) // not a report: ignored
	read := func() map[string]string {
		t.Helper()
		tree, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat")})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, p := range []string{
			"pool[name=a]/state/addresses", "pool[name=a]/state/blocks-total", "pool[name=a]/state/blocks-allocated", "pool[name=a]/state/subscribers",
			"pool[name=a]/state/usage-percent", "pool[name=a]/state/port-key-set", "pool[name=a]/state/block-size",
			"pool[name=a]/state/user-planes/user-plane[name=up1]/state/sessions", "pool[name=a]/state/user-planes/user-plane[name=up1]/state/translations-in2out",
			"pool[name=a]/state/user-planes/user-plane[name=up1]/state/no-mapping-drops", "pool[name=a]/state/user-planes/user-plane[name=up1]/state/handoff-congestion-drops",
			"pool[name=a]/state/user-planes/user-plane[name=up2]/state/sessions",
			"pool[name=small]/state/blocks-allocated", "pool[name=small]/state/port-key-set", "pool[name=small]/state/user-planes/user-plane[name=up1]/state/sessions",
		} {
			n, err := tree.Get(config.MustParsePath("/nat/pools/" + p))
			if err != nil {
				out[p] = "<absent>"
				continue
			}
			out[p] = n.Lexical()
		}
		return out
	}
	got := read()
	for p, want := range map[string]string{
		"pool[name=a]/state/addresses": "2", "pool[name=a]/state/blocks-total": "4", "pool[name=a]/state/blocks-allocated": "1", "pool[name=a]/state/subscribers": "1",
		"pool[name=a]/state/usage-percent": "25", "pool[name=a]/state/port-key-set": "true", "pool[name=a]/state/block-size": "32256",
		"pool[name=a]/state/user-planes/user-plane[name=up1]/state/sessions":                 "5",
		"pool[name=a]/state/user-planes/user-plane[name=up1]/state/translations-in2out":      "7",
		"pool[name=a]/state/user-planes/user-plane[name=up1]/state/no-mapping-drops":         "11",
		"pool[name=a]/state/user-planes/user-plane[name=up1]/state/handoff-congestion-drops": "10",
		"pool[name=a]/state/user-planes/user-plane[name=up2]/state/sessions":                 "2",
		"pool[name=small]/state/blocks-allocated":                                            "0", "pool[name=small]/state/port-key-set": "true",
		"pool[name=small]/state/user-planes/user-plane[name=up1]/state/sessions": "<absent>",
	} {
		if got[p] != want {
			t.Errorf("%s = %q, want %q", p, got[p], want)
		}
	}
	a.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up1", Msg: (*upv1.StatusReport)(nil)})
	got = read()
	if got["pool[name=a]/state/user-planes/user-plane[name=up1]/state/sessions"] != "<absent>" || got["pool[name=a]/state/user-planes/user-plane[name=up2]/state/sessions"] != "2" {
		t.Fatalf("after up1's stream ended: %v", got)
	}
}

// An address a search found full is not searched again until a block
// of it can be free (addrState.noneBefore). What can change that is a
// release: with no rest the released block is found by the very next
// allocation, with a rest it is not, and a search that found a pool
// exhausted does not hide a block released afterwards.
func TestAllocatorFindsABlockReleasedAfterASearchFoundNone(t *testing.T) {
	a := newRig(t).allocator()
	for _, pool := range []string{"small", "quick"} {
		for _, s := range []string{"1", "2"} {
			if _, err := a.Allocate(pool, "", "100.64.0."+s, pool+s, "ac-1"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.Allocate(pool, "", "100.64.0.3", pool+"3", "ac-1"); !errors.Is(err, nat.ErrPoolExhausted) {
			t.Fatalf("pool %s with both blocks held: %v", pool, err)
		}
		a.Release(pool + "2")
	}
	if _, err := a.Allocate("small", "", "100.64.0.3", "small3", "ac-1"); !errors.Is(err, nat.ErrPoolExhausted) {
		t.Fatalf("a resting block was reused: %v", err)
	}
	m, err := a.Allocate("quick", "", "100.64.0.3", "quick3", "ac-1")
	if err != nil {
		t.Fatalf("the block released after the search found none was not found: %v", err)
	}
	wantBlock(t, m, 0, "192.0.2.1", 33280, 65535)
	if _, err := a.Allocate("quick", "", "100.64.0.4", "quick4", "ac-1"); !errors.Is(err, nat.ErrPoolExhausted) {
		t.Fatalf("pool quick with both blocks held again: %v", err)
	}
}
