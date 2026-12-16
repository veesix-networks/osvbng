// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/radius"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/system"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }

// stub is a provider that merges fixed state objects and counts its
// calls: the stand-in for a component's memory.
type stub struct {
	prefix config.Path
	merges map[string]map[string]any
	calls  atomic.Int32
}

func (s *stub) Prefix() config.Path { return s.prefix }

func (s *stub) Provide(_ context.Context, _ config.Path, v *config.View) error {
	s.calls.Add(1)
	for p, obj := range s.merges {
		if err := v.Merge(config.MustParsePath(p), obj); err != nil {
			return err
		}
	}
	return nil
}

const document = `{
  "system": {"config": {"name": "bng-test"}},
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "internet", "type": "L3VRF"}}]},
  "access": {"resilience-groups": {"resilience-group": [
    {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]}},
  "subscriber-management": {
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "network-instance": "internet"}}]},
    "ipoe": {"profiles": {"profile": [{"config": {"name": "relay", "mode": "RELAY"},
      "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET"}, "servers": {"server": [{"config": {"address": "10.100.4.2"}}]}}}]}},
    "aaa": {
      "radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "osvbng"},
        "servers": {"server": [{"config": {"address": "172.31.100.20", "secret-key": "s"}}]}}]}},
      "policies": {"policy": [{"config": {"name": "line", "authentication-provider": "RADIUS", "username-format": "$circuit-id$"},
        "radius": {"config": {"authentication-group": "g1"}}}]},
      "users": {"user": [{"config": {"username": "alice@isp"}}]}}
  }
}`

const (
	sessionID = "sess-ac-1-020000000001"
	mac       = "02:00:00:00:00:01"
	address   = "10.1.1.10"
	username  = "alice@isp"
	sentAt    = uint64(1_700_000_000_000_000_000)
)

type rig struct {
	cfg   *config.Component
	stubs []*stub
	subs  *stub
}

