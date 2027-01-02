// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// subscriberColumns is the CP's own columns for the subscriber list in
// the fake: the key, then the leaves of state a table of it prints.
var subscriberColumns = []string{"id", "access-protocol", "status", "circuit", "resilience-group", "forwarding-member", "mac-address", "username", "subscriber-profile", "aaa-policy", "service-profile", "ipv4-address", "established-at"}

// cellsReply is the fake CP's read of cells (internal/cp/gnmi
// cells.go): the subscriber list its Get answers, each row the text
// of the columns asked for, kept and bounded as the CP does it. Any
// other list, and a fake without cells, is not read so.
func (f *fake) cellsReply(req *miv1.RowsRequest, stream grpc.ServerStreamingServer[miv1.RowsResponse]) error {
	f.mu.Lock()
	on, size, fail := f.cells, f.rowsPage, f.cellsFail
	f.cellReqs = append(f.cellReqs, req)
	f.mu.Unlock()
	if !on || req.GetPath() != subscriberList {
		return status.Errorf(codes.FailedPrecondition, "%s is not a list read as cells", req.GetPath())
	}
	if size == 0 {
		size = 500
	}
	cols := req.GetColumns()
	if len(cols) == 0 {
		cols = subscriberColumns
	}
	p, _ := config.ParsePath(req.GetPath())
	var all []any
	resp, err := f.Get(stream.Context(), &gpb.GetRequest{Path: []*gpb.Path{toGNMI(p)}, Type: gpb.GetRequest_STATE, Encoding: gpb.Encoding_JSON})
	switch {
	case status.Code(err) == codes.NotFound:
	case err != nil:
		return err
	default:
		v, _ := decode(resp.GetNotification()[0].GetUpdate()[0].GetVal())
		all, _ = v.([]any)
	}
	cell := func(en any, name string) string {
		v := en
		if name != "id" {
			v = en.(map[string]any)["state"]
		}
		for _, part := range strings.Split(name, "/") {
			m, _ := v.(map[string]any)
			v = m[part]
		}
		return config.CellText(v, strings.HasSuffix(name, "-at"))
	}
	var lines [][]byte
	for _, en := range all {
		if by := req.GetWhereColumn(); by != "" {
			got := cell(en, by)
			if (req.GetWherePrefix() && !strings.HasPrefix(got, req.GetWhereValue())) || (!req.GetWherePrefix() && got != req.GetWhereValue()) {
				continue
			}
		}
		var line []byte
		for i, name := range cols {
			if i > 0 {
				line = append(line, '\t')
			}
			line = config.AppendCell(line, cell(en, name))
		}
		lines = append(lines, append(line, '\n'))
	}
	more := false
	if n := int(req.GetLimit()); n > 0 && len(lines) > n {
		lines, more = lines[:n], true
	}
	for first := true; first || len(lines) > 0; first = false {
		var table []byte
		n := min(size, len(lines))
		for _, l := range lines[:n] {
			table = append(table, l...)
		}
		lines = lines[n:]
		if err := stream.Send(&miv1.RowsResponse{Header: cols, Table: table, Total: uint64(len(all)), More: more && len(lines) == 0}); err != nil {
			return err
		}
		if fail {
			return status.Error(codes.Unavailable, "the CP is going away")
		}
	}
	return nil
}

// osvbng #1110: a show of a list the CP sends as cells prints what
// the show of its entries prints, character for character, for the
// view and for the path, bounded and whole and narrowed; and it is
// answered without a Get or a read of entries.
func TestAShowAsCellsIsTheShowOfItsEntries(t *testing.T) {
	with(t, subscriberList, many(showRows+5))
	slow, fast := &fake{}, &fake{cells: true, rowsPage: 300}
	slowAddr, fastAddr := serve(t, slow, nil), serve(t, fast, nil)
	for _, args := range [][]string{
		{"show", "subscribers"},
		{"show", "subscribers", "-all"},
		{"show", subscriberList},
		{"show", subscriberList, "-all"},
		{"show", "subscribers", "-where", "circuit", "olt2-ac-9"},
		{"show", "subscribers", "-where", "circuit", "olt1*"},
		{"show", "-where", "id", "s-00*", subscriberList, "-all"},
		{"show", "subscribers", "-where", "access-protocol", "PPPOE"},
	} {
		want, errw, code := run(t, context.Background(), append([]string{"-addr", slowAddr}, args...)...)
		if code != 0 {
			t.Fatalf("%v as entries: exit %d, %s", args, code, errw)
		}
		got, errw, code := run(t, context.Background(), append([]string{"-addr", fastAddr}, args...)...)
		if code != 0 {
			t.Fatalf("%v as cells: exit %d, %s", args, code, errw)
		}
		if got != want {
			t.Fatalf("%v as cells\n%.600s\nand as entries\n%.600s", args, got, want)
		}
	}
	if len(fast.gets) != 8 || len(fast.rowsReqs) != 0 {
		// The fake's own read of its answer for each; the CLI made none.
		t.Fatalf("%d Gets and %d reads of entries reached the CP", len(fast.gets), len(fast.rowsReqs))
	}
	first, narrowed := fast.cellReqs[0], fast.cellReqs[5]
	if first.GetPath() != subscriberList || first.GetLimit() != showRows || len(first.GetColumns()) != 10 || first.GetColumns()[0] != "id" {
		t.Fatalf("the CP was asked %v", first)
	}
	if len(fast.cellReqs[2].GetColumns()) != 0 || fast.cellReqs[1].GetLimit() != 0 {
		t.Fatalf("a path asks for the CP's own columns, -all for every row: %v %v", fast.cellReqs[2], fast.cellReqs[1])
	}
	if narrowed.GetWhereColumn() != "circuit" || narrowed.GetWhereValue() != "olt1" || !narrowed.GetWherePrefix() {
		t.Fatalf("the CP was asked %v", narrowed)
	}
}

