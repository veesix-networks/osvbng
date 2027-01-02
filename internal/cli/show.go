// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// showOrigin is the CP's origin for the UP's shows (internal/cp/gnmi
// ShowOrigin): the driver's JSON passed through, with no schema.
const showOrigin = "osvbng-show"

// show prints a view by name or a path: a table when the path ends at
// a list read whole, else a tree (context/design/operational-state.md
// "The CLI", show). With over, a view is read twice that far apart and its
// counters are what they rose by between.
func show(ctx context.Context, c gpb.GNMIClient, mi miv1.ManagementServiceClient, s *config.Schema, arg string, over time.Duration, ask rowsAsk, w io.Writer) error {
	if tables, ok := views[arg]; ok {
		before := make([][]row, len(tables))
		if over > 0 {
			for i, t := range tables {
				p, _ := config.ParsePath(t.path) // TestViewsAgainstTheSchema parses every view
				plan, _, err := planList(s, p)
				if err != nil { // covskip: TestViewsAgainstTheSchema resolves every view
					return err
				}
				if before[i], _, err = read(ctx, c, mi, s, plan, ask); err != nil {
					return err
				}
			}
			select {
			case <-time.After(over):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for i, t := range tables {
			p, _ := config.ParsePath(t.path) // TestViewsAgainstTheSchema parses every view
			if t.columns == nil {
				return tree(ctx, c, s, p, w)
			}
			plan, _, err := planList(s, p)
			if err != nil { // covskip: TestViewsAgainstTheSchema resolves every view
				return err
			}
			cols, err := selectColumns(s, plan.lists, t.columns)
			if err != nil { // covskip: TestViewsAgainstTheSchema checks every column
				return err
			}
			if len(tables) > 1 {
				if i > 0 {
					fmt.Fprintln(w)
				}
				fmt.Fprintln(w, plan.lists[len(plan.lists)-1].Name)
			}
			if over == 0 {
				if err := table(ctx, c, mi, s, plan, cols, ask, w); err != nil {
					return err
				}
				continue
			}
			// The rise is between two reads of the same rows, so both
			// are held: the rows the show is bounded to, not the list.
			now, end, err := read(ctx, c, mi, s, plan, ask)
			if err != nil {
				return err
			}
			rise(plan, cols, before[i], now)
			if err := writeTable(w, cols, now); err != nil {
				return err
			}
			end.write(w, len(now), ask)
		}
		return nil
	}
	if origin, rest, ok := strings.Cut(arg, ":/"); ok && !strings.HasPrefix(arg, "/") {
		if origin != showOrigin {
			return fmt.Errorf("origin %s is not served; the CP's shows are %s:/<show>[user-plane=<name>]", origin, showOrigin)
		}
		return showPassthrough(ctx, c, "/"+rest, w)
	}
	p, err := config.ParsePath(arg)
	if err != nil {
		return err
	}
	plan, isTable, err := planList(s, p)
	if err != nil {
		return err
	}
	if isTable {
		return table(ctx, c, mi, s, plan, columns(s, plan.lists), ask, w)
	}
	if ask != (rowsAsk{}) {
		return fmt.Errorf("-where and -all are for a list, and %s is not one", p)
	}
	return tree(ctx, c, s, p, w)
}

// tree reads p once and prints a leaf's value or a node's subtree. A
// container or list entry's parent with nothing under it is an absent
// node to the CP (OS-19) and prints nothing here, as a list with no
// entries prints no rows: `show .../l2tp/dead-peers` with no dead peer
// is an answer, not a failure. A leaf with no value stays an error.
func tree(ctx context.Context, c gpb.GNMIClient, s *config.Schema, p config.Path, w io.Writer) error {
	e, _ := s.Resolve(p) // planList walked every element
	v, err := get(ctx, c, p, "")
	if status.Code(err) == codes.NotFound && e != nil && e.IsDir() && !keyed(p) {
		return nil
	}
	if err != nil {
		return err
	}
	if e != nil && !e.IsDir() {
		fmt.Fprintln(w, text(v))
		return nil
	}
	writeTree(w, s, e, v, "")
	return nil
}

// keyed reports whether p names a list entry anywhere along it. Under
// one, NotFound cannot be told from an entry that does not exist, so
// it stays the error it is.
func keyed(p config.Path) bool {
	for _, e := range p {
		if len(e.Keys) > 0 {
			return true
		}
	}
	return false
}

// showRows is how many rows a show of a list prints unless -all asks
// for every one (YCLI-9, osvbng #785). A show of the whole subscriber
// list read and laid out every row before it printed the first, which
// at 50,000 sessions took the CP 20 CPU-seconds and about 480 MiB; an
// operator who wants one subscriber or one circuit's narrows the list,
// and one who wants them all says so.
const showRows = 1000

// rowsAsk is what a show's flags ask of a list: every row (-all), and
// the rows whose leaf is a value or begins with it (-where).
type rowsAsk struct {
	all         bool
	leaf, value string
}

// rowsEnd is how a bounded read ended: what the list held, and whether
// the bound stopped it short.
type rowsEnd struct {
	total uint64
	more  bool
}

// write says, under a table the bound cut short, what was left out and
// how to see it.
func (e rowsEnd) write(w io.Writer, shown int, ask rowsAsk) {
	if !e.more {
		return
	}
	if ask.leaf != "" {
		fmt.Fprintf(w, "the first %d rows that match, of %d in the list; -all prints every one that matches\n", shown, e.total)
		return
	}
	fmt.Fprintf(w, "%d of %d rows; -where <leaf> <value> narrows the list, -all prints every row\n", shown, e.total)
}

// table prints a list's rows a page at a time as the CP sends them.
func table(ctx context.Context, c gpb.GNMIClient, mi miv1.ManagementServiceClient, s *config.Schema, plan listPlan, cols []column, ask rowsAsk, w io.Writer) error {
	// A list read by itself is asked for as cells first, whichever way
	// the show named it (cells.go): by words it is the same list as by
	// its view, and is not read the slow way for that.
	if len(plan.rest) == 0 {
		names := make([]string, len(cols))
		for i, col := range cols {
			names[i] = col.name
		}
		if done, err := showCells(ctx, mi, plan.get.String(), names, ask, w); done {
			return err
		}
	}
	p := &tablePrinter{w: w, cols: cols}
	shown := 0
	end, err := pages(ctx, c, mi, s, plan, ask, func(rs []row) error {
		shown += len(rs)
		return p.page(rs)
	})
	if err != nil {
		return err
	}
	end.write(w, shown, ask)
	return nil
}

// read is a table's rows, held: the rows a show is bounded to.
func read(ctx context.Context, c gpb.GNMIClient, mi miv1.ManagementServiceClient, s *config.Schema, plan listPlan, ask rowsAsk) ([]row, rowsEnd, error) {
	var out []row
	end, err := pages(ctx, c, mi, s, plan, ask, func(rs []row) error {
		out = append(out, rs...)
		return nil
	})
	return out, end, err
}

// pages reads the list at plan.get through the mi service's Rows, a
// page at a time, and hands each page's rows to each. The bound and
// the filter are the CP's to apply (YCLI-9: "filtering done in the
// CP"), and only to the list that is read: a list inside another's
// entries is small and is read with its parent, so -where is refused
// there and every row is printed. A CP from before Rows is read with
// one Get, as it always was.
func pages(ctx context.Context, c gpb.GNMIClient, mi miv1.ManagementServiceClient, s *config.Schema, plan listPlan, ask rowsAsk, each func([]row) error) (rowsEnd, error) {
	req := &miv1.RowsRequest{Path: plan.get.String()}
	if ask.leaf != "" {
		if len(plan.rest) != 0 {
			return rowsEnd{}, fmt.Errorf("-where is for a list read by itself, and %s is read inside %s", plan.lists[len(plan.lists)-1].Name, plan.get)
		}
		cols, err := selectColumns(s, plan.lists, []string{ask.leaf})
		if err != nil {
			return rowsEnd{}, err
		}
		req.WhereLeaf = cols[0].path
		req.WhereValue, req.WherePrefix = strings.CutSuffix(ask.value, "*")
	}
	if !ask.all && len(plan.rest) == 0 {
		req.Limit = showRows
	}
	stream, err := mi.Rows(ctx, req)
	if err != nil { // covskip: a server stream's refusals arrive on its first Recv
		return rowsEnd{}, err
	}
	var end rowsEnd
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return end, nil
		}
		if status.Code(err) == codes.Unimplemented {
			v, err := get(ctx, c, plan.get, "")
			if status.Code(err) == codes.NotFound {
				// A list with no entries is an absent node (OS-19).
				v, err = nil, nil
			}
			if err != nil {
				return rowsEnd{}, err
			}
			return rowsEnd{}, each(rows(plan, v))
		}
		if err != nil {
			return rowsEnd{}, err
		}
		v, err := decodeJSON(msg.GetEntries())
		if err != nil {
			return rowsEnd{}, err
		}
		if err := each(rows(plan, v)); err != nil {
			return rowsEnd{}, err
		}
		end = rowsEnd{total: msg.GetTotal(), more: msg.GetMore()}
	}
}

