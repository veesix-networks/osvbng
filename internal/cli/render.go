// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openconfig/goyang/pkg/yang"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/yangtree"
)

// Everything here lays out one answer of the CP against the schema;
// nothing filters, sorts entries, joins two reads or sums (ADR 0044
// point 10, OS-37: v0's CLI regrouped state in the client and printed
// a timing of its own). The CP's entry order is the order printed.

// column is one table column: its header and the path of the value
// below the row's entry (a key, a state leaf, a leaf deeper in state).
// A wildcarded parent's key has an empty path and is taken from the
// row's parent values by position.
type column struct {
	name   string
	path   []string
	parent int  // index into a row's parent key values, when path is nil
	stamp  bool // the leaf is an osvbng-types timestamp
}

// listPlan is a table path cut where the read stops: get is the path
// the CP is asked for, ending at the first list that has no keys; rest
// is what the CLI walks inside each entry of the answer (gNMI 2.2.2.1's
// wildcard, which the CP does not serve), ending at the list the rows
// come from. lists are the schema entries of every wildcarded list, the
// row list last.
type listPlan struct {
	get    config.Path
	rest   config.Path
	isList []bool // per element of rest
	lists  []*yang.Entry
}

// planList resolves p against the schema. ok is false for a path that
// names no list without keys (a tree). A path through a list with no
// keys must end at a list, and nothing after one may carry keys: the
// CLI never selects entries itself.
func planList(s *config.Schema, p config.Path) (plan listPlan, ok bool, err error) {
	var cur *yang.Entry
	cut := -1
	for i, el := range p {
		next := s.Children(cur)[simple(el.Name)]
		if next == nil {
			return plan, false, fmt.Errorf("%s names nothing in the schema", p[:i+1])
		}
		if next.IsList() {
			if len(el.Keys) == 0 {
				if cut < 0 {
					cut = i
				}
				plan.lists = append(plan.lists, next)
			} else {
				if cut >= 0 {
					return plan, false, fmt.Errorf("%s: no keys after a list read whole", p)
				}
				for _, k := range strings.Fields(next.Key) {
					if _, ok := el.Keys[k]; !ok || len(el.Keys) != len(strings.Fields(next.Key)) {
						return plan, false, fmt.Errorf("%s: list %s needs keys %s", p[:i+1], next.Name, next.Key)
					}
				}
			}
		} else if len(el.Keys) > 0 {
			return plan, false, fmt.Errorf("%s: keys on %s, which is not a list", p[:i+1], next.Name)
		}
		cur = next
	}
	if cut < 0 {
		return plan, false, nil
	}
	if !cur.IsList() {
		return plan, false, fmt.Errorf("%s: a path through a list with no keys ends at a list", p)
	}
	plan.get, plan.rest = p[:cut+1], p[cut+1:]
	cur = nil
	for i, el := range p {
		cur = s.Children(cur)[simple(el.Name)]
		if i > cut {
			plan.isList = append(plan.isList, cur.IsList())
		}
	}
	return plan, true, nil
}

// columns derives a table's columns from the schema: each wildcarded
// parent list's keys (named after the list when it has one key), then
// the row list's keys, then the leaves and leaf-lists directly under
// its state container in source order, less one that repeats a key
// (OpenConfig's key mirror). A list with no state container offers its
// own direct leaves.
func columns(s *config.Schema, lists []*yang.Entry) []column {
	var cols []column
	n := 0
	for _, l := range lists[:len(lists)-1] {
		keys := strings.Fields(l.Key)
		for _, k := range keys {
			name := k
			if len(keys) == 1 {
				name = l.Name
			}
			cols = append(cols, column{name: name, parent: n})
			n++
		}
	}
	row := lists[len(lists)-1]
	keys := strings.Fields(row.Key)
	for _, k := range keys {
		cols = append(cols, column{name: k, path: []string{k}})
	}
	dir, under := row, []string(nil)
	if st := s.Children(row)["state"]; st != nil {
		dir, under = st, []string{"state"}
	}
	for _, c := range yangtree.Children(dir) {
		if (!c.IsLeaf() && !c.IsLeafList()) || slices.Contains(keys, c.Name) {
			continue
		}
		cols = append(cols, column{name: c.Name, path: append(slices.Clone(under), c.Name), stamp: isStamp(c)})
	}
	return cols
}

