// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// scriptedFRR records every command and answers from a table keyed by
// the command's first distinguishing argument.
type scriptedFRR struct {
	runs    [][]string
	answers map[string]string
	fail    map[string]bool
	// failOutput is what a failing command prints, "% boom" when unset.
	failOutput map[string]string
}

func (f *scriptedFRR) run(_ context.Context, name string, args ...string) (string, error) {
	f.runs = append(f.runs, append([]string{filepath.Base(name)}, args...))
	key := filepath.Base(name)
	if len(args) > 0 {
		key += " " + args[0]
	}
	if len(args) > 1 && args[0] == "-c" {
		key = filepath.Base(name) + " " + args[1]
	}
	if f.fail[key] {
		if out, ok := f.failOutput[key]; ok {
			return out, errors.New("exit status 1")
		}
		return "% boom\nline 2", errors.New("exit status 1")
	}
	return f.answers[key], nil
}

func (f *scriptedFRR) commands() []string {
	var out []string
	for _, r := range f.runs {
		out = append(out, strings.Join(r, " "))
	}
	return out
}

func testDriver(t *testing.T) (*Driver, *scriptedFRR, *int) {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.ConfPath = filepath.Join(dir, "frr.conf")
	changes := 0
	d := New(slog.Default(), cfg, func() { changes++ })
	f := &scriptedFRR{answers: map[string]string{}, fail: map[string]bool{}}
	d.run = f.run
	return d, f, &changes
}

