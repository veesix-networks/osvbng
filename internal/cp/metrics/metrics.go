// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package metrics is the CP's Prometheus reader (ADR 0044 point 9,
// OS-36; context/design/operational-state.md "The metrics component"):
// a component that serves /metrics on its own listener and, on each
// scrape, makes one call to the same state assembly gNMI reads and
// turns the tree into samples. There is no goroutine, ticker or cache
// of its own, so nothing is collected between scrapes and every value
// is the providers' answer at the scrape: v0's exporter polled about
// 40 show handlers every 10 s regardless (osvbng bbcf9e00
// pkg/telemetry/show.go) and cost 117 percent CPU at 48k subscribers.
//
// Labels are the keys of the model's lists above the session and
// nothing else (v0 ADR 0009's 192k-series incident was a per-session
// label): every source's path is checked against an allowlist of
// lists sized by configuration or by code when the collector is built,
// so a session id, a MAC, an address or a username cannot become a
// label. The subscribers list is never read; its counts are the core's
// statistics/sessions list.
//
// Resilience (rule 10): nothing is projected and nothing is stored. A
// replica that takes over answers its first scrape from what it
// rebuilt, and its counters restart with the process as Prometheus
// counters do.
package metrics

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openconfig/goyang/pkg/yang"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/veesix-networks/osvbng/internal/cp/component"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// leaf is one named leaf of a source's state container. An empty name
// gives the series the source's prefix alone (a drop's count, the
// session count).
type leaf struct {
	path    string
	name    string
	counter bool
}

// source is one node of the model the scrape walks: path is the node
// without keys, labels names the keys of every list on it in path and
// key order, leaves the state leaves exported by name. Every leaf of a
// counters container under the node's state is a counter as well, so
// a counter a module adds is exported with no code here.
type source struct {
	path   string
	labels []string
	prefix string
	leaves []leaf
	// instance adds the network_instance label from the node's state,
	// the pool's reference to its instance: the one label read from a
	// leaf, the only place the model ties a count to an instance.
	instance bool
}

func gauges(names ...string) []leaf {
	out := make([]leaf, len(names))
	for i, n := range names {
		out[i] = leaf{path: n, name: n}
	}
	return out
}

var count = []leaf{{path: "count", counter: true}}

func pool(kind string) source {
	return source{path: "/subscriber-management/" + kind + "s/" + kind, labels: []string{"pool"}, prefix: "osvbng_" + strings.ReplaceAll(kind, "-", "_"), leaves: gauges("allocated", "free"), instance: true}
}

func drops(root, prefix string) source {
	return source{path: root + "/drops/drop", labels: []string{"reason"}, prefix: prefix + "_drops", leaves: count}
}

