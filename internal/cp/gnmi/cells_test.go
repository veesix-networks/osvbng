// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// cellsOf runs one Rows for cells and returns the header, each
// message's rows as lines, and how the last message ended.
func cellsOf(t *testing.T, mi miv1.ManagementServiceClient, req *miv1.RowsRequest) (header []string, pages [][]string, total uint64, more bool) {
	t.Helper()
	req.Cells = true
	stream, err := mi.Rows(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return header, pages, total, more
		}
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		if len(msg.GetTable()) > 0 {
			lines = strings.Split(strings.TrimSuffix(string(msg.GetTable()), "\n"), "\n")
		}
		header, pages, total, more = msg.GetHeader(), append(pages, lines), msg.GetTotal(), msg.GetMore()
	}
}

func lines(pages [][]string) []string {
	var out []string
	for _, p := range pages {
		out = append(out, p...)
	}
	return out
}

// osvbng #1110: a Rows that asks for cells answers a list its
// provider pages as the text of its table, a message of cellsPage
// entries at a time with the header on each: the list's own columns
// or the ones named, every row or the first of them, kept by a
// column the table prints or one it does not.
func TestRowsAsCells(t *testing.T) {
	r := newStateRig(t)
	r.mem.remove("a")
	if err := r.comp.AddProviders(itemLister{m: r.mem, gone: "i-0700x"}); err != nil {
		t.Fatal(err)
	}
	// A list with nothing but an entry that went: the header alone.
	header, pages, total, more := cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList})
	if fmt.Sprint(header) != "[id up]" || len(pages) != 1 || len(pages[0]) != 0 || total != 1 || more {
		t.Fatalf("an empty list: %v %v total %d more %t", header, pages, total, more)
	}
	const n = 2*cellsPage + 300
	for i := 0; i < n; i++ {
		r.mem.set(fmt.Sprintf("i-%04d", i), item{up: i%2 == 0, pkts: uint64(i)})
	}
	header, pages, total, more = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList})
	all := lines(pages)
	// The message that listed the entry that went is one row short.
	if len(pages) != 3 || len(pages[0]) != cellsPage-1 || len(all) != n || total != n+1 || more {
		t.Fatalf("%d messages, the first of %d rows, %d rows of %d, more %t", len(pages), len(pages[0]), len(all), total, more)
	}
	if all[0] != "i-0000\ttrue" || all[1] != "i-0001\tfalse" || all[n-1] != fmt.Sprintf("i-%04d\tfalse", n-1) {
		t.Fatalf("rows %q %q %q", all[0], all[1], all[n-1])
	}
	// Columns named, one of them below state.
	header, pages, _, _ = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Columns: []string{"counters/pkts", "id"}, Limit: 3})
	if got := lines(pages); fmt.Sprint(header) != "[counters/pkts id]" || fmt.Sprint(got) != "[0\ti-0000 1\ti-0001 2\ti-0002]" {
		t.Fatalf("named columns: %v %v", header, got)
	}
	// The limit: inside a message with rows left, and at the list's end.
	if _, pages, total, more = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Limit: cellsPage + 7}); len(lines(pages)) != cellsPage+7 || !more || total != n+1 {
		t.Fatalf("a limit inside a message: %d rows, more %t", len(lines(pages)), more)
	}
	if _, pages, _, more = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Limit: n}); len(lines(pages)) != n || more {
		t.Fatalf("a limit of the whole list: %d rows, more %t", len(lines(pages)), more)
	}
	// Kept by a column the table prints, and by one it does not.
	_, pages, _, more = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereColumn: "up", WhereValue: "true", Limit: 4})
	if got := lines(pages); fmt.Sprint(got) != "[i-0000\ttrue i-0002\ttrue i-0004\ttrue i-0006\ttrue]" || !more {
		t.Fatalf("kept by up: %v more %t", got, more)
	}
	header, pages, _, more = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereColumn: "counters/pkts", WhereValue: "429", WherePrefix: true})
	if got := lines(pages); fmt.Sprint(header) != "[id up]" || fmt.Sprint(got) != "[i-0429\tfalse i-4290\ttrue i-4291\tfalse i-4292\ttrue i-4293\tfalse i-4294\ttrue i-4295\tfalse i-4296\ttrue i-4297\tfalse i-4298\ttrue i-4299\tfalse]" || more {
		t.Fatalf("kept by a counter's digits: %v %v more %t", header, got, more)
	}
	if _, pages, _, _ = cellsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereColumn: "id", WhereValue: "no-such"}); len(pages) != 1 || len(pages[0]) != 0 {
		t.Fatalf("kept by nothing: %v", pages)
	}
}

// pagedCells is a cell source whose every page is its first key and
// how many it was asked for, rendered slower for the earlier pages so
// later ones finish first.
type pagedCells struct {
	cellSource
	calls atomic.Int64
}