// rise puts in place of each counter in now what it rose by since before. An
// entry that was not there, or a counter that fell because what counts it
// started again, has none.
func rise(plan listPlan, cols []column, before, now []row) {
	keys := strings.Fields(plan.lists[len(plan.lists)-1].Key)
	name := func(r row) string {
		parts := append([]string(nil), r.parents...)
		for _, k := range keys {
			parts = append(parts, text(r.entry[k]))
		}
		return strings.Join(parts, "\x00")
	}
	was := map[string]row{}
	for _, r := range before {
		was[name(r)] = r
	}
	for _, r := range now {
		for _, c := range cols {
			n := slices.Index(c.path, "counters")
			if n < 0 || n+1 >= len(c.path) {
				continue
			}
			held := func(r row) (map[string]any, uint64, bool) {
				var v any = r.entry
				for _, part := range c.path[:n+1] {
					m, _ := v.(map[string]any)
					v = m[part]
				}
				m, _ := v.(map[string]any)
				count, err := strconv.ParseUint(text(m[c.path[n+1]]), 10, 64)
				return m, count, err == nil
			}
			m, count, ok := held(r)
			if !ok {
				continue
			}
			if _, old, known := held(was[name(r)]); known && old <= count {
				m[c.path[n+1]] = json.Number(strconv.FormatUint(count-old, 10))
			} else {
				delete(m, c.path[n+1])
			}
		}
	}
}

