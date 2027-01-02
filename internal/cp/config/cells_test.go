// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// cellItems holds the test module's items and renders them both ways:
// as objects for an assembly or a page of rows, and, when cells is
// set, the leaf up as a cell.
type cellItems struct {
	itemsProvider
	up    map[string]bool
	cells bool
	// digits answers up as a number, as a provider of a counter would.
	digits bool
}

func (p *cellItems) CellLeaves(list Path) []string {
	if !p.cells || list.String() != "/inventory/items/item" {
		return nil
	}
	return []string{"up"}
}

func (p *cellItems) Cells(_ Path, keys []string, leaves []string, row *CellRow, emit func(string) bool) {
	for _, id := range keys {
		up, ok := p.up[id]
		if !ok {
			continue
		}
		row.Reset(len(leaves))
		for i, name := range leaves {
			switch {
			case name == "up" && p.digits:
				row.Uint(i, uint64(len(id)))
			case name == "up":
				row.String(i, fmt.Sprint(up))
			}
		}
		if !emit(id) {
			return
		}
	}
}

func cellComponent(t *testing.T, cells bool) (*Component, []string) {
	t.Helper()
	c, err := New(slog.Default(), nil, ComponentOptions{Persistence: NewMemory(10)},
		Registration{Component: "ts", Modules: []Module{{Name: "ts", YANG: stateModule}}})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"a", "b", "c\twith a tab", "d", "gone", "e"}
	p := &cellItems{cells: cells, up: map[string]bool{"a": true, "b": false, "c\twith a tab": true, "d": true, "e": false}}
	p.ids = ids
	p.prefix = mustPath(t, "/inventory")
	p.fill = func(prefix Path, v *View) error {
		id := prefix[len(prefix)-1].Keys["id"]
		up, ok := p.up[id]
		if !ok {
			return nil
		}
		return v.Merge(item(id, Elem{Name: "state"}), map[string]any{"id": id, "up": up, "tags": []string{"t-" + id, "x"}, "counters": map[string]any{"pkts": uint64(len(id))}})
	}
	if err := c.AddProviders(p); err != nil {
		t.Fatal(err)
	}
	return c, ids
}

