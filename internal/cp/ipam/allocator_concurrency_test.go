// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The concurrency lab (issue #286): two IPv4 pools wide enough for the
// storm, an ipv6-pool and a pd-pool, one dual-stack profile per IPv4
// pool.
const labStorm = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "east", "prefix": "10.10.0.0/22"}},
      {"config": {"name": "west", "prefix": "10.20.0.0/22"}}
    ]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:1::/112"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/48", "delegated-length": 60}}]},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "east", "service-profile": "basic", "ipv4-pool": ["east"], "ipv6-pool": ["na"], "pd-pool": ["pd"]}},
      {"config": {"name": "west", "service-profile": "basic", "ipv4-pool": ["west"], "ipv6-pool": ["na"], "pd-pool": ["pd"]}}
    ]}
  }
}`

// held reports whether the space indexes the address or prefix.
func (a *Allocator) held(space, addr string) bool {
	sp := a.space(space)
	sp.mu.Lock()
	defer sp.mu.Unlock()
	_, ok := sp.inUse[addr]
	return ok
}

// gatedJournal is the real journal with an append that can be held
// open or refused for one key, so a test can stand a writer inside its
// append and see what else proceeds.
type gatedJournal struct {
	*journal.Journal
	mu      sync.Mutex
	gateKey string
	entered chan struct{}
	open    chan struct{}
	refuse  string
}

func (g *gatedJournal) Append(rec *journalv1.Record) (uint64, error) {
	g.mu.Lock()
	gated, refused := rec.GetKey() == g.gateKey, rec.GetKey() == g.refuse
	g.mu.Unlock()
	if gated {
		close(g.entered)
		<-g.open
	}
	if refused {
		return 0, errors.New("disk full")
	}
	return g.Journal.Append(rec)
}

// memJournal is the shard journal's append without the disk: one lock
// ordering the generations with the record marshalled under it, so a
// benchmark measures the allocator and not the box's disk.
// latency, when set, is how long an append holds that lock, a Pebble
// commit's cost.
type memJournal struct {
	mu      sync.Mutex
	gen     uint64
	latency time.Duration
}

func (m *memJournal) Append(rec *journalv1.Record) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for start := time.Now(); time.Since(start) < m.latency; {
	}
	m.gen++
	rec.Generation = m.gen
	if _, err := proto.Marshal(rec); err != nil {
		return 0, err
	}
	return m.gen, nil
}

func (m *memJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	return m.Append(&journalv1.Record{Kind: kind, Key: key, Deleted: true})
}

func (m *memJournal) Replay(journalv1.Kind, func(*journalv1.Record) error) error { return nil }

func newStormRig(t testing.TB) (*Allocator, *gatedJournal) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, labStorm); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	g := &gatedJournal{Journal: j}
	return New(slog.Default(), ds, g), g
}

// The issue's first condition: while a writer is inside its journal
// append, Lookup of any key, its own included, answers, and writers of
// other keys complete in the same pool and in another pool, IPv6 too.
func TestAWriterInsideItsAppendBlocksNoOtherKey(t *testing.T) {
	a, g := newStormRig(t)
	if _, err := a.Offer(req("ac-1/held", "east"), nil, hold); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.gateKey, g.entered, g.open = "ac-1/slow", make(chan struct{}), make(chan struct{})
	g.mu.Unlock()
	slow := make(chan error, 1)
	go func() {
		_, err := a.Offer(req("ac-1/slow", "east"), nil, hold)
		slow <- err
	}()
	<-g.entered

	done := make(chan struct{})
	go func() {
		defer close(done)
		if b, ok := a.Lookup("ac-1/held"); !ok || b.Address == nil {
			t.Errorf("lookup of another key %+v %v", b, ok)
		}
		// The slow key's offer is not in memory until its record is.
		if _, ok := a.Lookup("ac-1/slow"); ok {
			t.Error("a lease is visible before its record is written")
		}
		for _, k := range []struct{ key, profile string }{{"ac-1/same-pool", "east"}, {"ac-1/other-pool", "west"}} {
			if _, err := a.Offer(req(k.key, k.profile), nil, hold); err != nil {
				t.Errorf("offer %s: %v", k.key, err)
			}
			if _, err := a.Bind(k.key, t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(30*time.Minute), t0.Add(45*time.Minute)); err != nil {
				t.Errorf("bind %s: %v", k.key, err)
			}
		}
		if _, _, err := a.Offer6(req("ac-1/v6", "east"), want6(true, true), hold); err != nil {
			t.Errorf("offer6: %v", err)
		}
		if _, err := a.Bind6("ac-1/v6", true, true, life6); err != nil {
			t.Errorf("bind6: %v", err)
		}
		a.ReleaseArm("ac-1/held", pipeline.ArmIPv4)
		a.Expire(t0)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("another key waited on a writer's append")
	}
	close(g.open)
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
	// The slow key's claimed address was never handed to the writer of
	// the same pool that ran during its append.
	s, _ := a.Lookup("ac-1/slow")
	o, _ := a.Lookup("ac-1/same-pool")
	if s.Address.Equal(o.Address) {
		t.Fatalf("two keys hold %s", s.Address)
	}
}

// The contract under concurrency: a refused record leaves the address
// it had claimed free, so the next client takes it.
func TestARefusedAppendFreesItsClaim(t *testing.T) {
	a, g := newStormRig(t)
	g.mu.Lock()
	g.refuse = "ac-1/refused"
	g.mu.Unlock()
	if _, err := a.Offer(req("ac-1/refused", "east"), nil, hold); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("offer: %v", err)
	}
	if _, _, err := a.Offer6(req("ac-1/refused", "east"), want6(true, true), hold); err == nil {
		t.Fatal("offer6 the journal refused")
	}
	if _, err := a.OfferSLAAC(pipeline.AddressRequest{Key: "ac-1/refused", SLAACPrefix: cidr("2001:db8:200::/64"), SubscriberProfile: "east"}, hold); err == nil {
		t.Fatal("slaac offer the journal refused")
	}
	if a.held("east", "10.10.0.1") || a.held(key6+"na", "2001:db8:1::1") || a.held(keyPD+"pd", "2001:db8:100::/60") || a.held(keyPD, "2001:db8:200::/64") {
		t.Fatal("a refused record left its claim")
	}
	// The cursor has moved on, as it does past any address; the next
	// client asking for the refused one by its hint gets it.
	b, err := a.Offer(req("ac-1/next", "east"), ip("10.10.0.1"), hold)
	if err != nil || !b.Address.Equal(ip("10.10.0.1")) {
		t.Fatalf("the next offer %+v %v", b, err)
	}
	w := want6(true, true)
	w.NAHint, w.PDHint = ip6("2001:db8:1::1"), cidr("2001:db8:100::/60")
	b, _, err = a.Offer6(req("ac-1/next", "east"), w, hold)
	if err != nil || !b.NA.Address.Equal(ip6("2001:db8:1::1")) || b.PD.Prefix.String() != "2001:db8:100::/60" {
		t.Fatalf("the next offer6 %+v %+v %v", b.NA, b.PD, err)
	}
}

// Concurrent Offer, Offer6, Bind, Lookup, Release and Expire over many
// keys and both pools, for -race: afterwards every key holds distinct
// addresses and prefixes, memory matches the journal, and every index
// entry belongs to a live lease.
func TestConcurrentWritersAndReadersKeepTheIndexes(t *testing.T) {
	a, g := newStormRig(t)
	const workers, perWorker = 32, 40
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			profile := []string{"east", "west"}[w%2]
			for i := range perWorker {
				key := fmt.Sprintf("ac-1/w%d-%d", w, i)
				r := req(key, profile)
				if _, err := a.Offer(r, nil, hold); err != nil {
					t.Error(err)
					return
				}
				if _, _, err := a.Offer6(r, want6(true, true), hold); err != nil {
					t.Error(err)
					return
				}
				// A reader of a key another worker is writing.
				a.Lookup(fmt.Sprintf("ac-1/w%d-%d", (w+1)%workers, i))
				if _, err := a.Bind(key, t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(30*time.Minute), t0.Add(45*time.Minute)); err != nil {
					t.Error(err)
					return
				}
				if _, err := a.Bind6(key, true, true, life6); err != nil {
					t.Error(err)
					return
				}
				if i%4 == 0 {
					a.Release(key)
				}
			}
		}()
	}
	// The expiry tick runs beside them: nothing is due before hold.
	stop := make(chan struct{})
	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		for {
			select {
			case <-stop:
				return
			default:
				if exp := a.Expire(t0); len(exp) != 0 {
					t.Errorf("expired %+v", exp)
				}
				a.occupancy()
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-ticked

	records := map[string]*journalv1.Lease{}
	if err := g.Replay(journalv1.Kind_KIND_LEASE, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(records, rec.GetKey())
		} else {
			records[rec.GetKey()] = rec.GetLease()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	live := 0
	for w := range workers {
		for i := range perWorker {
			key := fmt.Sprintf("ac-1/w%d-%d", w, i)
			b, ok := a.Lookup(key)
			rec := records[key]
			if i%4 == 0 {
				if ok || rec != nil {
					t.Fatalf("%s released but held %v or recorded %v", key, ok, rec)
				}
				continue
			}
			live++
			if !ok || !b.Bound || !b.NA.Bound || !b.PD.Bound {
				t.Fatalf("%s %+v", key, b)
			}
			if rec.GetAddress() != b.Address.String() || rec.GetIaNa().GetAddress() != b.NA.Address.String() || rec.GetIaPd().GetAddress() != b.PD.Prefix.String() {
				t.Fatalf("%s memory %v %v %v, record %v", key, b.Address, b.NA.Address, b.PD.Prefix, rec)
			}
			for _, k := range []string{b.Pool + "|" + b.Address.String(), "6|" + b.NA.Address.String(), "pd|" + b.PD.Prefix.String()} {
				if other, dup := seen[k]; dup {
					t.Fatalf("%s held by %s and %s", k, other, key)
				}
				seen[k] = key
			}
		}
	}
	occ := a.occupancy()
	if got := occ["ipv4-pool/east"].allocated + occ["ipv4-pool/west"].allocated; int(got) != live {
		t.Fatalf("ipv4 indexed %d, live %d", got, live)
	}
	if int(occ["ipv6-pool/na"].allocated) != live || int(occ["pd-pool/pd"].allocated) != live {
		t.Fatalf("ipv6 indexed %+v %+v, live %d", occ["ipv6-pool/na"], occ["pd-pool/pd"], live)
	}
}

// The punt path's allocator calls on parallel workers, one key per
// iteration across both pools: Lookup, Offer, Bind, Offer6, Bind6,
// Lookup, Release. Before and after numbers go in the PR that moves
// them (design/cp-performance-and-logging.md, Measurement).
func BenchmarkPuntPathParallel(b *testing.B) {
	ds := start(b)
	if err := commit(b, ds, labStorm); err != nil {
		b.Fatal(err)
	}
	a := New(slog.Default(), ds, &memJournal{})
	var n atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := n.Add(1)
			key := "ac-1/b" + strconv.FormatUint(i, 10)
			r := req(key, []string{"east", "west"}[i%2])
			a.Lookup(key)
			if _, err := a.Offer(r, nil, hold); err != nil {
				b.Error(err)
				return
			}
			if _, err := a.Bind(key, t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(30*time.Minute), t0.Add(45*time.Minute)); err != nil {
				b.Error(err)
				return
			}
			if _, _, err := a.Offer6(r, want6(true, true), hold); err != nil {
				b.Error(err)
				return
			}
			if _, err := a.Bind6(key, true, true, life6); err != nil {
				b.Error(err)
				return
			}
			a.Lookup(key)
			a.Release(key)
		}
	})
}

// Lookup on parallel readers while eight writers cycle Offer, Bind and
// Release through a journal whose append takes 5 us: the read path's
// cost when every write holds the journal for a Pebble commit.
func BenchmarkLookupDuringAppends(b *testing.B) {
	ds := start(b)
	if err := commit(b, ds, labStorm); err != nil {
		b.Fatal(err)
	}
	a := New(slog.Default(), ds, &memJournal{latency: 5 * time.Microsecond})
	for i := range 1000 {
		if _, err := a.Offer(req("ac-1/r"+strconv.Itoa(i), "east"), nil, hold); err != nil {
			b.Fatal(err)
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				key := "ac-1/w" + strconv.Itoa(w) + "-" + strconv.Itoa(i)
				if _, err := a.Offer(req(key, "west"), nil, hold); err != nil {
					b.Error(err)
					return
				}
				if _, err := a.Bind(key, t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(30*time.Minute), t0.Add(45*time.Minute)); err != nil {
					b.Error(err)
					return
				}
				a.Release(key)
			}
		}()
	}
	var n atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			a.Lookup("ac-1/r" + strconv.FormatUint(n.Add(1)%1000, 10))
		}
	})
	b.StopTimer()
	close(stop)
	wg.Wait()
}