func (p *pagedCells) Cells(_ context.Context, _ config.Path, keys []string, _ config.CellsRead, dst []byte) ([]byte, int, int) {
	p.calls.Add(1)
	if len(keys) == 0 {
		return dst, 0, 0
	}
	var n int
	fmt.Sscanf(keys[0], "k-%d", &n)
	for spin := 0; spin < (200-n/cellsPage)*50; spin++ {
		runtime.Gosched()
	}
	if n == 3*cellsPage {
		// A page with no row kept is no message.
		return dst, 0, len(keys)
	}
	return fmt.Appendf(dst, "%s %d\n", keys[0], len(keys)), 1, len(keys)
}

// osvbng #1110: the pages of a read of every row are rendered at once
// and sent in the list's order, each page whole; the last is sent
// even with no row; a send that fails ends the read and its readers,
// with no more than the bound rendered past what was sent.
func TestCellsOfEveryRowAreSentInOrder(t *testing.T) {
	const pages = 200
	keys := make([]string, pages*cellsPage-17)
	for i := range keys {
		keys[i] = fmt.Sprintf("k-%d", i)
	}
	src := &pagedCells{}
	var got []string
	err := cellsOfEvery(context.Background(), src, nil, keys, config.CellsRead{}, func(table []byte) error {
		got = append(got, string(table))
		return nil
	})
	if err != nil || len(got) != pages-1 || src.calls.Load() != pages {
		t.Fatalf("%v: %d messages of %d pages read", err, len(got), src.calls.Load())
	}
	for i, at := 0, 0; i < len(got); i, at = i+1, at+1 {
		if at == 3 {
			at++
		}
		want := fmt.Sprintf("k-%d %d\n", at*cellsPage, min(cellsPage, len(keys)-at*cellsPage))
		if got[i] != want {
			t.Fatalf("message %d is %q, want %q", i, got[i], want)
		}
	}
	// No entry: one message, which ends the table.
	got = nil
	if err := cellsOfEvery(context.Background(), &pagedCells{}, nil, nil, config.CellsRead{}, func(table []byte) error {
		got = append(got, string(table))
		return nil
	}); err != nil || len(got) != 1 || got[0] != "" {
		t.Fatalf("an empty list: %v %q", err, got)
	}
	// A reader that refuses the first message.
	src = &pagedCells{}
	gone := errors.New("gone")
	if err := cellsOfEvery(context.Background(), src, nil, keys, config.CellsRead{}, func([]byte) error { return gone }); err != gone {
		t.Fatalf("a send that failed: %v", err)
	}
	if n := src.calls.Load(); n > 1+2*cellsWorkers+cellsWorkers {
		t.Fatalf("%d pages were read for a reader that took none", n)
	}
	// The same of a read of a count of rows, which stops at the page
	// it could not send.
	src = &pagedCells{}
	if err := cellsUpTo(context.Background(), src, nil, keys, config.CellsRead{}, 3, func([]byte, bool) error { return gone }); err != gone || src.calls.Load() != 1 {
		t.Fatalf("a send that failed: %v after %d pages", err, src.calls.Load())
	}
}

// What a Rows for cells refuses: a list no provider pages, which is
// read as entries (FAILED_PRECONDITION, so a reader falls back), and
// a column or a filter's column the list has no leaf for.
func TestRowsAsCellsRefusals(t *testing.T) {
	r := newStateRig(t)
	refused := func(req *miv1.RowsRequest) error {
		req.Cells = true
		stream, err := r.mi.Rows(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = stream.Recv()
		return err
	}
	if err := refused(&miv1.RowsRequest{Path: itemList}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "is not a list read as cells") {
		t.Fatalf("a list no provider pages: %v", err)
	}
	if err := r.comp.AddProviders(itemLister{m: r.mem}); err != nil {
		t.Fatal(err)
	}
	if err := refused(&miv1.RowsRequest{Path: itemList, Columns: []string{"id", "no-such"}}); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "column no-such is not a leaf of item") {
		t.Fatalf("a column the list lacks: %v", err)
	}
	if err := refused(&miv1.RowsRequest{Path: itemList, WhereColumn: "counters"}); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "column counters is not a leaf of item") {
		t.Fatalf("a filter's column the list lacks: %v", err)
	}
	if err := refused(&miv1.RowsRequest{Path: "/inventory/items"}); code(err) != codes.InvalidArgument {
		t.Fatalf("a container: %v", err)
	}
	// A reader that goes away ends the read.
	for i := 0; i < 12*cellsPage; i++ {
		r.mem.set(fmt.Sprintf("i-%06d", i), item{})
	}
	// Of every row, whose pages are rendered at once, and of a count
	// of them, which are rendered in turn.
	for _, limit := range []uint32{0, 12 * cellsPage} {
		ctx, cancel := context.WithCancel(context.Background())
		stream, err := r.mi.Rows(ctx, &miv1.RowsRequest{Path: itemList, Cells: true, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		cancel()
		for err == nil {
			_, err = stream.Recv()
		}
		if code(err) != codes.Canceled {
			t.Fatalf("a reader that went, limit %d: %v", limit, err)
		}
	}
	// An instance that serves no state reads no list as cells.
	a := newRig(t, nil)
	s, err := a.mi.Rows(context.Background(), &miv1.RowsRequest{Path: "/ports/port", Cells: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); code(err) != codes.FailedPrecondition {
		t.Fatalf("no state served: %v", err)
	}
}
