// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"io"
	"strings"
	"unicode/utf8"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// A show of a list the CP pages is read as cells (osvbng #1110): the
// CP sends each row as the text of its columns and the CLI pads and
// prints it, a page as it arrives. Nothing of it needs the schema, so
// the show is tried before the schema is loaded, which is most of
// what the CLI does before any command (95 ms on the lab's hardware);
// and nothing of it is decoded, where a page of entries was parsed
// into objects a row to find ten values in each. Brandon's bar,
// 2027-01-02: fifty thousand lines in no more than 200 ms.

// cellsAsk is what a show asks as cells: the list and its columns,
// none for the CP's own (the keys, then every leaf directly under
// state). False for a show that is not of one list by its view or its
// path, which is read with the schema as it always was.
func cellsAsk(cmd command) (path string, columns []string, ok bool) {
	if cmd.name != "show" || cmd.ask || cmd.words != nil || cmd.over != 0 {
		return "", nil, false
	}
	if tables, view := views[cmd.arg]; view {
		if len(tables) != 1 || tables[0].columns == nil {
			return "", nil, false
		}
		return tables[0].path, tables[0].columns, true
	}
	if strings.HasPrefix(cmd.arg, "/") {
		return cmd.arg, nil, true
	}
	return "", nil, false
}

// showCells prints the list as the cells the CP sends. False when the
// CP does not answer it so, before anything is printed: a list it
// does not page, a path that is no list, a CP from before cells, or
// a refusal, each of which the show with the schema then answers or
// reports in its own words.
func showCells(ctx context.Context, mi miv1.ManagementServiceClient, path string, columns []string, ask rowsAsk, w io.Writer) (done bool, err error) {
	req := &miv1.RowsRequest{Path: path, Cells: true, Columns: columns}
	if ask.leaf != "" {
		req.WhereColumn = ask.leaf
		req.WhereValue, req.WherePrefix = strings.CutSuffix(ask.value, "*")
	}
	if !ask.all {
		req.Limit = showRows
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := mi.Rows(ctx, req)
	if err != nil { // covskip: a server stream's refusals arrive on its first Recv
		return false, nil
	}
	msg, err := stream.Recv()
	if err != nil || msg.GetHeader() == nil {
		return false, nil
	}
	p := cellPrinter{w: w}
	var end rowsEnd
	for {
		if err := p.page(msg.GetHeader(), msg.GetTable()); err != nil {
			return true, err
		}
		end = rowsEnd{total: msg.GetTotal(), more: msg.GetMore()}
		if msg, err = stream.Recv(); err == io.EOF {
			end.write(w, p.rows, ask)
			return true, nil
		}
		if err != nil {
			return true, err
		}
	}
}

// cellPrinter lays a table of cells out as tablePrinter lays one of
// entries out: two spaces between columns, each as wide as the first
// page needs, the header with the first page.
type cellPrinter struct {
	w      io.Writer
	widths []int
	rows   int
	out    []byte
}

func (p *cellPrinter) page(header []string, table []byte) error {
	if p.widths == nil {
		p.widths = make([]int, len(header))
		for i, name := range header {
			p.widths[i] = utf8.RuneCountInString(name)
		}
		eachCell(table, func(i int, text []byte, _ bool) {
			if i < len(p.widths) {
				p.widths[i] = max(p.widths[i], width(text))
			}
		})
		for i, name := range header {
			p.cell(i, []byte(name))
		}
		p.out = append(p.out, '\n')
	}
	if need := len(p.out) + 2*len(table); cap(p.out) < need {
		p.out = append(make([]byte, 0, need), p.out...)
	}
	eachCell(table, func(i int, text []byte, last bool) {
		if i < len(p.widths) {
			p.cell(i, text)
		}
		if last {
			p.out = append(p.out, '\n')
			p.rows++
		}
	})
	_, err := p.w.Write(p.out)
	p.out = p.out[:0]
	return err
}

// eachCell hands each cell of a page to fn as the text it was before
// AppendCell, with its place in its row and whether it ends the row.
// One pass over the page: a cell is what stands between two tabs, and
// only one with a backslash in it is rewritten.
func eachCell(table []byte, fn func(i int, text []byte, last bool)) {
	start, col, escaped := 0, 0, false
	for at, c := range table {
		switch c {
		case '\\':
			escaped = true
		case '\t', '\n':
			text := table[start:at]
			if escaped {
				text = config.ReadCell(text)
			}
			fn(col, text, c == '\n')
			start, col, escaped = at+1, col+1, false
			if c == '\n' {
				col = 0
			}
		}
	}
}

// width is how many characters a cell prints as: its bytes, unless
// one of them is part of a longer character.
func width(text []byte) int {
	for _, c := range text {
		if c >= utf8.RuneSelf {
			return utf8.RuneCount(text)
		}
	}
	return len(text)
}

// spaces is what pads a cell: longer than any column's gap is wide.
const spaces = "                                                                "

func (p *cellPrinter) cell(i int, text []byte) {
	p.out = append(p.out, text...)
	if i+1 == len(p.widths) {
		return
	}
	for pad := max(p.widths[i]-width(text), 0) + 2; pad > 0; pad -= len(spaces) {
		p.out = append(p.out, spaces[:min(pad, len(spaces))]...)
	}
}
