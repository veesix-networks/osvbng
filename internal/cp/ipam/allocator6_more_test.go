// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The edges of the IPv6 arms: pools named and gone, static assignments
// standing alone or held, the Exact recreation without a hint, the
// re-reservation of an unbound PD arm, the sweep for a released hole,
// the reserved identifiers, the pools in another instance, OnLink6 for
// a static address, the arms a release or retirement finds absent.
func TestIpv6ArmEdges(t *testing.T) {
	r := newRig6(t)
	a := r.a
	// A pool the request names that the configuration lacks.
	rq := req("ac-1/k1", "dual")
	rq.IPv6Pool, rq.PDPool = "gone", "gone-pd"
	if _, res, _ := a.Offer6(rq, want6(true, true), hold); res.NA != pipeline.IA6NoPool || res.PD != pipeline.IA6NoPool {
		t.Fatalf("pools gone: %+v", res)
	}
	// A static IA_NA address outside the pool stands alone in the
	// pools' instance; a second client naming it is Held.
	rq = req("ac-1/k2", "dual")
	rq.IPv6Address = ip6("2001:db8:7::1")
	b, res, _ := a.Offer6(rq, want6(true, false), hold)
	if res.NA != pipeline.IA6Reserved || b.NA.Pool != "" || !b.NA.Address.Equal(rq.IPv6Address) {
		t.Fatalf("standalone static %+v %+v", res, b.NA)
	}
	rq3 := req("ac-1/k3", "dual")
	rq3.IPv6Address = ip6("2001:db8:7::1")
	if _, res, _ := a.Offer6(rq3, want6(true, false), hold); res.NA != pipeline.IA6Held {
		t.Fatalf("held static %+v", res)
	}
	if on, known := a.OnLink6(rq, ip6("2001:db8:7::1")); !on || !known {
		t.Fatal("the key's static address is not on link")
	}
	rq4 := req("ac-1/k4", "pdonly")
	rq4.IPv6Address = ip6("2001:db8:7::2")
	if on, known := a.OnLink6(rq4, ip6("2001:db8:7::2")); !on || !known {
		t.Fatal("a requested static address is not on link")
	}
	// A static address with only the IPv4 pool to name the instance.
	rq5 := req("ac-1/k5", "v4")
	rq5.IPv6Address = ip6("2001:db8:7::5")
	if b5, res5, _ := a.Offer6(rq5, want6(true, false), hold); res5.NA != pipeline.IA6Reserved || b5.NA.Pool != "" {
		t.Fatalf("instance from the ipv4 pool %+v %+v", res5, b5)
	}
	rq6 := req("ac-1/k6", "v4")
	rq6.Pool = "small"
	rq6.IPv6Address = ip6("2001:db8:7::6")
	if _, res6, _ := a.Offer6(rq6, want6(true, false), hold); res6.NA != pipeline.IA6Reserved {
		t.Fatalf("instance from the requested ipv4 pool %+v", res6)
	}
	// A static delegated prefix with no instance anywhere; one held.
	rq7 := req("ac-1/k7", "nopools")
	rq7.DelegatedPrefix = cidr("2001:db8:700::/48")
	if _, res7, _ := a.Offer6(rq7, want6(false, true), hold); res7.PD != pipeline.IA6NoPool {
		t.Fatalf("static prefix with no instance %+v", res7)
	}
	rq8 := req("ac-1/k8", "dual")
	rq8.DelegatedPrefix = cidr("2001:db8:800::/48")
	if _, res8, _ := a.Offer6(rq8, want6(false, true), hold); res8.PD != pipeline.IA6Reserved {
		t.Fatalf("static prefix %+v", res8)
	}
	rq9 := req("ac-1/k9", "dual")
	rq9.DelegatedPrefix = cidr("2001:db8:800::/48")
	if _, res9, _ := a.Offer6(rq9, want6(false, true), hold); res9.PD != pipeline.IA6Held {
		t.Fatalf("held static prefix %+v", res9)
	}
	// An unbound PD arm is re-reserved with the new instant; an Exact
	// want with no hint allocates afresh.
	b10, _, _ := a.Offer6(req("ac-1/k10", "dual"), want6(false, true), hold)
	b10b, res10, _ := a.Offer6(req("ac-1/k10", "dual"), want6(false, true), hold.Add(time.Minute))
	if res10.PD != pipeline.IA6Reserved || b10b.PD.Prefix.String() != b10.PD.Prefix.String() || !b10b.PD.ReleaseAt.Equal(hold.Add(time.Minute)) {
		t.Fatalf("re-reserved pd %+v %+v", res10, b10b.PD)
	}
	exact := pipeline.IA6Want{DUID: duid1, NA: true, NAIAID: 1, Exact: true}
	if b11, res11, _ := a.Offer6(req("ac-1/k11", "dual"), exact, hold); res11.NA != pipeline.IA6Reserved || b11.NA == nil {
		t.Fatalf("exact without a hint %+v", res11)
	}
	// A PD hint held by another under Exact.
	ex := pipeline.IA6Want{DUID: duid1, PD: true, PDIAID: 2, PDHint: b10.PD.Prefix, Exact: true}
	if _, res12, _ := a.Offer6(req("ac-1/k12", "dual"), ex, hold); res12.PD != pipeline.IA6Held {
		t.Fatalf("exact held prefix %+v", res12)
	}
	// An existing lease asked for an arm it cannot have changes nothing
	// and returns what it holds.
	b13, res13, _ := a.Offer6(req("ac-1/k11", "pdonly"), pipeline.IA6Want{DUID: duid1, NA: true, NAIAID: 1}, hold)
	if res13.NA != pipeline.IA6Reserved || b13.NA == nil {
		t.Fatalf("existing arm kept %+v %+v", res13, b13)
	}
	rqNo := req("ac-1/k2", "nopools")
	if b14, res14, _ := a.Offer6(rqNo, want6(false, true), hold); res14.PD != pipeline.IA6NoPool || b14.NA == nil {
		t.Fatalf("no change on an existing lease %+v %+v", res14, b14)
	}
	// The release and retirement of arms a key does not hold are no-ops;
	// an unknown key is too.
	a.ReleaseArm("ac-1/nobody", pipeline.ArmNA)
	a.RetireArm("ac-1/nobody", pipeline.ArmNA)
	a.ReleaseArm("ac-1/k2", pipeline.ArmIPv4)
	a.ReleaseArm("ac-1/k2", pipeline.ArmPD)
	a.RetireArm("ac-1/k2", pipeline.ArmNA) // reserved, not bound
	a.RetireArm("ac-1/k2", pipeline.ArmPD)
	if b, ok := a.Lookup("ac-1/k2"); !ok || b.NA == nil || b.NA.Retired {
		t.Fatalf("no-op releases changed the lease %+v", b)
	}
	// Retiring the IPv4 arm is its release.
	if _, err := a.Offer(req("ac-1/k2", "dual"), nil, hold); err != nil {
		t.Fatal(err)
	}
	a.RetireArm("ac-1/k2", pipeline.ArmIPv4)
	if b, _ := a.Lookup("ac-1/k2"); b.Address != nil {
		t.Fatal("the ipv4 arm survived its retirement")
	}
	// Bind6 of arms that were never reserved, and of a key with nothing.
	if _, err := a.Bind6("ac-1/k2", false, true, life6); err == nil || !strings.Contains(err.Error(), "no IA_PD reserved") {
		t.Fatalf("bind6 pd without a reservation: %v", err)
	}
	if _, err := a.Bind6("ac-1/k10", true, false, life6); err == nil || !strings.Contains(err.Error(), "no IA_NA reserved") {
		t.Fatalf("bind6 na without a reservation: %v", err)
	}
	if _, err := a.Bind6("ac-1/nobody", true, false, life6); err == nil {
		t.Fatal("bind6 of nothing succeeded")
	}
}

