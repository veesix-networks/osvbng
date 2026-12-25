// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"golang.org/x/sys/unix"
)

// The rendered conf is the ADR 0015 contract with the dataplane; the
// load-bearing lines are asserted so a future edit cannot quietly
// re-enable the plugin free-for-all or lose a knob.
func TestRenderStartupConf(t *testing.T) {
	lc := defaultLaunchConfig()
	lc.PluginDir = "/opt/plugins"

	conf := renderStartupConf(lc, launchSettings{Workers: 4, PacketBuffers: 65536, HeapSizeMB: 2048}, "/dev/shm/x", "/run/vpp/x.evt")

	for _, want := range []string{
		"plugin default { disable }",
		"plugin af_packet_plugin.so { enable }",
		"plugin bng_punt_plugin.so { enable }",
		"plugin bng_srg_plugin.so { enable }",
		"plugin bng_pppoe_plugin.so { enable }",
		"plugin bng_ipoe_plugin.so { enable }",
		"plugin cgnat_plugin.so { enable }",
		// ADR 0091 point 1: circuits inside a VXLAN tunnel; without it the
		// Hello never advertises TRANSPORT_VXLAN (tests/51's first run).
		"plugin vxlan_plugin.so { enable }",
		"memory { main-heap-size 2048M }",
		"buffers { buffers-per-numa 65536 }",
		"cpu { relative main-core 0 workers 4 }",
		"path /opt/plugins",
		"shm-path /dev/shm/x",
		"event-socket /run/vpp/x.evt",
		"socksvr { socket-name /run/vpp/api.sock }",
		"statseg { socket-name /run/vpp/stats.sock size 256M }",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("rendered conf missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "workers 0") {
		t.Error("zero workers must omit the workers clause")
	}
}

// ULS-5: the entity's zeros are the documented defaults, and what is
// set is rendered in the pinned VPP's grammar; no entity is all
// defaults, which is what the lab ran with before ADR 0048.
func TestRenderStartupConfLaunchSettings(t *testing.T) {
	lc := defaultLaunchConfig()
	conf := renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/run/vpp/x.evt")
	// The statistics memory's default is 256M, not VPP's 32M, which ran
	// out at about 46,600 subscribers (tests/55-scale-mlx5).
	for _, want := range []string{"cpu { relative main-core 0 }", fmt.Sprintf("memory { main-heap-size %dM }", defaultHeapSizeMB()), "buffers { buffers-per-numa 16384 }", "size 256M }"} {
		if !strings.Contains(conf, want) {
			t.Errorf("defaults: missing %q:\n%s", want, conf)
		}
	}
	got := settingsOf(&upv1.DataplaneLaunch{Workers: 2})
	if got != (launchSettings{Workers: 2, PacketBuffers: 16384, HeapSizeMB: defaultHeapSizeMB(), StatsSizeMB: 256, Profile: profileBNG}) {
		t.Fatalf("workers only = %+v", got)
	}
	// ADR 0062 point 13: the CGNAT profile loads no session plugin and
	// every other plugin as before; BNG and an unset profile load all.
	cgnat := renderStartupConf(lc, settingsOf(&upv1.DataplaneLaunch{Profile: upv1.DataplaneLaunch_PROFILE_CGNAT}), "/dev/shm/x", "/run/vpp/x.evt")
	for _, absent := range []string{"bng_ipoe_plugin.so", "bng_pppoe_plugin.so", "vxlan_plugin.so"} {
		if strings.Contains(cgnat, absent) {
			t.Errorf("cgnat profile loads %s:\n%s", absent, cgnat)
		}
	}
	for _, want := range []string{"plugin cgnat_plugin.so { enable }", "plugin bng_qos_plugin.so { enable }", "plugin bng_srg_plugin.so { enable }", "plugin bng_punt_plugin.so { enable }"} {
		if !strings.Contains(cgnat, want) {
			t.Errorf("cgnat profile: missing %q:\n%s", want, cgnat)
		}
	}
	if !strings.Contains(conf, "bng_ipoe_plugin.so { enable }") || settingsOf(&upv1.DataplaneLaunch{Profile: upv1.DataplaneLaunch_PROFILE_CGNAT}).Profile != profileCGNAT {
		t.Fatal("the BNG profile or the CGNAT record is wrong")
	}
	conf = renderStartupConf(lc, settingsOf(&upv1.DataplaneLaunch{Workers: 2, PacketBuffers: 32768, HeapSizeMb: 1024, StatsSizeMb: 512}), "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{"cpu { relative main-core 0 workers 2 }", "memory { main-heap-size 1024M }", "buffers { buffers-per-numa 32768 }", "statseg { socket-name /run/vpp/stats.sock size 512M }"} {
		if !strings.Contains(conf, want) {
			t.Errorf("set: missing %q:\n%s", want, conf)
		}
	}
}

// HLM-13, HLM-14: main-core is always rendered relative, an index into
// the affinity VPP starts with, and a hugepage size fixes the buffer
// pool's page size beside the heap; with none the memory stanza is the
// heap alone.
func TestRenderStartupConfPlacementAndPageSize(t *testing.T) {
	lc := defaultLaunchConfig()
	lc.MainCore = 1
	lc.HugepageSize = 2 << 20
	conf := renderStartupConf(lc, launchSettings{Workers: 1, PacketBuffers: 16384, HeapSizeMB: 512}, "/dev/shm/x", "/run/vpp/x.evt")
	for _, want := range []string{"cpu { relative main-core 1 workers 1 }", "memory { main-heap-size 512M default-hugepage-size 2M }"} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q:\n%s", want, conf)
		}
	}
	lc.HugepageSize = 1 << 30
	if conf := renderStartupConf(lc, settingsOf(nil), "/dev/shm/x", "/run/vpp/x.evt"); !strings.Contains(conf, "default-hugepage-size 1G }") {
		t.Errorf("1G:\n%s", conf)
	}
}