// sources is the scrape, as data (design/operational-state.md "The
// collector").
var sources = []source{
	{path: "/system", prefix: "osvbng_system", leaves: gauges("converged")},
	{path: "/system/components/component", labels: []string{"component"}, prefix: "osvbng_component",
		leaves: append(gauges("applied-generation", "desired-generation", "last-diff-size", "last-run-at"), leaf{"runs", "runs", true}, leaf{"failures", "failures", true})},
	{path: "/user-planes/user-plane", labels: []string{"user_plane"}, prefix: "osvbng_user_plane",
		leaves: gauges("associated", "association-epoch", "applied-generation", "dataplane-epoch", "mirror-generation", "desired-generation", "last-audit-clean", "last-audit-at", "pending-dataplane-restart", "refused-entities")},
	{path: "/user-planes/user-plane/ports/port", labels: []string{"user_plane", "port"}, prefix: "osvbng_user_plane_port", leaves: gauges("link-up", "speed-mbps")},
	// ADR 0134: a scrape asks each user plane once.
	{path: "/user-planes/user-plane/load/workers/worker", labels: []string{"user_plane", "worker"}, prefix: "osvbng_user_plane_worker", leaves: gauges("packets-per-poll", "polls-per-second")},
	{path: "/user-planes/user-plane/load/receive-queues/receive-queue", labels: []string{"user_plane", "port", "member", "queue"}, prefix: "osvbng_user_plane_receive_queue", leaves: gauges("worker")},
	{path: "/user-planes/user-plane/load/receive-spreads/receive-spread", labels: []string{"user_plane", "port", "member"}, prefix: "osvbng_user_plane_receive_spread"},
	{path: "/user-planes/user-plane/load/port-losses/port-loss", labels: []string{"user_plane", "port", "member"}, prefix: "osvbng_user_plane_port"},
	{path: "/user-planes/user-plane/load/buffer-pools/buffer-pool", labels: []string{"user_plane", "numa_node"}, prefix: "osvbng_user_plane_buffers", leaves: gauges("used", "available")},
	{path: "/access/resilience-groups/resilience-group/members/member", labels: []string{"resilience_group", "user_plane"}, prefix: "osvbng_resilience_group_member",
		leaves: gauges("requested-state", "operational-state", "condition")},
	{path: "/subscriber-management/statistics/sessions/session-count", labels: []string{"status", "access_protocol", "resilience_group", "user_plane"}, prefix: "osvbng_subscriber_sessions",
		leaves: []leaf{{path: "count"}}},
	// ADR 0109 point 9: the sessions BFD is enabled for by the state of
	// their BFD session, a closed set of six.
	{path: "/subscriber-management/statistics/bfd-sessions/bfd-session-count", labels: []string{"bfd_state"}, prefix: "osvbng_subscriber_bfd_sessions",
		leaves: []leaf{{path: "count"}}},
	{path: "/subscriber-management/statistics", prefix: "osvbng_subscriber_management"},
	drops("/subscriber-management", "osvbng_subscriber_management"),
	{path: "/subscriber-management/ipoe/statistics", prefix: "osvbng_ipoe"},
	drops("/subscriber-management/ipoe", "osvbng_ipoe"),
	{path: "/subscriber-management/ipoe/profiles/profile/ipv4/servers/server", labels: []string{"ipoe_profile", "server"}, prefix: "osvbng_ipoe_ipv4_server", leaves: gauges("last-reply-at")},
	{path: "/subscriber-management/ipoe/profiles/profile/ipv6/servers/server", labels: []string{"ipoe_profile", "server"}, prefix: "osvbng_ipoe_ipv6_server", leaves: gauges("last-reply-at")},
	{path: "/subscriber-management/pppoe/statistics", prefix: "osvbng_pppoe"},
	drops("/subscriber-management/pppoe", "osvbng_pppoe"),
	{path: "/subscriber-management/aaa/radius/server-groups/server-group", labels: []string{"server_group"}, prefix: "osvbng_radius_server_group"},
	{path: "/subscriber-management/aaa/radius/server-groups/server-group/servers/server", labels: []string{"server_group", "server"}, prefix: "osvbng_radius_server", leaves: gauges("dead-since")},
	drops("/subscriber-management/aaa/radius", "osvbng_radius"),
	{path: "/subscriber-management/aaa/policies/policy/radius", labels: []string{"policy"}, prefix: "osvbng_aaa_policy_radius"},
	pool("ipv4-pool"), pool("ipv6-pool"), pool("pd-pool"),
}

// prefixes is what one scrape asks the assembly for: the sources'
// subtrees and never the subscribers list, and /access/resilience-
// groups rather than /access, which keeps the circuits' re-export (one
// per subscriber on a 1:1 VLAN) out of the scrape.
var prefixes = []string{
	"/system", "/user-planes", "/access/resilience-groups",
	"/subscriber-management/statistics", "/subscriber-management/drops",
	"/subscriber-management/ipoe", "/subscriber-management/pppoe", "/subscriber-management/aaa",
	"/subscriber-management/ipv4-pools", "/subscriber-management/ipv6-pools", "/subscriber-management/pd-pools",
}

// allowed is every list whose keys may be a label: each sized by the
// configuration or by the code, never by the subscribers (ADR 0044
// point 9, Brandon 2026-10-27). subscriber, circuit and the local user
// list are not here and never will be.
var allowed = map[string]bool{
	"component": true, "user-plane": true, "port": true, "worker": true, "receive-queue": true, "receive-spread": true, "port-loss": true, "buffer-pool": true, "resilience-group": true, "member": true,
	"session-count": true, "bfd-session-count": true, "drop": true, "profile": true, "server-group": true, "server": true,
	"policy": true, "ipv4-pool": true, "ipv6-pool": true, "pd-pool": true,
}