func conf(t *testing.T, d *Driver) string {
	t.Helper()
	b, err := os.ReadFile(d.cfg.ConfPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ADR 0038 point 2: a protocol is advertised because its daemon answers
// under watchfrr, and an FRR that does not answer advertises nothing.
func TestProtocolsFromRunningDaemons(t *testing.T) {
	d, f, _ := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd bfdd watchfrr\n"
	got := d.Protocols()
	want := []upv1.RoutingProtocol{upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC,
		upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP, upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF}
	if len(got) != len(want) {
		t.Fatalf("protocols %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("protocols %v", got)
		}
	}
	f.fail["vtysh show daemons"] = true
	if d.Protocols() != nil {
		t.Fatal("a silent frr advertised protocols")
	}
}

// ADR 0038 point 3 across a daemon restart: the check calls back on its
// first read (a Hello may predate FRR answering) and then only when the
// set changes (bgpd gone, bgpd back), and Protocols answers from the
// last read without running vtysh, so the agent can compare its Hello
// on every routing callback.
func TestDaemonSetChangesCallBack(t *testing.T) {
	d, f, changes := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd staticd watchfrr\n"
	d.checkDaemons()
	d.checkDaemons()
	if *changes != 1 {
		t.Fatalf("%d callbacks for a first read and no change", *changes)
	}
	*changes = 0
	f.answers["vtysh show daemons"] = " zebra staticd watchfrr\n"
	d.checkDaemons()
	if *changes != 1 || len(d.Protocols()) != 1 {
		t.Fatalf("bgpd gone: %d callbacks, protocols %v", *changes, d.Protocols())
	}
	// A read that fails is no change: the set stands, nothing calls
	// back, and the agent keeps its association.
	f.fail["vtysh show daemons"] = true
	d.checkDaemons()
	if *changes != 1 || len(d.Protocols()) != 1 {
		t.Fatalf("a failed read: %d callbacks, protocols %v", *changes, d.Protocols())
	}
	f.fail["vtysh show daemons"] = false
	f.answers["vtysh show daemons"] = " zebra bgpd staticd watchfrr\n"
	runs := len(f.runs)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.watchDaemons(ctx) // one check, then the ended context stops it
	if *changes != 2 || len(d.Protocols()) != 2 || len(f.runs) != runs+1 {
		t.Fatalf("bgpd back: %d callbacks, protocols %v, %d runs", *changes, d.Protocols(), len(f.runs)-runs)
	}
}

// The daemons are read again on every daemonsEvery, not only at the
// start: a daemon watchfrr restarts later is found by the period.
func TestDaemonsAreReadAgainEachPeriod(t *testing.T) {
	d, _, _ := testDriver(t)
	d.daemonsEvery = time.Millisecond
	reads := make(chan struct{}, 64)
	d.run = func(context.Context, string, ...string) (string, error) {
		reads <- struct{}{}
		return " zebra bgpd staticd\n", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.watchDaemons(ctx)
		close(done)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-reads:
		case <-time.After(5 * time.Second):
			t.Fatalf("read %d of the daemons never came", i+1)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop with the context")
	}
}

// ADR 0038 point 6: the whole configuration is tested then reloaded,
// once per commit, and a commit with nothing new runs nothing. An
// unconfigured UP never touches FRR.
func TestCommitTestsThenReloadsOncePerChange(t *testing.T) {
	d, f, _ := testDriver(t)
	if err := d.Commit(); err != nil || len(f.runs) != 0 {
		t.Fatalf("an empty commit ran %v (%v)", f.commands(), err)
	}
	d.st = labState(t)
	d.dirty = true
	if !d.Dirty() {
		t.Fatal("not dirty")
	}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	cand := d.cfg.ConfPath + ".candidate"
	want := []string{"frr-reload.py --test " + cand, "frr-reload.py --reload " + cand}
	if strings.Join(f.commands(), "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands %q", f.commands())
	}
	if conf(t, d) != d.applied || d.Dirty() {
		t.Fatal("the file is not what was applied")
	}
	f.runs = nil
	if err := d.ApplyEntity("routing_instance", "default", ent(d.st.instances["default"])); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err != nil || len(f.runs) != 0 {
		t.Fatalf("a re-assert ran %v", f.commands())
	}
}

// OSPF6-13 (ADR 0059 point 5): ospfd and ospf6d keep the old router id
// after a reload until the process is cleared, so a commit whose reload
// changed one clears that process, by VRF, and nothing else; a process
// first seen in this agent life is not cleared; a failed clear leaves
// the commit to retry, and the retry clears again.
func TestRouterIdChangeClearsTheProcess(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	mustApply(t, d.st, "ospf6_instance", "internet", &upv1.Ospf6Instance{Id: "internet", VrfId: "internet", RouterId: "10.254.0.1"})
	d.dirty = true
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.commands() {
		if strings.Contains(c, "clear") {
			t.Fatalf("the first reload cleared a process: %v", f.commands())
		}
	}
	f.runs = nil
	o := d.st.ospf["default"]
	o.RouterId = "10.254.0.11"
	mustApply(t, d.st, "ospf_instance", "default", o)
	o6 := d.st.ospf6["internet"]
	o6.RouterId = "10.254.0.11"
	mustApply(t, d.st, "ospf6_instance", "internet", o6)
	d.dirty = true
	f.fail["vtysh clear ipv6 ospf6 vrf internet process"] = true
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "clear ipv6 ospf6 vrf internet process after the router id changed") {
		t.Fatalf("a failed clear passed: %v", err)
	}
	cand := d.cfg.ConfPath + ".candidate"
	want := []string{"frr-reload.py --test " + cand, "frr-reload.py --reload " + cand, "vtysh -c clear ip ospf process", "vtysh -c clear ipv6 ospf6 vrf internet process"}
	if strings.Join(f.commands(), "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands %q", f.commands())
	}
	// The retry reloads (an empty delta on FRR's side) and clears only
	// the process whose clear failed.
	f.runs = nil
	delete(f.fail, "vtysh clear ipv6 ospf6 vrf internet process")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	want = []string{"frr-reload.py --test " + cand, "frr-reload.py --reload " + cand, "vtysh -c clear ipv6 ospf6 vrf internet process"}
	if strings.Join(f.commands(), "\n") != strings.Join(want, "\n") {
		t.Fatalf("retry commands %q", f.commands())
	}
	// A re-assert of the same ids runs nothing; a deleted process is
	// forgotten.
	f.runs = nil
	if err := d.Commit(); err != nil || len(f.runs) != 0 {
		t.Fatalf("a re-assert ran %v (%v)", f.commands(), err)
	}
	if _, err := d.st.remove("ospf6_instance", "internet"); err != nil {
		t.Fatal(err)
	}
	d.dirty = true
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.appliedRouterIDs["ospf6/internet"]; ok {
		t.Fatal("a removed process is still tracked")
	}
}

