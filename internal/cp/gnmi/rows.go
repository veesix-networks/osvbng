// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"encoding/json"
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
// the entries of a list whose provider pages it (config.EntryLister).
type entryLister interface {
	Entries(list config.Path) ([]config.Path, bool)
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
	// one page's entries.
	read := func(prefixes []config.Path) ([]any, error) {
		tree, err := s.assemble(ctx, false, prefixes)
		if err != nil { // covskip: the path resolved above and every entry path is under it
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		val, err := tree.EncodeStateJSON(p, false, false)
		if errors.Is(err, config.ErrNoNode) {
			return nil, nil
		}
		if err != nil { // covskip: the path resolved, so the encoder can only report an absent node
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		rows, _ := val.([]any)
		return rows, nil
	}

	// The reads to make: a page of entries each for a list its
	// provider pages, and one of the whole list for any other.
	reads := [][]config.Path{{p}}
	total := -1
	if l, ok := s.state.(entryLister); ok {
		if entries, paged := l.Entries(p); paged {
			total = len(entries)
			reads = reads[:0]
			for len(entries) > 0 {
				n := min(rowsPage, len(entries))
				reads = append(reads, entries[:n])
				entries = entries[n:]
			}
		}
	}
	limit := int(req.GetLimit())
	sent := 0
	send := func(rows []any, more bool) error {
		if rows == nil {
			rows = []any{}
		}
		raw, err := json.Marshal(rows)
		if err != nil { // covskip: a value the tree encoded always marshals
			return status.Errorf(codes.Internal, "%v", err)
		}
		sent += len(rows)
		return stream.Send(&miv1.RowsResponse{Entries: raw, Total: uint64(total), More: more})
	}
	for i, prefixes := range reads {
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
				unread := len(page) > cut || len(kept) > 0 || i+1 < len(reads)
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
