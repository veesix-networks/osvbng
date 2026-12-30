// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// The driver drives the dataplane (Brandon, 2026-08-09; v0 precedent:
// osvbng rendered VPP's startup.conf and owned the process). When
// launch mode is on, VPP's configuration is rendered from driver
// settings, the process is spawned and supervised as part of the Run
// lifetime, and dataplane ports are created over binapi. Nothing about
// the dataplane is configured out of band: no hand-written
// startup.conf, no vppctl in an entrypoint, no index guessing.
package vpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.fd.io/govpp/api"
	"golang.org/x/sys/unix"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/memclnt"
	"github.com/veesix-networks/osvbng/internal/hostprep"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// launchConfig is the node-local part of the rendered startup.conf,
// -dataplane-config settings: where things live and which core the
// main thread takes, which name this box's hardware and never cross
// the SCi (rule 5, ADR 0048 point 1). The sizing is the CP's
// (launchSettings).
type launchConfig struct {
	Binary    string // vpp executable
	RunDir    string // cli.sock, api.sock, rendered conf
	MainCore  int    // an index into CPUs, rendered relative (ADR 0050 point 8)
	PluginDir string
	Netns     string // linux-cp's default namespace; empty loads no linux-cp
	// CPUs is the set VPP launches over, absolute CPU numbers in
	// ascending order: the pod's cpuset the entrypoint read before it
	// pinned the agent to the main core. Empty is the agent's own
	// affinity (a driver built without Open, or a cpus setting unset).
	CPUs []int
	// AutoWorkers is the node's word on a configuration that leaves the
	// workers unset: as many as the machine allows, where false is none
	// (ADR 0137). `osvbng install` sets it.
	AutoWorkers bool
	// HugepageSize is the page size of the buffer pool in bytes, zero
	// for VPP's default huge size; Hugepages is the budget in bytes
	// the pool must fit, zero for none (ADR 0050 point 9).
	HugepageSize uint64
	Hugepages    uint64
	// DPDK is the ports VPP attaches through its dpdk plugin (dpdk.go),
	// rendered into the dpdk block with FilePrefix as the EAL's; none
	// loads no dpdk plugin (ADR 0052 point 7, DPP-25).
	DPDK       []dpdkPort
	FilePrefix string
}

func defaultLaunchConfig() launchConfig {
	return launchConfig{
		Binary:   "vpp",
		RunDir:   "/run/vpp",
		MainCore: 0,
	}
}

// launchSettings is the sizing a DataplaneLaunch entity carries (ADR
// 0048), with the defaults filled in: what one VPP life was or will be
// started with, compared whole for the pending restart.
type launchSettings struct {
	// Workers is how many the dataplane runs with. Asked is what was
	// configured where that is more than the machine could place, and
	// WorkerCPUs where they are when they are not the set's first
	// (ADR 0136); both are absent from a life that needs neither, which
	// is every life recorded before them.
	Workers       uint32 `json:"workers"`
	Asked         uint32 `json:"workers_asked,omitempty"`
	WorkerCPUs    string `json:"worker_cpus,omitempty"`
	PacketBuffers uint32 `json:"packet_buffers"`
	HeapSizeMB    uint32 `json:"heap_size_mb"`
	StatsSizeMB   uint32 `json:"stats_size_mb"`
	// Jumbo is whether the dataplane receives frames longer than one
	// buffer (ADR 0114). False, VPP is started with no-multi-seg and a
	// DPDK port takes its driver's vectorized receive; a port's MTU
	// over singleSegmentMTU is then refused (ports.go). A record from
	// before the setting reads false while that VPP runs
	// multi-segment, the wider of the two: nothing it carries is
	// refused wrongly, since the refusal is the dpdk plugin's own.
	Jumbo bool `json:"jumbo,omitempty"`
	// Profile is the plugin set (ADR 0062 point 13): "BNG" is every
	// plugin, "CGNAT" the standalone translator with no session plugin.
	Profile string `json:"profile"`
	// Aggregations is what each aggregated role's bond was or will be
	// made with (ADR 0111 point 4, aggregate.go desiredAggregations):
	// VPP fixes a bond's mode and hash and a member's LACP flags when
	// it makes them, so they are settings of a dataplane life like the
	// rest. One string, roles sorted, so the struct stays comparable.
	// Empty on a node that aggregates nothing.
	Aggregations string `json:"aggregations,omitempty"`
	// RxDesc and TxDesc are the descriptors of a queue of every DPDK
	// port, and PortRings the ports that have their own, as
	// `role:rx:tx` joined by commas with the roles sorted, so the
	// struct stays comparable (ADR 0148). Zero, and a role not named,
	// are the driver's own sizes for the port's card (ring).
	RxDesc    uint32 `json:"rx_descriptors,omitempty"`
	TxDesc    uint32 `json:"tx_descriptors,omitempty"`
	PortRings string `json:"port_rings,omitempty"`
}

// ring is the descriptors of one receive and one transmit queue of a
// DPDK port under these settings: the port's own where its role has
// them, else the user plane's, else the driver's size for the card
// (rxDesc, txDesc, and mlx5RxDesc for a ConnectX port's receive ring).
// A member of an aggregate takes its role's.
func (ls launchSettings) ring(p dpdkPort) (rx, tx uint32) {
	rx, tx = ls.RxDesc, ls.TxDesc
	role := p.Role
	if p.Of != "" {
		role = p.Of
	}
	for _, f := range strings.Split(ls.PortRings, ",") {
		part := strings.Split(f, ":")
		if len(part) != 3 || part[0] != role {
			continue
		}
		if n, _ := strconv.ParseUint(part[1], 10, 32); n != 0 {
			rx = uint32(n)
		}
		if n, _ := strconv.ParseUint(part[2], 10, 32); n != 0 {
			tx = uint32(n)
		}
	}
	if rx == 0 {
		rx = rxDesc
		if p.mlx5() {
			rx = mlx5RxDesc
		}
	}
	if tx == 0 {
		tx = txDesc
	}
	return rx, tx
}

