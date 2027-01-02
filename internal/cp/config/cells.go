// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openconfig/goyang/pkg/yang"

	"github.com/veesix-networks/osvbng/internal/yangtree"
)

// The cells of a list: what an operator's show of a large list prints,
// rendered in the CP as the text of each column asked for and nothing
// else (osvbng #1110; context/design/cli-grammar.md "A show that is
// bounded"). Brandon's bar, 2027-01-02: fifty thousand lines printed
// in no more than 200 ms.
//
// A page of rows (Rows) still built an object for every block of
// every subscriber, 18 KB a row for the ten leaves a table prints,
// and the CLI decoded each row back into objects to lay it out: 2.2 s
// for 50,000 sessions. A cell is written once, from the record that
// holds it to the page that is sent, and the page is lines of text:
// the cells of a row with a tab between them.

// CellColumn is one column of a list's table: its header and where
// its value is inside an entry, a key of the list (id) or a leaf
// below the entry (state, circuit).
type CellColumn struct {
	Name string
	Path []string
	// Stamp marks a leaf of osvbng-types' timestamp: nanoseconds since
	// the Unix epoch, printed as the instant in UTC.
	Stamp bool
}

// CellProvider is a StateProvider that writes the leaves directly
// under an entry's state container as cells, with no object between:
// the provider that holds a large list's records. Whatever it does
// not answer (a leaf inside a block another provider adds) is read
// through Rows, at that path's cost.
type CellProvider interface {
	// CellLeaves is the names of the leaves directly under the state
	// container of the list's entries that Cells answers; nil for a
	// list that is not the provider's.
	CellLeaves(list Path) []string
	// Cells renders the entries of keys in that order. For each entry
	// it holds it resets row, sets the leaves it has a value for, by
	// their place in leaves, and calls emit with the entry's key; it
	// stops when emit returns false. Under Provide's rule: no lock a
	// packet path waits on is held across a call to emit.
	Cells(list Path, keys []string, leaves []string, row *CellRow, emit func(key string) bool)
}

// CellRow is one entry's cells as a provider sets them: a string as
// it is held, a number unformatted. A leaf that is not set is absent.
type CellRow struct {
	kind []uint8
	text []string
	num  []uint64
}

const (
	cellAbsent = iota
	cellText
	cellNumber
)

// Reset makes the row of n leaves, none set.
func (r *CellRow) Reset(n int) {
	if cap(r.kind) < n {
		r.kind, r.text, r.num = make([]uint8, n), make([]string, n), make([]uint64, n)
	}
	r.kind, r.text, r.num = r.kind[:n], r.text[:n], r.num[:n]
	clear(r.kind)
}

// String sets leaf i to a value held as text; an empty one is absent,
// as a provider leaves an empty leaf out of its state (OS-19).
func (r *CellRow) String(i int, v string) {
	if v != "" {
		r.kind[i], r.text[i] = cellText, v
	}
}

// Uint sets leaf i to a number.
func (r *CellRow) Uint(i int, v uint64) { r.kind[i], r.num[i] = cellNumber, v }

// CellColumns resolves a table's columns for the state list at list:
// those named, each a key, a leaf directly under the entry's state
// container, or a path below that container (counters/in-octets); or,
// with none named, the list's keys and then the leaves and leaf-lists
// directly under state in the module's order, less one that repeats a
// key. It is the CLI's own rule for a table's columns (internal/cli
// render.go columns and selectColumns), here so the CP can answer a
// table to a reader that holds no schema.
func (c *Component) CellColumns(list Path, names []string) ([]CellColumn, error) {
	e, ok := c.rowList(list)
	if !ok {
		return nil, fmt.Errorf("%s is not a list of state with one key", list)
	}
	state := c.schema.Children(e)["state"]
	var all []CellColumn
	all = append(all, CellColumn{Name: e.Key, Path: []string{e.Key}})
	if state != nil {
		for _, child := range yangtree.Children(state) {
			if (!child.IsLeaf() && !child.IsLeafList()) || child.Name == e.Key {
				continue
			}
			all = append(all, CellColumn{Name: child.Name, Path: []string{"state", child.Name}, Stamp: isStampLeaf(child)})
		}
	}
	if len(names) == 0 {
		return all, nil
	}
	out := make([]CellColumn, 0, len(names))
	for _, name := range names {
		if i := slices.IndexFunc(all, func(col CellColumn) bool { return col.Name == name }); i >= 0 {
			out = append(out, all[i])
			continue
		}
		leaf := state
		for _, part := range strings.Split(name, "/") {
			if leaf == nil {
				break
			}
			leaf = c.schema.Children(leaf)[part]
		}
		if leaf == nil || (!leaf.IsLeaf() && !leaf.IsLeafList()) {
			return nil, fmt.Errorf("column %s is not a leaf of %s", name, e.Name)
		}
		out = append(out, CellColumn{Name: name, Path: append([]string{"state"}, strings.Split(name, "/")...), Stamp: isStampLeaf(leaf)})
	}
	return out, nil
}