// RT-4 and ADR 0038 point 6: a group flip is the in-place network line
// over vtysh, no reload, and the file carries the new line, so a
// --test afterwards has nothing to do. A flip with another change is
// the in-place line first, then the reload of the rest.
func TestGroupFlipIsInPlace(t *testing.T) {
	d, f, changes := testDriver(t)
	d.st = labState(t)
	// srg-1 with the flagged prefix only, so backup re-tags it.
	d.SetGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high",
		BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	f.runs = nil
	d.SetGroupState("srg-1", false)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	want := "vtysh -c configure terminal -c router bgp 65000 -c address-family ipv4 unicast " +
		"-c network 10.1.1.0/24 route-map pref-low -c exit-address-family -c exit"
	if got := f.commands(); len(got) != 1 || got[0] != want {
		t.Fatalf("flip ran %q", got)
	}
	if !strings.Contains(conf(t, d), "  network 10.1.1.0/24 route-map pref-low\n") {
		t.Fatal("the file does not carry the flipped line")
	}

	// Flip back together with a VRF prefix (needs a reload): both.
	f.runs = nil
	d.SetGroupState("srg-1", true)
	d.SetGroupState("srg-2", false)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	got := f.commands()
	if len(got) != 3 || !strings.Contains(got[0], "network 10.1.1.0/24 route-map pref-high") ||
		!strings.Contains(got[1], "--test") || !strings.Contains(got[2], "--reload") {
		t.Fatalf("flip and change ran %q", got)
	}

	// An advertised-only default (ADR 0062 point 13) flips by re-entering
	// its default-originate lines, never a network line.
	f.runs = nil
	d.SetGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "0.0.0.0/0", AdvertiseOnly: true, ActivePolicy: "pref-high",
		BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	f.runs = nil
	d.SetGroupState("srg-1", false)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := f.commands(); len(got) != 1 || !strings.Contains(got[0], "default-originate route-map pref-low") || strings.Contains(got[0], "network 0.0.0.0/0") {
		t.Fatalf("default flip ran %q", got)
	}
	d.SetGroupState("srg-1", true)
	d.SetGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high",
		BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}

	// A VRF flip names the VRF's process.
	d.SetGroupState("srg-2", true)
	d.SetGroupPrefixes("srg-2", []*upv1.SrgPrefix{{Prefix: "100.64.0.0/16", VrfId: "internet",
		ActivePolicy: "pref-high", BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	f.runs = nil
	d.SetGroupState("srg-2", false)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := f.commands(); len(got) != 1 || !strings.Contains(got[0], "router bgp 65000 vrf internet") {
		t.Fatalf("vrf flip ran %q", got)
	}
	if *changes != 0 {
		t.Fatal("a clean commit reported a change")
	}

	// RT-16: deleting the group withdraws its prefix and its blackhole.
	d.DeleteGroup("srg-2")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf(t, d), "100.64.0.0/16") {
		t.Fatal("a deleted group's prefix stayed")
	}
}

// Every way FRR can refuse leaves the applied state where it was and
// the driver dirty, so the agent's retry runs again.
func TestCommitFailures(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	d.dirty = true
	f.fail["frr-reload.py --test"] = true
	if err := d.Commit(); err == nil || !strings.Contains(err.Error(), "refused the rendered configuration") || d.applied != "" {
		t.Fatalf("a refused test: %v", err)
	}
	f.fail = map[string]bool{"frr-reload.py --reload": true}
	if err := d.Commit(); err == nil || d.applied != "" {
		t.Fatalf("a refused reload: %v", err)
	}
	f.fail = map[string]bool{}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}

	d.SetGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high",
		BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	applied := d.applied
	d.SetGroupState("srg-1", false)
	f.fail["vtysh configure terminal"] = true
	if err := d.Commit(); err == nil || d.applied != applied || !d.Dirty() {
		t.Fatalf("a refused in-place line: %v", err)
	}
	// vtysh exiting zero with a refusal on its output is a refusal.
	f.fail = map[string]bool{}
	f.answers["vtysh configure terminal"] = "% Unknown command: network\n"
	if err := d.Commit(); err == nil {
		t.Fatal("a refusal on vtysh's output was accepted")
	}
	f.answers = map[string]string{}

	// The configuration cannot be written.
	d.cfg.ConfPath = "/proc/osvbng/frr.conf"
	if err := d.Commit(); err == nil {
		t.Fatal("an unwritable file was accepted")
	}
	d.applied = ""
	d.SetGroupState("srg-1", true)
	if err := d.Commit(); err == nil {
		t.Fatal("an unwritable candidate was accepted")
	}
	d.cfg.ConfPath = filepath.Join(t.TempDir(), "missing", "dir", "frr.conf")
	if err := os.WriteFile(filepath.Dir(filepath.Dir(d.cfg.ConfPath)), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err == nil {
		t.Fatal("a directory that cannot be made was accepted")
	}
}

// The renamed candidate failing to land is an error, not a silent
// divergence between FRR and the file it restarts from.
func TestCommitRenameFailure(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	d.dirty = true
	f.answers["frr-reload.py --reload"] = ""
	// A directory where the file should go makes the rename fail.
	if err := os.Mkdir(d.cfg.ConfPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.cfg.ConfPath, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(); err == nil {
		t.Fatal("a failed rename was accepted")
	}
}

// RT-14: the group's prefix conditions reach the agent with a change
// callback, and clear the same way.
func TestGroupErrorsReported(t *testing.T) {
	d, _, changes := testDriver(t)
	d.SetGroupPrefixes("g", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24"}})
	d.SetGroupState("g", true)
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if *changes != 1 || !strings.Contains(d.GroupErrors()["g"], "0x9") {
		t.Fatalf("changes=%d errors=%v", *changes, d.GroupErrors())
	}
	d.DeleteGroup("g")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if *changes != 2 || len(d.GroupErrors()) != 0 {
		t.Fatalf("changes=%d errors=%v", *changes, d.GroupErrors())
	}
}

// The change callback runs with the driver's lock released: the agent
// answers it by reading Protocols and the group conditions, and a
// callback under the lock hung the agent's apply loop (tests/02).
func TestCallbackMayReadTheDriver(t *testing.T) {
	d, f, _ := testDriver(t)
	f.answers["vtysh show daemons"] = " zebra bgpd\n"
	read := 0
	d.onChange = func() { read += len(d.Protocols()) + len(d.GroupErrors()) }
	d.SetGroupPrefixes("g", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24"}})
	d.SetGroupState("g", true)
	done := make(chan error, 1)
	go func() { done <- d.Commit() }()
	select {
	case err := <-done:
		if err != nil || read != 2 {
			t.Fatalf("commit %v, callback read %d", err, read)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the commit's callback deadlocked on the driver's lock")
	}
}

func TestApplyAndDeleteThroughTheDriver(t *testing.T) {
	d, _, _ := testDriver(t)
	if err := d.ApplyEntity("static_route", "a", ent(&upv1.StaticRoute{Prefix: "10.0.0.0/8", Blackhole: true})); err != nil || !d.Dirty() {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("static_route", "a"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("srg", "a"); err == nil {
		t.Fatal("a non-routing delete was taken")
	}
}

// ADR 0038 point 8: peer detail is an on-demand vtysh JSON show in the
// instance's VRF.
func TestShow(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	ctx := context.Background()
	cases := []struct {
		kind     upv1.RoutingShowQuery_Kind
		instance string
		cmd      string
	}{
		{upv1.RoutingShowQuery_KIND_BGP_SUMMARY, "", "show bgp summary json"},
		{upv1.RoutingShowQuery_KIND_BGP_NEIGHBORS, "internet", "show bgp vrf internet neighbors json"},
		{upv1.RoutingShowQuery_KIND_OSPF_NEIGHBORS, "default", "show ip ospf neighbor json"},
		{upv1.RoutingShowQuery_KIND_OSPFV3_NEIGHBORS, "default", "show ipv6 ospf6 neighbor json"},
		{upv1.RoutingShowQuery_KIND_LDP_NEIGHBORS, "", "show mpls ldp neighbor json"},
		{upv1.RoutingShowQuery_KIND_LDP_NEIGHBORS, "default", "show mpls ldp neighbor json"},
	}
	for _, c := range cases {
		f.answers["vtysh "+c.cmd] = `{"ok":true}`
		out, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: c.kind, InstanceId: c.instance})
		if err != nil || out != `{"ok":true}` {
			t.Fatalf("%s: %q %v", c.cmd, out, err)
		}
	}
	delete(d.st.instances, "default")
	if _, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: upv1.RoutingShowQuery_KIND_OSPF_NEIGHBORS, InstanceId: "default"}); err != nil {
		t.Fatalf("an ospf-only instance: %v", err)
	}
	// An instance with an OSPFv3 process alone is answered by it.
	mustApply(t, d.st, "ospf6_instance", "v6only", &upv1.Ospf6Instance{Id: "v6only", VrfId: "v6only"})
	f.answers["vtysh show ipv6 ospf6 vrf v6only neighbor json"] = `{"ok":true}`
	if out, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: upv1.RoutingShowQuery_KIND_OSPFV3_NEIGHBORS, InstanceId: "v6only"}); err != nil || out != `{"ok":true}` {
		t.Fatalf("an ospfv3-only instance: %q %v", out, err)
	}
	if _, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY, InstanceId: "nowhere"}); err == nil {
		t.Fatal("an unknown instance was answered")
	}
	if _, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: upv1.RoutingShowQuery_KIND_LDP_NEIGHBORS, InstanceId: "internet"}); err == nil {
		t.Fatal("an ldp show in a vrf was answered")
	}
	if _, err := d.Show(ctx, &upv1.RoutingShowQuery{}); err == nil {
		t.Fatal("no kind was answered")
	}
	f.fail["vtysh show bgp summary json"] = true
	if _, err := d.Show(ctx, &upv1.RoutingShowQuery{Kind: upv1.RoutingShowQuery_KIND_BGP_SUMMARY}); err == nil {
		t.Fatal("a refused show was answered")
	}
}