// portRings is DataplaneLaunch.port_descriptors as launchSettings
// carries it.
func portRings(ports []*upv1.PortDescriptors) string {
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		out = append(out, fmt.Sprintf("%s:%d:%d", p.GetPort(), p.GetRxDescriptors(), p.GetTxDescriptors()))
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// desiredSettings is what the next launch starts with: the held
// DataplaneLaunch, or the defaults, and every aggregated role's held
// aggregation. Called with launchMu held.
func (d *Driver) desiredSettings() launchSettings {
	s := d.cfg.Launch.settings(d.desired)
	s.Aggregations = d.desiredAggregations()
	return s
}

// The profiles' names as the record and the log carry them.
const (
	profileBNG   = "BNG"
	profileCGNAT = "CGNAT"
)

// The defaults of an unset leaf, stated in osvbng-user-planes: no
// workers, VPP's own buffers-per-numa default (src/vlib/buffer.c
// VLIB_BUFFER_DEFAULT_BUFFERS_PER_NUMA) and a heap of mostHeapSizeMB, or of
// half the machine's memory where that is less, and never under
// leastHeapSizeMB. VPP aborts when its heap is full, and the 512 MB it had
// were nearly full before the first subscriber: 463 MB with two ConnectX
// ports and eight workers, so that box went down at 14,000 PPPoE
// subscribers. A heap is address space that VPP takes page by page as it
// fills it, so a larger one costs nothing until it is used; half the memory
// is what a kernel that will not promise more than it has still grants. The
// statistics memory's default is
// not VPP's: its 32 MB (src/vlib/stats/stats.h STAT_SEGMENT_DEFAULT_SIZE)
// ran out at about 46,600 IPoE subscribers on tests/55-scale-mlx5, where
// an adjacency's per-thread counters failed to grow and VPP aborted.
const (
	defaultPacketBuffers = 16384
	mostHeapSizeMB       = 4096
	leastHeapSizeMB      = 512
	defaultStatsSizeMB   = 256
)

// settings is the entity's settings on this node: settingsOf, and an
// unset packet-buffers grown by what the receive rings of the node's
// mlx5 ports hold (rxRingBuffers, MLX-15). The rings own their buffers
// from the first moment, so the default is the 16384 the workers had
// before, beside the rings, and a box with ConnectX ports starts with
// no setting at all (ADR 0052 amendment of 2026-12-15). The transmit
// rings of the PCI ports are counted beside them (txRingBuffers,
// osvbng #713): what they can hold is no longer the workers' either.
// A value the operator set is theirs and is never grown.
func (lc launchConfig) settings(e *upv1.DataplaneLaunch) launchSettings {
	s := settingsOf(e)
	unset := !e.GetWorkersGiven() && e.GetWorkers() == 0
	lc.place(&s, e.GetWorkersAuto() || lc.AutoWorkers && unset)
	pool := s.PacketBuffers
	size := func() {
		if e.GetPacketBuffers() == 0 {
			s.PacketBuffers = pool + rxRingBuffers(lc.DPDK, s) + txRingBuffers(lc.DPDK, s)
		}
	}
	size()
	// A machine given more CPUs, or another socket, whose NUMA node takes
	// packet buffers as well, and no more hugepages: as many workers as the
	// memory has buffers for, never a start refused for it. Buffers the
	// operator counted are the operator's, and are refused as they were.
	asked := max(s.Asked, s.Workers)
	for e.GetPacketBuffers() == 0 && s.Workers > 1 && lc.checkLaunch(s) != nil {
		s.Workers--
		s.WorkerCPUs = ""
		lc.place(&s, false)
		s.Asked = asked
		size()
	}
	return s
}

// place decides how many workers a launch has and where they run, from the
// machine as it is now (placement.go).
func (lc launchConfig) place(s *launchSettings, auto bool) {
	cpus, err := lc.cpus()
	if err != nil || s.Workers == 0 && !auto { // covskip: agentAffinity fails only as marked there
		return
	}
	var pci []string
	for _, p := range lc.DPDK {
		if !p.vdev() {
			pci = append(pci, p.PCI)
		}
	}
	on := placeWorkers(hostKernel, cpus, lc.MainCore, int(s.Workers), auto, pci)
	if !auto && len(on) < int(s.Workers) {
		s.Asked = s.Workers
	}
	s.Workers = uint32(len(on))
	if !slices.Equal(on, firstWorkers(cpus, lc.MainCore, len(on))) {
		s.WorkerCPUs = hostprep.FormatCPUs(on)
	}
}

// settingsOf fills the entity's zeros with the defaults; nil is all
// defaults (no entity held).
func settingsOf(e *upv1.DataplaneLaunch) launchSettings {
	s := launchSettings{Workers: e.GetWorkers(), PacketBuffers: e.GetPacketBuffers(), HeapSizeMB: e.GetHeapSizeMb(),
		StatsSizeMB: e.GetStatsSizeMb(), Profile: profileBNG, Jumbo: e.GetJumboFrames(),
		RxDesc: e.GetRxDescriptors(), TxDesc: e.GetTxDescriptors(), PortRings: portRings(e.GetPortDescriptors())}
	if s.PacketBuffers == 0 {
		s.PacketBuffers = defaultPacketBuffers
	}
	if s.HeapSizeMB == 0 {
		s.HeapSizeMB = defaultHeapSizeMB()
	}
	if s.StatsSizeMB == 0 {
		s.StatsSizeMB = defaultStatsSizeMB
	}
	if e.GetProfile() == upv1.DataplaneLaunch_PROFILE_CGNAT {
		s.Profile = profileCGNAT
	}
	return s
}

// defaultHeapSizeMB is the heap of a launch whose settings name none. It is
// the same for as long as the machine has the memory it has, so an agent
// that restarts reads the running VPP's settings as its own.
func defaultHeapSizeMB() uint32 {
	for line := range strings.Lines(readSys(filepath.Join(sysRoot, "proc/meminfo"))) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "MemTotal:" {
			if kb, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				return uint32(min(max(kb/1024/2, leastHeapSizeMB), mostHeapSizeMB))
			}
		}
	}
	return leastHeapSizeMB
}

// launchRecord is what a launch wrote beside startup.conf, the
// settings that VPP life started with: read back when an agent life
// adopts a VPP it did not launch (ADR 0048 point 4). The run directory
// lives as long as the VPP, so a record never outlives its life.
const launchRecord = "launch.json"

// agentAffinity is the CPUs the agent may run on, ascending; a
// variable so a test can fix it.
var agentAffinity = func() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil { // covskip: the call on the calling process cannot fail
		return nil, err
	}
	var cpus []int
	for c := 0; c < len(set)*64; c++ {
		if set.IsSet(c) {
			cpus = append(cpus, c)
		}
	}
	return cpus, nil
}

// cpus is the set VPP launches over: the configured one, else the
// agent's affinity, which a VPP it starts inherits.
func (lc launchConfig) cpus() ([]int, error) {
	if len(lc.CPUs) > 0 {
		return lc.CPUs, nil
	}
	return agentAffinity()
}

// workerCPUs is how many CPUs VPP can give workers with `cpu {
// relative main-core N }` over the set: every CPU but the main
// thread's, and never CPU 0, which VPP leaves to the host in relative
// mode with no last-resort fallback (src/vlib/threads.c
// vlib_thread_init, "Use CPU 0 as a last resort" guarded by
// !tm->cpu_translate). On a set of every CPU with main-core 0 this is
// the set less one, as before relative was rendered.
func workerCPUs(cpus []int, mainCore int) int {
	n := 0
	for i, c := range cpus {
		if i != mainCore && c != 0 {
			n++
		}
	}
	return n
}

