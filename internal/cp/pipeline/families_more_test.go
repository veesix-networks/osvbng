// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// flakyJournal refuses appends when told to, over the real journal.
type flakyJournal struct {
	*journal.Journal
	fail bool
}

func (f *flakyJournal) Append(rec *journalv1.Record) (uint64, error) {
	if f.fail {
		return 0, errors.New("disk full")
	}
	return f.Journal.Append(rec)
}

// Sessions lists a frontend's installed sessions sorted by key; a
// Commit that must rewrite the context and a narrow that must refresh
// it report the journal's refusal (RS-2: nothing announced that the
// journal does not hold).
func TestSessionsListAndContextRewriteRefusals(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	flaky := &flakyJournal{Journal: j}
	redis := miniredis.RunT(t)
	r := &rig{store: &stubStore{}, alloc: &stubAllocator{bound: map[string]Binding{}}, auth: &captureAuth{}, fe: &captureFrontend{}, j: j, ds: start(t), now: t0}
	locker := lock.New(redis.Addr(), "shard-test")
	locker.Acquire = 100 * time.Millisecond
	t.Cleanup(func() { locker.Close() })
	r.p = New(slog.Default(), r.store, stubInjector{}, r.ds, flaky, locker, r.auth, r.alloc, r.fe)
	r.p.now = func() time.Time { return r.now }
	f := r.frame("ac-1")
	for _, key := range []string{"ac-1/bb", "ac-1/aa"} {
		adm, _ := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{})
		if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
			t.Fatal(err)
		}
	}
	s := r.p.Sessions("IPOE")
	if len(s) != 2 || s[0].Key != "ac-1/aa" || s[1].Key != "ac-1/bb" || s[0].Circuit != "ac-1" {
		t.Fatalf("sessions %+v", s)
	}
	if len(r.p.Sessions("PPPOE")) != 0 {
		t.Fatal("another protocol's sessions listed")
	}
	// The journal refuses: a family joining (the fill changes the
	// evidence) and a narrow (the addresses change) both fail by name.
	flaky.fail = true
	adm := &Admission{SubscriberKey: "ac-1/aa", ClientMAC: "02:00:00:00:00:01", Circuit: "ac-1"}
	joined := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NA: &Lease6{Address: net.ParseIP("2001:db8:1::10"), Bound: true}}
	err = f.Commit(adm, joined, func(sc *journalv1.SessionContext) {
		sc.AccessProtocol = "IPOE"
		sc.Dhcpv6 = &journalv1.Dhcpv6Evidence{Duid: "x"}
	})
	if err == nil {
		t.Fatal("a refused context rewrite succeeded")
	}
	// RS-2: the record in memory is still the journal's, so the
	// retransmission finds the change to write (vbng #601).
	if sc, _ := f.Context("ac-1/aa"); sc.GetDhcpv6() != nil || sc.GetIpv6Address() != "" {
		t.Fatalf("a refused rewrite moved the record in memory: %+v", sc)
	}
	r.alloc.bound["ac-1/aa"] = Binding{Address: net.IPv4(10, 1, 1, 11), Bound: true}
	if _, err := f.Reinstall("ac-1/aa", journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err == nil {
		t.Fatal("a refused context refresh succeeded")
	}
}