// RT-13 (TR-459 R-36, 6.7.5.4): an instance is connected while its
// kernel table holds a route from a dynamic protocol; the change is
// reported once, at the edge; a VRF whose device is missing is
// isolated with that reason.
func TestInstanceStatuses(t *testing.T) {
	d, f, changes := testDriver(t)
	d.st = labState(t)
	st := d.InstanceStatuses()
	if len(st) != 2 || st[0].GetVrfId() != "" || st[0].GetHealthy() || !strings.Contains(st[1].GetDetail(), "not present") {
		t.Fatalf("statuses %v", st)
	}
	d.reportIfChanged()
	if *changes != 1 {
		t.Fatalf("the first report: %d", *changes)
	}
	// A dynamic route alone no longer connects the instance (ADR 0066
	// point 2): the protocols' neighbors have to be read first, and the
	// changed reason is a report of its own.
	d.tracker.Apply(kernelnet.RouteEvent{Table: kernelnet.MainTable, Dst: "10.0.0.0/8", Protocol: unix.RTPROT_BGP, Add: true})
	d.reportIfChanged()
	if st := d.InstanceStatuses()[0]; *changes != 2 || st.GetHealthy() || !strings.Contains(st.GetDetail(), "not been read") {
		t.Fatalf("connected before the neighbors were read: %d %v", *changes, st)
	}
	converge(t, f)
	d.readConvergence()
	d.reportIfChanged()
	d.reportIfChanged()
	if *changes != 3 || !d.InstanceStatuses()[0].GetHealthy() {
		t.Fatalf("connected not reported once: %d %v", *changes, d.InstanceStatuses())
	}
}