// The buffer stride and VPP's page arithmetic, at the pin. A buffer
// takes vlib_buffer_alloc_size (src/vlib/buffer.c): the 256 byte
// vlib_buffer_t (two header cache lines and 128 bytes of pre-data,
// src/vlib/buffer.h, PRE_DATA_SIZE in src/vlib/CMakeLists.txt) plus the
// 2048 byte default data size, rounded to the 64 byte
// VLIB_BUFFER_ALIGN and then given one more cache line for an even
// count: 2368. The research spike's 16808 buffers on 19 two MiB pages
// is this stride. The dpdk plugin registers its rte_mbuf and the
// mempool object header in front of every buffer
// (VLIB_BUFFER_SET_EXT_HDR_SIZE in src/plugins/dpdk/buffer.c: 128 and
// 24 bytes, rounded to 192), which makes the stride 2496 whenever it
// is loaded (DPP-13).
const (
	bufferStride     = 2368
	bufferStrideDPDK = 2496
)

// ealPreallocBytes is what the EAL takes of the default huge page size
// on each NUMA node with CPUs under --in-memory: "at least 16MB of
// hugepages per socket", rounded up to whole pages (dpdk init.c
// dpdk_config, over tm->cpu_socket_bitmap, the nodes in
// /sys/devices/system/node/online), so a 1 GiB page size takes a
// whole page per node (DPP-13).
const ealPreallocBytes = 16 << 20

// bufferPoolBytes is the hugepage memory the buffer pools take:
// vlib_buffer_main_init_numa_alloc's n_pages = (buffers - 1) /
// (pagesize / stride) + 1 for each pool, and VPP makes one pool per
// NUMA node that is online and has memory (vlib_buffer_main_init), the
// same buffers-per-numa in each.
func bufferPoolBytes(buffers uint32, pageSize, stride uint64, nodes int) uint64 {
	perPage := pageSize / stride
	pages := (uint64(buffers)-1)/perPage + 1
	return pages * pageSize * uint64(nodes)
}

// ealBytes is the EAL's preallocation over the nodes with CPUs.
func ealBytes(pageSize uint64, nodes int) uint64 {
	pages := (ealPreallocBytes + pageSize - 1) / pageSize
	return pages * pageSize * uint64(nodes)
}

// cpuNodes counts the NUMA nodes the EAL preallocates on, read as
// os_get_online_cpu_node_bitmap reads them; one when sysfs says
// nothing. A variable so a test can fix it.
var cpuNodes = func() int {
	online, err := readCPUList("/sys/devices/system/node/online")
	if err != nil || len(online) == 0 { // covskip: sysfs on every host the tests run on
		return 1
	}
	return len(online)
}

// bufferNodes counts the NUMA nodes VPP makes a buffer pool on, read
// as vlib_buffer_main_init reads them: node/online and node/has_memory
// from sysfs, one when sysfs says nothing. A variable so a test can
// fix it.
var bufferNodes = func() int {
	online, err1 := readCPUList("/sys/devices/system/node/online")
	memory, err2 := readCPUList("/sys/devices/system/node/has_memory")
	if err1 != nil || err2 != nil { // covskip: sysfs on every host the tests run on
		return 1
	}
	n := 0
	for _, a := range online {
		for _, b := range memory {
			if a == b {
				n++
			}
		}
	}
	if n == 0 { // covskip: sysfs on every host the tests run on
		return 1
	}
	return n
}

func readCPUList(path string) ([]int, error) {
	raw, err := os.ReadFile(path)
	if err != nil { // covskip: sysfs on every host the tests run on
		return nil, err
	}
	return parseCPUList(strings.TrimSpace(string(raw)), ",")
}

// checkLaunch refuses settings VPP would not start with as intended:
// workers beyond the CPUs beside the main thread, where VPP refuses
// to start ("no available cpus", ULS-9), and a buffer pool beyond the
// hugepage budget, where VPP falls back to normal pages with a warning
// and runs on memory nobody sized (src/vlib/buffer.c
// vlib_buffer_main_init_numa_node, "falling back to non-hugepage
// backed buffer pool"; HLM-15, ADR 0050 point 9). Both name the
// numbers, so the operator reads what to change.
func (lc launchConfig) checkLaunch(ls launchSettings) error {
	if ls.Workers > 0 {
		cpus, err := lc.cpus()
		if err != nil { // covskip: agentAffinity fails only as marked there
			return fmt.Errorf("launch settings: %w", err)
		}
		if n := workerCPUs(cpus, lc.MainCore); int(ls.Workers) > n { // covskip: place gives no more than there are
			return fmt.Errorf("launch settings refused: %d workers need %d cpus beside the main thread, vpp may place workers on %d of cpus %s",
				ls.Workers, ls.Workers, n, formatCPUList(cpus))
		}
	}
	if err := checkDescriptors(ls); err != nil {
		return err
	}
	if err := lc.checkRings(ls); err != nil {
		return err
	}
	return lc.checkBudget(ls)
}

// errRingsFill is checkRings' refusal, so the agent's start can tell
// it from a setting no life could run with (Open).
var errRingsFill = errors.New("launch settings refused")

// The punt region as bng_punt lays it out with its defaults, which
// this driver never overrides (osvbng-vpp plugins/bng_punt/docs/API.md,
// "Shared memory protocol"): a ring of puntRingSlots slots a VPP thread
// and one more for egress, puntSlotBytes a slot. vppAPIBytes is the
// two files VPP keeps beside the region for its binary API,
// vppAPIFiles, at their default sizes: the root region's header and
// private heap, 132 KB, and the API's 16 MB with its own, each with the
// page VPP writes past the end to give the file its length. All of it
// is taken when VPP starts (osvbng-vpp patch 0017).
const (
	puntRingSlots = 4096
	puntSlotBytes = 2048
	vppAPIBytes   = (33+1)*shmPage + (4096+33+1)*shmPage
	shmPage       = 4096
)

var vppAPIFiles = []string{"global_vm", "vpe-api"}

// puntRegionBytes is what a VPP of that many workers takes of the
// filesystem under the punt region. It is exact, with no margin: under
// a filesystem something else has filled, a VPP that ended leaves room
// for one like it and no more, and that one is to be started.
func puntRegionBytes(workers uint32) uint64 {
	threads := uint64(workers) + 1
	region := headerSize + threads*(ringHeaderSize+puntRingSlots*puntDescSize) +
		ringHeaderSize + puntRingSlots*egressDescSize +
		(threads+1)*puntRingSlots*puntSlotBytes
	return (region+shmPage-1)/shmPage*shmPage + vppAPIBytes
}

// roomFor is what the filesystem under the punt region could give the
// next VPP: what is free, and what the files of the one before still
// hold, since each goes when the next VPP makes its own. A variable so
// a test can say what it is.
var roomFor = func(path string) (uint64, error) {
	dir := filepath.Dir(path)
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	room := fs.Bavail * uint64(fs.Bsize)
	for _, name := range append([]string{filepath.Base(path)}, vppAPIFiles...) {
		var old unix.Stat_t
		if unix.Stat(filepath.Join(dir, name), &old) == nil {
			room += uint64(old.Blocks) * 512
		}
	}
	return room, nil
}