// The budget arithmetic is VPP's (buffer.c): 885 buffers of 2368 bytes
// on a 2 MiB page, so the default 16384 take 19 pages, the 39845888
// bytes the research spike measured charged to the pod; 885 fit one
// page exactly and 886 take two; each NUMA node holds its own pool.
// With the dpdk plugin's 192 byte header a buffer takes 2496 (DPP-13):
// 840 to a 2 MiB page, the default 16384 on 20.
func TestBufferPoolBytes(t *testing.T) {
	const mb2 = 2 << 20
	for _, c := range []struct {
		buffers uint32
		page    uint64
		stride  uint64
		nodes   int
		want    uint64
	}{
		{16384, mb2, bufferStride, 1, 39845888},
		{885, mb2, bufferStride, 1, mb2},
		{886, mb2, bufferStride, 1, 2 * mb2},
		{16384, mb2, bufferStride, 2, 2 * 39845888},
		{16384, 1 << 30, bufferStride, 1, 1 << 30},
		{1, 4096, bufferStride, 1, 4096},
		{16384, mb2, bufferStrideDPDK, 1, 20 * mb2},
		{840, mb2, bufferStrideDPDK, 1, mb2},
		{841, mb2, bufferStrideDPDK, 1, 2 * mb2},
	} {
		if got := bufferPoolBytes(c.buffers, c.page, c.stride, c.nodes); got != c.want {
			t.Errorf("%d buffers on %d byte pages, %d nodes: %d, want %d", c.buffers, c.page, c.nodes, got, c.want)
		}
	}
	if n := bufferNodes(); n < 1 {
		t.Fatalf("buffer nodes = %d", n)
	}
}

// HLM-15: a buffer pool beyond the hugepage budget is refused by name
// with the numbers, the settings held before stay, and a pool that
// fits exactly is taken. No budget is no check.
func TestLaunchEntityRefusedBeyondTheHugepages(t *testing.T) {
	saved := bufferNodes
	t.Cleanup(func() { bufferNodes = saved })
	bufferNodes = func() int { return 1 }
	lc := defaultLaunchConfig()
	lc.HugepageSize = 2 << 20
	lc.Hugepages = 39845888
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil)
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", PacketBuffers: 16384})); err != nil {
		t.Fatalf("16384 buffers in 19 pages: %v", err)
	}
	err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", PacketBuffers: 200000}))
	want := "launch settings refused: 200000 packet buffers take 473956352 bytes of 2M hugepages, the hugepages budget is 39845888 bytes"
	if err == nil || err.Error() != want {
		t.Fatalf("200000 buffers: %v", err)
	}
	if d.desired.GetPacketBuffers() != 16384 {
		t.Fatalf("refusal replaced the held settings: %v", d.desired)
	}
	d = New(slog.Default(), Config{LaunchVPP: true, Launch: defaultLaunchConfig()}, nil)
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", PacketBuffers: 200000})); err != nil {
		t.Fatalf("no budget: %v", err)
	}
}