// selectColumns picks a view's columns: a derived column by name, else
// a path below the entry's state container (counters/in-octets), which
// must name a leaf or leaf-list of the schema.
func selectColumns(s *config.Schema, lists []*yang.Entry, names []string) ([]column, error) {
	all := columns(s, lists)
	var out []column
	for _, name := range names {
		if i := slices.IndexFunc(all, func(c column) bool { return c.name == name }); i >= 0 {
			out = append(out, all[i])
			continue
		}
		e := s.Children(lists[len(lists)-1])["state"]
		for _, part := range strings.Split(name, "/") {
			if e == nil {
				break
			}
			e = s.Children(e)[part]
		}
		if e == nil || (!e.IsLeaf() && !e.IsLeafList()) {
			return nil, fmt.Errorf("column %s is not a leaf of %s", name, lists[len(lists)-1].Name)
		}
		out = append(out, column{name: name, path: append([]string{"state"}, strings.Split(name, "/")...), stamp: isStamp(e)})
	}
	return out, nil
}

// rows walks the answer at plan.get into one row per entry of the row
// list, each with the key values of the wildcarded lists above it.
func rows(plan listPlan, answer any) []row {
	var out []row
	var walk func(v any, at int, parents []string, lvl int)
	walk = func(v any, at int, parents []string, lvl int) {
		entries, _ := v.([]any)
		for _, en := range entries {
			obj, _ := en.(map[string]any)
			if at == len(plan.rest) {
				out = append(out, row{parents: parents, entry: obj})
				continue
			}
			keys := slices.Clone(parents)
			for _, k := range strings.Fields(plan.lists[lvl].Key) {
				keys = append(keys, text(obj[k]))
			}
			// Down the containers to the next list of the path; the
			// path ends at a list, so one is always reached.
			var x any = obj
			for i := at; i < len(plan.rest); i++ {
				m, _ := x.(map[string]any)
				x = m[simple(plan.rest[i].Name)]
				if plan.isList[i] {
					walk(x, i+1, keys, lvl+1)
					break
				}
			}
		}
	}
	walk(answer, 0, nil, 0)
	return out
}

type row struct {
	parents []string
	entry   map[string]any
}

// writeTable prints a header and one line per row, two spaces between
// columns, "-" for a value the answer lacks.
func writeTable(w io.Writer, cols []column, rs []row) error {
	return (&tablePrinter{w: w, cols: cols}).page(rs)
}

// tablePrinter prints a table a page of rows at a time, so a list read
// in pages is printed as it arrives and never held whole (YCLI-9). The
// header goes out with the first page, and every column is as wide as
// the first page needs: a later value that is longer pushes its own
// line's columns along and no other's.
type tablePrinter struct {
	w      io.Writer
	cols   []column
	widths []int
}

func (p *tablePrinter) page(rs []row) error {
	lines := make([][]string, 0, len(rs)+1)
	if p.widths == nil {
		names := make([]string, len(p.cols))
		for i, c := range p.cols {
			names[i] = c.name
		}
		lines = append(lines, names)
	}
	for _, r := range rs {
		vals := make([]string, len(p.cols))
		for i, c := range p.cols {
			if c.path == nil {
				vals[i] = r.parents[c.parent]
				continue
			}
			var v any = r.entry
			for _, part := range c.path {
				m, _ := v.(map[string]any)
				v = m[part]
			}
			if c.stamp {
				vals[i] = stampText(v)
			} else {
				vals[i] = text(v)
			}
		}
		lines = append(lines, vals)
	}
	if p.widths == nil {
		p.widths = make([]int, len(p.cols))
		for _, l := range lines {
			for i, cell := range l {
				p.widths[i] = max(p.widths[i], utf8.RuneCountInString(cell))
			}
		}
	}
	var b strings.Builder
	for _, l := range lines {
		for i, cell := range l {
			b.WriteString(cell)
			if i+1 < len(l) {
				b.WriteString(strings.Repeat(" ", max(p.widths[i]-utf8.RuneCountInString(cell), 0)+2))
			}
		}
		b.WriteByte('\n')
	}
	_, err := io.WriteString(p.w, b.String())
	return err
}