// errPuntRegion is checkPuntRegion's refusal.
var errPuntRegion = errors.New("punt region refused")

// checkPuntRegion refuses a launch whose shared memory there is no
// room for: the punt region and VPP's API files beside it. Each is
// taken whole at VPP's start, never as it is first reached, where a
// page the filesystem does not have is a bus error (osvbng #865).
// Without its API files VPP does not start, and without the region it
// runs on, forwarding and punting nothing, so the reason is given here
// before there is a VPP. Too little room is a container's /dev/shm, 64
// MB unless it is given more where eight workers need 98 MB, or
// anything else that has filled it. A filesystem that cannot be read
// is not refused: nothing is known against it.
func checkPuntRegion(shmPath string, workers uint32) error {
	dir := filepath.Dir(shmPath)
	have, err := roomFor(shmPath)
	if err != nil {
		return nil
	}
	if need := puntRegionBytes(workers); have < need {
		return fmt.Errorf("%w: %s has room for %d MB and VPP with %d workers needs %d MB: give the user plane's container that much shared memory (shm_size under Docker, a memory-backed volume at /dev/shm under Kubernetes), or clear what else is in it",
			errPuntRegion, dir, have>>20, workers, (need+(1<<20)-1)>>20)
	}
	return nil
}

// checkRings refuses a buffer pool the receive rings alone fill. The
// rings of the mlx5 ports own a buffer per descriptor from the first
// moment (rxRingBuffers, MLX-15), and a pool they do not fit in fails
// the port's queue setup inside VPP; what the workers need beyond the
// rings is the operator's sizing, and no margin is invented here. A
// pool the receive and transmit rings fill between them starts, and
// stops forwarding the first time the transmit rings back up
// (txRingBuffers), so it is refused as well.
func (lc launchConfig) checkRings(ls launchSettings) error {
	rx := rxRingBuffers(lc.DPDK, ls)
	if rx >= ls.PacketBuffers {
		return fmt.Errorf("%w: the receive rings of the ports hold %d packet buffers (a queue a worker; unless rx-descriptors says otherwise, %d descriptors a queue on a ConnectX port and %d on any other), packet-buffers is %d",
			errRingsFill, rx, mlx5RxDesc, rxDesc, ls.PacketBuffers)
	}
	if tx := txRingBuffers(lc.DPDK, ls); rx > 0 && rx+tx >= ls.PacketBuffers {
		return fmt.Errorf("%w: the receive rings of the ports hold %d packet buffers and their transmit rings can hold %d more (a queue a thread; %d descriptors a queue unless tx-descriptors says otherwise), packet-buffers is %d",
			errRingsFill, rx, tx, txDesc, ls.PacketBuffers)
	}
	return nil
}

// errDescriptors is checkDescriptors' refusal.
var errDescriptors = errors.New("ring sizes refused")

// minDesc and maxDesc bound a ring the operator sizes (ADR 0148): 64
// is the least the Intel drivers take and 32768 the most any card
// here does. What one card takes inside them is its driver's to say
// when VPP starts.
const (
	minDesc = 64
	maxDesc = 32768
)

// checkDescriptors refuses ring sizes no poll-mode driver takes: not a
// power of two (the mlx5 and ixgbe rings are indexed by mask) or
// outside minDesc to maxDesc. Which port a size lands on is not judged
// here: a role this node does not bind has its DataplanePort refused,
// and one it runs on a kernel interface has no ring of VPP's to size,
// which the CP refuses where the operator named the device (ADR 0148
// point 4).
func checkDescriptors(ls launchSettings) error {
	sized := func(what string, n uint32) error {
		if n != 0 && (n < minDesc || n > maxDesc || n&(n-1) != 0) {
			return fmt.Errorf("%w: %s is %d, a ring is a power of two from %d to %d", errDescriptors, what, n, minDesc, maxDesc)
		}
		return nil
	}
	if err := errors.Join(sized("rx-descriptors", ls.RxDesc), sized("tx-descriptors", ls.TxDesc)); err != nil {
		return err
	}
	if ls.PortRings == "" {
		return nil
	}
	for _, f := range strings.Split(ls.PortRings, ",") {
		part := strings.Split(f, ":")
		rx, _ := strconv.ParseUint(part[1], 10, 32)
		tx, _ := strconv.ParseUint(part[2], 10, 32)
		if err := errors.Join(sized("port "+part[0]+" rx-descriptors", uint32(rx)), sized("port "+part[0]+" tx-descriptors", uint32(tx))); err != nil {
			return err
		}
	}
	return nil
}

// checkBudget refuses a buffer pool beyond the hugepage budget.
func (lc launchConfig) checkBudget(ls launchSettings) error {
	if lc.Hugepages > 0 {
		if len(lc.DPDK) == 0 {
			need := bufferPoolBytes(ls.PacketBuffers, lc.HugepageSize, bufferStride, bufferNodes())
			if need > lc.Hugepages {
				return fmt.Errorf("launch settings refused: %d packet buffers take %d bytes of %s hugepages, the hugepages budget is %d bytes",
					ls.PacketBuffers, need, formatSize(lc.HugepageSize), lc.Hugepages)
			}
			return nil
		}
		pool := bufferPoolBytes(ls.PacketBuffers, lc.HugepageSize, bufferStrideDPDK, bufferNodes())
		eal := ealBytes(lc.HugepageSize, cpuNodes())
		if pool+eal > lc.Hugepages {
			return fmt.Errorf("launch settings refused: %d packet buffers take %d bytes of %s hugepages with dpdk and its eal %d more, the hugepages budget is %d bytes",
				ls.PacketBuffers, pool, formatSize(lc.HugepageSize), eal, lc.Hugepages)
		}
	}
	return nil
}

// applyLaunch holds the settings for the next launch and touches no
// running VPP (ADR 0048 point 4; ADR 0022 point 3: a dataplane-restart
// change is never applied in place). Refused when this driver does not
// launch VPP (something else owns its startup.conf), and when
// checkLaunch would refuse the settings, which would leave the member
// without the dataplane it was sized for at its next restart (ULS-9,
// HLM-15). A refusal keeps the settings held before.
func (d *Driver) applyLaunch(e *upv1.DataplaneLaunch) error {
	if !d.cfg.LaunchVPP {
		return fmt.Errorf("launch settings refused: this driver attaches to a vpp it does not launch")
	}
	if err := d.cfg.Launch.checkLaunch(d.cfg.Launch.settings(e)); err != nil {
		return err
	}
	d.launchMu.Lock()
	d.desired = e
	d.launchMu.Unlock()
	return nil
}

// deleteLaunch returns the next launch to the defaults.
func (d *Driver) deleteLaunch() {
	d.launchMu.Lock()
	d.desired = nil
	d.launchMu.Unlock()
}