func launchEntity(l *upv1.DataplaneLaunch) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_DataplaneLaunch{DataplaneLaunch: l}}
}

// ULS-2: applying the settings records them for the next launch and
// makes no VPP call (there is no connection at all here); deleting
// them returns the next launch to the defaults.
func TestLaunchEntityRecordedNotApplied(t *testing.T) {
	d := New(slog.Default(), Config{LaunchVPP: true}, nil)
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", HeapSizeMb: 1024})); err != nil {
		t.Fatal(err)
	}
	if d.desired.GetHeapSizeMb() != 1024 {
		t.Fatalf("held = %v", d.desired)
	}
	if err := d.DeleteEntity("dataplane_launch", "up1"); err != nil || d.desired != nil {
		t.Fatalf("delete: %v, held %v", err, d.desired)
	}
}

// ULS-8: a driver that attaches to a VPP it does not launch cannot
// take launch settings and says so; it is never pending.
func TestLaunchEntityRefusedWithoutLaunch(t *testing.T) {
	d := New(slog.Default(), Config{}, nil)
	err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1"}))
	if err == nil || !strings.Contains(err.Error(), "does not launch") {
		t.Fatalf("got %v", err)
	}
	if d.RestartPending() {
		t.Fatal("a driver that refuses the settings is never pending")
	}
}

// ULS-9 as ADR 0136 has it: a worker count VPP would refuse to start with
// is run with what there is, and what was asked is kept to be said. A
// machine given fewer CPUs starts. With the agent's affinity every CPU
// from 0, workers take every CPU but main's.
func TestLaunchRunsWithTheCPUsThereAre(t *testing.T) {
	saved := agentAffinity
	t.Cleanup(func() { agentAffinity = saved })
	agentAffinity = func() ([]int, error) { return []int{0, 1, 2, 3}, nil }
	d := New(slog.Default(), Config{LaunchVPP: true}, nil)
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", Workers: 3})); err != nil {
		t.Fatalf("3 workers on 4 cpus: %v", err)
	}
	if s := d.desiredSettings(); s.Workers != 3 || s.Asked != 0 || s.WorkerCPUs != "" {
		t.Fatalf("3 workers on 4 cpus: %+v", s)
	}
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", Workers: 4})); err != nil {
		t.Fatalf("4 workers on 4 cpus: %v", err)
	}
	if s := d.desiredSettings(); s.Workers != 3 || s.Asked != 4 || s.WorkerCPUs != "" {
		t.Fatalf("4 workers on 4 cpus: %+v", s)
	}
	// The real reader answers this process's affinity.
	if cpus, err := saved(); err != nil || len(cpus) < 1 {
		t.Fatalf("affinity = %v, %v", cpus, err)
	}
}

// HLM-13: in a cpuset the workers fit beside the main core's index,
// and CPU 0, which VPP never gives a worker in relative mode, does not
// count; the configured set wins over the agent's own affinity, which
// is the main core alone once the entrypoint pinned it.
func TestLaunchWorkersCountedInTheCpuset(t *testing.T) {
	saved := agentAffinity
	t.Cleanup(func() { agentAffinity = saved })
	agentAffinity = func() ([]int, error) { return []int{2}, nil }
	lc := defaultLaunchConfig()
	lc.CPUs = []int{2, 12, 14}
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil)
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", Workers: 2})); err != nil {
		t.Fatalf("2 workers in 2,12,14: %v", err)
	}
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", Workers: 3})); err != nil {
		t.Fatalf("3 workers in 2,12,14: %v", err)
	}
	if s := d.desiredSettings(); s.Workers != 2 || s.Asked != 3 {
		t.Fatalf("3 workers in 2,12,14: %+v", s)
	}
	if n := workerCPUs([]int{0, 5, 6}, 1); n != 1 {
		t.Fatalf("0,5,6 with main on 5: %d workers, CPU 0 is never a worker's in relative mode", n)
	}
}

