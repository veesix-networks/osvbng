// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// osvbng #1110: the core writes a subscriber's leaves as cells from
// its record, with no object between, and that is what a table of the
// list prints. Every leaf directly under an entry's state is one it
// answers so, and for every kind of record it holds (a session, an
// admission in flight, an ending whose Stop is pending) the cells are
// what the entry's object says: the same read made through the
// entries, which a column the core does not answer forces, gives the
// same text.
func TestTheCoresCellsAreItsEntries(t *testing.T) {
	sr := newStateRig(t)
	sr.online(t, "ac-1", key1, AuthResult{Username: "alice"})
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	keyG := "ac-g/02:00:00:00:00:09"
	if _, err := sr.fe.fctx.Admit(keyG, "02:00:00:00:00:09", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	keyT := "ac-timed/02:00:00:00:00:02"
	sr.online(t, "ac-timed", keyT, AuthResult{Username: "bob"})
	if err := sr.p.Terminate(keyT, userRequest); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list := append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "subscriber"})
	keys, ok := sr.comp.Entries(list)
	if !ok || len(keys) != 3 {
		t.Fatalf("entries %v %v", keys, ok)
	}
	keys = append(keys, "sess-no-such")

	cols, err := sr.comp.CellColumns(list, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Every leaf under state is the core's to answer as a cell.
	answered := sr.p.StateProvider().(config.CellProvider).CellLeaves(list)
	for _, col := range cols[1:] {
		found := false
		for _, name := range answered {
			found = found || name == col.Name
		}
		if !found {
			t.Errorf("the leaf %s is not answered as a cell", col.Name)
		}
	}
	if len(answered) != len(cols)-1 {
		t.Errorf("%d leaves answered as cells, the list has %d: %v", len(answered), len(cols)-1, answered)
	}
	if sr.p.StateProvider().(config.CellProvider).CellLeaves(SubscribersPath) != nil {
		t.Error("the container above the list has cells")
	}

	cells, rows, read := sr.comp.Cells(ctx, list, keys, config.CellsRead{Columns: cols, Where: -1}, nil)
	if rows != 3 || read != len(keys) {
		t.Fatalf("%d rows, %d keys read:\n%s", rows, read, cells)
	}
	// The same through the entries: a counter is no cell of the core's.
	more, err := sr.comp.CellColumns(list, []string{"counters/in-octets"})
	if err != nil {
		t.Fatal(err)
	}
	through, n, _ := sr.comp.Cells(ctx, list, keys, config.CellsRead{Columns: append(cols[:len(cols):len(cols)], more[0]), Where: -1, Show: len(cols)}, nil)
	if n != 3 || string(through) != string(cells) {
		t.Fatalf("as cells\n%s\nthrough the entries\n%s", cells, through)
	}
	for _, want := range []string{"\tESTABLISHED\t", "\tADMITTING\t", "\tTERMINATING\t", "alice", "bob", "ac-g"} {
		if !strings.Contains(string(cells), want) {
			t.Errorf("no %q in\n%s", want, cells)
		}
	}
	// A reader that has what it wants stops the read.
	first, rows, read := sr.comp.Cells(ctx, list, keys, config.CellsRead{Columns: cols, Where: -1, Limit: 1}, nil)
	if rows != 1 || read != 1 || !strings.HasPrefix(string(cells), string(first)) {
		t.Fatalf("a limit of one: %d rows, %d keys read: %s", rows, read, first)
	}
	// An entry that went between the listing and its turn is no row.
	sr.p.mu.Lock()
	gone := recordRef{id: "sess-x", acctID: "no-such-acct"}
	var row config.CellRow
	row.Reset(len(answered))
	places := cellLeafPlaces(answered)
	if sr.p.cells(gone, nil, sr.p.view(), true, places, &row) {
		t.Error("an ending that is gone has cells")
	}
	if sr.p.cells(recordRef{id: "sess-y", key: "no-such-key"}, nil, sr.p.view(), true, places, &row) {
		t.Error("an admission that is gone has cells")
	}
	sr.p.mu.Unlock()
	// A subscriber back before its last session's Stop is answered is
	// one entry, the session's.
	sr.online(t, "ac-timed", keyT, AuthResult{Username: "bob"})
	if again, _ := sr.comp.Entries(list); len(again) != 3 {
		t.Fatalf("entries with a session and its ending: %v", again)
	}
	cells, rows, _ = sr.comp.Cells(ctx, list, []string{SessionID(keyT)}, config.CellsRead{Columns: cols, Where: -1}, nil)
	if rows != 1 || !strings.Contains(string(cells), "\tESTABLISHED\t") {
		t.Fatalf("the session of a subscriber that came back: %s", cells)
	}
}
