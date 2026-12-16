// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"

	"go.fd.io/govpp/adapter"
	"go.fd.io/govpp/adapter/mock"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// shownDriver is a driver attached to the staged dataplane with both
// plugins answering, the circuit ac-1 adopted at sw_if_index 5 on
// access0 (index 1).
func shownDriver(t *testing.T, api *fakeAPI) *Driver {
	t.Helper()
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 3, LcpEchoOffload: true}
	d.caps.Srg = &SrgCapabilities{APIVersion: 1 << 16}
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	return d
}

func showDoc(t *testing.T, d *Driver, kind upv1.RoutingShowQuery_Kind, into any) {
	t.Helper()
	out, err := d.Show(context.Background(), kind)
	if err != nil {
		t.Fatalf("show %s: %v", kind, err)
	}
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatalf("show %s: %v in %s", kind, err, out)
	}
}

// OS-39 (ADR 0044 point 5): the srg show is bng_srg's dump passed
// through, every group with its state, sizes and counters, sorted by
// name; without the plugin it is refused by name, and a dump that
// fails is the error.
func TestSrgShow(t *testing.T) {
	api := stagedDataplane(t)
	vmac, _ := net.ParseMAC("02:00:5e:00:01:01")
	api.srgs = []srgDetail{
		{name: "srg-2", vmac: vmac, active: false, interfaces: 1, gateways: 1, counters: srgCounters{ArpDroppedBackup: 4}},
		{name: "srg-1", vmac: vmac, active: true, interfaces: 2, gateways: 3, counters: srgCounters{ArpReplied: 7, Announced: 2, MacAdds: 1}},
	}
	api.srgMembers = map[string][]uint32{"srg-1": {5}, "srg-2": {5}}
	api.srgGateways = map[string][]string{"srg-1": {"10.1.1.1"}, "srg-2": {"10.1.2.1"}}
	d := shownDriver(t, api)

	var groups []srgShow
	showDoc(t, d, upv1.RoutingShowQuery_KIND_SRG, &groups)
	if len(groups) != 2 || groups[0].Name != "srg-1" || groups[1].Name != "srg-2" {
		t.Fatalf("groups %+v", groups)
	}
	g := groups[0]
	if !g.Active || g.VirtualMac != "02:00:5e:00:01:01" || g.Interfaces != 2 || g.Gateways != 3 ||
		g.ArpReplied != 7 || g.Announced != 2 || g.MacAdds != 1 || g.ArpDroppedBackup != 0 {
		t.Fatalf("srg-1 %+v", g)
	}
	if groups[1].Active || groups[1].ArpDroppedBackup != 4 {
		t.Fatalf("srg-2 %+v", groups[1])
	}

	api.failDump = "srg_dump"
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SRG); err == nil {
		t.Fatal("a failed dump answered")
	}
	api.failDump = ""
	d.mu.Lock()
	d.caps.Srg = nil
	d.mu.Unlock()
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SRG); err == nil || !strings.Contains(err.Error(), "bng_srg is not loaded") {
		t.Fatalf("without the plugin: %v", err)
	}
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_BGP_SUMMARY); err == nil || !strings.Contains(err.Error(), "unknown show") {
		t.Fatalf("a routing kind: %v", err)
	}
	bare := New(slog.Default(), Config{}, nil)
	if _, err := bare.Show(context.Background(), upv1.RoutingShowQuery_KIND_SRG); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("unattached: %v", err)
	}
}