// The launch starts VPP over the configured set whatever the agent's
// own affinity, and puts the agent's thread back; a CPU outside what
// the process may use is refused before any process exists.
func TestStartOverWidensTheChildAndRestores(t *testing.T) {
	cpus, err := agentAffinity()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("grep", "Cpus_allowed_list", "/proc/self/status")
	var out strings.Builder
	cmd.Stdout = &out
	if err := startOver(cmd, cpus[:1], 0); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(strings.TrimPrefix(out.String(), "Cpus_allowed_list:")); got != fmt.Sprint(cpus[0]) {
		t.Fatalf("child affinity %q, want %d", got, cpus[0])
	}
	if after, _ := agentAffinity(); !slices.Equal(after, cpus) {
		t.Fatalf("affinity after %v, before %v", after, cpus)
	}
	if err := startOver(exec.Command("true"), []int{1000}, 0); err == nil || !strings.Contains(err.Error(), "cpus 1000") {
		t.Fatalf("cpu 1000: %v", err)
	}
}

// The agent yields the main core to a dataplane with workers and takes
// its share back for one without (yield.go): every thread it has is
// set, once per change; a launch by an agent that yields forks at the
// default priority and goes back; and an agent that may not raise its
// priority never lowers it.
func TestAgentYieldsTheMainCoreToADataplaneWithWorkers(t *testing.T) {
	realSet, realThreads := setPriority, ownThreads
	defer func() { setPriority, ownThreads = realSet, realThreads }()
	var mu sync.Mutex
	var calls []string
	mayRaise := true
	setPriority = func(tid, nice int) error {
		mu.Lock()
		defer mu.Unlock()
		if !mayRaise && nice == 0 {
			return errors.New("permission denied")
		}
		calls = append(calls, fmt.Sprintf("%d=%d", tid, nice))
		return nil
	}
	ownThreads = func() []int { return []int{11, 12, 13} }
	took := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}

	d := &Driver{log: slog.Default()}
	d.yield(2)
	if got := took(); !slices.Equal(got, []string{"0=1", "0=0", "11=19", "12=19", "13=19"}) || d.niced != yieldNice {
		t.Fatalf("with workers: %v, niced %d", got, d.niced)
	}
	d.yield(4)
	if got := took(); len(got) != 0 {
		t.Fatalf("workers again: %v, want nothing", got)
	}
	cpus, err := agentAffinity()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("true")
	if err := startOver(cmd, cpus[:1], d.niced); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if got := took(); !slices.Equal(got, []string{"0=0", "0=19"}) {
		t.Fatalf("a launch while yielding: %v, want the forking thread at 0 and back", got)
	}
	d.yield(0)
	if got := took(); !slices.Equal(got, []string{"11=0", "12=0", "13=0"}) || d.niced != 0 {
		t.Fatalf("without workers: %v, niced %d", got, d.niced)
	}

	mayRaise = false
	d.yield(2)
	if got := took(); !slices.Equal(got, []string{"0=1"}) || d.niced != 0 {
		t.Fatalf("an agent that may not raise its priority: %v, niced %d, want it left alone", got, d.niced)
	}
	if err := startOver(exec.Command("true"), cpus[:1], yieldNice); err == nil {
		t.Fatal("a launch from a thread that cannot be raised started a process")
	}
}