// Next fit: once a pool's cursor has run off the end, the sweep from
// the start moves it too, so a second pass over a pool finds each free
// address or prefix right after the last one taken. The sweep that left
// the cursor at the end rescanned every one the pass had taken for each
// new one, n squared lookups for a wave of n (tests/55, a 100,000
// subscriber wave after the ramps at a fifth of its rate).
func TestTheCursorIsCircular(t *testing.T) {
	sp := &space{inUse: map[string]string{}, withheld: map[string]time.Time{}}
	p := &pdPool{name: "pd", prefix: cidr("2001:db8::/48"), delegatedLen: 56}
	for i := range 256 {
		if _, ok := sp.nextPD(p, fmt.Sprint("first-", i)); !ok {
			t.Fatalf("first pass refused prefix %d", i)
		}
	}
	clear(sp.inUse)
	for i := range 10 {
		pfx, ok := sp.nextPD(p, fmt.Sprint("second-", i))
		if !ok || pfx.String() != nthPrefix(p, uint64(i)).String() || sp.cursorPD != uint64(i+1) {
			t.Fatalf("second pass %d: %v %v, cursor %d", i, pfx, ok, sp.cursorPD)
		}
	}

	v4 := &pool{lo: u32(net.ParseIP("100.64.0.1")), hi: u32(net.ParseIP("100.64.0.8"))}
	for i := range 8 {
		sp.next4(v4, fmt.Sprint("a-", i))
	}
	clear(sp.inUse)
	if ip, ok := sp.next4(v4, "b-0"); !ok || ip.String() != "100.64.0.1" || sp.cursor != v4.lo+1 {
		t.Fatalf("ipv4 second pass: %v %v, cursor %d", ip, ok, sp.cursor-v4.lo)
	}

	p6 := &pool6{prefix: cidr("2001:db8:1::/120")}
	v := &poolsView{interfaces6: map[string]map[string]bool{}}
	for i := range 20 {
		sp.next6(v, p6, fmt.Sprint("c-", i))
	}
	sp.cursor6 = increment(ip6("2001:db8:1::ff"))
	clear(sp.inUse)
	if ip, ok := sp.next6(v, p6, "d-0"); !ok || !sp.cursor6.Equal(increment(ip)) {
		t.Fatalf("ipv6 second pass: %v %v, cursor %v", ip, ok, sp.cursor6)
	}
}

