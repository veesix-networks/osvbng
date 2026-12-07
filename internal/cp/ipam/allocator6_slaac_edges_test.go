// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The SLAAC arm's edges (PP-99, PP-108; RS-2): a static prefix outside
// every pool on a profile that names no pool at all is refused by name
// (no instance to route it in, rule 8a); a journal that refuses the
// write fails the offer and the bind without a reservation left
// behind; releasing a SLAAC arm a key never held is a no-op.
func TestSlaacOfferAndBindEdges(t *testing.T) {
	r := newRig6(t)
	if err := commit(t, r.ds, labSLAAC); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, r.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "bare", "service-profile": "basic"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	flaky := &switchJournal{Journal: r.j}
	a := New(slog.Default(), r.ds, flaky)

	bare := req("ac-1/bare", "bare")
	bare.SLAACPrefix = cidr("2001:db8:9:9::/64")
	if _, err := a.OfferSLAAC(bare, hold); err == nil || !strings.Contains(err.Error(), "lies in no pool and no pool names the key's network instance") {
		t.Fatalf("a static prefix with no instance to route it in: %v", err)
	}

	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	if _, err := a.OfferSLAAC(req("ac-1/k1", "ppp"), hold); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("an offer the journal refused: %v", err)
	}
	if _, held := a.Lookup("ac-1/k1"); held {
		t.Fatal("a refused offer left a reservation")
	}
	flaky.fail = nil
	if _, err := a.OfferSLAAC(req("ac-1/k1", "ppp"), hold); err != nil {
		t.Fatal(err)
	}
	flaky.fail = &failingJournal{appendErr: errors.New("disk full"), deleteErr: errors.New("disk full")}
	if _, err := a.BindSLAAC("ac-1/k1"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("a bind the journal refused: %v", err)
	}
	if b, _ := a.Lookup("ac-1/k1"); b.SLAAC == nil || b.SLAAC.Bound {
		t.Fatalf("a refused bind changed the arm: %+v", b.SLAAC)
	}
	flaky.fail = nil

	// No SLAAC arm on the key: the release is a no-op and the IPv4 arm
	// it holds stays.
	if _, err := a.Offer(req("ac-1/k2", "ppp"), nil, hold); err != nil {
		t.Fatal(err)
	}
	a.ReleaseArm("ac-1/k2", pipeline.ArmSLAAC)
	if b, held := a.Lookup("ac-1/k2"); !held || b.Address == nil {
		t.Fatalf("releasing a SLAAC arm the key never held touched it: %+v %v", b, held)
	}
}