// The schema is not loaded for a show the CP answers as cells, and is
// for everything else: a show by words, a view of several tables, a
// view read twice, a tree, and a list the CP does not send as cells.
func TestAShowAsCellsLoadsNoSchema(t *testing.T) {
	f := &fake{cells: true}
	addr := serve(t, f, nil)
	s := builtinSchema(t)
	loads := 0
	load := func() (*config.Schema, error) { loads++; return s, nil }
	run := func(args ...string) int {
		var out, errw strings.Builder
		return Run(context.Background(), load, append([]string{"-addr", addr}, args...), &out, &errw)
	}
	for _, args := range [][]string{{"show", "subscribers"}, {"show", subscriberList, "-all"}, {"show"}, {"help"}} {
		if code := run(args...); code != 0 || loads != 0 {
			t.Fatalf("%v: exit %d, the schema loaded %d times", args, code, loads)
		}
	}
	for i, args := range [][]string{
		{"show", "subscriber-management", "subscribers", "subscriber"},
		{"show", "pools"},
		{"show", "subscribers", "-over", "1ms"},
		{"show", "/system/state"},
		{"show", "srg"},
	} {
		if code := run(args...); code != 0 || loads != i+1 {
			t.Fatalf("%v: exit %d, the schema loaded %d times", args, code, loads)
		}
		// By words the list is the same list: read as cells all the
		// same, once the words are a path, and never as entries.
		if i == 0 && (len(f.rowsReqs) != 0 || len(f.cellReqs) != 3 || f.cellReqs[2].GetPath() != subscriberList) {
			t.Fatalf("the list by its words: %d reads of entries, cells asked %v", len(f.rowsReqs), f.cellReqs)
		}
	}
}

// What a read of cells that goes wrong is: a CP that cannot be dialled
// and one that refuses the read leave the show to its other path and
// its words; a stream that fails after a page, and a table that cannot
// be written, are the command's error.
func TestAShowAsCellsThatFails(t *testing.T) {
	with(t, subscriberList, many(40))
	f := &fake{cells: true, rowsPage: 10, cellsFail: true}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers")
	if code != 1 || !strings.Contains(errw, "the CP is going away") || strings.Count(out, "\n") != 11 {
		t.Fatalf("a stream that failed: exit %d, %q, %d lines", code, errw, strings.Count(out, "\n"))
	}
	var errb strings.Builder
	f = &fake{cells: true}
	if code := Run(context.Background(), loaded(builtinSchema(t)), []string{"-addr", serve(t, f, nil), "show", "subscribers"}, closedPipe{}, &errb); code != 1 || !strings.Contains(errb.String(), "the pipe is closed") {
		t.Fatalf("a table that cannot be written: exit %d, %q", code, errb.String())
	}
	if _, errw, code := run(t, context.Background(), "-addr", "127.0.0.1:1", "show", "subscribers"); code != 1 || errw == "" {
		t.Fatalf("a CP that cannot be reached: exit %d, %q", code, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", "not an address", "show", "subscribers"); code != 1 || !strings.Contains(errw, "address") {
		t.Fatalf("an address that is none: exit %d, %q", code, errw)
	}
	// A refusal of the read of cells is not the show's: the column the
	// list has no leaf for is named by the show with the schema.
	f = &fake{cells: true}
	if _, errw, code := run(t, context.Background(), "-addr", serve(t, f, nil), "show", "/nosuch"); code != 1 || !strings.Contains(errw, "names nothing in the schema") {
		t.Fatalf("a path the schema lacks: exit %d, %q", code, errw)
	}
}

// A cell holds what its text holds: a tab, a newline and a backslash
// inside one reach the table as they are, and a column is as wide as
// its widest cell of the first page.
func TestCellsAreLaidOutAsTheyWereWritten(t *testing.T) {
	var out strings.Builder
	p := cellPrinter{w: &out}
	var table []byte
	for _, row := range [][]string{{"a", "tab\there", "x"}, {"long id", "back\\slash and\nnewline", "-"}, {"caf\u00e9", "\u00fcber", "z"}} {
		for i, cell := range row {
			if i > 0 {
				table = append(table, '\t')
			}
			table = config.AppendCell(table, cell)
		}
		table = append(table, '\n')
	}
	if err := p.page([]string{"id", "text", "last"}, table); err != nil {
		t.Fatal(err)
	}
	// A second page keeps the first's widths and needs no header.
	if err := p.page([]string{"id", "text", "last"}, []byte("b\ta cell wider than the first page's column was\ty\n")); err != nil {
		t.Fatal(err)
	}
	// The text column is as wide as its widest cell of the first page,
	// the 22 characters of the second row's.
	want := "id       text                    last\n" +
		"a        tab\there                x\n" +
		"long id  back\\slash and\nnewline  -\n" +
		// A character of several bytes is one column wide.
		"caf\u00e9     \u00fcber                    z\n" +
		"b        a cell wider than the first page's column was  y\n"
	if out.String() != want || p.rows != 4 {
		t.Fatalf("%d rows:\n%q\nwant\n%q", p.rows, out.String(), want)
	}
	if err := (&cellPrinter{w: closedPipe{}}).page([]string{"id"}, nil); err == nil {
		t.Fatal("a closed pipe took a header")
	}
}