// newRig is the product's schema with the configuration above applied
// and every provider a stub, so each sample can be compared with the
// leaf the same assembly answers.
func newRig(t *testing.T) *rig {
	t.Helper()
	cfg, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		system.Registration(&system.Identity{}, nil), userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), radius.Registration(), ipoe.Registration(), ppp.Registration(), pppoe.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := cfg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Stop(context.Background()) })
	v, err := config.DecodeJSON([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
	// The components whose re-exports the scrape reads; access and
	// network-instances place on a UP, which this rig has none of.
	applied := func() bool {
		st := cfg.Statuses()
		for _, name := range []string{"system", "user-planes", "subscriber-management", "ipam", "ipoe", "aaa", "radius"} {
			if st[name].Generation != 1 {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(5 * time.Second)
	for !applied() {
		if time.Now().After(deadline) {
			t.Fatal("the configuration never converged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := &rig{cfg: cfg}
	add := func(prefix string, merges map[string]map[string]any) *stub {
		s := &stub{prefix: config.MustParsePath(prefix), merges: merges}
		r.stubs = append(r.stubs, s)
		return s
	}
	add("/user-planes", map[string]map[string]any{
		"/user-planes/user-plane[name=up1]/state":                          {"associated": true, "applied-generation": uint64(3), "last-audit-at": sentAt, "dataplane": "vpp"},
		"/user-planes/user-plane[name=up1]/ports/port[name=access0]/state": {"link-up": true, "speed-mbps": uint32(10000)},
	})
	add("/access", map[string]map[string]any{
		"/access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up1]/state": {"requested-state": "ACTIVE", "operational-state": "ACTIVE", "condition": "UP", "detail": "ready"},
	})
	add("/subscriber-management/statistics", map[string]map[string]any{
		"/subscriber-management/statistics/state": {"counters": map[string]any{"keepalive-timeouts": uint64(2)}},
		"/subscriber-management/statistics/sessions/session-count[status=ESTABLISHED][access-protocol=IPOE][resilience-group=srg-1][user-plane=up1]/state": {"status": "ESTABLISHED", "access-protocol": "IPOE", "resilience-group": "srg-1", "user-plane": "up1", "count": uint32(1)},
		"/subscriber-management/statistics/sessions/session-count[status=ADMITTING][access-protocol=][resilience-group=][user-plane=]/state":               {"status": "ADMITTING", "count": uint32(1)},
		"/subscriber-management/drops/drop[reason=refused: authenticate]/state":                                                                            {"reason": "refused: authenticate", "count": uint64(4)},
		"/subscriber-management/statistics/bfd-sessions/bfd-session-count[bfd-state=UP]/state":                                                             {"bfd-state": "UP", "count": uint32(3)},
		"/subscriber-management/statistics/bfd-sessions/bfd-session-count[bfd-state=NOT_REPORTED]/state":                                                   {"bfd-state": "NOT_REPORTED", "count": uint32(1)},
	})
	add("/subscriber-management/ipoe", map[string]map[string]any{
		"/subscriber-management/ipoe/statistics/state":                                                           {"counters": map[string]any{"dhcpv4-offers": uint64(5), "dhcpv4-acks": uint64(5)}},
		"/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers/server[address=10.100.4.2]/state": {"last-reply-at": sentAt, "counters": map[string]any{"forwarded": uint64(7), "replies": uint64(6)}},
	})
	add("/subscriber-management/aaa", map[string]map[string]any{
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state":                                       {"counters": map[string]any{"refused": uint64(1)}},
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state": {"dead-since": sentAt, "counters": map[string]any{"access-requests": uint64(9)}},
		"/subscriber-management/aaa/policies/policy[name=line]/radius/state":                                                {"counters": map[string]any{"refused": uint64(1)}},
		"/subscriber-management/aaa/radius/drops/drop[reason=framed-route unparsed]/state":                                  {"reason": "framed-route unparsed", "count": uint64(1)},
	})
	add("/subscriber-management/ipv4-pools", map[string]map[string]any{
		"/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state": {"allocated": uint32(1), "free": uint32(252)},
	})
	// The subscribers list holds a session whose every identity the
	// scrape must never carry, and which the scrape must never read.
	r.subs = add("/subscriber-management/subscribers", map[string]map[string]any{
		"/subscriber-management/subscribers/subscriber[id=" + sessionID + "]/state": {"id": sessionID, "status": "ESTABLISHED", "mac-address": mac, "ipv4-address": address, "username": username, "circuit": "ac-1"},
	})
	providers := make([]config.StateProvider, len(r.stubs))
	for i, s := range r.stubs {
		providers[i] = s
	}
	if err := cfg.AddProviders(providers...); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) collector(t *testing.T) *Collector {
	t.Helper()
	c, err := NewCollector(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// series is one sample by name and its labels as name=value pairs.
type series struct {
	name   string
	labels map[string]string
	value  float64
	typ    dto.MetricType
}

func scrape(t *testing.T, c prometheus.Collector) []series {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []series
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			s := series{name: mf.GetName(), labels: map[string]string{}, typ: mf.GetType()}
			for _, lp := range m.GetLabel() {
				s.labels[lp.GetName()] = lp.GetValue()
			}
			if m.Gauge != nil {
				s.value = m.GetGauge().GetValue()
			} else {
				s.value = m.GetCounter().GetValue()
			}
			out = append(out, s)
		}
	}
	return out
}

func find(ss []series, name string, labels map[string]string) (series, bool) {
	for _, s := range ss {
		if s.name != name || len(s.labels) != len(labels) {
			continue
		}
		match := true
		for k, v := range labels {
			if s.labels[k] != v {
				match = false
			}
		}
		if match {
			return s, true
		}
	}
	return series{}, false
}

// OS-36: the families' names, types and label names, from the model's
// lists above the session; an absent leaf is an absent series.
func TestScrapeFamiliesAndLabels(t *testing.T) {
	r := newRig(t)
	ss := scrape(t, r.collector(t))
	gauge, counter := dto.MetricType_GAUGE, dto.MetricType_COUNTER
	for _, w := range []struct {
		name   string
		labels map[string]string
		value  float64
		typ    dto.MetricType
	}{
		// access and network-instances wait on a UP the rig lacks.
		{"osvbng_system_converged", map[string]string{}, 0, gauge},
		{"osvbng_user_plane_associated", map[string]string{"user_plane": "up1"}, 1, gauge},
		{"osvbng_user_plane_applied_generation", map[string]string{"user_plane": "up1"}, 3, gauge},
		{"osvbng_user_plane_last_audit_at_timestamp_seconds", map[string]string{"user_plane": "up1"}, 1.7e9, gauge},
		{"osvbng_user_plane_port_link_up", map[string]string{"user_plane": "up1", "port": "access0"}, 1, gauge},
		{"osvbng_user_plane_port_speed_mbps", map[string]string{"user_plane": "up1", "port": "access0"}, 10000, gauge},
		{"osvbng_resilience_group_member_operational_state", map[string]string{"resilience_group": "srg-1", "user_plane": "up1", "operational_state": "ACTIVE"}, 1, gauge},
		{"osvbng_resilience_group_member_operational_state", map[string]string{"resilience_group": "srg-1", "user_plane": "up1", "operational_state": "BACKUP"}, 0, gauge},
		{"osvbng_resilience_group_member_condition", map[string]string{"resilience_group": "srg-1", "user_plane": "up1", "condition": "UP"}, 1, gauge},
		{"osvbng_subscriber_sessions", map[string]string{"status": "ESTABLISHED", "access_protocol": "IPOE", "resilience_group": "srg-1", "user_plane": "up1"}, 1, gauge},
		{"osvbng_subscriber_sessions", map[string]string{"status": "ADMITTING", "access_protocol": "", "resilience_group": "", "user_plane": ""}, 1, gauge},
		// ADR 0109 point 9: the sessions BFD is enabled for, by state.
		{"osvbng_subscriber_bfd_sessions", map[string]string{"bfd_state": "UP"}, 3, gauge},
		{"osvbng_subscriber_bfd_sessions", map[string]string{"bfd_state": "NOT_REPORTED"}, 1, gauge},
		{"osvbng_subscriber_management_keepalive_timeouts_total", map[string]string{}, 2, counter},
		{"osvbng_subscriber_management_drops_total", map[string]string{"reason": "refused: authenticate"}, 4, counter},
		{"osvbng_ipoe_dhcpv4_offers_total", map[string]string{}, 5, counter},
		{"osvbng_ipoe_ipv4_server_forwarded_total", map[string]string{"ipoe_profile": "relay", "server": "10.100.4.2"}, 7, counter},
		{"osvbng_ipoe_ipv4_server_last_reply_at_timestamp_seconds", map[string]string{"ipoe_profile": "relay", "server": "10.100.4.2"}, 1.7e9, gauge},
		{"osvbng_radius_server_group_refused_total", map[string]string{"server_group": "g1"}, 1, counter},
		{"osvbng_radius_server_access_requests_total", map[string]string{"server_group": "g1", "server": "172.31.100.20"}, 9, counter},
		{"osvbng_radius_server_dead_since_timestamp_seconds", map[string]string{"server_group": "g1", "server": "172.31.100.20"}, 1.7e9, gauge},
		{"osvbng_radius_drops_total", map[string]string{"reason": "framed-route unparsed"}, 1, counter},
		{"osvbng_aaa_policy_radius_refused_total", map[string]string{"policy": "line"}, 1, counter},
		{"osvbng_ipv4_pool_allocated", map[string]string{"pool": "homes", "network_instance": "internet"}, 1, gauge},
		{"osvbng_ipv4_pool_free", map[string]string{"pool": "homes", "network_instance": "internet"}, 252, gauge},
	} {
		s, ok := find(ss, w.name, w.labels)
		if !ok {
			t.Errorf("no %s%v", w.name, w.labels)
			continue
		}
		if s.value != w.value || s.typ != w.typ {
			t.Errorf("%s%v = %v %v, want %v %v", w.name, w.labels, s.value, s.typ, w.value, w.typ)
		}
	}
	// The system component reports its runs; nothing reported the
	// pppoe frontend's counters or a mirror generation, so no series.
	if _, ok := find(ss, "osvbng_component_runs_total", map[string]string{"component": "system"}); !ok {
		t.Error("no runs for the system component")
	}
	for _, s := range ss {
		if strings.HasPrefix(s.name, "osvbng_pppoe_") || s.name == "osvbng_user_plane_mirror_generation" {
			t.Errorf("an absent leaf became a series: %s", s.name)
		}
	}
}

// OS-36: no source crosses a list sized by the subscribers, a source
// that would is refused at construction, and a scrape with a session in
// the subscribers list carries none of its identities and never asks
// the list's provider.
func TestNoSessionLabels(t *testing.T) {
	r := newRig(t)
	for _, src := range sources {
		for _, banned := range []string{"subscriber", "circuit", "user"} {
			for _, el := range strings.Split(src.path, "/") {
				if el == banned+"s" || el == banned {
					t.Errorf("source %s crosses %s", src.path, el)
				}
			}
		}
	}
	for _, bad := range []source{
		{path: "/subscriber-management/subscribers/subscriber", labels: []string{"id"}, prefix: "osvbng_x"},
		{path: "/access/circuits/circuit", labels: []string{"circuit"}, prefix: "osvbng_x"},
		{path: "/subscriber-management/aaa/users/user", labels: []string{"username"}, prefix: "osvbng_x"},
		{path: "/user-planes/user-plane", prefix: "osvbng_x"},
		{path: "/no-such-node", prefix: "osvbng_x"},
		{path: "no-slash", prefix: "osvbng_x"},
	} {
		if _, err := newCollector(r.cfg, []source{bad}); err == nil {
			t.Errorf("source %s was accepted", bad.path)
		}
	}
	ss := scrape(t, r.collector(t))
	if len(ss) == 0 {
		t.Fatal("an empty scrape proves nothing")
	}
	for _, s := range ss {
		for k, v := range s.labels {
			for _, id := range []string{sessionID, mac, address, username, "ac-1"} {
				if strings.Contains(s.name+k+v, id) {
					t.Errorf("%s{%s=%q} carries %q", s.name, k, v, id)
				}
			}
		}
	}
	if n := r.subs.calls.Load(); n != 0 {
		t.Fatalf("the scrape read the subscribers list %d times", n)
	}
}

// OS-36: every sample equals the leaf the same assembly answers for its
// path, and a provider's memory that moves between two scrapes moves
// the sample.
func TestScrapeEqualsTheProviders(t *testing.T) {
	r := newRig(t)
	c := r.collector(t)
	tree, err := r.cfg.State(context.Background(), nil, c.prefixes)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) float64 {
		t.Helper()
		n, err := tree.Get(config.MustParsePath(p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		v, err := strconv.ParseFloat(n.Lexical(), 64)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		return v
	}
	ss := scrape(t, c)
	for _, w := range []struct {
		name   string
		labels map[string]string
		path   string
	}{
		{"osvbng_ipoe_dhcpv4_acks_total", map[string]string{}, "/subscriber-management/ipoe/statistics/state/counters/dhcpv4-acks"},
		{"osvbng_ipv4_pool_free", map[string]string{"pool": "homes", "network_instance": "internet"}, "/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state/free"},
		{"osvbng_subscriber_sessions", map[string]string{"status": "ESTABLISHED", "access_protocol": "IPOE", "resilience_group": "srg-1", "user_plane": "up1"},
			"/subscriber-management/statistics/sessions/session-count[status=ESTABLISHED][access-protocol=IPOE][resilience-group=srg-1][user-plane=up1]/state/count"},
		{"osvbng_component_applied_generation", map[string]string{"component": "ipam"}, "/system/components/component[name=ipam]/state/applied-generation"},
		{"osvbng_radius_server_access_requests_total", map[string]string{"server_group": "g1", "server": "172.31.100.20"},
			"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state/counters/access-requests"},
	} {
		s, ok := find(ss, w.name, w.labels)
		if !ok {
			t.Fatalf("no %s%v", w.name, w.labels)
		}
		if want := leaf(w.path); s.value != want {
			t.Errorf("%s = %v, the tree reads %v", w.name, s.value, want)
		}
	}
	r.stubs[3].merges["/subscriber-management/ipoe/statistics/state"] = map[string]any{"counters": map[string]any{"dhcpv4-acks": uint64(8)}}
	if s, _ := find(scrape(t, c), "osvbng_ipoe_dhcpv4_acks_total", map[string]string{}); s.value != 8 {
		t.Fatalf("the next scrape reads %v, the provider holds 8", s.value)
	}
}

// OS-36: the exposition passes client_golang's promlint, the checks
// `promtool check metrics` runs.
func TestScrapeLint(t *testing.T) {
	r := newRig(t)
	problems, err := testutil.CollectAndLint(r.collector(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}

// OS-36 (ADR 0044 point 9): the providers are called once per scrape
// and never between scrapes, through the listener's real handler; the
// listener starts, serves and stops.
func TestNothingBetweenScrapes(t *testing.T) {
	r := newRig(t)
	l := NewListener("127.0.0.1:0", r.collector(t))
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer l.Stop(context.Background())
	<-l.Ready()
	pools := r.stubs[5]
	get := func() string {
		t.Helper()
		resp, err := http.Get("http://" + l.Addr() + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("scrape %d: %s", resp.StatusCode, body)
		}
		return string(body)
	}
	body := get()
	for _, want := range []string{"osvbng_subscriber_sessions{", "go_goroutines", "# HELP osvbng_ipv4_pool_free"} {
		if !strings.Contains(body, want) {
			t.Errorf("the exposition lacks %q", want)
		}
	}
	if n := pools.calls.Load(); n != 1 {
		t.Fatalf("one scrape called the pools' provider %d times", n)
	}
	time.Sleep(50 * time.Millisecond)
	if n := pools.calls.Load(); n != 1 {
		t.Fatalf("the provider was called %d times with no scrape", n)
	}
	get()
	if n := pools.calls.Load(); n != 2 {
		t.Fatalf("two scrapes called the provider %d times", n)
	}
	if err := l.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get("http://" + l.Addr() + "/metrics"); err == nil {
		t.Fatal("the listener still serves after Stop")
	}
	busy := NewListener(l.Addr(), r.collector(t))
	if err := (&Listener{addr: "127.0.0.1:-1"}).Start(context.Background()); err == nil {
		t.Fatal("a bad address bound")
	}
	if err := busy.Stop(context.Background()); err != nil {
		t.Fatalf("a listener never started: %v", err)
	}
}

// The family names are unique per type: two sources never emit the
// same name, which Prometheus would refuse as one family of two types.
func TestFamilyNamesAreDistinct(t *testing.T) {
	r := newRig(t)
	types := map[string]dto.MetricType{}
	for _, s := range scrape(t, r.collector(t)) {
		if typ, ok := types[s.name]; ok && typ != s.typ {
			t.Errorf("%s is both %v and %v", s.name, typ, s.typ)
		}
		types[s.name] = s.typ
	}
	names := make([]string, 0, len(types))
	for n := range types {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) < 20 {
		t.Fatalf("only %d families: %v", len(names), names)
	}
}

// An entry the assembly gave no state has no series, and a pool whose
// instance is not in use labels it empty rather than dropping the
// pool's figures.
func TestEntryWithoutStateAndPoolWithoutInstance(t *testing.T) {
	r := newRig(t)
	tree := config.NewTree(r.cfg.Schema())
	if err := tree.SetLexical(config.MustParsePath("/user-planes/user-plane[name=up9]/config/name"), "up9"); err != nil {
		t.Fatal(err)
	}
	ch := make(chan prometheus.Metric, 8)
	up, _ := tree.Get(config.MustParsePath("/user-planes/user-plane[name=up9]"))
	emit(ch, sources[2], up, []string{"up9"})
	if len(ch) != 0 {
		t.Fatalf("an entry with no state emitted %d series", len(ch))
	}
	r.stubs[5].merges["/subscriber-management/ipv4-pools/ipv4-pool[name=orphan]/state"] = map[string]any{"allocated": uint32(2)}
	s, ok := find(scrape(t, r.collector(t)), "osvbng_ipv4_pool_allocated", map[string]string{"pool": "orphan", "network_instance": ""})
	if !ok || s.value != 2 {
		t.Fatalf("the orphan pool reads %v %v", s, ok)
	}
}
