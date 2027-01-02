// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"fmt"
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
// about 370 MiB (osvbng #785); a page of this size holds about 4.
const rowsPage = 500

// entryLister is the part of the config component a paged read asks:
// the keys of a list whose provider pages it (config.EntryLister).
type entryLister interface {
	Entries(list config.Path) ([]string, bool)
	// Rows renders the entries of those keys with no tree between
	// (config.Component.Rows); false for a list it cannot, which is
	// read through the assembly.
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
		got := fmt.Sprint(v)
		if req.GetWherePrefix() {
			return strings.HasPrefix(got, req.GetWhereValue())
		}
		return got == req.GetWhereValue()
	}
	// read renders the entries under the prefixes: the whole list, or
	// one page's entries. A page is encoded an entry at a time, each
	// by its own path: a provider may fill more than it was asked
	// (config.StateProvider), and what it adds is not this page's. An
	// entry that went between the listing and its page is left out.
	read := func(prefixes []config.Path) ([]any, error) {
		// A page of a list that is state alone is rendered with no
		// tree (config.Component.Rows): the tree and its encoding were
		// most of what a row cost.
		if l, ok := s.state.(entryLister); ok && len(prefixes[0][len(p)-1].Keys) > 0 {
			keys := make([]string, len(prefixes))
			for i, at := range prefixes {
				keys[i] = at[len(p)-1].Keys[e.Key]
			}
			if rows, ok := l.Rows(ctx, p, keys); ok {
				return rows, nil
			}
		}
		tree, err := s.assemble(ctx, false, prefixes)
		if err != nil { // covskip: the path resolved above and every entry path is under it
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		var rows []any
		for _, at := range prefixes {
			val, err := tree.EncodeStateJSON(at, false, false)
			if errors.Is(err, config.ErrNoNode) {
				continue
			}
			if err != nil { // covskip: the path resolved, so the encoder can only report an absent node
				return nil, status.Errorf(codes.Internal, "%v", err)
			}
			if list, whole := val.([]any); whole {
				rows = append(rows, list...)
				continue
			}
			rows = append(rows, val)
		}
		return rows, nil
	}

	// The reads to make: a page of entries each for a list its
	// provider pages, and one of the whole list for any other.
	var keys []string
	total, paged := -1, false
	if l, ok := s.state.(entryLister); ok {
		if keys, paged = l.Entries(p); paged {
			total = len(keys)
		}
	}
	// next is the prefixes of the read after the ones made: the whole
	// list once, or the entries of the next page of keys.
	next := func() []config.Path {
		if !paged {
			paged, keys = true, nil
			return []config.Path{p}
		}
		n := min(rowsPage, len(keys))
		page := make([]config.Path, n)
		for i, k := range keys[:n] {
			entry := append(config.Path(nil), p...)
			entry[len(entry)-1].Keys = map[string]string{e.Key: k}
			page[i] = entry
		}
		keys = keys[n:]
		return page
	}
	limit := int(req.GetLimit())
	sent := 0
	// A page's buffer is made at the size the last page's rows came
	// to: one sized by guess grew by doubling, and the copies were a
	// quarter of what a page allocated.
	rowBytes := 2048
	send := func(rows []any, more bool) error {
		if rows == nil {
			rows = []any{}
		}
		raw, err := config.AppendJSON(make([]byte, 0, rowBytes*len(rows)+2), rows)
		if err != nil { // covskip: a value the tree or a provider's merge made always encodes
			return status.Errorf(codes.Internal, "%v", err)
		}
		if len(rows) > 0 {
			rowBytes = len(raw)/len(rows) + 128
		}
		sent += len(rows)
		return stream.Send(&miv1.RowsResponse{Entries: raw, Total: uint64(total), More: more})
	}
	for prefixes := next(); len(prefixes) > 0; prefixes = next() {
		rows, err := read(prefixes)
		if err != nil { // covskip: read's own errors are the two marked above
			return err
		}
		if total < 0 {
			total = len(rows)
		}
		kept := rows[:0]
		for _, r := range rows {
			if keep(r) {
				kept = append(kept, r)
			}
		}
		// A list read whole is sent in pages all the same, so the
		// reader's side is one shape.
		for first := true; first || len(kept) > 0; first = false {
			page := kept[:min(rowsPage, len(kept))]
			kept = kept[len(page):]
			if limit > 0 && sent+len(page) >= limit {
				cut := limit - sent
				unread := len(page) > cut || len(kept) > 0 || len(keys) > 0
				return send(page[:cut], unread)
			}
			if len(page) == 0 {
				break
			}
			if err := send(page, false); err != nil {
				return err
			}
		}
	}
	if sent == 0 {
		return send(nil, false)
	}
	return nil
}