// text is one value as a table cell or a tree leaf: a leaf-list's
// values joined with commas, an absent value "-".
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if x == "" {
			return `""`
		}
		return x
	case json.Number:
		return x.String()
	case bool:
		return fmt.Sprint(x)
	case []any:
		if len(x) == 0 {
			return "-"
		}
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = text(e)
		}
		return strings.Join(parts, ",")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// isStamp reports a leaf of osvbng-types' timestamp typedef: an
// absolute instant as nanoseconds since the Unix epoch, which the CP
// sends as the number and an operator cannot read.
func isStamp(e *yang.Entry) bool {
	return e.IsLeaf() && e.Type != nil && e.Type.Name == "timestamp" && e.Type.Kind == yang.Yuint64
}

// stampText is a timestamp as UTC in RFC 3339 with its nanoseconds. A
// uint64 arrives as a string (RFC 7951 6.1) or a number; anything that
// does not parse prints as text would.
func stampText(v any) string {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = x.String()
	default:
		return text(v)
	}
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return text(v)
	}
	return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
}

// writeTree prints the value of node e: a leaf as name: value, a
// container's name with its children indented, a list entry as
// name[key=value] with its other children indented, children in the
// schema's source order. A name the schema does not know (none should
// reach here) prints last, by name.
func writeTree(w io.Writer, s *config.Schema, e *yang.Entry, v any, indent string) {
	obj, _ := v.(map[string]any)
	var kids []*yang.Entry
	if e == nil {
		top := s.Children(nil)
		names := make([]string, 0, len(top))
		for n := range top {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			kids = append(kids, top[n])
		}
	} else {
		kids = yangtree.Children(e)
	}
	var keys []string
	if e != nil && e.IsList() {
		keys = strings.Fields(e.Key)
	}
	seen := map[string]bool{}
	for _, c := range kids {
		val, ok := obj[c.Name]
		if !ok {
			continue
		}
		seen[c.Name] = true
		if slices.Contains(keys, c.Name) {
			continue
		}
		writeNode(w, s, c, val, indent)
	}
	var rest []string
	for n := range obj {
		if !seen[n] && !slices.Contains(keys, n) {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	for _, n := range rest {
		fmt.Fprintf(w, "%s%s: %s\n", indent, n, text(obj[n]))
	}
}

func writeNode(w io.Writer, s *config.Schema, c *yang.Entry, val any, indent string) {
	switch {
	case c.IsLeaf() && isStamp(c):
		fmt.Fprintf(w, "%s%s: %s\n", indent, c.Name, stampText(val))
	case c.IsLeaf() || c.IsLeafList():
		fmt.Fprintf(w, "%s%s: %s\n", indent, c.Name, text(val))
	case c.IsList():
		entries, _ := val.([]any)
		for _, en := range entries {
			fmt.Fprintf(w, "%s%s%s\n", indent, c.Name, entryKeys(c, en))
			writeTree(w, s, c, en, indent+"  ")
		}
	default:
		fmt.Fprintf(w, "%s%s\n", indent, c.Name)
		writeTree(w, s, c, val, indent+"  ")
	}
}

// entryKeys is a list entry's keys in the path syntax, [k=v] per key in
// the schema's key order.
func entryKeys(list *yang.Entry, en any) string {
	obj, _ := en.(map[string]any)
	var b strings.Builder
	for _, k := range strings.Fields(list.Key) {
		fmt.Fprintf(&b, "[%s=%s]", k, text(obj[k]))
	}
	return b.String()
}

// simple strips a module qualifier from a path element's name; the
// plain JSON encoding the CLI asks for names nodes without one.
func simple(name string) string {
	if _, n, ok := strings.Cut(name, ":"); ok {
		return n
	}
	return name
}
