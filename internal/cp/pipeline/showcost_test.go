// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// BenchmarkSubscribersPage is one page of the subscriber list as the
// mi service's Rows reads it (500 entries filled, encoded and
// marshalled) out of lists of two sizes: a page must cost the same
// whatever the list holds (YCLI-9, osvbng #785).
func BenchmarkSubscribersPage(b *testing.B) {
	for _, rows := range []int{5000, 50000} {
		comp := startComponent(b)
		commit(b, comp.Datastore(), groupDocument)
		p := New(slog.Default(), &stubStore{}, stubInjector{}, comp.Datastore(), nil, nil, nil, nil, &captureFrontend{})
		now := t0
		for i := 0; i < rows; i++ {
			key := fmt.Sprintf("ac-g/02:00:00:%02x:%02x:%02x", i>>16, (i>>8)&0xff, i&0xff)
			sc := &journalv1.SessionContext{AccessProtocol: "IPOE", Circuit: "ac-g", MacAddress: key[5:], Username: fmt.Sprintf("user%d", i),
				SubscriberProfile: "homes", AaaPolicy: "local", ServiceProfile: "basic", Ipv4Address: fmt.Sprintf("10.%d.%d.%d", i>>16, (i>>8)&0xff, i&0xff),
				EstablishedAt: timestamppb.New(now), SubscriberKey: key, AccountingMember: "up1", AccountingSessionId: SessionID(key) + "-0001020304050607"}
			s := &session{sc: sc, key: key, circuit: "ac-g", entityType: "ipoe_session", acct: p.newClocks(sc, now)}
			s.acct.keep("up1", &upv1.SessionStatsReport{Counters: counters(uint64(i)), UpLocalTimeNs: uint64(now.UnixNano())}, now)
			p.sessions[SessionID(key)] = s
		}
		if err := comp.AddProviders(p.StateProvider()); err != nil {
			b.Fatal(err)
		}
		list := append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "subscriber"})
		ids, _ := comp.Entries(list)
		prefixes := make([]config.Path, 500)
		for i, id := range ids[:500] {
			prefixes[i] = SubscriberEntry(id)
		}
		// Through a tree, as a Get of each entry is read, and with none
		// (config.Component.Rows), as the page is.
		b.Run(fmt.Sprintf("of %d through a tree", rows), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				page, err := comp.State(context.Background(), nil, prefixes)
				if err != nil {
					b.Fatal(err)
				}
				for _, at := range prefixes {
					v, err := page.EncodeStateJSON(at, false, false)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := json.Marshal(v); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("of %d", rows), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				page, ok := comp.Rows(context.Background(), list, ids[:500])
				if !ok || len(page) != 500 {
					b.Fatalf("%d rows, %v", len(page), ok)
				}
				if _, err := config.AppendJSON(make([]byte, 0, 512*len(page)), page); err != nil {
					b.Fatal(err)
				}
			}
		})
		// The whole list as the cells a table prints (osvbng #1110):
		// listed, and every row's ten columns written, with one buffer.
		b.Run(fmt.Sprintf("every row of %d as cells", rows), func(b *testing.B) {
			cols, err := comp.CellColumns(list, []string{"id", "access-protocol", "status", "circuit", "username", "mac-address", "ipv4-address", "resilience-group", "forwarding-member", "established-at"})
			if err != nil {
				b.Fatal(err)
			}
			buf := make([]byte, 0, 256*rows)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				keys, _ := comp.Entries(list)
				out, n, _ := comp.Cells(context.Background(), list, keys, config.CellsRead{Columns: cols, Where: -1}, buf[:0])
				if n != rows || len(out) == 0 {
					b.Fatalf("%d rows", n)
				}
			}
		})
	}
}

