// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// cellsPage is how many entries one message of a read of cells
// covers: about 400 kB of a table's text, a tenth of what a gRPC
// message may be.
const cellsPage = 2000

// cellSource is the part of the config component a read of cells
// asks (config.Component Entries, CellColumns and Cells).
type cellSource interface {
	Entries(list config.Path) ([]string, bool)
	CellColumns(list config.Path, names []string) ([]config.CellColumn, error)
	Cells(ctx context.Context, list config.Path, keys []string, rd config.CellsRead, dst []byte) ([]byte, int, int)
}

// cells answers a Rows that asked for a table's cells (osvbng #1110;
// context/design/cli-grammar.md "A show that is bounded"): the text
// of each column of each row of a list its provider pages, rendered
// from the records that hold it, so a reader prints a page as it
// arrives and needs no schema to do it. The first screen of the
// subscribers and every row of fifty thousand are the same read.
func (s *Server) cells(req *miv1.RowsRequest, p config.Path, stream grpc.ServerStreamingServer[miv1.RowsResponse]) error {
	ctx := stream.Context()
	src, _ := s.state.(cellSource)
	var keys []string
	paged := false
	if src != nil {
		keys, paged = src.Entries(p)
	}
	if !paged {
		return status.Errorf(codes.FailedPrecondition, "%s is not a list read as cells", p)
	}
	cols, err := src.CellColumns(p, req.GetColumns())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "%v", err)
	}
	header := make([]string, len(cols))
	for i, col := range cols {
		header[i] = col.Name
	}
	rd := config.CellsRead{Columns: cols, Where: -1}
	if name := req.GetWhereColumn(); name != "" {
		by, err := src.CellColumns(p, []string{name})
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "%v", err)
		}
		rd.Value, rd.Prefix = req.GetWhereValue(), req.GetWherePrefix()
		if rd.Where = slices.IndexFunc(cols, func(col config.CellColumn) bool { return col.Name == by[0].Name }); rd.Where < 0 {
			// Kept by a column the table does not print: read after
			// the ones it does, and left out of the row.
			rd.Show, rd.Where = len(cols), len(cols)
			rd.Columns = append(slices.Clone(cols), by[0])
		}
	}
	total := uint64(len(keys))
	send := func(table []byte, more bool) error {
		return stream.Send(&miv1.RowsResponse{Header: header, Table: table, Total: total, More: more})
	}
	if limit := int(req.GetLimit()); limit > 0 {
		return cellsUpTo(ctx, src, p, keys, rd, limit, send)
	}
	return cellsOfEvery(ctx, src, p, keys, rd, func(table []byte) error { return send(table, false) })
}

// cellsUpTo sends the table of the first limit rows of the entries of
// keys, a page a message, and says on the last whether the list holds
// more. One reader: a first screen is a page or two.
func cellsUpTo(ctx context.Context, src cellSource, p config.Path, keys []string, rd config.CellsRead, limit int, send func(table []byte, more bool) error) error {
	sent, rowBytes := 0, 256
	for {
		page := keys[:min(cellsPage, len(keys))]
		rd.Limit = limit - sent
		// A buffer a message, at the size the last one's rows came to:
		// the stream may still hold a message after Send returns.
		table, rows, read := src.Cells(ctx, p, page, rd, make([]byte, 0, rowBytes*len(page)))
		keys = keys[read:]
		sent += rows
		if rows > 0 {
			rowBytes = len(table)/rows + 32
		}
		done := len(keys) == 0 || sent >= limit
		if rows > 0 || done {
			if err := send(table, done && len(keys) > 0); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
	}
}

// cellsWorkers is how many pages of a read of every row are rendered
// at once. A row is mostly the wait for its session's record to come
// out of memory, a dozen places a session that nothing else has read
// since it was established: on the lab's hardware one reader spent
// 110 ms on fifty thousand rows, nearly all of it waiting so, and
// those waits are what several readers overlap (osvbng #1110). They
// take the pipeline's lock as readers, so none holds another up.
const cellsWorkers = 4

// cellsOfEvery sends the table of every entry of keys, a page of
// cellsPage a message in the list's order, the last one even when it
// has no row, since it is what ends the table for the reader. No more
// than twice cellsWorkers pages are rendered and not yet sent, so a
// reader that is slow to take them holds the CP to that much and not
// to the list.
func cellsOfEvery(ctx context.Context, src cellSource, p config.Path, keys []string, rd config.CellsRead, send func(table []byte) error) error {
	pages := max(1, (len(keys)+cellsPage-1)/cellsPage)
	out := make([]chan []byte, pages)
	for i := range out {
		out[i] = make(chan []byte, 1)
	}
	ahead := make(chan struct{}, 2*cellsWorkers)
	stop := make(chan struct{})
	var workers sync.WaitGroup
	defer func() {
		close(stop)
		workers.Wait()
	}()
	var next atomic.Int64
	for range min(cellsWorkers, pages, runtime.GOMAXPROCS(0)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case ahead <- struct{}{}:
				case <-stop:
					return
				}
				i := int(next.Add(1)) - 1
				if i >= pages {
					return
				}
				page := keys[min(i*cellsPage, len(keys)):min((i+1)*cellsPage, len(keys))]
				table, _, _ := src.Cells(ctx, p, page, rd, make([]byte, 0, 256*len(page)))
				out[i] <- table
			}
		}()
	}
	for i := range out {
		// Pages are claimed in order and one is claimed whenever fewer
		// than the bound are in hand, so the next to send is always
		// being rendered or already here.
		table := <-out[i]
		<-ahead
		if len(table) > 0 || i == pages-1 {
			if err := send(table); err != nil {
				return err
			}
		}
	}
	return nil
}
