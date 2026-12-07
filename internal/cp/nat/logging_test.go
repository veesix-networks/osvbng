// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

func logging(cfg string, collectors ...string) string {
	return `{"nat": {"logging": {"config": {` + cfg + `}, "collectors": {"collector": [` + strings.Join(collectors, ",") + `]}}}}`
}

func collectorDoc(name, rest string) string {
	return `{"config": {"name": "` + name + `", "address": "192.0.2.10"` + rest + `}}`
}

// The verifier (design/cgnat.md, the fourth section): collectors with
// no observation domain id, a UDP collector without template-refresh or
// with reconnect-interval, a TCP collector with template-refresh, two
// collectors on one endpoint, a source address of the other family;
// the complete shapes commit and decode with the defaults (port 4739,
// a day's retention, 60 s reconnect).
func TestLoggingVerifierAndDecode(t *testing.T) {
	ds := start(t)
	mustCommit(t, ds, base)
	for name, c := range map[string]struct{ doc, want string }{
		"no domain id":       {logging(`"retention": 3600`, collectorDoc("c", `, "transport": "UDP", "template-refresh": 30`)), "observation-domain-id is unset"},
		"udp no refresh":     {logging(`"observation-domain-id": 1`, collectorDoc("c", `, "transport": "UDP"`)), "transport UDP needs template-refresh"},
		"udp with reconnect": {logging(`"observation-domain-id": 1`, collectorDoc("c", `, "transport": "UDP", "template-refresh": 30, "reconnect-interval": 5`)), "reconnect-interval is set under transport UDP"},
		"tcp with refresh":   {logging(`"observation-domain-id": 1`, collectorDoc("c", `, "transport": "TCP", "template-refresh": 30`)), "template-refresh is set under transport TCP"},
		"same endpoint": {logging(`"observation-domain-id": 1`, collectorDoc("c1", `, "transport": "TCP"`), collectorDoc("c2", `, "transport": "TCP"`)),
			"192.0.2.10 port 4739 over TCP is also collector c1's"},
		"retention floor": {logging(`"observation-domain-id": 1, "retention": 30`, collectorDoc("c", `, "transport": "TCP"`)), "retention"},
	} {
		if err := commit(t, ds, c.doc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	mustCommit(t, ds, logging(`"observation-domain-id": 4201`,
		collectorDoc("c-udp", `, "transport": "UDP", "template-refresh": 30, "source-address": "192.0.2.1"`),
		collectorDoc("c-tcp", `, "transport": "TCP", "port": 4740, "reconnect-interval": 5`)))
	tree, _ := ds.Running()
	cfg, err := nat.Logging(tree)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ObservationDomainID != 4201 || cfg.Retention != 86400*time.Second || len(cfg.Collectors) != 2 {
		t.Fatalf("logging %+v", cfg)
	}
	tcp, udp := cfg.Collectors[0], cfg.Collectors[1]
	if tcp.Name != "c-tcp" || tcp.Port != 4740 || tcp.Transport != "TCP" || tcp.ReconnectInterval != 5*time.Second || tcp.TemplateRefresh != 0 || tcp.Endpoint() != "192.0.2.10:4740" {
		t.Fatalf("tcp %+v", tcp)
	}
	if udp.Name != "c-udp" || udp.Port != 4739 || udp.TemplateRefresh != 30*time.Second || udp.ReconnectInterval != 60*time.Second || udp.SourceAddress.String() != "192.0.2.1" {
		t.Fatalf("udp %+v", udp)
	}
	// Nothing configured decodes to nothing.
	empty, _ := nat.Logging(func() *config.Tree { d := start(t); mustCommit(t, d, base); tr, _ := d.Running(); return tr }())
	if len(empty.Collectors) != 0 || empty.Retention != 86400*time.Second {
		t.Fatalf("empty %+v", empty)
	}
}

// The logging reconciler hands the exporter the committed collectors on
// every commit (the runs start and stop with the tree) and the state
// provider renders each run.
func TestLoggingReconcilerConfiguresTheExporter(t *testing.T) {
	j := newMemJournal()
	events := nat.NewEvents(slog.Default(), j)
	x := nat.NewExporter(slog.Default(), j, events)
	defer x.Stop()
	comp := startWith(t, noPlacer{}, nat.NewKeys(newMemJournal()))
	ds := comp.Datastore()
	if err := comp.AddProviders(x.StateProvider()); err != nil {
		t.Fatal(err)
	}
	recorder := nat.NewRecorder(slog.Default())
	recorder.SetEvents(events)
	var r config.Reconciler
	for _, rec := range nat.Registration(noPlacer{}, nat.NewKeys(j), recorder, x, nil).Reconcilers {
		if rec.Name() == "nat-logging" {
			r = rec
		}
	}
	if r == nil || r.Priority() != 1 {
		t.Fatal("reconciler identity")
	}
	mustCommit(t, ds, base)
	// A deterministic pool committed before any collector: its
	// configuration record is written when the collectors come (the
	// pools reconcile first), once.
	mustCommit(t, ds, detStatic)
	detTree, _ := ds.Running()
	pools, err := nat.Pools(detTree)
	if err != nil {
		t.Fatal(err)
	}
	recorder.Commit(pools)
	recorder.Export()
	if n := len(j.live(journalv1.Kind_KIND_NAT_EVENT)); n != 0 {
		t.Fatalf("%d events before a collector", n)
	}
	// An unreachable TCP collector: the run exists, reconnecting.
	// A refused connection (the loopback's port 1), not a black hole:
	// the dialer's own timeout would outlast the test.
	// Beside it a UDP collector on a loopback socket that receives, so
	// the state shows an export time.
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	port := netip.MustParseAddrPort(udp.LocalAddr().String()).Port()
	mustCommit(t, ds, logging(`"observation-domain-id": 1`,
		`{"config": {"name": "c", "address": "127.0.0.1", "transport": "TCP", "port": 1, "reconnect-interval": 1}}`,
		fmt.Sprintf(`{"config": {"name": "u", "address": "127.0.0.1", "transport": "UDP", "port": %d, "template-refresh": 60}}`, port)))
	tree, _ := ds.Running()
	// Before the reconcile the tree's collectors have no run and no state.
	if _, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat/logging")}); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 || !events.Enabled() {
		t.Fatalf("configured %d, %v, enabled %v", n, err, events.Enabled())
	}
	if n := len(j.live(journalv1.Kind_KIND_NAT_EVENT)); n != 1 {
		t.Fatalf("%d configuration events after the collectors came", n)
	}
	recorder.Export()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 1 {
		t.Fatalf("a second export: %d %v, %d events", n, err, len(j.live(journalv1.Kind_KIND_NAT_EVENT)))
	}
	waitFor(t, "a reconnect counted", func() bool { return x.States()["c"].Reconnects >= 1 })
	events.Record(allocation("10.1.2.3", time.Now()))
	waitFor(t, "the udp collector's export", func() bool { return x.States()["u"].RecordsSent == 2 })
	// The state read renders the config leaves from the generation the
	// component has applied, and the component converges the commit on
	// its own time: a read before it caught up has no collectors to
	// hang the exporter's state on (a slow hosted runner saw it), so the
	// read waits for the commit it asserts.
	var state *config.Tree
	waitFor(t, "the collectors in the state read", func() bool {
		var err error
		state, err = comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat/logging")})
		if err != nil {
			return false
		}
		_, err = state.Get(config.MustParsePath("/nat/logging/collectors/collector[name=c]/state/connected"))
		return err == nil
	})
	for path, want := range map[string]string{"connected": "false", "sequence": "0", "records-sent": "0"} {
		n, err := state.Get(config.MustParsePath("/nat/logging/collectors/collector[name=c]/state/" + path))
		if err != nil || n.Lexical() != want {
			t.Errorf("%s = %v %v", path, n, err)
		}
	}
	if n, err := state.Get(config.MustParsePath("/nat/logging/collectors/collector[name=u]/state/last-export")); err != nil || n.Lexical() == "" || n.Lexical() == "0" {
		t.Errorf("last-export = %v %v", n, err)
	}
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 {
		t.Fatalf("unchanged reconfigured %d", n)
	}
	// A nil exporter (another module's test) reconciles nothing.
	for _, rec := range nat.Registration(noPlacer{}, nat.NewKeys(j), nat.NewRecorder(slog.Default()), nil, nil).Reconcilers {
		if rec.Name() == "nat-logging" {
			t.Fatal("a logging reconciler without an exporter")
		}
	}
}
