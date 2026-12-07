// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

// The deterministic pools of rfc7422 2 (design/cgnat.md, the third
// section): "det" lists 100.64.0.0/28 in the default instance and in
// blue (N_I 32) over 203.0.113.0/30 (N_O 4), so C is 8; with D 2 and
// blocks of 64, S is floor(64512 / 10) rounded down to whole blocks,
// 6400; the dynamic range of every address starts at 1024 + 8 * 6400 =
// 52224 and holds 208 blocks; M 6464 allows one overflow block. "spare"
// lists 100.64.1.0/29 (8 addresses) over three addresses (a /30 less
// one), so C is 3 and the last address's third slot maps to nobody.
// "alarmed" is a PBA pool of one address and two blocks with the alarm
// at 40 percent.
const detPools = `{"nat": {"pools": {"pool": [
  {"config": {"name": "det", "id": 1, "mode": "DETERMINISTIC", "outside-network-instance": "default", "block-size": 64, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "deterministic": {"config": {"dynamic-factor": 2, "max-ports": 6464}},
   "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/28", "network-instance": "default"}}, {"config": {"prefix": "100.64.0.0/28", "network-instance": "blue"}}]},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/30"}}]}},
  {"config": {"name": "spare", "id": 2, "mode": "DETERMINISTIC", "outside-network-instance": "default", "block-size": 64, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.1.0/29", "network-instance": "default"}}]},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "198.51.100.0/30", "excluded": ["198.51.100.3"]}}]}},
  {"config": {"name": "alarmed", "id": 3, "outside-network-instance": "default", "block-size": 32256, "max-sessions-per-subscriber": 1000, "max-sessions": 100000, "utilisation-alarm-percent": 40},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "192.0.2.1/32"}}]}}
]}}}`

func newDetRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{j: newMemJournal(), log: &bytes.Buffer{}}
	r.keys = nat.NewKeys(newMemJournal())
	r.ds = startWith(t, noPlacer{}, r.keys).Datastore()
	mustCommit(t, r.ds, base)
	mustCommit(t, r.ds, detPools)
	return r
}

// destinations is n distinct no-translate destination entries.
func destinations(n int) string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf(`{"config": {"prefix": "198.51.%d.0/24"}}`, i))
	}
	return strings.Join(out, ",")
}

