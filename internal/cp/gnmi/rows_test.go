// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// itemLister pages the rig's item list: the ids the memory holds, in
// order, and one id it does not, as an entry that went between the
// listing and its page. It renders nothing: memProvider does.
type itemLister struct {
	m    *memory
	gone string
}

func (itemLister) Prefix() config.Path { return config.MustParsePath("/inventory") }

func (itemLister) Provide(context.Context, config.Path, *config.View) error { return nil }

func (l itemLister) ListEntries(list config.Path) ([]string, bool) {
	if list.String() != "/inventory/items/item" {
		return nil, false
	}
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	ids := make([]string, 0, len(l.m.items)+1)
	for id := range l.m.items {
		ids = append(ids, id)
	}
	if l.gone != "" {
		ids = append(ids, l.gone)
	}
	sort.Strings(ids)
	return ids, true
}

// rowsOf runs one Rows and returns each page's entries with how the
// last page ended.
func rowsOf(t *testing.T, mi miv1.ManagementServiceClient, req *miv1.RowsRequest) (pages [][]any, total uint64, more bool) {
	t.Helper()
	stream, err := mi.Rows(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return pages, total, more
		}
		if err != nil {
			t.Fatal(err)
		}
		var page []any
		if err := json.Unmarshal(msg.GetEntries(), &page); err != nil || page == nil {
			t.Fatalf("a page that is no JSON array: %q %v", msg.GetEntries(), err)
		}
		pages, total, more = append(pages, page), msg.GetTotal(), msg.GetMore()
	}
}

func flat(pages [][]any) []any {
	var out []any
	for _, p := range pages {
		out = append(out, p...)
	}
	return out
}

const itemList = "/inventory/items/item"

// YCLI-9 (osvbng #785): the mi service's Rows reads a list a page at a
// time. What it sends is what a Get of type STATE of the list answers,
// entry for entry, whether the list's provider pages it or the list
// is read whole and cut into pages; the limit ends the read and says
// entries were left; and a list with nothing is one empty page.
func TestRowsReadsAListInPages(t *testing.T) {
	for _, paged := range []bool{false, true} {
		t.Run(fmt.Sprintf("paged=%t", paged), func(t *testing.T) {
			r := newStateRig(t)
			r.mem.remove("a")
			if paged {
				if err := r.comp.AddProviders(itemLister{m: r.mem, gone: "i-0700x"}); err != nil {
					t.Fatal(err)
				}
			}
			// With nothing in the list.
			pages, total, more := rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList})
			if paged {
				// The one entry listed is gone by its page.
				if len(pages) != 1 || len(pages[0]) != 0 || total != 1 || more {
					t.Fatalf("an entry that went: %v total %d more %t", pages, total, more)
				}
			} else if len(pages) != 1 || len(pages[0]) != 0 || total != 0 || more {
				t.Fatalf("an empty list: %v total %d more %t", pages, total, more)
			}

			const n = 2*rowsPage + 200
			for i := 0; i < n; i++ {
				r.mem.set(fmt.Sprintf("i-%04d", i), item{up: i%2 == 0, pkts: uint64(i)})
			}
			listed := uint64(n)
			if paged {
				listed++
			}
			resp, err := r.client.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{gp(itemList)}, Type: gpb.GetRequest_STATE, Encoding: gpb.Encoding_JSON})
			if err != nil {
				t.Fatal(err)
			}
			var whole []any
			if err := json.Unmarshal(resp.Notification[0].Update[0].Val.GetJsonVal(), &whole); err != nil || len(whole) != n {
				t.Fatalf("the Get: %d entries, %v", len(whole), err)
			}

			pages, total, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList})
			// Pages of rowsPage entries; the page that listed the entry
			// that went is one short, and the next starts where it would.
			sizes := []int{rowsPage, rowsPage, 200}
			if paged {
				sizes = []int{rowsPage, rowsPage - 1, 201}
			}
			if len(pages) != 3 || len(pages[0]) != sizes[0] || len(pages[1]) != sizes[1] || len(pages[2]) != sizes[2] || total != listed || more {
				t.Fatalf("%d pages, the first of %d, total %d, more %t", len(pages), len(pages[0]), total, more)
			}
			if got := flat(pages); !reflect.DeepEqual(got, whole) {
				t.Fatalf("the pages are not the Get's entries: first %v, want %v", got[0], whole[0])
			}

			// The limit: inside a page, at a page's end, and at the list's.
			pages, total, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Limit: rowsPage + 7})
			if got := flat(pages); len(got) != rowsPage+7 || !more || total != listed || !reflect.DeepEqual(got, whole[:rowsPage+7]) {
				t.Fatalf("a limit inside a page: %d entries, more %t", len(got), more)
			}
			if pages, _, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Limit: rowsPage}); len(flat(pages)) != rowsPage || !more {
				t.Fatalf("a limit at a page's end: %d entries, more %t", len(flat(pages)), more)
			}
			if pages, _, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, Limit: n}); len(flat(pages)) != n || more {
				t.Fatalf("a limit of the whole list: %d entries, more %t", len(flat(pages)), more)
			}

			// The filter is applied in the CP, to a leaf inside the entry.
			pages, total, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereLeaf: []string{"state", "up"}, WhereValue: "true", Limit: 10})
			if got := flat(pages); len(got) != 10 || !more || total != listed || got[1].(map[string]any)["id"] != "i-0002" {
				t.Fatalf("where up is true, ten of them: %v more %t total %d", got, more, total)
			}
			pages, _, more = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereLeaf: []string{"id"}, WhereValue: "i-110", WherePrefix: true})
			if got := flat(pages); len(got) != 10 || more {
				t.Fatalf("where id begins i-110: %d entries, more %t", len(got), more)
			}
			pages, _, _ = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereLeaf: []string{"state", "counters", "pkts"}, WhereValue: "1199"})
			if got := flat(pages); len(got) != 1 || got[0].(map[string]any)["id"] != "i-1199" {
				t.Fatalf("where a counter is a value: %v", got)
			}
			// An instant is kept by its date, which is what a table
			// prints of it and what a read of cells keeps a row by.
			r.mem.set("i-1199", item{pkts: 1199, at: uint64(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano())})
			pages, _, _ = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereLeaf: []string{"state", "counters", "collected-at"}, WhereValue: "2027-01-02T03:", WherePrefix: true})
			if got := flat(pages); len(got) != 1 || got[0].(map[string]any)["id"] != "i-1199" {
				t.Fatalf("where an instant begins with a date: %v", got)
			}
			// A leaf no entry has, and a name that is a container, keep
			// nothing: one empty page.
			for _, leaf := range [][]string{{"state", "no-such"}, {"state", "counters"}, {"state", "up", "deeper"}} {
				if pages, _, _ = rowsOf(t, r.mi, &miv1.RowsRequest{Path: itemList, WhereLeaf: leaf, WhereValue: "true"}); len(pages) != 1 || len(pages[0]) != 0 {
					t.Fatalf("where %v: %v", leaf, pages)
				}
			}
		})
	}
}