// TestShowCostByStage is a measurement, run by hand with SHOWCOST=1:
// what each step of a Get of the whole subscriber list costs the CP,
// at the sizes tests/55 reads (context/design/cli-grammar.md "What a
// show costs today").
func TestShowCostByStage(t *testing.T) {
	if os.Getenv("SHOWCOST") == "" {
		t.Skip("a measurement: SHOWCOST=1")
	}
	for _, rows := range []int{5000, 20000, 50000} {
		comp := startComponent(t)
		commit(t, comp.Datastore(), groupDocument)
		p := New(slog.Default(), &stubStore{}, stubInjector{}, comp.Datastore(), nil, nil, nil, nil, &captureFrontend{})
		now := t0
		for i := 0; i < rows; i++ {
			key := fmt.Sprintf("ac-g/02:00:00:%02x:%02x:%02x", i>>16, (i>>8)&0xff, i&0xff)
			sc := &journalv1.SessionContext{AccessProtocol: "IPOE", Circuit: "ac-g", MacAddress: key[5:], Username: fmt.Sprintf("user%d", i),
				SubscriberProfile: "homes", AaaPolicy: "local", ServiceProfile: "basic", Ipv4Address: fmt.Sprintf("10.%d.%d.%d", i>>16, (i>>8)&0xff, i&0xff),
				EstablishedAt: timestamppb.New(now), SubscriberKey: key, AccountingMember: "up1", AccountingSessionId: SessionID(key) + "-0001020304050607"}
			s := &session{sc: sc, key: key, circuit: "ac-g", entityType: "ipoe_session", acct: p.newClocks(sc, now)}
			s.acct.keep("up1", &upv1.SessionStatsReport{Counters: counters(uint64(i)), UpLocalTimeNs: uint64(now.UnixNano())}, now)
			p.sessions[SessionID(key)] = s
		}
		if err := comp.AddProviders(p.StateProvider()); err != nil {
			t.Fatal(err)
		}
		var tree *config.Tree
		var val any
		var raw []byte
		stage := func(name string, fn func()) {
			runtime.GC()
			var a, b, c runtime.MemStats
			runtime.ReadMemStats(&a)
			start := time.Now()
			fn()
			took := time.Since(start)
			runtime.ReadMemStats(&b)
			runtime.GC()
			runtime.ReadMemStats(&c)
			t.Logf("%6d rows  %-22s %8.0f ms  allocated %7.1f MiB  held after %7.1f MiB  gc cycles %d",
				rows, name, float64(took.Microseconds())/1000, float64(b.TotalAlloc-a.TotalAlloc)/(1<<20),
				(float64(c.HeapAlloc)-float64(a.HeapAlloc))/(1<<20), b.NumGC-a.NumGC)
		}
		stage("fill the tree", func() {
			var err error
			if tree, err = comp.State(context.Background(), nil, []config.Path{SubscribersPath}); err != nil {
				t.Fatal(err)
			}
		})
		stage("encode to a value", func() {
			var err error
			if val, err = tree.EncodeStateJSON(SubscribersPath, false, false); err != nil {
				t.Fatal(err)
			}
		})
		stage("marshal the value", func() {
			var err error
			if raw, err = json.Marshal(val); err != nil {
				t.Fatal(err)
			}
		})
		t.Logf("%6d rows  the answer is %.2f MB", rows, float64(len(raw))/1e6)
		runtime.KeepAlive(tree)
		runtime.KeepAlive(val)
		tree, val, raw = nil, nil, nil
		// The same list as the mi service's Rows reads it: the entries
		// listed, then a page of them filled, encoded and marshalled
		// at a time, nothing of a page kept for the next.
		list := append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "subscriber"})
		paged := func(limit int) func() {
			return func() {
				entries, ok := comp.Entries(list)
				if !ok || len(entries) != rows {
					t.Fatalf("%d entries listed, %v", len(entries), ok)
				}
				for sent := 0; len(entries) > 0 && (limit == 0 || sent < limit); {
					n := min(500, len(entries))
					prefixes := make([]config.Path, n)
					for i, id := range entries[:n] {
						prefixes[i] = SubscriberEntry(id)
					}
					page, ok := comp.Rows(context.Background(), list, entries[:n])
					if !ok || len(page) != n || len(prefixes) != n {
						t.Fatalf("a page of %d rows, %v", len(page), ok)
					}
					if _, err := json.Marshal(page); err != nil {
						t.Fatal(err)
					}
					entries, sent = entries[n:], sent+n
				}
			}
		}
		stage("list the entries", func() {
			if entries, ok := comp.Entries(list); !ok || len(entries) != rows {
				t.Fatalf("%d entries listed, %v", len(entries), ok)
			}
		})
		stage("paged, the first 1000", paged(1000))
		stage("paged, every row", paged(0))
	}
}