// isStampLeaf reports a leaf of osvbng-types' timestamp typedef.
func isStampLeaf(e *yang.Entry) bool {
	return e.IsLeaf() && e.Type != nil && e.Type.Name == "timestamp" && e.Type.Kind == yang.Yuint64
}

// CellsRead is one read of a list's cells: the columns, the filter
// and how many rows are still wanted.
type CellsRead struct {
	Columns []CellColumn
	// Where is the place in Columns of the cell a row is kept by, -1
	// for every row: the cell's text is Value, or begins with it when
	// Prefix is set.
	Where  int
	Value  string
	Prefix bool
	// Limit is the most rows to append, 0 for all of them.
	Limit int
	// Show is how many of Columns, from the first, are written; 0 for
	// all of them. A column past it is read only to keep rows by.
	Show int
}

// Cells appends to dst the rows of the entries of keys, in that
// order, a line a row with a tab between its cells (AppendCell), and
// says how many rows it appended and how many of keys it read to do
// it: fewer than all when the limit was met. An entry no provider
// holds is not a row; a cell with no value is "-".
func (c *Component) Cells(ctx context.Context, list Path, keys []string, rd CellsRead, dst []byte) (out []byte, rows, read int) {
	e, ok := c.rowList(list)
	if !ok {
		return dst, 0, len(keys)
	}
	// The row as it is written, and whether it stays: the filter reads
	// the cell it names out of what was just appended.
	start, whereAt, whereEnd, shown := len(dst), 0, 0, 0
	last := rd.Show - 1
	if rd.Show == 0 {
		last = len(rd.Columns) - 1
	}
	keep := func() bool {
		if rd.Where < 0 {
			return true
		}
		cell := dst[whereAt:whereEnd]
		if rd.Prefix {
			return bytes.HasPrefix(cell, []byte(rd.Value))
		}
		return string(cell) == rd.Value
	}
	end := func() bool {
		if !keep() {
			dst = dst[:start]
			return true
		}
		dst = append(dst[:shown], '\n')
		rows++
		return rd.Limit == 0 || rows < rd.Limit
	}

	if p, leaves, slot := c.cellProvider(list, e, rd.Columns); p != nil {
		var row CellRow
		n := 0
		p.Cells(list, keys, leaves, &row, func(key string) bool {
			// The keys before this one that the provider passed over
			// are read too.
			for n < len(keys) && keys[n] != key {
				n++
			}
			n++
			start = len(dst)
			for i, col := range rd.Columns {
				if i > 0 {
					dst = append(dst, '\t')
				}
				at := len(dst)
				s := slot[i]
				switch {
				case s < 0:
					dst = AppendCell(dst, key)
				case row.kind[s] == cellText:
					dst = AppendCell(dst, row.text[s])
				case row.kind[s] == cellNumber && col.Stamp:
					dst = time.Unix(0, int64(row.num[s])).UTC().AppendFormat(dst, time.RFC3339Nano)
				case row.kind[s] == cellNumber:
					dst = strconv.AppendUint(dst, row.num[s], 10)
				default:
					dst = append(dst, '-')
				}
				if i == rd.Where {
					whereAt, whereEnd = at, len(dst)
				}
				if i == last {
					shown = len(dst)
				}
			}
			return end()
		})
		if rd.Limit == 0 || rows < rd.Limit {
			n = len(keys)
		}
		return dst, rows, n
	}

	// A column no cell provider answers: the entries as objects, and
	// each cell out of its object.
	objs, _ := c.Rows(ctx, list, keys)
	byKey := make(map[string]map[string]any, len(objs))
	for _, o := range objs {
		m := o.(map[string]any)
		byKey[fmt.Sprint(m[e.Key])] = m
	}
	for n, key := range keys {
		obj := byKey[key]
		if obj == nil {
			continue
		}
		start = len(dst)
		for i, col := range rd.Columns {
			if i > 0 {
				dst = append(dst, '\t')
			}
			at := len(dst)
			var v any = obj
			for _, part := range col.Path {
				m, _ := v.(map[string]any)
				v = m[part]
			}
			dst = AppendCell(dst, CellText(v, col.Stamp))
			if i == rd.Where {
				whereAt, whereEnd = at, len(dst)
			}
			if i == last {
				shown = len(dst)
			}
		}
		if !end() {
			return dst, rows, n + 1
		}
	}
	return dst, rows, len(keys)
}