// Run watches the namespace's RIB until its context ends; a namespace
// that does not exist is an error the caller retries.
func TestRunWatchesTheNamespace(t *testing.T) {
	d, _, _ := testDriver(t)
	// Run's watchers call back from their own goroutines; the shared
	// counter testDriver hands out is for the single-goroutine tests.
	d.onChange = func() {}
	d.cfg.Netns = "osvbng-no-such-netns"
	if err := d.Run(context.Background()); err == nil {
		t.Fatal("a missing namespace was accepted")
	}
	d.cfg.Netns = ""
	d.st = labState(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := d.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run: %v", err)
	}
	// The handle the run left lists the namespace's VRF devices.
	if _, ok := d.tables()[""]; !ok {
		t.Fatal("no main table")
	}
}

type vrfList struct {
	vrfs map[string]uint32
	err  error
}

func (v vrfList) Vrfs() (map[string]uint32, error) { return v.vrfs, v.err }

// The EVPN mirrors are evpn_test.go's fakeNamespace's; a VRF listing
// holds none.
func (vrfList) EnsureEvpnMirror(kernelnet.EvpnMirror) error { return nil }
func (vrfList) DeleteEvpnMirror(uint32) error               { return nil }
func (vrfList) EvpnMirrorVNIs() ([]uint32, error)           { return nil, nil }