// OS-39 (ADR 0044 point 5): the pppoe-sessions show carries every
// session bng_pppoe holds with the echo offload's running state and
// the per-family counters, the circuit and the port in place of the
// interface index (rule 5), a session on an interface that is no
// circuit with neither; pppoe-groups is the backup gate by group
// (ADR 0065 point 4), every group the plugin holds with its state and
// session count, the ones held backup listed apart.
func TestPppoeShows(t *testing.T) {
	api := stagedDataplane(t)
	held := pppoeDetail{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", IPv6: "2001:db8::10",
		SLAAC: "2001:db8:1::/64", DelegatedPrefix: "2001:db8:100::/56", LinkLocal: "fe80::1", MTU: 1492, MSS4: 1452,
		Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}
	foreign := pppoeDetail{SessionID: 7, ClientMAC: "02:00:00:00:00:09", LocalMAC: "02:fe:00:00:00:01", EncapSwIfIndex: 77, IPv4: "10.1.1.12"}
	api.pppoeSessions = []pppoeDetail{held, foreign}
	api.pppoeEcho = []pppoeEchoState{{Missed: 1, Sent: 12, TimeoutsReported: 0}}
	api.pppoeCounters = []pppoeCounters{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", RxPackets: 10, RxBytes: 1000, Tx6Packets: 3, Tx6Bytes: 300}}
	api.pppoeGroups = []pppoeGroup{{Name: "srg-2"}, {Name: "srg-1", Backup: true, Sessions: 1}}
	d := shownDriver(t, api)

	var sessions []pppoeSessionShow
	showDoc(t, d, upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS, &sessions)
	if len(sessions) != 2 || sessions[0].SessionID != 7 || sessions[1].SessionID != 42 {
		t.Fatalf("sessions %+v", sessions)
	}
	s := sessions[1]
	if s.Circuit != "ac-1" || s.Port != "access0" || s.ClientMac != "02:00:00:00:00:07" || s.OuterVlan != 100 || s.InnerVlan != 200 ||
		s.Ipv4 != "10.1.1.10" || s.Ipv6 != "2001:db8::10" || s.SlaacPrefix != "2001:db8:1::/64" || s.DelegatedPrefix != "2001:db8:100::/56" ||
		s.LinkLocal != "fe80::1" || s.Mtu != 1492 || s.Mss4 != 1452 || s.Mss6 != 0 {
		t.Fatalf("session 42 %+v", s)
	}
	if e := s.Echo; !e.Enabled || e.Interval != 30 || e.MaxMissed != 3 || e.Missed != 1 || e.TimedOut || e.Sent != 12 || e.TxMagic != 7 || e.RxMagic != 9 {
		t.Fatalf("echo %+v", e)
	}
	if c := s.Counters; c.RxPackets != 10 || c.RxBytes != 1000 || c.Tx6Packets != 3 || c.Tx6Bytes != 300 || c.TxPackets != 0 {
		t.Fatalf("counters %+v", c)
	}
	if f := sessions[0]; f.Circuit != "" || f.Port != "" || f.Echo.Enabled || f.Counters.RxPackets != 0 {
		t.Fatalf("foreign session %+v", f)
	}

	var groups pppoeGroupsShow
	showDoc(t, d, upv1.RoutingShowQuery_KIND_PPPOE_GROUPS, &groups)
	if len(groups.Backup) != 1 || groups.Backup[0] != "srg-1" || len(groups.Groups) != 2 ||
		groups.Groups[0] != (pppoeGroupShow{Name: "srg-1", Backup: true, Sessions: 1}) || groups.Groups[1] != (pppoeGroupShow{Name: "srg-2"}) {
		t.Fatalf("groups %+v", groups)
	}
	api.pppoeGroups = nil
	showDoc(t, d, upv1.RoutingShowQuery_KIND_PPPOE_GROUPS, &groups)
	if groups.Backup == nil || len(groups.Backup) != 0 || groups.Groups == nil || len(groups.Groups) != 0 {
		t.Fatalf("no groups %+v", groups)
	}

	for _, dump := range []string{"pppoe_sessions", "pppoe_groups"} {
		api.failDump = dump
		for _, kind := range []upv1.RoutingShowQuery_Kind{upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS, upv1.RoutingShowQuery_KIND_PPPOE_GROUPS} {
			_, err := d.Show(context.Background(), kind)
			if (err != nil) != (kind.String() == "KIND_"+strings.ToUpper(dump)) {
				t.Fatalf("%s with %s failing: %v", kind, dump, err)
			}
		}
	}
	api.failDump = ""
	d.mu.Lock()
	d.caps.Pppoe = nil
	d.mu.Unlock()
	for _, kind := range []upv1.RoutingShowQuery_Kind{upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS, upv1.RoutingShowQuery_KIND_PPPOE_GROUPS} {
		if _, err := d.Show(context.Background(), kind); err == nil || !strings.Contains(err.Error(), "bng_pppoe is not loaded") {
			t.Fatalf("%s without the plugin: %v", kind, err)
		}
	}
	// The retired per-interface show (contract v0.14) is an unknown
	// show, never a stale answer.
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_PPPOE_INTERFACES); err == nil || !strings.Contains(err.Error(), "unknown show") {
		t.Fatalf("retired show: %v", err)
	}
	bare := New(slog.Default(), Config{}, nil)
	for _, kind := range []upv1.RoutingShowQuery_Kind{upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS, upv1.RoutingShowQuery_KIND_PPPOE_GROUPS} {
		if _, err := bare.Show(context.Background(), kind); err == nil || !strings.Contains(err.Error(), "not connected") {
			t.Fatalf("%s unattached: %v", kind, err)
		}
	}
}

