// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

// viewTable is one table of a view: a list path as `show` takes it and
// the columns printed, each a derived column's name or a path below
// the entry's state container. A view with no columns names a
// container and prints as a tree.
type viewTable struct {
	path    string
	columns []string
}

// views are the named shows, column selections declared as data (ADR
// 0044 point 10): a view never filters, sorts, joins or sums, so
// anything an operator needs that a view lacks is a leaf in a module,
// never code here. TestViewsAgainstTheSchema fails a path that does
// not resolve or a column that is not a leaf under the entry.
var views = map[string][]viewTable{
	"subscribers": {{
		path:    "/subscriber-management/subscribers/subscriber",
		columns: []string{"id", "access-protocol", "status", "circuit", "username", "mac-address", "ipv4-address", "resilience-group", "forwarding-member", "established-at"},
	}},
	"srg": {{
		path:    "/access/resilience-groups/resilience-group/members/member",
		columns: []string{"resilience-group", "user-plane", "requested-state", "operational-state", "condition", "detail"},
	}},
	"user-planes": {
		{path: "/user-planes/user-plane",
			columns: []string{"name", "associated", "dataplane", "applied-generation", "mirror-generation", "desired-generation", "last-audit-clean", "pending-dataplane-restart", "refused-entities", "host-findings"}},
		// What it does not hold of what was placed on it, and why.
		{path: "/user-planes/user-plane/state/refusals/refusal",
			columns: []string{"user-plane", "type", "id", "reason", "since"}},
		// What each user plane could carry a port on (ADR 0127 point 4).
		{path: "/user-planes/user-plane/state/devices/device",
			columns: []string{"user-plane", "name", "kernel-name", "driver", "mac", "link-up", "numa-node", "port"}},
	},
	// How each user plane shares its work (ADR 0134): a worker at its limit
	// is seen in packets-per-poll, and what it cost in queue-full-drops.
	"workers": {
		{path: "/user-planes/user-plane/load/workers/worker",
			columns: []string{"user-plane", "index", "cpu", "packets-per-poll", "polls-per-second", "counters/handed-over", "counters/hand-over-drops"}},
		{path: "/user-planes/user-plane/load/receive-queues/receive-queue",
			columns: []string{"user-plane", "port", "member", "queue", "worker", "counters/in-packets", "counters/in-octets"}},
		{path: "/user-planes/user-plane/load/receive-spreads/receive-spread",
			columns: []string{"user-plane", "port", "member", "software", "counters/rules-refused"}},
		{path: "/user-planes/user-plane/load/port-losses/port-loss",
			columns: []string{"user-plane", "port", "member", "counters/queue-full-drops", "counters/no-buffer-drops", "counters/port-buffer-drops", "counters/in-errors", "counters/out-errors"}},
		{path: "/user-planes/user-plane/load/buffer-pools/buffer-pool",
			columns: []string{"user-plane", "numa-node", "used", "available"}},
	},
	"pools": {
		{path: "/subscriber-management/ipv4-pools/ipv4-pool", columns: []string{"name", "prefix", "network-instance", "resilience-group", "allocated", "free"}},
		{path: "/subscriber-management/ipv6-pools/ipv6-pool", columns: []string{"name", "prefix", "network-instance", "resilience-group", "allocated", "free"}},
		{path: "/subscriber-management/pd-pools/pd-pool", columns: []string{"name", "prefix", "network-instance", "resilience-group", "allocated", "free"}},
	},
	"radius": {{
		path: "/subscriber-management/aaa/radius/server-groups/server-group/servers/server",
		columns: []string{"server-group", "address", "auth-port", "acct-port", "dead-since",
			"counters/access-requests", "counters/access-accepts", "counters/access-rejects", "counters/timeout-access-requests",
			"counters/accounting-requests", "counters/accounting-responses"},
	}},
	"components": {{
		path:    "/system/components/component",
		columns: []string{"name", "applied-generation", "desired-generation", "last-diff-size", "runs", "failures", "last-error"},
	}},
	"replica": {{path: "/system/state/replica"}},
}
