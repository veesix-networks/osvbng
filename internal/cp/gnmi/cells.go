// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"slices"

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
	limit, sent, rowBytes := int(req.GetLimit()), 0, 256
	for {
		page := keys[:min(cellsPage, len(keys))]
		if limit > 0 {
			rd.Limit = limit - sent
		}
		// A buffer a message, at the size the last one's rows came to:
		// the stream may still hold a message after Send returns.
		table, rows, read := src.Cells(ctx, p, page, rd, make([]byte, 0, rowBytes*len(page)))
		keys = keys[read:]
		sent += rows
		if rows > 0 {
			rowBytes = len(table)/rows + 32
		}
		done := len(keys) == 0 || (limit > 0 && sent >= limit)
		if rows > 0 || done {
			if err := stream.Send(&miv1.RowsResponse{Header: header, Table: table, Total: total, More: done && len(keys) > 0}); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
	}
}