// RestartPending: the settings held differ from those the running life
// started with, or this agent would start it with another
// configuration than the one it read. The second is an update: a new
// agent that adopts the running VPP may render startup.conf
// differently (an option a release added, a port its node now names),
// which reaches VPP only at its next start, so the user plane says so
// until then (ADR 0126 point 6). A life whose settings are unknown
// (adopted with no record) is pending while any settings are held;
// with none held it is not, there being nothing to take. A driver
// that does not launch VPP refuses the settings and is never pending.
func (d *Driver) RestartPending() bool {
	if !d.cfg.LaunchVPP {
		return false
	}
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	if d.launched == nil {
		return d.desired != nil
	}
	want := d.desiredSettings()
	if want != *d.launched {
		return true
	}
	// A port's devices changed in the configuration (ADR 0127 point 5).
	if !samePorts(d.heldPorts, d.launchedPorts) {
		return true
	}
	if d.launchedConf == "" {
		return false
	}
	shm, eventSocket := d.puntPaths()
	return renderStartupConf(d.cfg.Launch, want, shm, eventSocket) != d.launchedConf
}

// errStoppedForRestart ends an attachment whose VPP the operator's
// restart stopped; the caller's next Run launches the new life.
var errStoppedForRestart = errors.New("vpp stopped for the operator's restart")

// stopTimeout is how long a VPP has to exit on SIGTERM before it is
// killed; a variable so a test can run a stand-in that ignores it.
var stopTimeout = 10 * time.Second

// learnPID records the pid the attached VPP gives in its control ping
// reply (src/vlibmemory/memclnt_api.c, getpid ()): the process this
// attachment talks to, whichever agent life launched it, with no
// record to go stale. A ping that fails leaves it unknown and the
// restart refused.
func (d *Driver) learnPID(ctx context.Context, conn api.Connection) {
	reply, err := memclnt.NewServiceClient(conn).ControlPing(ctx, &memclnt.ControlPing{})
	if err != nil {
		d.log.Warn("vpp control ping failed, the dataplane restart is refused this attachment", "err", err)
		return
	}
	d.mu.Lock()
	d.vppPID = int(reply.VpePID)
	d.mu.Unlock()
}

// RestartDataplane implements agent.Dataplane (ADR 0049 point 4): the
// attached VPP is sent SIGTERM, VPP's clean exit through its main loop
// (src/vlib/unix/main.c unix_signal_handler), and SIGKILL when it is
// still alive after stopTimeout; then the attachment ends at once
// rather than on the liveness poll, so the caller's next Run launches
// a VPP with the settings held (ADR 0048 point 4). Refused with launch
// off, since something else owns the process, with no VPP attached, and
// with no room for the shared memory of the VPP that would follow: the
// one that runs is stopped only for one that can start.
func (d *Driver) RestartDataplane(ctx context.Context) error {
	if !d.cfg.LaunchVPP {
		return fmt.Errorf("dataplane restart refused: this driver attaches to a vpp it does not launch")
	}
	// The rings are checked as the settings arrive (applyLaunch); the
	// room for them is the machine's, so it is asked now.
	d.launchMu.Lock()
	workers := d.desiredSettings().Workers
	d.launchMu.Unlock()
	shmPath, _ := d.puntPaths()
	if err := checkPuntRegion(shmPath, workers); err != nil {
		return fmt.Errorf("dataplane restart refused, the running dataplane is left as it is: %w", err)
	}
	d.mu.Lock()
	pid, end := d.vppPID, d.endAttach
	if pid > 0 && end != nil {
		// The attachment's exit watch sees this VPP end too: it is the
		// operator's stop, not a death.
		d.stopAsked = true
	}
	d.mu.Unlock()
	if pid <= 0 || end == nil {
		return fmt.Errorf("dataplane restart refused: no vpp attached")
	}
	d.log.Info("stopping vpp for the operator's restart", "pid", pid)
	if err := unix.Kill(pid, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("dataplane restart: sigterm %d: %w", pid, err)
	}
	if !waitExit(ctx, pid, stopTimeout) {
		d.log.Warn("vpp ignored sigterm, killing it", "pid", pid, "after", stopTimeout)
		_ = unix.Kill(pid, unix.SIGKILL)
		if !waitExit(ctx, pid, stopTimeout) { // covskip: the kernel ends a process a SIGKILL reaches, and one it has not ended within the bound is nothing a test can make
			return fmt.Errorf("dataplane restart: vpp %d still running after sigkill", pid)
		}
	}
	end()
	return nil
}

// waitExit returns true once the process with the pid has ended, and
// false when the bound passes or the context ends first. The ending is
// the process's own event (processGone), whoever reaps it: a VPP this
// agent life launched is reaped by launchVPP's waiter, an adopted one
// by whoever reaps the agent's orphans. A poll of the pid every 50 ms
// was here before (osvbng #1012): the next life waited up to that long
// for a dataplane that had already gone.
func waitExit(ctx context.Context, pid int, bound time.Duration) bool {
	stop := make(chan struct{})
	defer close(stop)
	gone, err := processGone(pid, stop)
	if err != nil { // covskip: a pid that names no process is gone (noProcess); pidfd_open refuses a live one only for want of descriptors or memory
		return false
	}
	limit := time.NewTimer(bound)
	defer limit.Stop()
	select {
	case <-gone:
		return true
	case <-limit.C:
	case <-ctx.Done():
	}
	// The bound and the ending can come together, and a bound of
	// nothing asks only whether the process has ended: the kernel is
	// asked once more, without waiting.
	return processEnded(pid)
}

// readLaunchRecord loads what an adopted VPP was launched with, its
// settings and the configuration it read; a missing or unreadable
// record leaves them unknown.
func (d *Driver) readLaunchRecord() {
	var s *launchSettings
	if raw, err := os.ReadFile(filepath.Join(d.cfg.Launch.RunDir, launchRecord)); err == nil {
		var rec launchSettings
		if json.Unmarshal(raw, &rec) == nil {
			s = &rec
		}
	}
	conf, _ := os.ReadFile(filepath.Join(d.cfg.Launch.RunDir, "startup.conf"))
	// The devices the configuration named when that VPP was launched;
	// none recorded (a VPP an earlier agent launched) is the node's
	// binding alone, as it was then.
	ports := map[string][]string{}
	if raw, err := os.ReadFile(filepath.Join(d.cfg.Launch.RunDir, portsRecord)); err == nil {
		_ = json.Unmarshal(raw, &ports)
	}
	if err := d.bindLife(ports, false); err != nil {
		d.log.Error("the adopted dataplane's ports", "err", err)
	}
	d.launchMu.Lock()
	d.launched, d.launchedConf, d.launchedPorts = s, string(conf), ports
	d.launchMu.Unlock()
}

// puntPaths are the punt region and event socket a launch names.
func (d *Driver) puntPaths() (shm, eventSocket string) {
	shm, eventSocket = d.cfg.ShmPath, d.cfg.SocketPath
	if shm == "" {
		shm = "/dev/shm/osvbng-punt"
	}
	if eventSocket == "" {
		eventSocket = filepath.Join(d.cfg.Launch.RunDir, "bng-punt.evt")
	}
	return shm, eventSocket
}