// OS-39 (ADR 0044 point 5): the errors show is the stats segment's
// /err/ tree as rows, the node and the full reason text, the workers'
// counters summed whether the entry is the error vector (stats v1) or
// the symlink's per-worker simple counters (v2, VPP 26.06), zero rows
// omitted as `show errors` omits them, sorted by node then reason; an
// entry of another type or shape is skipped; a socket nobody serves
// is the error.
func TestErrorsShow(t *testing.T) {
	entry := func(name string, data adapter.Stat) adapter.StatEntry {
		return adapter.StatEntry{StatIdentifier: adapter.StatIdentifier{Name: []byte(name)}, Data: data}
	}
	rows := errorRows([]adapter.StatEntry{
		entry("/err/ip4-input/ip4 length > l2 length", adapter.ErrorStat{3, 4}),
		entry("/err/bng-pppoe-input/no session", adapter.SimpleCounterStat{{0}, {2}}),
		entry("/err/bng-pppoe-input/dropped", adapter.SimpleCounterStat{{0}, {0}}),
		entry("/err/bng-pppoe-input/bad magic", adapter.ErrorStat{1}),
		entry("/err/malformed", adapter.ErrorStat{1}),
		entry("/if/names", adapter.ErrorStat{1}),
		entry("/err/ip4-input/other", adapter.ScalarStat(1)),
		entry("/err/ip4-input/workers", adapter.SimpleCounterStat{{1, 2}, {3}}),
	})
	if len(rows) != 4 ||
		rows[0] != (errorRow{Node: "bng-pppoe-input", Reason: "bad magic", Count: 1}) ||
		rows[1] != (errorRow{Node: "bng-pppoe-input", Reason: "no session", Count: 2}) ||
		rows[2] != (errorRow{Node: "ip4-input", Reason: "ip4 length > l2 length", Count: 7}) ||
		rows[3] != (errorRow{Node: "ip4-input", Reason: "workers", Count: 6}) {
		t.Fatalf("rows %+v", rows)
	}
	if empty := errorRows(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("no entries: %#v", empty)
	}
	// The document is for an operator: ">" stays ">", not an HTML
	// escape, and no trailing newline.
	d := New(slog.Default(), Config{StatsSocket: t.TempDir() + "/none.sock"}, nil)
	d.mu.Lock()
	d.client = stagedDataplane(t)
	d.caps.Srg = &SrgCapabilities{}
	d.mu.Unlock()
	out, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SRG)
	if err != nil || out != "[]" {
		t.Fatalf("empty srg show %q %v", out, err)
	}
	api := d.client.(*fakeAPI)
	api.srgs = []srgDetail{{name: "a>b"}}
	if out, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_SRG); err != nil || !strings.Contains(out, `"name":"a>b"`) {
		t.Fatalf("escaped %q %v", out, err)
	}
	// The real client against a socket nobody serves is the error by
	// path; a segment that answers is the rows, one whose dump fails
	// the error.
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_ERRORS); err == nil || !strings.Contains(err.Error(), "stats segment") {
		t.Fatalf("no segment: %v", err)
	}
	fake := &fakeStats{StatsAdapter: mock.NewStatsAdapter()}
	fake.MockStats([]adapter.StatEntry{entry("/err/ip4-input/ip4 length > l2 length", adapter.ErrorStat{3, 4})})
	real := statsClient
	statsClient = func(string) adapter.StatsAPI { return fake }
	t.Cleanup(func() { statsClient = real })
	out, err = d.Show(context.Background(), upv1.RoutingShowQuery_KIND_ERRORS)
	if err != nil || out != `[{"node":"ip4-input","reason":"ip4 length > l2 length","count":7}]` {
		t.Fatalf("errors show %q %v", out, err)
	}
	fake.dumpErr = errVPP
	if _, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_ERRORS); err == nil || !strings.Contains(err.Error(), "stats segment") {
		t.Fatalf("failed dump: %v", err)
	}
}

// The punt show is the driver's own counters, needing no plugin and
// no API: what a storm reads to tell a frame shed on the UP from one
// the ring never held (vbng #301). The default queue is the ring's.
func TestPuntShow(t *testing.T) {
	d := New(slog.Default(), Config{}, nil)
	d.queuePunt(&cpriv1.UpFrame{})
	d.translateFail.Add(2)
	out, err := d.Show(context.Background(), upv1.RoutingShowQuery_KIND_PUNT)
	want := `{"punted":1,"queue_drops":0,"queue_depth":1,"queue_capacity":4096,"queue_high_water":1,` +
		`"translate_failed":2,"injected":0,"inject_drops":0,"inject_held":0,"backup_drops":0,"l2tp_unresolved":0,"events_forwarded":0,"events_unknown":0,` +
		`"nat_events_forwarded":0,"nat_events_unknown":0}`
	if err != nil || out != want {
		t.Fatalf("punt show %q %v", out, err)
	}
}

// fakeStats is govpp's mock stats adapter with a dump that can fail.
type fakeStats struct {
	*mock.StatsAdapter
	dumpErr error
}

func (f *fakeStats) DumpStats(patterns ...string) ([]adapter.StatEntry, error) {
	if f.dumpErr != nil {
		return nil, f.dumpErr
	}
	return f.StatsAdapter.DumpStats(patterns...)
}