// checkSources resolves every source in the schema and refuses one
// that crosses a list not on the allowlist or names the wrong number
// of labels for the keys it crosses.
func checkSources(s *config.Schema, srcs []source) error {
	for _, src := range srcs {
		p, err := config.ParsePath(src.path)
		if err != nil {
			return err
		}
		keys := 0
		var e *yang.Entry
		for _, el := range p {
			// The schema's own walk: Resolve wants keys to descend a
			// list, and a source names every entry.
			if e = s.Children(e)[el.Name]; e == nil {
				return fmt.Errorf("metrics source %s: no schema node %s", src.path, el.Name)
			}
			if !e.IsList() {
				continue
			}
			if !allowed[e.Name] {
				return fmt.Errorf("metrics source %s: list %s may not be a label", src.path, e.Name)
			}
			keys += len(strings.Fields(e.Key))
		}
		if keys != len(src.labels) {
			return fmt.Errorf("metrics source %s: %d keys, %d labels", src.path, keys, len(src.labels))
		}
	}
	return nil
}

// Collector is the scrape: an unchecked prometheus.Collector (Describe
// sends nothing) whose families follow the tree.
type Collector struct {
	cfg      *config.Component
	srcs     []source
	prefixes []config.Path
}

// NewCollector checks the sources against the schema and the label
// allowlist.
func NewCollector(cfg *config.Component) (*Collector, error) {
	return newCollector(cfg, sources)
}

func newCollector(cfg *config.Component, srcs []source) (*Collector, error) {
	if err := checkSources(cfg.Schema(), srcs); err != nil {
		return nil, err
	}
	c := &Collector{cfg: cfg, srcs: srcs}
	for _, p := range prefixes {
		c.prefixes = append(c.prefixes, config.MustParsePath(p))
	}
	return c, nil
}

// Describe sends nothing: the collector is unchecked.
func (c *Collector) Describe(chan<- *prometheus.Desc) {}

// Collect assembles the state once and walks every source over it.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	tree, err := c.cfg.State(context.Background(), nil, c.prefixes)
	if err != nil { // covskip: the prefixes are fixed and every one resolves in the product's schema, which NewCollector's check of the sources already walked
		ch <- prometheus.NewInvalidMetric(prometheus.NewDesc("osvbng_state_assembly_error", "The state assembly refused the scrape.", nil, nil), err)
		return
	}
	for _, src := range c.srcs {
		p := config.MustParsePath(src.path)
		each(tree.Root(), p, nil, func(n *config.Node, keys []string) {
			emit(ch, src, n, keys)
		})
	}
}

// each walks the path from n, every entry of every list on the way,
// collecting the key values in key order, and calls fn at the end.
func each(n *config.Node, p config.Path, keys []string, fn func(*config.Node, []string)) {
	if len(p) == 0 {
		fn(n, keys)
		return
	}
	child := n.Child(p[0].Name)
	if child == nil {
		return
	}
	e := child.Entry()
	if !e.IsList() {
		each(child, p[1:], keys, fn)
		return
	}
	for _, en := range child.Entries() {
		k := append([]string(nil), keys...)
		for _, name := range strings.Fields(e.Key) {
			k = append(k, lexical(en.Child(name)))
		}
		each(en, p[1:], k, fn)
	}
}

func lexical(n *config.Node) string {
	if n == nil {
		return ""
	}
	return n.Lexical()
}

// emit turns one source node's state into samples: the named leaves,
// then every leaf of its counters container. An absent leaf is an
// absent series (rfc8342 5.3: nothing is in use), never a zero.
func emit(ch chan<- prometheus.Metric, src source, n *config.Node, keys []string) {
	st := n.Child("state")
	if st == nil {
		return
	}
	names := append([]string(nil), src.labels...)
	values := append([]string(nil), keys...)
	if src.instance {
		names = append(names, "network_instance")
		values = append(values, lexical(st.Child("network-instance")))
	}
	for _, l := range src.leaves {
		if v := st.Child(l.path); v != nil {
			sample(ch, metricName(src.prefix, l.name), l.counter, v, names, values)
		}
	}
	cs := st.Child("counters")
	if cs == nil {
		return
	}
	leaves := make([]string, 0, len(cs.Entry().Dir))
	for name := range cs.Entry().Dir {
		leaves = append(leaves, name)
	}
	sort.Strings(leaves)
	for _, name := range leaves {
		if v := cs.Child(name); v != nil {
			sample(ch, metricName(src.prefix, name), true, v, names, values)
		}
	}
}