// renderStartupConf builds VPP's configuration from driver settings.
// Every plugin is disabled by default and only what this driver
// actually programs is enabled: an appliance loads what it uses,
// nothing else (deny by default, same stance as the rest of the
// system). af_packet carries the kernel-bound ports; bng_punt is ours;
// dpdk only when a DPDK port is bound (dpdk.go, DPP-25).
func renderStartupConf(lc launchConfig, ls launchSettings, shmPath, eventSocket string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "unix { nodaemon log %s/vpp.log cli-listen %s/cli.sock gid 0 }\n",
		lc.RunDir, lc.RunDir)
	fmt.Fprintf(&b, "socksvr { socket-name %s/api.sock }\n", lc.RunDir)
	// The stats segment beside the API socket: the errors show reads
	// the node error counters from it (ADR 0044 point 5), with the
	// full reason text the CLI column truncates. Its size is the
	// statistics memory every subscriber's counters take (stats-size;
	// src/vlib/stats/init.c reads "size" with unformat_memory_size). A
	// launch record from a UP before contract v0.19 carries no size.
	stats := ls.StatsSizeMB
	if stats == 0 {
		stats = defaultStatsSizeMB
	}
	fmt.Fprintf(&b, "statseg { socket-name %s/stats.sock size %dM }\n", lc.RunDir, stats)
	// The sizing (ADR 0048, ULS-5), in the grammar of the pinned VPP:
	// cpu's "<thread type> <count>" for the registration named
	// "workers" (src/vlib/threads.c cpu_config, src/vlib/main.c),
	// memory's main-heap-size with an M suffix (src/vpp/vnet/main.c,
	// unformat_memory_size in src/vppinfra/std-formats.c: powers of
	// two), buffers' buffers-per-numa (src/vlib/buffer.c).
	//
	// relative makes main-core and the workers' placement indices into
	// the affinity VPP starts with (threads.c, cpu_translate): in a pod
	// whose cpuset is 2,12,14 an absolute main-core 0 aborts, relative
	// puts main on 2 and the workers on 12 and 14 (ADR 0050 point 8,
	// HLM-13). Where the affinity is every CPU it places exactly as
	// absolute did.
	//
	// Workers that are not the set's first (ADR 0136) are named, by the
	// machine's own numbers and the main thread with them: relative
	// translates a list only for the first registration that has one.
	if cpus, err := lc.cpus(); err == nil && ls.WorkerCPUs != "" && lc.MainCore < len(cpus) {
		fmt.Fprintf(&b, "cpu { main-core %d corelist-workers %s }\n", cpus[lc.MainCore], ls.WorkerCPUs)
	} else if ls.Workers > 0 {
		fmt.Fprintf(&b, "cpu { relative main-core %d workers %d }\n", lc.MainCore, ls.Workers)
	} else {
		fmt.Fprintf(&b, "cpu { relative main-core %d }\n", lc.MainCore)
	}
	// default-hugepage-size is what the buffer pool's default huge
	// page means (src/vpp/vnet/main.c, unformat_log2_page_size): without
	// it VPP takes the node's default size, and a pod granted 2 MiB
	// pages on a 1 GiB default node runs on normal pages (HLM-14).
	if lc.HugepageSize > 0 {
		fmt.Fprintf(&b, "memory { main-heap-size %dM default-hugepage-size %s }\n", ls.HeapSizeMB, formatSize(lc.HugepageSize))
	} else {
		fmt.Fprintf(&b, "memory { main-heap-size %dM }\n", ls.HeapSizeMB)
	}
	if len(lc.DPDK) > 0 {
		// DPDK DMAs from the buffer pool, so it must be the hugepages
		// sized for it: a page size given to buffers makes VPP fail
		// its start when the pool cannot have them, where the default
		// falls back to normal pages with a warning (src/vlib/buffer.c
		// vlib_buffer_main_init_numa_node; pmalloc.c refuses a failed
		// mlock the same way), one vfio map per 4 KiB page (DPP-12,
		// DPP-14). Open refuses DPDK without hugepage-size.
		fmt.Fprintf(&b, "buffers { buffers-per-numa %d page-size %s }\n", ls.PacketBuffers, formatSize(lc.HugepageSize))
	} else {
		fmt.Fprintf(&b, "buffers { buffers-per-numa %d }\n", ls.PacketBuffers)
	}
	b.WriteString("plugins {\n")
	if lc.PluginDir != "" {
		fmt.Fprintf(&b, "  path %s\n", lc.PluginDir)
	}
	b.WriteString("  plugin default { disable }\n")
	b.WriteString("  plugin af_packet_plugin.so { enable }\n")
	// LACP for a port carried by several devices (ADR 0111). Loaded on
	// every node, so the Hello's port_aggregation says what the
	// dataplane can do, not what this node happens to bind.
	b.WriteString("  plugin lacp_plugin.so { enable }\n")
	if len(lc.DPDK) > 0 {
		b.WriteString("  plugin dpdk_plugin.so { enable }\n")
	}
	b.WriteString("  plugin bng_punt_plugin.so { enable }\n")
	b.WriteString("  plugin bng_srg_plugin.so { enable }\n")
	// The session plugins load under the BNG profile alone (ADR 0062
	// point 13): a standalone CGNAT user plane translates what
	// nat/static-mappings names and no circuit, so bng_ipoe and
	// bng_pppoe stay out and the Hello advertises no access technology.
	if ls.Profile != profileCGNAT {
		b.WriteString("  plugin bng_pppoe_plugin.so { enable }\n")
		b.WriteString("  plugin bng_ipoe_plugin.so { enable }\n")
		// The LAC and the LNS (design/l2tp.md): bng_l2tp takes UDP 1701
		// at init and redirects nothing until a tunnel or a circuit is
		// programmed; a packet that finds neither is dropped and counted
		// in its input node.
		b.WriteString("  plugin bng_l2tp_plugin.so { enable }\n")
		// The VXLAN terminator (ADR 0091 point 1, design/vxlan.md): VPP's
		// vxlan plugin as osvbng-vpp patches it, the parent of circuits
		// inside a tunnel; it takes its UDP port with its first tunnel and
		// answers the capability the Hello advertises as TRANSPORT_VXLAN.
		b.WriteString("  plugin vxlan_plugin.so { enable }\n")
		// The layer 2 wholesale gateway (ADR 0091 point 5,
		// design/l2gw.md): a device-input feature on an interface only
		// while a line or an arming names it, so it costs nothing else.
		b.WriteString("  plugin bng_l2gw_plugin.so { enable }\n")
	}
	// The per-subscriber policers (ADR 0060): bng_qos owns the objects
	// the session plugins meter on and resolves VPP's own policer
	// plugin for the conversion from kbps and bytes, so both load;
	// nothing binds the policer plugin's nodes to any interface.
	b.WriteString("  plugin policer_plugin.so { enable }\n")
	b.WriteString("  plugin bng_qos_plugin.so { enable }\n")
	// CP-centric NAT44 (ADR 0062, context/design/cgnat.md): the plugin
	// loads on every UP and does nothing until a pool is programmed and
	// a circuit is enabled; its capability query is how the driver
	// learns the UP can translate (NAT_MODE_CP_CENTRIC).
	b.WriteString("  plugin cgnat_plugin.so { enable }\n")
	// VPP's ICMP echo responder lives in the ping plugin; without it a
	// subscriber's ping to its gateway dies in ip4-icmp-input as an
	// unknown type (found by the lab, tests/09-pppoe-cp-restart).
	// lcp.rst recommends disabling ping beside linux-cp because Linux
	// answers on the mirrored interfaces; here VPP must still answer
	// the subscribers, whose circuits are never mirrored, so it stays.
	// The ARP, ND and IGMP plugins lcp.rst names are off by the default
	// above.
	b.WriteString("  plugin ping_plugin.so { enable }\n")
	if lc.Netns != "" {
		// The kernel mirror (ADR 0038 point 7): linux_cp makes the
		// pairs, linux_nl mirrors the kernel's addresses, neighbours
		// and routes into VPP. A pair's host side is a TAP, which VPP
		// 26.06 builds in its own plugin (linux-cp looks it up by
		// symbol and answers "feature disabled" without it; found by
		// tests/03 on the first deploy).
		b.WriteString("  plugin tap_plugin.so { enable }\n")
		b.WriteString("  plugin linux_cp_plugin.so { enable }\n")
		b.WriteString("  plugin linux_nl_plugin.so { enable }\n")
	}
	b.WriteString("}\n")
	fmt.Fprintf(&b, "bng_punt {\n  shm-path %s\n  event-socket %s\n}\n",
		shmPath, eventSocket)
	if len(lc.DPDK) > 0 {
		cpus, _ := lc.cpus()
		renderDPDK(&b, lc.DPDK, ls, lc.FilePrefix, ls.workersOn(cpus, lc.MainCore))
	}
	if lc.Netns != "" {
		// lcp-sync pushes VPP's interface state and addresses to the
		// taps, so a pair recreated after a VPP restart carries them
		// again without the agent touching Linux (point 10).
		// skip-route-protocol (osvbng-vpp patch 0010) keeps the
		// subscriber routes written for FRR out of the FIB, where they
		// would be a second source on every session's entry (ADR 0118).
		// persistent-taps (osvbng-vpp patch 0016, ADR 0120): a pair's
		// device stays in the kernel when this VPP ends, and the next
		// one's pair takes it up again by name, so a restart of the
		// dataplane is no interface event to the routing stack. The
		// driver holds the taps' carrier and removes the devices
		// (mirror.go).
		fmt.Fprintf(&b, "linux-cp {\n  default netns %s\n  lcp-sync\n  persistent-taps\n  skip-route-protocol %d\n}\n",
			lc.Netns, kernelnet.SubscriberRouteProtocol)
	}
	b.WriteString(laterStartupConf)
	return b.String()
}