// osvbng #1110: a list's table as cells. The columns are the CLI's
// rule for a table; a row is a line of its cells' text; and a read a
// cell provider answers is what the same read through the entries'
// objects is, byte for byte, kept by a column and bounded alike.
func TestCellsAreTheEntriesText(t *testing.T) {
	fast, ids := cellComponent(t, true)
	slow, _ := cellComponent(t, false)
	ctx := context.Background()
	list := mustPath(t, "/inventory/items/item")

	cols, err := fast.CellColumns(list, nil)
	if err != nil {
		t.Fatal(err)
	}
	if names := fmt.Sprint(cols); names != "[{id [id] false} {up [state up] false} {tags [state tags] false}]" {
		t.Fatalf("the list's own columns: %s", names)
	}
	named, err := fast.CellColumns(list, []string{"up", "id", "counters/pkts"})
	if err != nil || fmt.Sprint(named) != "[{up [state up] false} {id [id] false} {counters/pkts [state counters pkts] false}]" {
		t.Fatalf("named columns: %v %v", named, err)
	}
	for _, bad := range []string{"no-such", "counters", "counters/no-such/deeper"} {
		if _, err := fast.CellColumns(list, []string{bad}); err == nil || !strings.Contains(err.Error(), "column "+bad+" is not a leaf of item") {
			t.Fatalf("column %s: %v", bad, err)
		}
	}
	if _, err := fast.CellColumns(mustPath(t, "/inventory/state"), nil); err == nil {
		t.Fatal("a container has columns")
	}

	idUp, _ := fast.CellColumns(list, []string{"id", "up"})
	whole, rows, read := fast.Cells(ctx, list, ids, CellsRead{Columns: idUp, Where: -1}, []byte("kept:"))
	if want := "kept:a\ttrue\nb\tfalse\nc\\twith a tab\ttrue\nd\ttrue\ne\tfalse\n"; string(whole) != want || rows != 5 || read != len(ids) {
		t.Fatalf("%d rows of %d keys read:\n%q\nwant\n%q", rows, read, whole, want)
	}
	// Each read both ways: by the cell provider, and through the
	// entries where a column is one it does not answer.
	upOnly, _ := fast.CellColumns(list, []string{"up"})
	for name, rd := range map[string]CellsRead{
		"every row":                 {Columns: idUp, Where: -1},
		"kept by a column":          {Columns: idUp, Where: 1, Value: "true"},
		"kept by how it begins":     {Columns: idUp, Where: 0, Value: "c", Prefix: true},
		"kept by nothing":           {Columns: idUp, Where: 1, Value: "perhaps"},
		"the first two":             {Columns: idUp, Where: -1, Limit: 2},
		"the first two kept":        {Columns: idUp, Where: 1, Value: "true", Limit: 2},
		"kept by a column unshown":  {Columns: append(upOnly[:1:1], idUp[0]), Where: 1, Value: "d", Show: 1},
		"a limit the list does not": {Columns: idUp, Where: -1, Limit: 50},
	} {
		a, an, ar := fast.Cells(ctx, list, ids, rd, nil)
		b, bn, br := slow.Cells(ctx, list, ids, rd, nil)
		if string(a) != string(b) || an != bn {
			t.Errorf("%s: as cells %d rows\n%q\nthrough the entries %d rows\n%q", name, an, a, bn, b)
		}
		if rd.Limit == 0 && (ar != len(ids) || br != len(ids)) {
			t.Errorf("%s: %d and %d keys read of %d", name, ar, br, len(ids))
		}
		if rd.Limit == 2 && rd.Where < 0 && (ar != 2 || br != 2 || an != 2) {
			t.Errorf("%s: %d rows, %d and %d keys read", name, an, ar, br)
		}
	}
	if out, n, _ := fast.Cells(ctx, list, ids, CellsRead{Columns: append(upOnly[:1:1], idUp[0]), Where: 1, Value: "d", Show: 1}, nil); string(out) != "true\n" || n != 1 {
		t.Fatalf("kept by a column unshown: %d rows, %q", n, out)
	}
	// A column no cell provider answers: the leaf-list and a counter
	// out of the entries, with the absent ones.
	mixed, _ := fast.CellColumns(list, []string{"id", "tags", "counters/pkts", "up"})
	out, n, _ := fast.Cells(ctx, list, []string{"a", "gone", "b"}, CellsRead{Columns: mixed, Where: -1}, nil)
	if string(out) != "a\tt-a,x\t1\ttrue\nb\tt-b,x\t1\tfalse\n" || n != 2 {
		t.Fatalf("through the entries: %d rows, %q", n, out)
	}
	// A number a provider hands over that is no instant is its digits.
	for _, sp := range fast.providers {
		if p, ok := sp.(*cellItems); ok {
			p.digits = true
		}
	}
	if out, _, _ := fast.Cells(ctx, list, []string{"a", "d"}, CellsRead{Columns: idUp, Where: -1}, nil); string(out) != "a\t1\nd\t1\n" {
		t.Fatalf("a number as a cell: %q", out)
	}
	// Not a list of state with one key: nothing is appended.
	if out, n, read := fast.Cells(ctx, mustPath(t, "/inventory/state"), ids, CellsRead{Columns: idUp, Where: -1}, []byte("x")); string(out) != "x" || n != 0 || read != len(ids) {
		t.Fatalf("a container as cells: %q %d %d", out, n, read)
	}
}

// A cell's text is the table's: CellText is what the CLI prints for a
// value of the state tree's JSON, and a cell written with AppendCell
// is read back whole whatever it holds.
func TestCellTextAndItsEscapes(t *testing.T) {
	for _, tc := range []struct {
		v     any
		stamp bool
		want  string
	}{
		{nil, false, "-"},
		{"", false, `""`},
		{"text", false, "text"},
		{json.Number("42"), false, "42"},
		{true, false, "true"},
		{uint64(7), false, "7"},
		{uint32(8), false, "8"},
		{int64(-9), false, "-9"},
		{-1, false, "-1"},
		{[]string{"a", "b"}, false, "a,b"},
		{[]string{}, false, "-"},
		{[]any{"a", json.Number("2")}, false, "a,2"},
		{[]any{}, false, "-"},
		{map[string]any{"k": "v"}, false, `{"k":"v"}`},
		{json.Number("1794139200000000000"), true, "2026-11-08T12:00:00Z"},
		{"1794139200000000001", true, "2026-11-08T12:00:00.000000001Z"},
		{uint64(1794139200000000000), true, "2026-11-08T12:00:00Z"},
		{"not a number", true, "not a number"},
		{nil, true, "-"},
	} {
		if got := CellText(tc.v, tc.stamp); got != tc.want {
			t.Errorf("CellText(%#v, %t) = %q, want %q", tc.v, tc.stamp, got, tc.want)
		}
	}
	for _, cell := range []string{"", "plain", "a\tb", "a\nb", `a\b`, "\\t is not a tab", "caf\u00e9\t\n\\", `trailing\`} {
		enc := AppendCell([]byte("x"), cell)[1:]
		if strings.ContainsAny(string(enc), "\t\n") {
			t.Errorf("%q was written with a tab or a newline in it: %q", cell, enc)
		}
		if got := string(ReadCell(enc)); got != cell {
			t.Errorf("%q came back %q through %q", cell, got, enc)
		}
	}
	if got := string(ReadCell([]byte(`a\`))); got != `a\` {
		t.Errorf("a backslash at the end: %q", got)
	}
}
