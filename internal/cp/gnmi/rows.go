// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// rowsPage is how many entries one page of a Rows read holds, and so
// the most of a paged list the CP renders at once. A Get of 50,000
// subscribers held the tree, its encoded value and the JSON together,
// about 370 MiB (osvbng #785); a page of this size holds about 1.
const rowsPage = 500

// rowSource is the part of the config component a paged read asks:
// the keys of a list whose provider pages it, and a page of its
// entries rendered with no tree between (config.Component.Entries and
// Rows).
type rowSource interface {
	Entries(list config.Path) ([]string, bool)
	Rows(ctx context.Context, list config.Path, keys []string) ([]any, bool)
}

// Rows implements the mi service's read of one list a page at a time
// (YCLI-9; context/design/cli-grammar.md "A show that is bounded").
// gNMI's Get has no limit and is left as it is for a collector that
// wants a list whole (gNMI 3.3); this is what the operator's own show
// reads, so that a first screen costs a page whatever the list holds.
func (s *Server) Rows(req *miv1.RowsRequest, stream grpc.ServerStreamingServer[miv1.RowsResponse]) error {
	ctx := stream.Context()
	if _, err := s.authenticate(ctx, "Rows"); err != nil {
		return err
	}
	p, err := config.ParsePath(req.GetPath())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "%v", err)
	}
	e, err := s.ds.Schema().Resolve(p)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if len(p) == 0 || !e.IsList() || len(p[len(p)-1].Keys) != 0 {
		return status.Errorf(codes.InvalidArgument, "%s is not a list without keys", p)
	}
	if req.GetCells() {
		return s.cells(req, p, stream)
	}
	// A row is kept by the leaf's text as a table prints it, which is
	// what a read of cells keeps one by: an instant as its date.
	whereLeaf := e
	for _, name := range req.GetWhereLeaf() {
		if whereLeaf != nil {
			whereLeaf = whereLeaf.Dir[name]
		}
	}
	stamp := whereLeaf != nil && config.IsStampLeaf(whereLeaf)
	keep := func(entry any) bool {
		if len(req.GetWhereLeaf()) == 0 {
			return true
		}
		v := entry
		for _, name := range req.GetWhereLeaf() {
			m, _ := v.(map[string]any)
			v = m[name]
		}
		if v == nil {
			return false
		}
		if _, dir := v.(map[string]any); dir {
			return false
		}
		got := config.CellText(v, stamp)
		if req.GetWherePrefix() {
			return strings.HasPrefix(got, req.GetWhereValue())
		}
		return got == req.GetWhereValue()
	}

	// The list's pages. One whose provider pages it is listed by key
	// and rendered a page of entries at a time, with no tree. Any
	// other is small: it is read whole through the assembly, once, and
	// cut into pages so the reader's side is one shape.
	var keys []string
	var whole []any
	src, _ := s.state.(rowSource)
	paged := false
	if src != nil {
		keys, paged = src.Entries(p)
	}
	total := len(keys)
	if !paged {
		tree, err := s.assemble(ctx, false, []config.Path{p})
		if err != nil { // covskip: the path resolved above
			return status.Errorf(codes.Internal, "%v", err)
		}
		val, err := tree.EncodeStateJSON(p, false, false)
		if err != nil && !errors.Is(err, config.ErrNoNode) { // covskip: the path resolved, so the encoder can only report an absent node
			return status.Errorf(codes.Internal, "%v", err)
		}
		whole, _ = val.([]any)
		total = len(whole)
	}
	// next is the next page's entries, and whether the list holds more
	// after them; nil at the list's end. An entry that went between
	// the listing and its page is left out of it.
	next := func() (rows []any, more bool) {
		if paged {
			if len(keys) == 0 {
				return nil, false
			}
			n := min(rowsPage, len(keys))
			page := keys[:n]
			keys = keys[n:]
			// Entries answers only for a list Rows renders, and Rows
			// answers a page, empty when every entry of it went.
			rows, _ = src.Rows(ctx, p, page)
			return rows, len(keys) > 0
		}
		if len(whole) == 0 {
			return nil, false
		}
		n := min(rowsPage, len(whole))
		rows, whole = whole[:n], whole[n:]
		return rows, len(whole) > 0
	}

	limit := int(req.GetLimit())
	sent, pages := 0, 0
	// A page's buffer is made at the size the last page's rows came
	// to: one sized by guess grew by doubling, and the copies were a
	// quarter of what a page allocated.
	rowBytes := 2048
	send := func(rows []any, more bool) error {
		raw, err := config.AppendJSON(make([]byte, 0, rowBytes*len(rows)+2), rows)
		if err != nil { // covskip: a value the tree or a provider's merge made always encodes
			return status.Errorf(codes.Internal, "%v", err)
		}
		if len(rows) > 0 {
			rowBytes = len(raw)/len(rows) + 128
		}
		sent += len(rows)
		pages++
		return stream.Send(&miv1.RowsResponse{Entries: raw, Total: uint64(total), More: more})
	}
	for rows, more := next(); rows != nil; rows, more = next() {
		kept := rows[:0]
		for _, r := range rows {
			if keep(r) {
				kept = append(kept, r)
			}
		}
		if limit > 0 && sent+len(kept) >= limit {
			cut := limit - sent
			return send(kept[:cut], more || len(kept) > cut)
		}
		if len(kept) == 0 {
			continue
		}
		if err := send(kept, false); err != nil {
			return err
		}
	}
	if pages == 0 {
		return send([]any{}, false)
	}
	return nil
}