// The verifier's deterministic refusals (rfc7422 2; v0 defect 14: a
// ratio dividing to a block size of zero crash-looped the daemon) and
// the destination rules, each by its message; the shapes that commit.
func TestPoolVerifierDeterministic(t *testing.T) {
	det := func(cfg, rest string) string {
		return pools(pool("a", 1, `, "block-size": 64, "mode": "DETERMINISTIC"`+cfg, rest))
	}
	cases := []struct{ name, doc, want string }{
		{"a range of whole blocks", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")), ""},
		// One /28 over a /30: C 4; S 16128 with D 0, 10752 with D 2.
		{"with a dynamic range", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")+`, "deterministic": {"config": {"dynamic-factor": 2, "max-ports": 10816}}`), ""},
		{"one prefix in two instances", det("", `, "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/28", "network-instance": "default"}}, {"config": {"prefix": "100.64.0.0/28", "network-instance": "blue"}}]}`+outside("203.0.113.0/30")), ""},
		{"no inside prefix", det("", outside("203.0.113.0/30")), "pool a: mode DETERMINISTIC needs an inside prefix"},
		{"no whole block", det("", inside("100.64.0.0/16", "default")+outside("203.0.113.1/32")), "fewer than one block of 64"},
		{"D without M", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")+`, "deterministic": {"config": {"dynamic-factor": 2}}`), "max-ports is unset"},
		{"D with M at S", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")+`, "deterministic": {"config": {"dynamic-factor": 2, "max-ports": 10752}}`), "max-ports 10752 equals the deterministic range"},
		{"M below S", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")+`, "deterministic": {"config": {"max-ports": 100}}`), "max-ports 100 is below the 16128 ports"},
		{"M above S without D", det("", inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")+`, "deterministic": {"config": {"max-ports": 20000}}`), "max-ports 20000 promises ports above the deterministic range of 16128 with dynamic-factor 0"},
		{"alarm without a dynamic range", det(`, "utilisation-alarm-percent": 50`, inside("100.64.0.0/28", "default")+outside("203.0.113.0/30")), "utilisation-alarm-percent measures the dynamic range's blocks, and dynamic-factor 0 leaves none"},
		{"the default leaves under pba", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "deterministic": {"config": {"dynamic-factor": 0, "algorithm": "SEQUENTIAL"}}`)), ""},
		{"max-ports under pba", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "deterministic": {"config": {"max-ports": 4096}}`)), "a deterministic leaf is set under mode PBA"},
		{"destination inside the outside prefixes", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "no-translate-destinations": {"destination": [{"config": {"prefix": "203.0.113.128/25"}}]}`)), "no-translate destination 203.0.113.128/25 overlaps outside prefix 203.0.113.0/24"},
		{"destination with half a port range", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "no-translate-destinations": {"destination": [{"config": {"prefix": "198.51.100.0/24", "port-end": 80}}]}`)), "port-start 0 and port-end 80 must both be set or both 0"},
		{"destination ports reversed", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "no-translate-destinations": {"destination": [{"config": {"prefix": "198.51.100.0/24", "port-start": 90, "port-end": 80}}]}`)), "port-end 80 is below port-start 90"},
		{"thirty-three destinations", pools(pool("a", 1, block1024, outside("203.0.113.0/24")+`, "no-translate-destinations": {"destination": [`+destinations(33)+`]}`)), "33 no-translate destinations, the user plane holds 32"},
		{"outside prefixes overlapping each other", pools(pool("a", 1, block1024, `, "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/24"}}, {"config": {"prefix": "203.0.113.0/25"}}]}`)), "overlaps its own"},
	}
	for _, c := range cases {
		ds := start(t)
		mustCommit(t, ds, base)
		err := commit(t, ds, c.doc)
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// rfc7422 2 step 2, A = SEQUENTIAL (CGN-70; design/cgnat.md, the third
// section): the block is a function of the pool's variables and the
// inside address in its instance, one entry of S ports; the same
// address in two instances is two subscribers with disjoint blocks
// (rfc6598 4, CGN-74); an address in no inside prefix is refused by
// name; the pool's occupancy counts the dynamic blocks alone; the log
// line says DETERMINISTIC.
func TestDeterministicBlockFollowsTheAddress(t *testing.T) {
	r := newDetRig(t)
	a := r.allocator()
	// The enumeration is blue's prefix (the instances by shown name:
	// "blue" before "default") then default's.
	m, err := a.Allocate("det", "blue", "100.64.0.5", "s1", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	// n = 5: address 5 div 8 = 0, slot 5: 1024 + 5 * 6400.
	wantBlock(t, m, 0, "203.0.113.0", 33024, 39423)
	m, err = a.Allocate("det", "", "100.64.0.5", "s2", "ac-2")
	if err != nil {
		t.Fatal(err)
	}
	// n = 16 + 5 = 21: address 2, slot 5: the same ports, another address.
	wantBlock(t, m, 0, "203.0.113.2", 33024, 39423)
	m, err = a.Allocate("det", "", "100.64.0.15", "s3", "ac-2")
	if err != nil {
		t.Fatal(err)
	}
	// n = 31: address 3, slot 7: 1024 + 7 * 6400 = 45824.
	wantBlock(t, m, 0, "203.0.113.3", 45824, 52223)
	if _, err := a.Allocate("det", "", "100.64.0.16", "s4", "ac-1"); err == nil || !strings.Contains(err.Error(), "inside address 100.64.0.16 in network-instance \"default\" is in none of the pool's inside prefixes") {
		t.Fatalf("an address outside the enumeration: %v", err)
	}
	if _, err := a.Allocate("det", "red", "100.64.0.5", "s5", "ac-1"); err == nil || !strings.Contains(err.Error(), `network-instance "red"`) {
		t.Fatalf("an instance the pool does not list: %v", err)
	}
	// Idempotent by session: the same block, no second record.
	again, err := a.Allocate("det", "blue", "100.64.0.5", "s1", "ac-1")
	if err != nil || again.GetBlocks()[0].GetPortStart() != 33024 {
		t.Fatalf("again: %v %v", again, err)
	}
	if o := a.Occupancy()["det"]; o != (nat.PoolOccupancy{Addresses: 4, BlocksTotal: 4 * 208, BlocksAllocated: 0, Subscribers: 3}) {
		t.Fatalf("occupancy %+v", o)
	}
	// The UP bounds a mapping's blocks by the entity's leaf: the range
	// and the overflow blocks M allows (rfc7422 2 step 4), not the PBA
	// default of one.
	tree, _ := r.ds.Running()
	pools, err := nat.Pools(tree)
	if err != nil || pools["det"].Entity.GetMaxBlocksPerSubscriber() != 2 || pools["spare"].Entity.GetMaxBlocksPerSubscriber() != 1 {
		t.Fatalf("max blocks on the entity: det %d spare %d %v", pools["det"].Entity.GetMaxBlocksPerSubscriber(), pools["spare"].Entity.GetMaxBlocksPerSubscriber(), err)
	}
	if lines := strings.Count(r.log.String(), `allocation=DETERMINISTIC`); lines != 3 {
		t.Fatalf("%d deterministic allocation lines in\n%s", lines, r.log.String())
	}
	if n := len(r.j.live(journalv1.Kind_KIND_NAT_MAPPING)); n != 3 {
		t.Fatalf("%d mapping records", n)
	}
}

// rfc7422 2 step 4 (CGN-70): a subscriber past its range draws an
// overflow block from the dynamic range of its own address by the PBA
// path, logged DYNAMIC (the MUST record), bounded by M; the dynamic
// blocks are the occupancy; a release frees the overflow block and the
// range needs no freeing.
func TestDeterministicOverflowFromTheDynamicRange(t *testing.T) {
	r := newDetRig(t)
	a := r.allocator()
	if _, err := a.Allocate("det", "blue", "100.64.0.5", "s1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	m, err := a.Extend("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 0, "203.0.113.0", 33024, 39423)
	wantBlock(t, m, 1, "203.0.113.0", 52224, 52287)
	if !strings.Contains(r.log.String(), "port-start=52224 port-end=52287 allocation=DYNAMIC") {
		t.Fatalf("the overflow block was not logged DYNAMIC:\n%s", r.log.String())
	}
	_, err = a.Extend("s1")
	if !errors.Is(err, nat.ErrPoolExhausted) || !strings.Contains(err.Error(), "the 1 overflow blocks max-ports 6464 allows") {
		t.Fatalf("a second overflow block: %v", err)
	}
	if o := a.Occupancy()["det"]; o.BlocksAllocated != 1 || o.Subscribers != 1 {
		t.Fatalf("occupancy %+v", o)
	}
	// A second subscriber on the same outside address takes the next
	// dynamic block, never a deterministic range.
	if _, err := a.Allocate("det", "blue", "100.64.0.6", "s2", "ac-1"); err != nil {
		t.Fatal(err)
	}
	m, err = a.Extend("s2")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, m, 1, "203.0.113.0", 52288, 52351)
	a.Release("s1")
	if o := a.Occupancy()["det"]; o.BlocksAllocated != 1 || o.Subscribers != 1 {
		t.Fatalf("occupancy after the release %+v", o)
	}
	if !strings.Contains(r.log.String(), "nat block released") || strings.Count(r.log.String(), "nat block released") != 2 {
		t.Fatalf("release lines:\n%s", r.log.String())
	}
}

// rfc7422 2's function 2 (CGN-69): for every address of both inside
// prefixes the reverse of the forward's first and last port names the
// subscriber, its instance and its live session; a port of the dynamic
// range answers DYNAMIC with the mapping holding it or NONE with the
// log as the record; a reserved port, an address in no pool, an
// excluded address and a slot beyond the enumeration answer NONE with
// the reason; a PBA pool's held port answers DYNAMIC.
func TestReverseInvertsForward(t *testing.T) {
	r := newDetRig(t)
	a := r.allocator()
	type sub struct{ instance, inside string }
	var subs []sub
	for i := 0; i < 16; i++ {
		subs = append(subs, sub{"", fmt.Sprintf("100.64.0.%d", i)}, sub{"blue", fmt.Sprintf("100.64.0.%d", i)})
	}
	for i, s := range subs {
		m, err := a.Allocate("det", s.instance, s.inside, fmt.Sprintf("s%d", i), "ac-1")
		if err != nil {
			t.Fatal(err)
		}
		b := m.GetBlocks()[0]
		for _, port := range []int{int(b.GetPortStart()), int(b.GetPortEnd()), int(b.GetPortStart()) + 17} {
			ans := a.Reverse(netip.MustParseAddr(b.GetOutsideIp()), port)
			if ans.Allocation != "DETERMINISTIC" || ans.Pool != "det" || ans.NetworkInstance != s.instance || ans.InsideAddress != s.inside || ans.SessionID != fmt.Sprintf("s%d", i) || ans.Circuit != "ac-1" || ans.Reason != "" {
				t.Fatalf("reverse of %s:%d for %+v: %+v", b.GetOutsideIp(), port, s, ans)
			}
		}
	}
	// The blocks are disjoint: 32 subscribers, 4 addresses, 8 ranges
	// each, no two the same (address, start).
	seen := map[string]bool{}
	for i := range subs {
		m, _ := a.Lookup(fmt.Sprintf("s%d", i))
		k := fmt.Sprintf("%s:%d", m.GetBlocks()[0].GetOutsideIp(), m.GetBlocks()[0].GetPortStart())
		if seen[k] {
			t.Fatalf("two subscribers share %s", k)
		}
		seen[k] = true
	}
	// A subscriber offline: the range is still its own. s0 is (default,
	// 100.64.0.0): n 16, address 2, slot 0.
	a.Release("s0")
	if ans := a.Reverse(netip.MustParseAddr("203.0.113.2"), 1024); ans.Allocation != "DETERMINISTIC" || ans.NetworkInstance != "" || ans.InsideAddress != "100.64.0.0" || ans.SessionID != "" || !strings.Contains(ans.Reason, "no live session") {
		t.Fatalf("offline subscriber: %+v", ans)
	}
	// The dynamic range: nobody, then the overflow holder (s2 is
	// (default, 100.64.0.1): n 17, address 2).
	if ans := a.Reverse(netip.MustParseAddr("203.0.113.2"), 52300); ans.Allocation != "NONE" || !strings.Contains(ans.Reason, "no live mapping holds 203.0.113.2:52300") {
		t.Fatalf("empty dynamic port: %+v", ans)
	}
	if _, err := a.Extend("s2"); err != nil {
		t.Fatal(err)
	}
	if ans := a.Reverse(netip.MustParseAddr("203.0.113.2"), 52230); ans.Allocation != "DYNAMIC" || ans.InsideAddress != "100.64.0.1" || ans.SessionID != "s2" {
		t.Fatalf("overflow port: %+v", ans)
	}
	for port, want := range map[int]string{80: "a reserved port", 70000: "a reserved port"} {
		if ans := a.Reverse(netip.MustParseAddr("203.0.113.0"), port); ans.Allocation != "NONE" || !strings.Contains(ans.Reason, want) {
			t.Fatalf("port %d: %+v", port, ans)
		}
	}
	if ans := a.Reverse(netip.MustParseAddr("8.8.8.8"), 2000); ans.Allocation != "NONE" || ans.Pool != "" || !strings.Contains(ans.Reason, "in no pool's outside prefixes") {
		t.Fatalf("unknown address: %+v", ans)
	}
	if ans := a.Reverse(netip.MustParseAddr("198.51.100.3"), 2000); ans.Allocation != "NONE" || ans.Pool != "spare" || !strings.Contains(ans.Reason, "excluded") {
		t.Fatalf("excluded address: %+v", ans)
	}
	// spare: 8 addresses over 3, C 3, S = floor(64512 / 3 / 64) * 64 =
	// 21504; address 2's third slot (n = 8) is nobody's.
	if ans := a.Reverse(netip.MustParseAddr("198.51.100.2"), 1024+2*21504); ans.Allocation != "NONE" || !strings.Contains(ans.Reason, "beyond the inside addresses") {
		t.Fatalf("spare slot: %+v", ans)
	}
	if ans := a.Reverse(netip.MustParseAddr("198.51.100.2"), 1024+21504); ans.Allocation != "DETERMINISTIC" || ans.InsideAddress != "100.64.1.7" {
		t.Fatalf("spare's last subscriber: %+v", ans)
	}
	// A PBA pool's port: the holder or nobody.
	if _, err := a.Allocate("alarmed", "", "100.64.9.9", "p1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if ans := a.Reverse(netip.MustParseAddr("192.0.2.1"), 2000); ans.Allocation != "DYNAMIC" || ans.InsideAddress != "100.64.9.9" || ans.SessionID != "p1" {
		t.Fatalf("pba port: %+v", ans)
	}
	if ans := a.Reverse(netip.MustParseAddr("192.0.2.1"), 40000); ans.Allocation != "NONE" {
		t.Fatalf("pba free port: %+v", ans)
	}
}

// The action over the handler (ADR 0044 point 8's mechanism): the
// input as the schema decoded it, the output as the tree names it, an
// address or port that is not one refused InvalidArgument.
func TestReverseAction(t *testing.T) {
	r := newDetRig(t)
	a := r.allocator()
	if _, err := a.Allocate("det", "blue", "100.64.0.5", "s1", "ac-7"); err != nil {
		t.Fatal(err)
	}
	h := a.ReverseAction()
	if h.Action().String() != "/nat/reverse" {
		t.Fatalf("path %s", h.Action())
	}
	// (blue, 100.64.0.5) is n 5: address 0, slot 5.
	out, err := h.Invoke(context.Background(), config.ActionCall{Path: h.Action(), Input: map[string]any{"outside-address": "203.0.113.0", "port": "33100"}, Principal: "op"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"pool": "det", "allocation": "DETERMINISTIC", "network-instance": "blue", "inside-address": "100.64.0.5", "session-id": "s1", "circuit": "ac-7"}
	if fmt.Sprint(out) != fmt.Sprint(want) {
		t.Fatalf("output %v, want %v", out, want)
	}
	// (default, 100.64.0.0) is n 16: address 2, slot 0, nobody online.
	out, err = h.Invoke(context.Background(), config.ActionCall{Path: h.Action(), Input: map[string]any{"outside-address": "203.0.113.2", "port": "1024"}})
	if err != nil || out["allocation"] != "DETERMINISTIC" || out["network-instance"] != "default" || out["session-id"] != nil || out["reason"] == nil {
		t.Fatalf("offline: %v %v", out, err)
	}
	for _, in := range []map[string]any{{"outside-address": "nope", "port": "1"}, {"outside-address": "203.0.113.0", "port": "x"}, {"outside-address": "203.0.113.0", "port": "70000"}} {
		if _, err := h.Invoke(context.Background(), config.ActionCall{Path: h.Action(), Input: in}); err == nil || !strings.Contains(err.Error(), "InvalidArgument") {
			t.Fatalf("%v: %v", in, err)
		}
	}
	if !strings.Contains(r.log.String(), `msg="nat reverse" principal=op outside=203.0.113.0 port=33100 pool=det allocation=DETERMINISTIC`) {
		t.Fatalf("no audit line:\n%s", r.log.String())
	}
}

// rfc7422 2.2 (CGN-71; Brandon 2026-11-23): one warning when the
// allocator's usage crosses the threshold upward, none while it stays
// above, one when it crosses back; the state leaf follows.
func TestUtilisationAlarmCrossesOnce(t *testing.T) {
	r := newDetRig(t)
	a := r.allocator()
	above := func() int { return strings.Count(r.log.String(), "nat pool utilisation above threshold") }
	below := func() int { return strings.Count(r.log.String(), "nat pool utilisation back below threshold") }
	if _, err := a.Allocate("alarmed", "", "100.64.9.1", "p1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if above() != 1 || below() != 0 || !a.Occupancy()["alarmed"].AlarmRaised {
		t.Fatalf("after one block (50 percent): above %d below %d %+v", above(), below(), a.Occupancy()["alarmed"])
	}
	if _, err := a.Allocate("alarmed", "", "100.64.9.2", "p2", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if above() != 1 || below() != 0 {
		t.Fatalf("after two blocks (100 percent): above %d below %d", above(), below())
	}
	a.Release("p1")
	if above() != 1 || below() != 0 {
		t.Fatalf("after one release (50 percent): above %d below %d", above(), below())
	}
	a.Release("p2")
	if above() != 1 || below() != 1 || a.Occupancy()["alarmed"].AlarmRaised {
		t.Fatalf("after both released: above %d below %d %+v", above(), below(), a.Occupancy()["alarmed"])
	}
	if !strings.Contains(r.log.String(), "pool=alarmed usage-percent=50 threshold-percent=40 blocks-allocated=1 blocks-total=2") {
		t.Fatalf("the line's fields:\n%s", r.log.String())
	}
	// A pool without the leaf never alarms.
	for i := 0; i < 3; i++ {
		if _, err := a.Allocate("det", "", fmt.Sprintf("100.64.0.%d", i), fmt.Sprintf("d%d", i), "ac-1"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Extend(fmt.Sprintf("d%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if above() != 1 || a.Occupancy()["det"].AlarmRaised {
		t.Fatalf("det alarmed without a threshold")
	}
}

// rfc7422 3 (CGN-72): the record line with I, the inside mask, O, the
// outside mask and excluded addresses, D, M, A and R at the commit that
// changes a deterministic pool and not at one that does not, every
// deterministic pool once a day, nothing for a PBA pool.
func TestDeterministicRecordAtCommitAndDaily(t *testing.T) {
	r := newDetRig(t)
	var log bytes.Buffer
	rec := nat.NewRecorder(slog.New(slog.NewTextHandler(&log, nil)))
	eventLog := newMemJournal()
	events := nat.NewEvents(slog.Default(), eventLog)
	events.SetEnabled(true)
	rec.SetEvents(events)
	tree, _ := r.ds.Running()
	pools, err := nat.Pools(tree)
	if err != nil {
		t.Fatal(err)
	}
	rec.Commit(pools)
	// Each record is also the configuration event for the exporter
	// (rfc7422 3 as an options record), the variables as the record's.
	if n := len(eventLog.live(journalv1.Kind_KIND_NAT_EVENT)); n != 2 {
		t.Fatalf("%d configuration events", n)
	}
	for _, ev := range eventLog.live(journalv1.Kind_KIND_NAT_EVENT) {
		c := ev.GetNatEvent().GetConfiguration()
		if ev.GetNatEvent().GetKind() != journalv1.NatEventRecord_KIND_CONFIGURATION || c.GetReservedPorts() != "0-1023" || c.GetAlgorithm() != 0 {
			t.Fatalf("configuration event %v", ev)
		}
		if ev.GetNatEvent().GetPool() == "det" && (ev.GetNatEvent().GetPoolId() != 1 || c.GetInsidePrefixes() != "blue:100.64.0.0/28,default:100.64.0.0/28" || c.GetOutsidePrefixes() != "203.0.113.0/30" || c.GetDynamicFactor() != 2 || c.GetMaxPorts() != 6464) {
			t.Fatalf("det's configuration event %v", c)
		}
		if ev.GetNatEvent().GetPool() == "spare" && c.GetOutsidePrefixes() != "198.51.100.0/30 excluded 198.51.100.3" {
			t.Fatalf("spare's configuration event %v", c)
		}
	}
	lines := func() []string {
		var out []string
		for _, l := range strings.Split(log.String(), "\n") {
			if strings.Contains(l, "nat deterministic configuration") {
				out = append(out, l)
			}
		}
		return out
	}
	got := lines()
	if len(got) != 2 {
		t.Fatalf("%d record lines after the first commit:\n%s", len(got), log.String())
	}
	want := `record="pool=det mode=DETERMINISTIC inside=blue:100.64.0.0/28,default:100.64.0.0/28 outside=203.0.113.0/30 D=2 M=6464 A=SEQUENTIAL R=0-1023 C=8 S=6400 inside-addresses=32 outside-addresses=4 dynamic-range=52224-65535 block-size=64" reason=changed`
	if !strings.Contains(got[0], want) {
		t.Fatalf("det's record:\n%s\nwant %s", got[0], want)
	}
	if !strings.Contains(got[1], "pool=spare mode=DETERMINISTIC inside=default:100.64.1.0/29 outside=198.51.100.0/30 excluded=198.51.100.3 D=0 M=21504 A=SEQUENTIAL R=0-1023 C=3 S=21504 inside-addresses=8 outside-addresses=3 dynamic-range=none block-size=64") {
		t.Fatalf("spare's record:\n%s", got[1])
	}
	if strings.Contains(log.String(), "pool=alarmed") {
		t.Fatal("a PBA pool was recorded")
	}
	rec.Commit(pools)
	if len(lines()) != 2 {
		t.Fatalf("an unchanged commit logged again:\n%s", log.String())
	}
	rec.Daily(pools)
	if got := lines(); len(got) != 4 || !strings.Contains(got[2], "reason=daily") {
		t.Fatalf("the daily lines:\n%s", log.String())
	}
	// D changes (an acknowledged entity-disruptive commit): one more
	// line for det alone, with the new range.
	if err := commitAck(t, r.ds, `{"nat": {"pools": {"pool": [{"config": {"name": "det"}, "deterministic": {"config": {"dynamic-factor": 3, "max-ports": 6464}}}]}}}`, config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	tree, _ = r.ds.Running()
	pools, _ = nat.Pools(tree)
	rec.Commit(pools)
	got = lines()
	if len(got) != 5 || !strings.Contains(got[4], "pool=det") || !strings.Contains(got[4], "D=3") || !strings.Contains(got[4], "S=5824") {
		t.Fatalf("after the change:\n%s", log.String())
	}
	// A pool that left the tree is forgotten, so the same pool created
	// again is recorded again; the pools that stayed are not.
	without := map[string]*nat.Pool{}
	for name, p := range pools {
		if name != "spare" {
			without[name] = p
		}
	}
	rec.Commit(without)
	rec.Commit(pools)
	got = lines()
	if len(got) != 6 || !strings.Contains(got[5], "pool=spare") {
		t.Fatalf("after spare left and returned:\n%s", log.String())
	}

	// Run waits until the next 00:00 UTC, writes the daily line of
	// every deterministic pool of the running generation, and waits
	// for the midnight after it; it ends with its context.
	ctx, cancel := context.WithCancel(context.Background())
	var waits []time.Duration
	fired := make(chan time.Time, 1)
	fired <- time.Time{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.Run(ctx, r.ds, func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			if len(waits) == 2 {
				cancel()
			}
			return fired
		})
	}()
	<-done
	if len(waits) != 2 || waits[0] <= 0 || waits[0] > 24*time.Hour {
		t.Fatalf("Run waited %v, want twice, the first until the next midnight", waits)
	}
	got = lines()
	if len(got) != 8 || !strings.Contains(got[6], "pool=det") || !strings.Contains(got[6], "reason=daily") || !strings.Contains(got[7], "pool=spare") || !strings.Contains(got[7], "reason=daily") {
		t.Fatalf("Run's daily lines:\n%s", log.String())
	}
}

// The derived leaves in state (design/cgnat.md, the third section's
// tree): C, S, the dynamic range start and the enumeration's length
// under deterministic/state, the alarm under state, the dynamic blocks
// as the pool's totals.
func TestDeterministicStateLeaves(t *testing.T) {
	j := newMemJournal()
	keys := nat.NewKeys(j)
	comp := startWith(t, noPlacer{}, keys)
	ds := comp.Datastore()
	a := nat.NewAllocator(slog.Default(), ds, j, keys)
	if err := comp.AddProviders(a.StateProvider()); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ds, base)
	mustCommit(t, ds, detPools)
	_, gen := ds.Running()
	for deadline := time.Now().Add(3 * time.Second); comp.Statuses()["nat"].Generation != gen; {
		if time.Now().After(deadline) {
			t.Fatalf("the nat driver did not apply generation %d", gen)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := a.Allocate("alarmed", "", "100.64.9.1", "p1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	a.OnUpStatus(bus.Event{Topic: bus.TopicUpStatus, Key: "up1", Msg: &upv1.StatusReport{NatPools: []*upv1.NatPoolStatus{{PoolId: "det", Bypassed: 42}}}})
	tree, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat")})
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"pool[name=det]/deterministic/state/compression-ratio":                 "8",
		"pool[name=det]/deterministic/state/ports-per-subscriber":              "6400",
		"pool[name=det]/deterministic/state/dynamic-range-start":               "52224",
		"pool[name=det]/deterministic/state/inside-addresses":                  "32",
		"pool[name=det]/deterministic/state/dynamic-factor":                    "2",
		"pool[name=det]/state/blocks-total":                                    "832",
		"pool[name=det]/state/utilisation-alarm-raised":                        "false",
		"pool[name=det]/state/user-planes/user-plane[name=up1]/state/bypassed": "42",
		"pool[name=spare]/deterministic/state/dynamic-range-start":             "<absent>",
		"pool[name=spare]/state/blocks-total":                                  "0",
		"pool[name=alarmed]/deterministic/state/compression-ratio":             "<absent>",
		"pool[name=alarmed]/state/utilisation-alarm-raised":                    "true",
		"pool[name=alarmed]/state/usage-percent":                               "50",
	} {
		n, err := tree.Get(config.MustParsePath("/nat/pools/" + p))
		got := "<absent>"
		if err == nil {
			got = n.Lexical()
		}
		if got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}