func metricName(prefix, leaf string) string {
	if leaf == "" {
		return prefix
	}
	return prefix + "_" + snake(leaf)
}

func snake(s string) string { return strings.ReplaceAll(s, "-", "_") }

// sample renders one leaf by its YANG type: an integer as itself, a
// boolean 1 or 0, a vt:timestamp (nanoseconds since the epoch) as
// seconds under a _timestamp_seconds name, an enumeration as an
// OpenMetrics state set over the values the schema declares. A string
// is not a metric, and a value the type does not parse is dropped
// rather than emitted wrong (the view already refused it, OS-20).
func sample(ch chan<- prometheus.Metric, name string, counter bool, n *config.Node, labels, values []string) {
	e := n.Entry()
	help := strings.Join(strings.Fields(e.Description), " ")
	typ := prometheus.GaugeValue
	if counter {
		typ = prometheus.CounterValue
		name += "_total"
	}
	lex := n.Lexical()
	switch e.Type.Kind {
	case yang.Ybool:
		v := 0.0
		if lex == "true" {
			v = 1
		}
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(name, help, labels, nil), typ, v, values...)
	case yang.Yenum:
		label := snake(e.Name)
		desc := prometheus.NewDesc(name, help, append(append([]string(nil), labels...), label), nil)
		for _, val := range e.Type.Enum.Names() {
			v := 0.0
			if val == lex {
				v = 1
			}
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v, append(append([]string(nil), values...), val)...)
		}
	case yang.Yint8, yang.Yint16, yang.Yint32, yang.Yint64, yang.Yuint8, yang.Yuint16, yang.Yuint32, yang.Yuint64:
		v, err := strconv.ParseFloat(lex, 64)
		if err != nil { // covskip: the tree holds only values the leaf's type parsed (config.View, OS-20)
			return
		}
		if e.Type.Name == "timestamp" {
			name, v = name+"_timestamp_seconds", v/1e9
		}
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(name, help, labels, nil), typ, v, values...)
	}
}

// Listener is the component: /metrics over plain HTTP on its own
// address (the default is loopback, deny by default as gNMI's is),
// with the collector and the Go and process collectors (the CP's own
// CPU and memory, the figure v0's incident was found by).
type Listener struct {
	*component.Base
	addr string
	reg  *prometheus.Registry
	srv  *http.Server
}

// NewListener builds the registry over the collectors: the tree's
// Collector on a leader, and beside it whatever reads no tree (the
// replica's own, ADR 0055 point 8), which is all a follower has: it
// serves nothing but this listener and assembles no state (point 2).
func NewListener(addr string, cs ...prometheus.Collector) *Listener {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(cs...)
	return &Listener{Base: component.NewBase("metrics", component.StateNotReady), addr: addr, reg: reg}
}

// Start binds and serves; a bind failure is the error.
func (l *Listener) Start(context.Context) error {
	lis, err := net.Listen("tcp", l.addr)
	if err != nil {
		return fmt.Errorf("metrics listen %s: %w", l.addr, err)
	}
	l.addr = lis.Addr().String()
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(l.reg, promhttp.HandlerOpts{}))
	l.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	// Serve returns ErrServerClosed after Shutdown, and otherwise only
	// if the listener breaks under it, which nothing here can repair.
	go func() { _ = l.srv.Serve(lis) }()
	l.SetState(component.StateReady)
	l.SignalReady()
	return nil
}

// Addr is the bound address (a :0 test listener's port).
func (l *Listener) Addr() string { return l.addr }

// Stop shuts the server down; a scrape in flight finishes or the
// context ends it.
func (l *Listener) Stop(ctx context.Context) error {
	l.SetState(component.StateDraining)
	if l.srv == nil {
		return nil
	}
	return l.srv.Shutdown(ctx)
}