// The agent takes the CPUs its dataplane leaves spare (ADR 0102): the
// ones after the main thread's and the workers', at the default
// priority; with none spare it shares the main core and yields; a
// dataplane with more workers sends it back; a set that was never
// configured, and a CPU the kernel refuses, leave it where it was.
func TestAgentTakesTheCPUsItsDataplaneLeavesSpare(t *testing.T) {
	for _, c := range []struct {
		cpus    []int
		main    int
		workers uint32
		want    []int
	}{
		{[]int{4, 5, 6, 7}, 0, 2, []int{7}},
		{[]int{4, 5, 6}, 0, 2, nil},
		{[]int{4, 5, 6, 7}, 0, 0, []int{5, 6, 7}},
		{[]int{2, 12, 14, 15}, 1, 1, []int{14, 15}},
		// VPP never places a worker on CPU 0, so it is spare.
		{[]int{0, 1, 2, 3}, 1, 2, []int{0}},
		{[]int{4}, 0, 0, nil},
	} {
		if got := spareCPUs(c.cpus, c.main, firstWorkers(c.cpus, c.main, int(c.workers))); !slices.Equal(got, c.want) {
			t.Errorf("spareCPUs(%v, %d, %d) = %v, want %v", c.cpus, c.main, c.workers, got, c.want)
		}
	}

	realSet, realAff, realThreads := setPriority, setAffinity, ownThreads
	defer func() { setPriority, setAffinity, ownThreads = realSet, realAff, realThreads }()
	var calls []string
	var refuse error
	setPriority = func(tid, nice int) error {
		calls = append(calls, fmt.Sprintf("%d=%d", tid, nice))
		return nil
	}
	setAffinity = func(tid int, cpus []int) error {
		if tid == 12 {
			return unix.ESRCH
		}
		if refuse != nil {
			return refuse
		}
		calls = append(calls, fmt.Sprintf("%d@%s", tid, formatCPUList(cpus)))
		return nil
	}
	ownThreads = func() []int { return []int{11, 12, 13} }
	took := func() []string {
		out := calls
		calls = nil
		return out
	}

	d := &Driver{log: slog.Default()}
	d.cfg.Launch.CPUs = []int{4, 5, 6, 7}
	d.yield(2)
	if got := took(); !slices.Equal(got, []string{"11@7", "13@7"}) || d.niced != 0 {
		t.Fatalf("a spare cpu: %v, niced %d", got, d.niced)
	}
	d.yield(2)
	if got := took(); len(got) != 0 {
		t.Fatalf("the same dataplane again: %v, want nothing", got)
	}
	d.yield(3)
	if got := took(); !slices.Equal(got, []string{"11@4", "13@4", "0=1", "0=0", "11=19", "12=19", "13=19"}) || d.niced != yieldNice {
		t.Fatalf("workers on every cpu: %v, niced %d, want the main core and the yield", got, d.niced)
	}
	d.yield(1)
	if got := took(); !slices.Equal(got, []string{"11@6,7", "13@6,7", "11=0", "12=0", "13=0"}) || d.niced != 0 {
		t.Fatalf("fewer workers: %v, niced %d", got, d.niced)
	}

	// No spare CPU from the start: nothing is moved.
	d = &Driver{log: slog.Default()}
	d.cfg.Launch.CPUs = []int{4, 5, 6}
	d.yield(2)
	if got := took(); !slices.Equal(got, []string{"0=1", "0=0", "11=19", "12=19", "13=19"}) {
		t.Fatalf("no spare cpu: %v", got)
	}

	// A CPU the kernel refuses: the agent stays and yields.
	d = &Driver{log: slog.Default()}
	d.cfg.Launch.CPUs = []int{4, 5, 6, 7}
	refuse = unix.EINVAL
	d.yield(2)
	if got := took(); !slices.Equal(got, []string{"0=1", "0=0", "11=19", "12=19", "13=19"}) || d.placed != "" {
		t.Fatalf("a refused cpu: %v, placed %q", got, d.placed)
	}
}

// A launch that cannot write its record or its conf fails before any
// process starts.
func TestLaunchFailsWhenItCannotWrite(t *testing.T) {
	for _, blocked := range []string{launchRecord, "startup.conf"} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, blocked), 0o755); err != nil {
			t.Fatal(err)
		}
		lc := defaultLaunchConfig()
		lc.RunDir = dir
		d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)
		if err := d.launchVPP(); err == nil || !strings.Contains(err.Error(), blocked) {
			t.Fatalf("%s a directory: %v", blocked, err)
		}
	}
}

// ULS-3: pending is the held settings against what the running life
// started with, from the launch itself or from the record an adopted
// VPP's launch left; unknown with settings held is pending.
// A socket file a dead life left in the run directory is not the
// launched VPP's: the launch removes it and waits for the one this VPP
// makes, so a VPP that never listens is a failed launch and not one
// reported ready on the strength of the old file (osvbng #689).
func TestLaunchDoesNotTakeAStaleSocketForItsOwn(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	lc.Binary = "/bin/false" // exits at once and makes no socket
	for _, name := range []string{"api.sock", "cli.sock", "stats.sock"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)
	err := d.launchVPP()
	if err == nil || !strings.Contains(err.Error(), "exited before its api socket appeared") {
		t.Fatalf("launch beside stale sockets = %v, want the vpp's exit", err)
	}
	for _, name := range []string{"api.sock", "cli.sock", "stats.sock"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s was left in place: %v", name, err)
		}
	}
}