// cellProvider is the provider that answers every column of a read as
// cells, with the leaves to ask it for and each column's place among
// them (-1 for the list's key); nil when a column is one no provider
// answers so.
func (c *Component) cellProvider(list Path, e *yang.Entry, cols []CellColumn) (CellProvider, []string, []int) {
	for _, sp := range c.providers {
		p, ok := sp.(CellProvider)
		if !ok || !list.HasPrefix(sp.Prefix()) {
			continue
		}
		has := p.CellLeaves(list)
		if has == nil {
			continue
		}
		leaves := make([]string, 0, len(cols))
		slot := make([]int, len(cols))
		all := true
		for i, col := range cols {
			switch {
			case len(col.Path) == 1 && col.Path[0] == e.Key:
				slot[i] = -1
			case len(col.Path) == 2 && col.Path[0] == "state" && slices.Contains(has, col.Path[1]):
				slot[i] = len(leaves)
				leaves = append(leaves, col.Path[1])
			default:
				all = false
			}
		}
		if all {
			return p, leaves, slot
		}
	}
	return nil, nil, nil
}

// CellText is a value of the state tree's JSON as a table prints it:
// a string as it is and the empty one as "", a number in digits, a
// leaf-list's values with commas between them, an absent value "-",
// and a timestamp as its instant in UTC (RFC 3339, with its
// nanoseconds). The CLI prints a table read as objects by the same
// function, so the two cannot differ.
func CellText(v any, stamp bool) string {
	if stamp {
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case json.Number:
			s = x.String()
		case uint64:
			return time.Unix(0, int64(x)).UTC().Format(time.RFC3339Nano)
		}
		if ns, err := strconv.ParseInt(s, 10, 64); err == nil && s != "" {
			return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
		}
	}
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
		return strconv.FormatBool(x)
	case uint64:
		return strconv.FormatUint(x, 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case []string:
		if len(x) == 0 {
			return "-"
		}
		return strings.Join(x, ",")
	case []any:
		if len(x) == 0 {
			return "-"
		}
		parts := make([]string, len(x))
		for i, el := range x {
			parts[i] = CellText(el, false)
		}
		return strings.Join(parts, ",")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// AppendCell appends a cell's text to a page of cells. A tab ends a
// cell and a newline a row, so the three characters a cell cannot
// hold as they are go in as \t, \n and \\ (ReadCell).
func AppendCell(dst []byte, s string) []byte {
	plain := true
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == '\t' || c == '\n' || c == '\\' {
			plain = false
			break
		}
	}
	if plain {
		return append(dst, s...)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\\':
			dst = append(dst, '\\', '\\')
		default:
			dst = append(dst, s[i])
		}
	}
	return dst
}

// ReadCell is a cell's text as it was before AppendCell.
func ReadCell(cell []byte) []byte {
	if bytes.IndexByte(cell, '\\') < 0 {
		return cell
	}
	out := make([]byte, 0, len(cell))
	for i := 0; i < len(cell); i++ {
		if cell[i] == '\\' && i+1 < len(cell) {
			i++
			switch cell[i] {
			case 't':
				out = append(out, '\t')
			case 'n':
				out = append(out, '\n')
			default:
				out = append(out, cell[i])
			}
			continue
		}
		out = append(out, cell[i])
	}
	return out
}