// showPassthrough prints a UP show's JSON indented.
func showPassthrough(ctx context.Context, c gpb.GNMIClient, path string, w io.Writer) error {
	p, err := config.ParsePath(path)
	if err != nil {
		return err
	}
	v, err := get(ctx, c, p, showOrigin)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", "  ") // a decoded value marshals again
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// get is one Get of type STATE, encoding JSON (plain names), at p:
// the state in use, the re-exported configuration included (gNMI
// 3.3.1, ADR 0044 point 2).
func get(ctx context.Context, c gpb.GNMIClient, p config.Path, origin string) (any, error) {
	gp := toGNMI(p)
	gp.Origin = origin
	return getPath(ctx, c, gp, gpb.GetRequest_STATE)
}

// getType is get in our own model, of the configuration or the state.
func getType(ctx context.Context, c gpb.GNMIClient, p config.Path, kind gpb.GetRequest_DataType) (any, error) {
	return getPath(ctx, c, toGNMI(p), kind)
}

func getPath(ctx context.Context, c gpb.GNMIClient, p *gpb.Path, kind gpb.GetRequest_DataType) (any, error) {
	resp, err := c.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{p}, Type: kind, Encoding: gpb.Encoding_JSON})
	if err != nil {
		return nil, err
	}
	for _, n := range resp.GetNotification() {
		for _, u := range n.GetUpdate() {
			return decode(u.GetVal())
		}
	}
	return nil, status.Errorf(codes.NotFound, "%s has no value", fromGNMI(nil, p))
}

func decode(tv *gpb.TypedValue) (any, error) {
	raw := tv.GetJsonVal()
	if raw == nil {
		raw = tv.GetJsonIetfVal()
	}
	if raw == nil {
		return nil, fmt.Errorf("the CP answered %T, not JSON", tv.GetValue())
	}
	return decodeJSON(raw)
}

// decodeJSON keeps numbers as written: a uint64 counter prints whole.
func decodeJSON(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func toGNMI(p config.Path) *gpb.Path {
	out := &gpb.Path{}
	for _, el := range p {
		pe := &gpb.PathElem{Name: el.Name}
		if len(el.Keys) > 0 {
			pe.Key = map[string]string{}
			for k, v := range el.Keys {
				pe.Key[k] = v
			}
		}
		out.Elem = append(out.Elem, pe)
	}
	return out
}

func fromGNMI(prefix, p *gpb.Path) config.Path {
	var out config.Path
	for _, src := range []*gpb.Path{prefix, p} {
		for _, el := range src.GetElem() {
			e := config.Elem{Name: el.GetName()}
			if len(el.GetKey()) > 0 {
				e.Keys = map[string]string{}
				for k, v := range el.GetKey() {
					e.Keys[k] = v
				}
			}
			out = append(out, e)
		}
	}
	return out
}

// usageViews lists the view names, for the usage text.
func usageViews() string {
	names := make([]string, 0, len(views))
	for n := range views {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// errorText is a gRPC refusal as an operator reads it: the code and
// the CP's message.
func errorText(err error) string {
	if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
		return fmt.Sprintf("%s: %s", st.Code(), st.Message())
	}
	return err.Error()
}