func TestRestartPendingFollowsTheLaunchedSettings(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	lc.Binary = "/bin/false" // exits at once: the launch fails after recording
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)

	if d.RestartPending() {
		t.Fatal("nothing held, nothing known: not pending")
	}
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", HeapSizeMb: 1024})); err != nil {
		t.Fatal(err)
	}
	if !d.RestartPending() {
		t.Fatal("settings held, the running life unknown: pending")
	}
	_ = d.launchVPP()
	if d.RestartPending() {
		t.Fatal("launched with the held settings: not pending")
	}
	conf, err := os.ReadFile(filepath.Join(dir, "startup.conf"))
	if err != nil || !strings.Contains(string(conf), "main-heap-size 1024M") {
		t.Fatalf("startup.conf: %v\n%s", err, conf)
	}
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", HeapSizeMb: 2048})); err != nil {
		t.Fatal(err)
	}
	if !d.RestartPending() {
		t.Fatal("changed after the launch: pending")
	}

	// A new agent life adopting that VPP reads the record back.
	d2 := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)
	d2.readLaunchRecord()
	_ = d2.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", HeapSizeMb: 1024}))
	if d2.RestartPending() {
		t.Fatal("adopted with the record of the same settings: not pending")
	}
	// An agent of another release adopts it with the same settings and
	// would render another startup.conf: what it changed reaches VPP
	// at its next start, so that start is owed (ADR 0126 point 6).
	other := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/y", SocketPath: "/x.evt"}, nil)
	other.readLaunchRecord()
	_ = other.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", HeapSizeMb: 1024}))
	if !other.RestartPending() {
		t.Fatal("adopted by an agent that renders another configuration: pending")
	}
	// The configuration file gone: known settings, unknown text, judged
	// by the settings alone.
	os.Remove(filepath.Join(dir, "startup.conf"))
	other.readLaunchRecord()
	if other.RestartPending() {
		t.Fatal("no configuration to compare: the settings decide")
	}
	// No record: unknown, pending while settings are held.
	os.Remove(filepath.Join(dir, launchRecord))
	d2.readLaunchRecord()
	if !d2.RestartPending() {
		t.Fatal("adopted with no record and settings held: pending")
	}
	// A deletion returns to the defaults, which a default launch has.
	d3 := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)
	_ = d3.launchVPP()
	_ = d3.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", Workers: 0}))
	if d3.RestartPending() {
		t.Fatal("an entity of zeros is the defaults: not pending")
	}
}

// The tests create host ports over the fake API with no kernel
// interface behind them; sizing the kernel interface succeeds. The
// real one is kept (package variables initialize before init) for its
// own test.
var realSetHostInterfaceMTU = setHostInterfaceMTU

// The kernel link reader answers up the same way (links.go); a test
// that wants a port down drives portLinkChanged.
var realHostInterfaceLink = hostInterfaceLink

// Taking a kernel interface answers a fixed MAC and touches nothing
// (adopt.go takeHostInterface); the real one has its own test.
var (
	realTakeHostInterface = takeHostInterface
	testKernelMAC         = net.HardwareAddr{0x02, 0xaa, 0, 0, 0, 0x01}
)

func init() {
	takeHostInterface = func(string) (net.HardwareAddr, error) { return testKernelMAC, nil }
	setHostInterfaceMTU = func(string, uint32) error { return nil }
	hostInterfaceLink = func(string) (bool, error) { return true, nil }
}

// The real kernel calls against a name that is not an interface, and
// the link read against the one interface every test host has.
func TestKernelInterfaceMTU(t *testing.T) {
	if err := realSetHostInterfaceMTU("osvbng-no-such-if", 1500); err == nil || !strings.Contains(err.Error(), "osvbng-no-such-if") {
		t.Fatalf("a missing interface must fail by name: %v", err)
	}
	up, err := realHostInterfaceLink("lo")
	if err != nil || !up {
		t.Fatalf("lo link up = %v, %v", up, err)
	}
	if _, err := realHostInterfaceLink("osvbng-no-such-if"); err == nil {
		t.Fatal("a missing interface must fail the link read")
	}
	if _, err := realTakeHostInterface("osvbng-no-such-if"); err == nil {
		t.Fatal("a missing interface must fail the take")
	}
	// With the MAC read answered, the take itself reaches the kernel
	// and is refused by the interface's name: nothing is touched.
	saved := hostInterfaceMAC
	defer func() { hostInterfaceMAC = saved }()
	hostInterfaceMAC = func(string) (net.HardwareAddr, error) { return testKernelMAC, nil }
	if _, err := realTakeHostInterface("osvbng-no-such-if"); err == nil || !strings.Contains(err.Error(), "osvbng-no-such-if") {
		t.Fatalf("the take of a missing interface must fail by name: %v", err)
	}
}