// laterStartupConf is empty in every build but one made with the
// e2econf tag: a release whose agent renders an option the one before
// it did not, which tests/56-host-packages updates to and rolls back
// from (#860, ADR 0126's amendment point 1).
var laterStartupConf string

// ensureVPP attaches to a live VPP or launches one (ADR 0022: the
// dataplane epoch is VPP's lifetime, not the agent's). Liveness is the
// API socket accepting a connection; a socket file left by a dead VPP
// refuses, and a launch replaces it.
func (d *Driver) ensureVPP() error {
	apiSock := filepath.Join(d.cfg.Launch.RunDir, "api.sock")
	if apiAlive(apiSock) {
		d.log.Info("vpp already running, attaching", "api", apiSock)
		d.readLaunchRecord()
	} else if err := d.launchVPP(); err != nil {
		return err
	}
	// The agent's priority follows the dataplane it drives (yield.go):
	// set once the VPP of this life exists, so a launch is never at the
	// lowered priority.
	d.launchMu.Lock()
	workers := uint32(0)
	known := d.launched != nil
	if known {
		workers = d.launched.Workers
	}
	d.launchMu.Unlock()
	d.yield(workers)
	// A VPP adopted with no record started with a worker count the
	// driver does not know, so neither its polling CPUs (host.go).
	if known {
		d.checkHost(workers)
	}
	return nil
}

// apiAlive reports whether something listens on VPP's API socket: a
// dead VPP leaves the file behind and refuses. One whose main thread is
// busy accepts nothing, and once its listen queue is full a connect is
// told to try again (unix(7), EAGAIN): that VPP is alive and holds its
// devices, and a second launched beside it gets none of them (osvbng
// #908). Its exit is the pid watch's to say (exitwatch.go). The probe
// connects and closes without a handshake, which VPP's socket reader
// sees as a read of zero bytes; the VPP tree in osvbng-vpp carries the
// patch that makes it drop the registration then (patches/0001), because
// upstream only drops it when errno is not EAGAIN, and with FRR's
// netlink traffic in the main loop errno nearly always is. Without the
// patch the first probe after routing came up left VPP's main thread
// spinning on the closed descriptor, CLI and API dead, found by the
// FRR core lab (tests/03).
func apiAlive(apiSock string) bool {
	conn, err := net.DialTimeout("unix", apiSock, time.Second)
	if err != nil {
		return errors.Is(err, unix.EAGAIN)
	}
	conn.Close()
	return true
}

// startOver starts the process with the CPUs as its affinity. The
// agent runs pinned to the main core (ADR 0050 point 8: the entrypoint
// keeps it and FRR off the cores VPP's workers poll), so a VPP that
// inherited the agent's affinity would see one CPU. A child takes the
// affinity of the thread that forks it, so the fork runs on a locked
// thread widened to the set for the call and narrowed back after;
// widening within the container's cpuset is allowed
// (sched_setaffinity(2)), and a CPU outside it is refused here, before
// VPP exists, rather than by VPP's own pin.
//
// The priority is inherited the same way: niced is the agent's own
// (yield.go), and the forking thread is back at the default for the
// call, so a VPP relaunched by an agent that yields does not start at
// the agent's priority. A thread that cannot be raised launches
// nothing.
func startOver(cmd *exec.Cmd, cpus []int, niced int) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if niced != 0 {
		if err := setPriority(0, 0); err != nil {
			return fmt.Errorf("scheduling priority for the launch: %w", err)
		}
		defer func() { _ = setPriority(0, niced) }()
	}
	var saved, set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &saved); err != nil { // covskip: the call on the calling thread cannot fail
		return err
	}
	for _, c := range cpus {
		set.Set(c)
	}
	if err := unix.SchedSetaffinity(0, &set); err != nil {
		return fmt.Errorf("cpus %s: %w", formatCPUList(cpus), err)
	}
	err := cmd.Start()
	if rerr := unix.SchedSetaffinity(0, &saved); rerr != nil && err == nil { // covskip: restoring the affinity the thread just had cannot fail
		err = rerr
	}
	return err
}