// The subscriber routes are subroutes_test.go's kernelRoutes'; a VRF
// listing holds none.
func (vrfList) SubscriberRoutes() ([]kernelnet.SubscriberRoute, error) { return nil, nil }
func (vrfList) SetSubscriberRoute(kernelnet.SubscriberRoute) error     { return nil }
func (vrfList) DeleteSubscriberRoute(kernelnet.SubscriberRoute) error  { return nil }

// A VRF instance's table is the one its device carries; a listing that
// fails leaves every VRF isolated rather than guessed. OSPFv3-only VRFs
// are routed instances too.
func TestInstanceTablesFromTheVrfDevices(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	mustApply(t, d.st, "ospf6_instance", "voice", &upv1.Ospf6Instance{Id: "voice", VrfId: "voice"})
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	d.tracker.Apply(kernelnet.RouteEvent{Table: 3, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_BGP, Add: true})
	converge(t, f)
	d.readConvergence()
	st := d.InstanceStatuses()
	if len(st) != 3 || !st[1].GetHealthy() || st[1].GetVrfId() != "internet" || st[2].GetVrfId() != "voice" {
		t.Fatalf("statuses %v", st)
	}
	d.kn = vrfList{err: errors.New("netlink gone")}
	if d.InstanceStatuses()[1].GetHealthy() {
		t.Fatal("a failed listing reported a vrf connected")
	}
}

// A VRF whose kernel device the namespace does not hold yet is left out
// of the file and the driver stays dirty, so the batch that brings the
// device commits again and renders it. bgpd given `router bgp vrf X`
// before zebra has told it of X asks the label pool for X's VPN labels
// with the VRF id unknown, and a family's label is then never allocated
// (FRR 10.7.1; tests/25 lost the IPv4 pool's export in one run of four).
func TestVrfInstanceWaitsForItsDevice(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	mustApply(t, d.st, "ospf_instance", "voice", &upv1.OspfInstance{Id: "voice", VrfId: "voice", RouterId: "10.254.2.1"})
	mustApply(t, d.st, "ospf6_instance", "voice", &upv1.Ospf6Instance{Id: "voice", VrfId: "voice", RouterId: "10.254.2.1"})
	d.dirty = true
	d.kn = vrfList{vrfs: map[string]uint32{}}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if c := conf(t, d); strings.Contains(c, "vrf internet") || strings.Contains(c, "vrf voice") {
		t.Fatalf("an instance rendered before its device:\n%s", c)
	}
	if !d.Dirty() {
		t.Fatal("not dirty while the device is absent")
	}
	f.runs = nil
	if err := d.Commit(); err != nil || len(f.runs) != 0 {
		t.Fatalf("a commit with the device still absent ran %v", f.commands())
	}
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3, "voice": 4}}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if c := conf(t, d); !strings.Contains(c, "router bgp 65000 vrf internet") || !strings.Contains(c, "router ospf vrf voice") || !strings.Contains(c, "router ospf6 vrf voice") {
		t.Fatalf("an instance is not rendered once its device is there:\n%s", c)
	}
	if d.Dirty() {
		t.Fatal("dirty after the device arrived")
	}
	// A listing that fails holds nothing back: FRR takes the file and
	// binds the instance when zebra reports the device.
	d.kn = vrfList{err: errors.New("netlink gone")}
	d.dirty = true
	if err := d.Commit(); err != nil || d.Dirty() {
		t.Fatalf("a failed listing: %v, dirty %v", err, d.Dirty())
	}
}

