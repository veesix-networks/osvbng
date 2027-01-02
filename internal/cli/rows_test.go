// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Rows is the fake CP's paged read: the list its Get answers, filtered
// and bounded as the CP does it (internal/cp/gnmi rows.go), sent in
// pages of rowsPage entries. A fake with noRows is a CP from before
// the RPC.
func (f *fake) Rows(req *miv1.RowsRequest, stream grpc.ServerStreamingServer[miv1.RowsResponse]) error {
	if req.GetCells() {
		return f.cellsReply(req, stream)
	}
	f.mu.Lock()
	old, size := f.noRows, f.rowsPage
	f.rowsReqs = append(f.rowsReqs, req)
	f.mu.Unlock()
	if old {
		return status.Error(codes.Unimplemented, "method Rows not implemented")
	}
	if f.rowsRaw != nil {
		return stream.Send(&miv1.RowsResponse{Entries: f.rowsRaw})
	}
	if size == 0 {
		size = 500
	}
	p, err := config.ParsePath(req.GetPath())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "%v", err)
	}
	var all []any
	resp, err := f.Get(stream.Context(), &gpb.GetRequest{Path: []*gpb.Path{toGNMI(p)}, Type: gpb.GetRequest_STATE, Encoding: gpb.Encoding_JSON})
	switch {
	case status.Code(err) == codes.NotFound:
	case err != nil:
		return err
	default:
		v, err := decode(resp.GetNotification()[0].GetUpdate()[0].GetVal())
		if err != nil {
			return err
		}
		all, _ = v.([]any)
	}
	var kept []any
	for _, en := range all {
		v := en
		for _, name := range req.GetWhereLeaf() {
			m, _ := v.(map[string]any)
			v = m[name]
		}
		got := fmt.Sprint(v)
		switch {
		case len(req.GetWhereLeaf()) == 0,
			req.GetWherePrefix() && v != nil && strings.HasPrefix(got, req.GetWhereValue()),
			!req.GetWherePrefix() && v != nil && got == req.GetWhereValue():
			kept = append(kept, en)
		}
	}
	more := false
	if n := int(req.GetLimit()); n > 0 && len(kept) > n {
		kept, more = kept[:n], true
	}
	for first := true; first || len(kept) > 0; first = false {
		page := kept[:min(size, len(kept))]
		kept = kept[len(page):]
		if page == nil {
			page = []any{}
		}
		raw, _ := json.Marshal(page)
		if err := stream.Send(&miv1.RowsResponse{Entries: raw, Total: uint64(len(all)), More: more && len(kept) == 0}); err != nil {
			return err
		}
	}
	return nil
}

// many is a subscriber list of n sessions, the last on another circuit
// with a longer id than the first page's.
func many(n int) string {
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		id, circuit := fmt.Sprintf("s-%03d", i), "olt1-ac-1"
		if i == n-1 {
			id, circuit = "s-the-last-of-them", "olt2-ac-9"
		}
		fmt.Fprintf(&b, `{"id": %q, "state": {"id": %q, "access-protocol": "IPOE", "status": "ESTABLISHED", "circuit": %q}}`, id, id, circuit)
	}
	b.WriteString("]")
	return b.String()
}

// with answers a path with js for one test.
func with(t *testing.T, path, js string) {
	t.Helper()
	was, had := answers[path]
	answers[path] = js
	t.Cleanup(func() {
		if had {
			answers[path] = was
		} else {
			delete(answers, path)
		}
	})
}

const subscriberList = "/subscriber-management/subscribers/subscriber"

