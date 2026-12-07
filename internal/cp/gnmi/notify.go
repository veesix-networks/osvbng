// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"sort"
	"strconv"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// A Notification's timestamp is when its values were collected, not
// sent (gNMI 3.5.2.3; OS-10). A block of counters the user plane
// reported carries its collection time as the collected-at leaf beside
// them (ADR 0044 point 4, design/operational-state.md "The
// subscribers tree"); the Updates under such a container travel in a
// Notification of their own stamped with it, one per container, so the
// four leaves of one report share one collection time (OS-16) and a
// sample over many sessions is one Notification per session's report.
// Everything else is stamped with the time of the read.

// notifications splits the updates by collection time.
func notifications(tree *config.Tree, prefix *gpb.Path, upd []*gpb.Update, del []*gpb.Path, now int64) []*gpb.Notification {
	var rest []*gpb.Update
	groups := map[string]*gpb.Notification{}
	for _, u := range upd {
		at, container, ok := collectedAt(tree, toPathOf(u.Path))
		if !ok {
			rest = append(rest, u)
			continue
		}
		n := groups[container]
		if n == nil {
			n = &gpb.Notification{Timestamp: at, Prefix: prefix}
			groups[container] = n
		}
		n.Update = append(n.Update, u)
	}
	var out []*gpb.Notification
	if len(rest) > 0 || len(del) > 0 {
		out = append(out, &gpb.Notification{Timestamp: now, Prefix: prefix, Update: rest, Delete: del})
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, groups[k])
	}
	return out
}

// collectedAt is the collection time of a path at or under a counters
// container that holds a collected-at leaf in tree, with the
// container's path as the group's key; false for any other path.
func collectedAt(tree *config.Tree, p config.Path) (int64, string, bool) {
	for i, el := range p {
		if el.Name != "counters" {
			continue
		}
		container := p[:i+1]
		n, err := tree.Get(append(append(config.Path(nil), container...), config.Elem{Name: "collected-at"}))
		if err != nil {
			return 0, "", false
		}
		at, err := strconv.ParseUint(n.Lexical(), 10, 64)
		if err != nil { // covskip: the leaf is a vt:timestamp, which the tree parsed as uint64
			return 0, "", false
		}
		return int64(at), container.String(), true
	}
	return 0, "", false
}
