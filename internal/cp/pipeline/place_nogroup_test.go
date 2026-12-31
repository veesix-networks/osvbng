// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// ADR 0149, #1072: a configuration stored before the rule, with a
// circuit on a port no group lists, is what a control plane updated
// over it starts on. That circuit's subscribers are answered nothing:
// the frame is refused at Place, before any reply, with the circuit
// named, and counted place-refused; an admission that was not placed
// first is refused the same way and holds nothing pending. The
// datastore here has no verifier, as the release that took the
// configuration had not.
func TestACircuitStoredOnAPortInNoGroupIsAnsweredNothing(t *testing.T) {
	ds, err := config.Open(slog.Default(), start(t).Schema(), config.DatastoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	commit(t, ds, document)
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/resilience-groups"))
	}); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	r := rigOver(t, ds, j, miniredis.RunT(t).Addr())
	inj := &recordingInjector{}
	r.p.injector = inj

	key := "ac-1/02:00:00:00:00:01"
	err = r.frame("ac-1").Place(key, "")
	if !errors.Is(err, ErrNoGroup) || !strings.Contains(err.Error(), "circuit ac-1: its port is in no resilience-group") {
		t.Fatalf("place: %v", err)
	}
	if _, err := r.frame("ac-1").Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{}); !errors.Is(err, ErrNoGroup) {
		t.Fatalf("admit: %v", err)
	}
	if n := r.p.counted()["place-refused"]; n != 2 {
		t.Fatalf("place-refused %d, want 2", n)
	}
	if pend := r.pendingGroups(); len(pend) != 0 || len(inj.frames) != 0 {
		t.Fatalf("pending %v, %d frames sent", pend, len(inj.frames))
	}
}