// The pool's sweep: once the cursor has run past the end a released
// identifier is found again from the start; the reserved identifiers
// are never handed out; the k-th prefix of a pool carved below the
// 64-bit boundary.
func TestIpv6PoolSweepAndReservedIdentifiers(t *testing.T) {
	r := newRig6(t)
	a := r.a
	for _, k := range []string{"ac-1/k1", "ac-1/k2", "ac-1/k3"} {
		if _, res, _ := a.Offer6(req(k, "dual"), want6(true, false), hold); res.NA != pipeline.IA6Reserved {
			t.Fatalf("%s: %+v", k, res)
		}
	}
	a.ReleaseArm("ac-1/k2", pipeline.ArmNA)
	b, res, _ := a.Offer6(req("ac-1/k4", "dual"), want6(true, false), hold)
	if res.NA != pipeline.IA6Reserved || !b.NA.Address.Equal(ip6("2001:db8:1::2")) {
		t.Fatalf("the sweep did not find the hole: %+v %+v", res, b.NA)
	}
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"2001:db8::", true}, {"2001:db8::1", false}, {"2001:db8::200:5eff:fe00:0", true}, {"2001:db8::200:5eff:fe00:5213", false},
		{"2001:db8::200:5eff:feff:ffff", true}, {"2001:db8::200:5eff:ff00:0", false}, {"2001:db8::fdff:ffff:ffff:ff80", true}, {"2001:db8::fdff:ffff:ffff:ff7f", false},
	} {
		if got := reservedIID(ip6(c.ip)); got != c.want {
			t.Errorf("reserved %s: %v", c.ip, got)
		}
	}
	p := &pdPool{name: "deep", prefix: cidr("2001:db8::ff00/120"), delegatedLen: 124}
	if got := nthPrefix(p, 3).String(); got != "2001:db8::ff30/124" {
		t.Fatalf("nth prefix below the boundary: %s", got)
	}
	wide := &pdPool{name: "wide", prefix: cidr("2001:db8::/32"), delegatedLen: 48}
	if got := nthPrefix(wide, 2).String(); got != "2001:db8:2::/48" {
		t.Fatalf("nth prefix above the boundary: %s", got)
	}
}