// vbng #608: an af_packet port is created with its kernel interface's
// MAC and the interface is taken from the kernel's stack first; an
// interface that cannot be taken fails the epoch with no port made.
// An adopted port and a vdev have theirs taken too.
func TestHostPortTakesItsKernelInterface(t *testing.T) {
	saved := takeHostInterface
	defer func() { takeHostInterface = saved }()
	var taken []string
	takeHostInterface = func(ifname string) (net.HardwareAddr, error) {
		taken = append(taken, ifname)
		return testKernelMAC, nil
	}
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := &fakeAPI{}
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(taken, []string{"eth1"}) || api.hostMAC.String() != testKernelMAC.String() {
		t.Fatalf("taken %v, created with %s", taken, api.hostMAC)
	}

	takeHostInterface = func(string) (net.HardwareAddr, error) { return nil, errors.New("operation not permitted") }
	d.circuits.reset()
	api = &fakeAPI{}
	if err := d.establishPorts(context.Background(), api); err == nil || !strings.Contains(err.Error(), "host port eth1 (access0): operation not permitted") {
		t.Fatalf("an interface that cannot be taken: %v", err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("a port was made on an interface the kernel still holds: %v", api.calls)
	}

	// The same for a port adopted from an earlier agent life and for a
	// vdev's kernel interface.
	api = &fakeAPI{ifs: []ifDetail{{Index: 1, Name: "host-eth1", MAC: testKernelMAC}}}
	if _, err := d.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "host port eth1 (access0): operation not permitted") {
		t.Fatalf("an adopted port whose interface cannot be taken: %v", err)
	}
	mac := net.HardwareAddr{0xaa, 0, 0, 0, 0, 2}
	dd, dapi := newDPDKDriver(t, []ifDetail{{Index: 2, Sup: 2, Name: "af_packet0", DevType: "dpdk", MAC: mac}})
	if _, err := dd.adopt(context.Background(), dapi); err == nil || !strings.Contains(err.Error(), "dpdk vdev eth2 (core0): operation not permitted") {
		t.Fatalf("a vdev whose interface cannot be taken: %v", err)
	}
	taken = nil
	takeHostInterface = func(ifname string) (net.HardwareAddr, error) {
		taken = append(taken, ifname)
		return testKernelMAC, nil
	}
	dd, dapi = newDPDKDriver(t, []ifDetail{{Index: 2, Sup: 2, Name: "af_packet0", DevType: "dpdk", MAC: mac}})
	if _, err := dd.adopt(context.Background(), dapi); err != nil || !slices.Equal(taken, []string{"eth2"}) {
		t.Fatalf("a vdev's interface: taken %v, %v", taken, err)
	}
}

func TestHostPortsEstablishedPerEpoch(t *testing.T) {
	d := New(slog.Default(), Config{
		HostPorts: map[string]string{"eth1": "access0"},
	}, nil)
	api := &fakeAPI{}
	// The kernel link that cannot be read fails the epoch.
	saved := hostInterfaceLink
	hostInterfaceLink = func(string) (bool, error) { return false, errors.New("no such interface") }
	if err := d.establishPorts(context.Background(), api); err == nil || !strings.Contains(err.Error(), "no such interface") {
		t.Fatalf("unreadable kernel link must fail the port, got %v", err)
	}
	d.circuits.reset()
	hostInterfaceLink = saved

	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	idx, ok := d.circuits.PortIndex("access0")
	if !ok {
		t.Fatal("created host port not resolvable by role name")
	}
	if name, _ := d.circuits.PortName(idx); name != "access0" {
		t.Fatalf("reverse resolution = %q", name)
	}
	// Created down and with no MTU of ours: the DataplanePort sets both
	// (ports_test.go).
	if want := fmt.Sprintf("host_if eth1 -> %d", idx); api.calls[len(api.calls)-1] != want || slices.ContainsFunc(api.calls, func(c string) bool { return !strings.HasPrefix(c, "host_if") }) {
		t.Fatalf("port programmed before its entity: %v", api.calls)
	}

	// A new epoch re-creates: the old index means nothing now.
	d.circuits.reset()
	if _, ok := d.circuits.PortIndex("access0"); ok {
		t.Fatal("parent survived the epoch reset")
	}
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	idx2, ok := d.circuits.PortIndex("access0")
	if !ok || idx2 == idx {
		t.Fatalf("epoch 2 port = %d ok=%v, want a fresh handle", idx2, ok)
	}

	// Host-ports mode without an API connection must refuse, not fall
	// back to guessing.
	if err := d.establishPorts(context.Background(), nil); err == nil {
		t.Fatal("host-ports without api must fail")
	}
}