// launchTimeout is how long a launched VPP has to open its API socket
// before it is killed as stuck; a variable so a test can run a stuck
// stand-in without waiting the real thirty seconds.
var launchTimeout = 30 * time.Second

// launchVPP renders the configuration, starts the process in its own
// session and waits for its API socket. The process is deliberately
// not tied to this driver: it is not killed when Run returns or the
// agent exits, so an agent restart is invisible to subscribers (ADR
// 0022). Whoever supervises the agent reaps it (tini in the UP image,
// in the lab and under Kubernetes alike, ADR 0050 point 6).
func (d *Driver) launchVPP() error {
	if err := os.MkdirAll(d.cfg.Launch.RunDir, 0o755); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	// The ports this life starts with: the node's binding with the
	// devices the configuration holds now (ADR 0127 point 3), recorded
	// beside startup.conf for an agent that adopts this VPP.
	d.launchMu.Lock()
	held := map[string][]string{}
	for role, devs := range d.heldPorts {
		held[role] = devs
	}
	d.launchMu.Unlock()
	if err := d.bindLife(held, true); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	rec, _ := json.Marshal(held)
	if err := os.WriteFile(filepath.Join(d.cfg.Launch.RunDir, portsRecord), rec, 0o644); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	d.launchMu.Lock()
	d.launchedPorts = held
	d.launchMu.Unlock()
	d.giveUpRoCE()
	lc := d.cfg.Launch

	shmPath, eventSocket := d.puntPaths()

	// The settings held now are what this life starts with, recorded
	// before the process exists so no attach can read an older record
	// beside a newer VPP.
	d.launchMu.Lock()
	ls := d.desiredSettings()
	d.launchMu.Unlock()
	// The defaults pass the agent's start unchecked against the rings
	// (Open), so a life with no DataplaneLaunch entity is refused
	// here, by name, before a VPP whose ports would fail inside it.
	if err := lc.checkRings(ls); err != nil {
		return err
	}
	if err := checkPuntRegion(shmPath, ls.Workers); err != nil {
		return err
	}
	rec, _ = json.Marshal(ls)
	if err := os.WriteFile(filepath.Join(lc.RunDir, launchRecord), rec, 0o644); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	confPath := filepath.Join(lc.RunDir, "startup.conf")
	conf := renderStartupConf(lc, ls, shmPath, eventSocket)
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	d.launchMu.Lock()
	d.launched, d.launchedConf = &ls, conf
	d.launchMu.Unlock()
	cpus, err := lc.cpus()
	if err != nil { // covskip: agentAffinity fails only as marked there
		return fmt.Errorf("launch: %w", err)
	}
	d.log.Info("vpp launch settings", "profile", ls.Profile, "workers", ls.Workers,
		"packet_buffers", ls.PacketBuffers, "heap_size_mb", ls.HeapSizeMB, "stats_size_mb", ls.StatsSizeMB,
		"cpus", formatCPUList(cpus))

	// The sockets of a life that ended stay behind as files (a
	// container restarted keeps its run directory), and the wait below
	// takes the API socket's file for this VPP's. With a stale one in
	// place the launch returned at once, the connect was refused by a
	// VPP still bringing its ports up, and the next attempt launched a
	// second VPP beside it, which exited on the first one's listeners
	// and took the statistics socket's file with it (found on two
	// 100G mlx5 ports, osvbng #689). Nothing listens on them here:
	// ensureVPP launches only when the API socket refuses.
	for _, name := range []string{"api.sock", "cli.sock", "stats.sock"} {
		if err := os.Remove(filepath.Join(lc.RunDir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("launch: %w", err)
		}
	}

	cmd := exec.Command(lc.Binary, "-c", confPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Own session: a signal to the agent's process group, and the
	// agent's own death, leave VPP running.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	d.launchMu.Lock()
	niced := d.niced
	d.launchMu.Unlock()
	if err := startOver(cmd, cpus, niced); err != nil {
		return fmt.Errorf("launch %s: %w", lc.Binary, err)
	}
	d.log.Info("vpp launched", "pid", cmd.Process.Pid, "conf", confPath)

	// Reap in the background so a crashed VPP does not zombie, and
	// keep how it ended ("signal: aborted" for an os_panic) for the
	// attachment's exit watch to report.
	waited := make(chan struct{})
	d.mu.Lock()
	d.reapedPID, d.reaped = cmd.Process.Pid, waited
	d.mu.Unlock()
	go func() {
		exit := "exited normally"
		if err := cmd.Wait(); err != nil {
			exit = err.Error()
		}
		d.log.Warn("vpp ended", "pid", cmd.Process.Pid, "exit", exit)
		d.mu.Lock()
		d.vppExit = exit
		d.mu.Unlock()
		close(waited)
	}()

	// The launch is over when VPP has bound its API socket, which the
	// directory says the moment it happens (exitwatch.go fileAppears;
	// this was a look every 200 ms). launchTimeout is no part of a
	// recovery: it is when a VPP that never binds is given up on and
	// killed, so the next Run can try again.
	apiSock := filepath.Join(lc.RunDir, "api.sock")
	stop := make(chan struct{})
	defer close(stop)
	appeared, err := fileAppears(apiSock, stop)
	if err != nil { // covskip: the run directory holds startup.conf by here, so only a kernel out of inotify instances refuses the watch
		_ = cmd.Process.Kill()
		return fmt.Errorf("launch: %w", err)
	}
	giveUp := time.NewTimer(launchTimeout)
	defer giveUp.Stop()
	select {
	case <-appeared:
	case <-waited:
		return fmt.Errorf("vpp exited before its api socket appeared")
	case <-giveUp.C:
		_ = cmd.Process.Kill()
		return fmt.Errorf("vpp api socket never appeared at %s", apiSock)
	}
	// The file is VPP's bind; it accepts from its listen, the next call
	// VPP makes on the socket (vppinfra/socket.c clib_socket_init), and
	// a connect between the two is refused. A launch that returned at
	// the file had its first connect refused there, and the stream's
	// retry, which has no backoff before a first attempt, launched a
	// second VPP beside the first: two dataplanes on a host from its
	// first boot (osvbng #824, tests/56). The kernel has no event for
	// another process's listen, so the connect is repeated with no
	// wait between attempts until it is accepted: the gap is one umask
	// call wide. The launch is over when the socket accepts, and every
	// other way out of here leaves no VPP running, so the driver never
	// launches beside one it launched.
	for {
		conn, err := net.Dial("unix", apiSock)
		if err == nil {
			conn.Close()
			return nil
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			_ = cmd.Process.Kill()
			return fmt.Errorf("launch: vpp api socket %s: %w", apiSock, err)
		}
		select {
		case <-waited:
			return fmt.Errorf("vpp exited before its api socket accepted")
		case <-giveUp.C:
			_ = cmd.Process.Kill()
			return fmt.Errorf("vpp api socket never accepted at %s", apiSock)
		default:
			runtime.Gosched()
		}
	}
}