// The journal's refusals leave the arms unchanged (RS-2), the deletion
// paths log, and a corrupt IPv6 record fails the replay by name; DNS6
// and an instance other than the default restore.
func TestIpv6LeaseRecordsAndRefusals(t *testing.T) {
	ds := start(t)
	doc := strings.Replace(lab6, `{"config": {"name": "pd", "prefix": "2001:db8:100::/56", "delegated-length": 57}}`,
		`{"config": {"name": "pd", "prefix": "2001:db8:100::/56", "delegated-length": 57}}, {"config": {"name": "pdblue", "prefix": "2001:db8:300::/56", "delegated-length": 57, "network-instance": "blue"}}`, 1)
	doc = strings.Replace(doc, `{"config": {"name": "v4", "service-profile": "basic", "ipv4-pool": ["small"]}}`,
		`{"config": {"name": "v4", "service-profile": "basic", "ipv4-pool": ["small"]}}, {"config": {"name": "blue", "service-profile": "basic", "pd-pool": ["pdblue"]}}`, 1)
	if err := commit(t, ds, doc); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	flaky := &switchJournal{Journal: j}
	a := New(slog.Default(), ds, flaky)
	rq := req("ac-1/k1", "blue")
	rq.DNS6 = []net.IP{ip6("2001:db8::53")}
	b, _, err := a.Offer6(rq, want6(false, true), hold)
	if err != nil || b.NetworkInstance != "blue" || len(b.DNS6) != 1 {
		t.Fatalf("blue pd %+v %v", b, err)
	}
	if _, err := a.Bind6("ac-1/k1", false, true, life6); err != nil {
		t.Fatal(err)
	}
	a2 := New(slog.Default(), ds, j)
	if _, err := a2.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, _ := a2.Lookup("ac-1/k1"); got.NetworkInstance != "blue" || len(got.DNS6) != 1 || !got.DNS6[0].Equal(ip6("2001:db8::53")) {
		t.Fatalf("restored blue %+v", got)
	}
	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	if _, _, err := a.Offer6(req("ac-1/k2", "dual"), want6(true, true), hold); err == nil {
		t.Fatal("offer6 with a refused record succeeded")
	}
	if _, ok := a.Lookup("ac-1/k2"); ok {
		t.Fatal("a refused offer6 is held")
	}
	if _, err := a.Bind6("ac-1/k1", false, true, life6); err == nil {
		t.Fatal("bind6 with a refused record succeeded")
	}
	if _, err := a.Grant6(req("ac-1/k3", "dual"), pipeline.Grant6{NA: &pipeline.Grant6Arm{Address: ip6("2001:db8:9::1")}}, hold); err == nil {
		t.Fatal("grant6 with a refused record succeeded")
	}
	if _, ok := a.Lookup("ac-1/k3"); ok {
		t.Fatal("a refused grant6 is held")
	}
	// The release and retirement with a refused record log and change
	// the memory anyway: the record is replaced by the next write.
	a.RetireArm("ac-1/k1", pipeline.ArmPD)
	if got, _ := a.Lookup("ac-1/k1"); got.PD == nil || got.PD.Retired {
		t.Fatalf("retire with a refused record: %+v", got.PD)
	}
	flaky.fail = nil
	a.RetireArm("ac-1/k1", pipeline.ArmPD)
	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	if _, _, err := a.Offer6(req("ac-1/k1", "blue"), want6(true, true), hold); err == nil {
		t.Fatal("a refused write on an existing lease succeeded")
	}
	a.ReleaseArm("ac-1/k1", pipeline.ArmPD)
	if _, ok := a.Lookup("ac-1/k1"); ok {
		t.Fatal("release with a refused deletion kept the lease")
	}
	// A release of one arm with another remaining under a refused
	// write: logged, the memory moves on.
	flaky.fail = nil
	if _, _, err := a.Offer6(req("ac-1/k6", "dual"), want6(true, true), hold); err != nil {
		t.Fatal(err)
	}
	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	a.ReleaseArm("ac-1/k6", pipeline.ArmNA)
	if got, ok := a.Lookup("ac-1/k6"); !ok || got.NA != nil || got.PD == nil {
		t.Fatalf("release with a refused write: %+v %v", got, ok)
	}
	a.ReleaseArm("ac-1/k6", pipeline.ArmNA) // no NA arm left: a no-op
	flaky.fail = nil
	// A corrupt record of each arm fails the replay by name.
	for _, bad := range []*journalv1.Lease{
		{IaNa: &journalv1.Lease6{Address: "nope"}},
		{IaNa: &journalv1.Lease6{Address: "10.1.1.1"}},
		{IaPd: &journalv1.Lease6{Address: "2001:db8::1"}},
		{Slaac: &journalv1.Lease6{Address: "nope"}},
		{Address: "nope"},
	} {
		j2, err := journal.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := j2.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: "k", Body: &journalv1.Record_Lease{Lease: bad}}); err != nil {
			t.Fatal(err)
		}
		if _, err := New(slog.Default(), ds, j2).Restore(); err == nil {
			t.Errorf("corrupt record %+v restored", bad)
		}
		j2.Close()
	}
	// Expire reports what remains when one arm of several goes.
	a3 := New(slog.Default(), ds, j)
	if _, _, err := a3.Offer6(req("ac-1/k5", "dual"), want6(true, true), hold); err != nil {
		t.Fatal(err)
	}
	later := life6
	later.ReleaseAt = hold.Add(time.Hour)
	if _, err := a3.Bind6("ac-1/k5", false, true, later); err != nil {
		t.Fatal(err)
	}
	exp := a3.Expire(hold)
	if len(exp) != 1 || exp[0].Arm != pipeline.ArmNA || exp[0].Remaining.PD == nil || !exp[0].Remaining.PD.Bound {
		t.Fatalf("remaining after the na expiry %+v", exp)
	}
}