// YCLI-9 (osvbng #785): a show of a list asks the CP for its first
// showRows rows and says how many the list holds and how to see the
// rest; -all asks for every row and says nothing; and a list that
// fits is printed whole with no line under it.
func TestAShowOfAListIsBounded(t *testing.T) {
	with(t, subscriberList, many(showRows+5))
	f := &fake{}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 1+showRows+1 {
		t.Fatalf("%d lines printed, want a header, %d rows and the line under them", len(lines), showRows)
	}
	if want := fmt.Sprintf("%d of %d rows; -where <leaf> <value> narrows the list, -all prints every row", showRows, showRows+5); lines[len(lines)-1] != want {
		t.Fatalf("the line under the table is %q, want %q", lines[len(lines)-1], want)
	}
	if req := f.rowsReqs[0]; req.GetPath() != subscriberList || req.GetLimit() != showRows || len(req.GetWhereLeaf()) != 0 {
		t.Fatalf("the CP was asked %v", req)
	}
	if len(f.gets) != 1 {
		// The fake's own read of its answer; the CLI made none.
		t.Fatalf("%d Gets reached the CP", len(f.gets))
	}

	out, errw, code = run(t, context.Background(), "-addr", addr, "show", "subscribers", "-all")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	lines = strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 1+showRows+5 || !strings.HasPrefix(lines[len(lines)-1], "s-the-last-of-them  ") {
		t.Fatalf("-all printed %d lines ending %q", len(lines), lines[len(lines)-1])
	}
	if req := f.rowsReqs[1]; req.GetLimit() != 0 {
		t.Fatalf("-all asked for %d rows", req.GetLimit())
	}
	// The columns are the first page's: the longer id of a later page
	// moves its own line and no other.
	if !strings.HasPrefix(lines[1], "s-000  IPOE") || !strings.HasPrefix(lines[len(lines)-1], "s-the-last-of-them  IPOE") {
		t.Fatalf("columns: %q and %q", lines[1], lines[len(lines)-1])
	}

	with(t, subscriberList, many(3))
	out, _, _ = run(t, context.Background(), "-addr", addr, "show", "subscribers")
	if n := strings.Count(out, "\n"); n != 4 || strings.Contains(out, "rows;") {
		t.Fatalf("a list that fits:\n%s", out)
	}
}

// -where is the CP's to apply: the CLI names the leaf by its column,
// sends where it is inside an entry and the value, with a final star
// for a value the leaf begins with, and says under a table the bound
// cut that it shows the first that match. A path and words take the
// same flags, which may stand before the list.
func TestAShowOfAListIsNarrowedInTheCP(t *testing.T) {
	with(t, subscriberList, many(showRows+5))
	f := &fake{}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers", "-where", "circuit", "olt2-ac-9")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, "s-the-last-of-them") {
		t.Fatalf("narrowed to one circuit:\n%s", out)
	}
	req := f.rowsReqs[0]
	if strings.Join(req.GetWhereLeaf(), "/") != "state/circuit" || req.GetWhereValue() != "olt2-ac-9" || req.GetWherePrefix() || req.GetLimit() != showRows {
		t.Fatalf("the CP was asked %v", req)
	}

	out, _, code = run(t, context.Background(), "-addr", addr, "show", "-where", "circuit", "olt1*", subscriberList)
	if code != 0 || !strings.HasSuffix(out, fmt.Sprintf("the first %d rows that match, of %d in the list; -all prints every one that matches\n", showRows, showRows+5)) {
		t.Fatalf("exit %d, the end of the table: %q", code, out[max(0, len(out)-120):])
	}
	if req := f.rowsReqs[1]; req.GetWhereValue() != "olt1" || !req.GetWherePrefix() {
		t.Fatalf("the CP was asked %v", req)
	}
	// The key is a leaf of the entry itself.
	if _, _, code = run(t, context.Background(), "-addr", addr, "show", "subscriber-management", "subscribers", "subscriber", "-where", "id", "s-001", "-all"); code != 0 {
		t.Fatal("the words form with -where and -all")
	}
	if req := f.rowsReqs[2]; strings.Join(req.GetWhereLeaf(), "/") != "id" || req.GetLimit() != 0 {
		t.Fatalf("the CP was asked %v", req)
	}
}