// The corners of the renderer and the store: sets sorted by sequence,
// a match naming a set not present, the extended community kinds, a
// prefix two groups carry rendered once, an OSPF process in a VRF, and
// a neighbor left out of a commit with its reason logged.
func TestRenderCorners(t *testing.T) {
	s := newState()
	mustApply(t, s, "routing_instance", "default", &upv1.RoutingInstance{Id: "default", Bgp: &upv1.Bgp{Asn: 65000}})
	mustApply(t, s, "as_path_set", "a", &upv1.AsPathSet{Id: "a", Name: "a", Entries: []*upv1.AsPathSetEntry{
		{Sequence: 20, Regex: "_2_"}, {Sequence: 10, Regex: "_1_"}}})
	mustApply(t, s, "community_set", "x", &upv1.CommunitySet{Id: "x", Name: "x", Kind: upv1.CommunitySet_KIND_EXTENDED, Members: []string{"rt 1:1"}})
	mustApply(t, s, "route_policy", "p", &upv1.RoutePolicy{Id: "p", Name: "p", Statements: []*upv1.RoutePolicyStatement{
		{Sequence: 10, MatchPrefixSet: "absent", MatchCommunitySet: "absent", SetCommunityDelete: "x"}}})
	mustApply(t, s, "bgp_neighbor", "default/10.0.0.1", &upv1.BgpNeighbor{Id: "default/10.0.0.1", InstanceId: "default",
		Address: "10.0.0.1", RemoteAsn: 1, AddressFamilies: []*upv1.BgpNeighborFamily{
			{Family: v4, SendCommunity: upv1.BgpNeighborFamily_SEND_COMMUNITY_EXTENDED}}})
	mustApply(t, s, "ospf_instance", "internet", &upv1.OspfInstance{Id: "internet", VrfId: "internet"})
	s.setGroupPrefixes("g1", []*upv1.SrgPrefix{{Prefix: "10.1.0.0/16"}})
	s.setGroupPrefixes("g2", []*upv1.SrgPrefix{{Prefix: "10.1.0.0/16"}})
	placed, _ := s.placePrefixes()
	c := render(s, placed).conf
	for _, want := range []string{
		"bgp as-path access-list a seq 10 permit _1_\nbgp as-path access-list a seq 20 permit _2_\n",
		" match ip address prefix-list absent\n", " match community absent\n", " set extended-comm-list x delete\n",
		"  no neighbor 10.0.0.1 send-community standard\n  no neighbor 10.0.0.1 send-community large\n",
		"router ospf vrf internet\n",
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("missing %q:\n%s", want, c)
		}
	}
	if strings.Count(c, "ip route 10.1.0.0/16 blackhole") != 1 {
		t.Fatalf("a shared prefix rendered twice:\n%s", c)
	}
	if !s.setGroupPrefixes("g1", []*upv1.SrgPrefix{{Prefix: "10.2.0.0/16"}}) {
		t.Fatal("a changed prefix of the same count reported no change")
	}
	if _, err := s.apply("bgp_neighbor", "n", &upv1.Entity{}); err == nil {
		t.Fatal("an empty neighbor was taken")
	}
	if _, err := s.apply("static_route", "r", &upv1.Entity{}); err == nil {
		t.Fatal("an empty static was taken")
	}

	d, _, _ := testDriver(t)
	d.st = s
	mustApply(t, d.st, "bgp_neighbor", "default/10.0.0.2", &upv1.BgpNeighbor{Id: "default/10.0.0.2", InstanceId: "default",
		Address: "10.0.0.2", PeerGroup: "later"})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.applied, "10.0.0.2") {
		t.Fatal("a neighbor without its peer group was rendered")
	}
}

// The flip writes the file in place; a file that cannot be written
// fails the commit after the in-place lines, and the next commit runs
// them again.
func TestFlipWriteFailure(t *testing.T) {
	d, f, _ := testDriver(t)
	d.st = labState(t)
	d.SetGroupPrefixes("srg-1", []*upv1.SrgPrefix{{Prefix: "10.1.1.0/24", ActivePolicy: "pref-high",
		BackupPolicy: "pref-low", AdvertiseWhenBackup: true}})
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.cfg.ConfPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d.cfg.ConfPath, 0o755); err != nil {
		t.Fatal(err)
	}
	d.SetGroupState("srg-1", false)
	f.runs = nil
	if err := d.Commit(); err == nil || !d.Dirty() {
		t.Fatalf("an unwritable file after a flip: %v", err)
	}
}

func TestExecRunner(t *testing.T) {
	if out, err := execRunner(context.Background(), "sh", "-c", "echo hi; echo err >&2"); err != nil || out != "hi\nerr\n" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := execRunner(context.Background(), "false"); err == nil {
		t.Fatal("a failing command succeeded")
	}
	if got := lastLines("1\n2\n3\n4\n5\n6\n7"); got != "3 | 4 | 5 | 6 | 7" {
		t.Fatal(got)
	}
}