// What Rows refuses: a caller with no credentials, a path the schema
// does not have or cannot parse, and a path that is not a list read
// whole.
func TestRowsRefusals(t *testing.T) {
	r := newStateRig(t)
	for path, want := range map[string]codes.Code{
		"/inventory/items/item[id=a]": codes.InvalidArgument,
		"/inventory/items":            codes.InvalidArgument,
		"/system/state/up":            codes.InvalidArgument,
		"/no/such/list":               codes.InvalidArgument,
		"inventory[":                  codes.InvalidArgument,
		"/":                           codes.InvalidArgument,
	} {
		stream, err := r.mi.Rows(context.Background(), &miv1.RowsRequest{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); code(err) != want {
			t.Errorf("%s: %v, want %s", path, err, want)
		}
	}
	a := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "pw"}})
	stream, err := a.mi.Rows(context.Background(), &miv1.RowsRequest{Path: "/ports/port"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); code(err) != codes.Unauthenticated {
		t.Fatalf("without credentials: %v", err)
	}
	// An instance that serves no state has no entries to send.
	op := metadata.AppendToOutgoingContext(context.Background(), "username", "op", "password", "pw")
	stream, err = a.mi.Rows(op, &miv1.RowsRequest{Path: "/ports/port"})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Recv(); err != nil || string(msg.GetEntries()) != "[]" || msg.GetTotal() != 0 {
		t.Fatalf("no state served: %v %v", msg, err)
	}
	// A reader that goes away ends the read. The list is more than the
	// stream's window holds unread, so the read cannot have ended
	// before the reader went: three pages were all sent by then, once
	// a page took a millisecond.
	for i := 0; i < 80*rowsPage; i++ {
		r.mem.set(fmt.Sprintf("i-%05d", i), item{})
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err = r.mi.Rows(ctx, &miv1.RowsRequest{Path: itemList})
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
		t.Fatalf("a reader that went: %v", err)
	}
}