// A socket file alone is not a live VPP: liveness is a connection
// being accepted (recovery suite, vpp-kill case).
func TestApiAliveNeedsAListener(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "api.sock")
	if apiAlive(sock) {
		t.Fatal("missing socket reported alive")
	}
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if !apiAlive(sock) {
		t.Fatal("listening socket reported dead")
	}
	lis.Close()
	if _, err := os.Stat(sock); err == nil {
		// Go unlinks on Close; recreate the stale file a crashed VPP
		// would leave behind.
		t.Fatal("unexpected: socket file still present")
	}
	os.WriteFile(sock, nil, 0o600)
	if apiAlive(sock) {
		t.Fatal("stale socket file reported alive")
	}
}

// A VPP whose main thread is busy accepts nothing, and once its listen
// queue is full a connect is told to try again and is not refused. That
// is a live one: taken for dead, a second was launched beside it, which
// found the network cards held (osvbng #908).
func TestApiAliveOfABusyListener(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "api.sock")
	lis, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(lis)
	if err := unix.Bind(lis, &unix.SockaddrUnix{Name: sock}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(lis, 0); err != nil {
		t.Fatal(err)
	}
	for {
		conn, err := net.Dial("unix", sock)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	if !apiAlive(sock) {
		t.Fatal("a listener with a full queue reported dead")
	}
}

func TestParseHostPorts(t *testing.T) {
	got, _, err := parseHostPorts("eth1:access0;eth2:core0")
	if err != nil || got["eth1"] != "access0" || got["eth2"] != "core0" {
		t.Fatalf("got %v err %v", got, err)
	}
	if _, _, err := parseHostPorts("eth1"); err == nil {
		t.Fatal("bare interface must be rejected")
	}
}

// SSR-5 (ADR 0114 point 2): jumbo frames are part of what a dataplane
// life starts with, so asking for them after a launch without is a
// restart pending, and the launch that follows is multi-segment.
func TestJumboIsARestartPending(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	lc.Binary = "/bin/false" // exits at once: the launch fails after recording
	lc.FilePrefix = "p"
	lc.DPDK = []dpdkPort{{Role: "access0", PCI: "0000:3b:02.6"}}
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, ShmPath: "/dev/shm/x", SocketPath: "/x.evt"}, nil)
	_ = d.launchVPP()
	if d.RestartPending() || !d.startedSingleSegment() {
		t.Fatal("a launch with nothing held is single-segment and owes nothing")
	}
	if err := d.ApplyEntity("dataplane_launch", "up1", launchEntity(&upv1.DataplaneLaunch{Id: "up1", JumboFrames: true})); err != nil {
		t.Fatal(err)
	}
	if !d.RestartPending() {
		t.Fatal("jumbo frames asked for after a single-segment launch: pending")
	}
	_ = d.launchVPP()
	conf, err := os.ReadFile(filepath.Join(dir, "startup.conf"))
	if err != nil || strings.Contains(string(conf), "no-multi-seg") || d.RestartPending() || d.startedSingleSegment() {
		t.Fatalf("the launch after: %v pending=%v\n%s", err, d.RestartPending(), conf)
	}
}

// The heap a launch gets when the settings name none: half the machine's
// memory, no more than 4 GB and no less than 512 MB, and the least when the
// machine does not say.
func TestTheDefaultHeapFollowsTheMachine(t *testing.T) {
	was := sysRoot
	t.Cleanup(func() { sysRoot = was })
	sysRoot = t.TempDir()
	if got := defaultHeapSizeMB(); got != 512 {
		t.Fatalf("no meminfo: %d", got)
	}
	if err := os.MkdirAll(sysRoot+"/proc", 0o755); err != nil {
		t.Fatal(err)
	}
	for total, want := range map[string]uint32{"196608000 kB": 4096, "8388608 kB": 4096, "4194304 kB": 2048, "524288 kB": 512, "x kB": 512} {
		if err := os.WriteFile(sysRoot+"/proc/meminfo", []byte("MemTotal:       "+total+"\nMemFree: 1 kB\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := defaultHeapSizeMB(); got != want {
			t.Errorf("%s: %d MB, want %d", total, got, want)
		}
	}
}