// What the flags are refused on, each before or without a read of a
// list: a leaf the list has none of, a list read inside another's
// entries, a node that is no list, and the flags' own shapes.
func TestWhereAndAllRefusals(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"show", "subscribers", "-where", "no-such-leaf", "x"}, "column no-such-leaf is not a leaf of subscriber"},
		{[]string{"show", "srg", "-where", "user-plane", "up-1"}, "-where is for a list read by itself, and member is read inside /access/resilience-groups/resilience-group"},
		{[]string{"show", "/system/state", "-all"}, "-where and -all are for a list, and /system/state is not one"},
		{[]string{"show", "subscribers", "-where", "circuit"}, "-where takes a leaf and a value, as -where circuit olt1"},
		{[]string{"show", "-all"}, "show takes a view, words or a path"},
		{[]string{"show", subscriberList, "-over", "10s"}, "-over takes a view: "},
		{[]string{"show", "subscribers", "-over"}, "-over takes a time of up to 30s, as 10s"},
		{[]string{"show", "/system/state", "/system/config"}, "show takes one path"},
	} {
		_, errw, code := run(t, context.Background(), append([]string{"-addr", addr}, tc.args...)...)
		if code == 0 || !strings.Contains(errw, tc.want) {
			t.Errorf("%v: exit %d, %q, want %q", tc.args, code, errw, tc.want)
		}
	}
}

// A list read inside another's entries is small and is read with its
// parent: every page, no bound, all its rows printed.
func TestAListInsideAnotherIsReadWhole(t *testing.T) {
	f := &fake{rowsPage: 1}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "srg")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	golden(t, "view-srg", out)
	if req := f.rowsReqs[0]; req.GetPath() != "/access/resilience-groups/resilience-group" || req.GetLimit() != 0 {
		t.Fatalf("the CP was asked %v", req)
	}
}

// A CP from before the paged read answers the show with one Get, as
// it always did; a list with no entries there is a header alone, and
// the CP's refusal of the read is the command's.
func TestAShowOfAListFromACPWithoutRows(t *testing.T) {
	f := &fake{noRows: true}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	golden(t, "view-subscribers", out)
	out, _, code = run(t, context.Background(), "-addr", addr, "show", "/subscriber-management/ipv6-pools/ipv6-pool")
	if code != 0 || strings.Count(out, "\n") != 1 {
		t.Fatalf("an empty list: exit %d, %q", code, out)
	}
	f.failPath = subscriberList
	if _, errw, code = run(t, context.Background(), "-addr", addr, "show", "subscribers"); code == 0 || !strings.Contains(errw, "the CP is going away") {
		t.Fatalf("a refused read: exit %d, %q", code, errw)
	}
}

// The CP's refusal of a paged read, and a page that is not JSON, are
// the command's failure with what the CP said.
func TestAShowOfAListThatFails(t *testing.T) {
	f := &fake{failPath: subscriberList}
	addr := serve(t, f, nil)
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers"); code == 0 || !strings.Contains(errw, "the CP is going away") {
		t.Fatalf("a refused read: exit %d, %q", code, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers", "-over", "1ms"); code == 0 || !strings.Contains(errw, "the CP is going away") {
		t.Fatalf("a refused first read of two: exit %d, %q", code, errw)
	}
	// The second read of two failing, after a first that answered.
	f = &fake{later: map[string]string{subscriberList: "{"}}
	addr = serve(t, f, nil)
	if out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers", "-over", "1ms"); code == 0 || out != "" || errw == "" {
		t.Fatalf("a second read that fails: exit %d, %q %q", code, out, errw)
	}
	// A page that is not JSON.
	f = &fake{rowsRaw: []byte("{")}
	addr = serve(t, f, nil)
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers"); code == 0 || errw == "" {
		t.Fatalf("a page that is not JSON: exit %d, %q", code, errw)
	}
	// The rise of a view into a pipe that closed is the command's error.
	var errb bytes.Buffer
	if code := Run(context.Background(), loaded(builtinSchema(t)), []string{"-addr", serve(t, &fake{}, nil), "show", "subscribers", "-over", "1ms"}, closedPipe{}, &errb); code != 1 || !strings.Contains(errb.String(), "the pipe is closed") {
		t.Fatalf("exit %d: %q", code, errb.String())
	}
}
