// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/settings"
)

// Open builds the VPP driver from driver-defined settings. Everything
// VPP-shaped about configuring this dataplane is parsed here, so the
// agent binary carries no VPP flags.
//
//	api=<path>        VPP binary API socket, default /run/vpp/api.sock.
//	                  The driver asks bng_punt where its region lives
//	                  and refuses a protocol version it cannot speak.
//	                  Empty skips the query, and then both paths below
//	                  must be given.
//	stats=<path>      VPP stats segment socket, default
//	                  /run/vpp/stats.sock, read by the errors show
//	                  alone (ADR 0044 point 5).
//	shm=<path>        override the region path the query reports
//	socket=<path>     override the event socket the query reports
//	punt-queue=<n>    frames buffered between the rings and the CPRi,
//	                  default 4096 (bng_punt's ring); full sheds the
//	                  oldest, counted in the punt show
//	ports=<i:name,..> handle-to-port-name map, a stand-in until entity
//	                  programming owns it. Names are the CP's
//	                  DataplanePort names ("access0"), never VPP
//	                  interface names (CLAUDE.md rule 5).
//	netns=<name>      the namespace of the kernel mirror and the
//	                  routing stack (ADR 0038); loads linux-cp. Unset,
//	                  kernel_mirror is refused.
//	launch=true       render startup.conf and launch VPP when none runs;
//	                  run-dir, main-core and plugin-dir are where and on
//	                  which core. The sizing (workers, packet buffers,
//	                  heap) is not a setting here: it is the CP's, a
//	                  DataplaneLaunch entity (ADR 0048 point 5).
//	cpus=<list>       the CPUs VPP launches over, a Linux CPU list with
//	                  ";" for "," ("2;12;14", "2-5;8"): the cpuset the
//	                  entrypoint read before pinning the agent to the
//	                  main core. main-core is an index into it. Unset,
//	                  the agent's own affinity (ADR 0050 point 8). The
//	                  agent moves to the CPUs of a configured set that
//	                  VPP leaves spare (yield.go, ADR 0102).
//	hugepage-size=<s> the buffer pool's page size, "2M" or "1G";
//	                  unset is the node's default huge size.
//	hugepages=<bytes> the hugepage budget the buffer pool must fit,
//	                  bytes or with a K, M or G suffix, the downward
//	                  API's limits.hugepages-<size>; needs
//	                  hugepage-size (ADR 0050 point 9).
//	dpdk-ports=<r:res;..> role to SR-IOV device plugin resource
//	                  ("access0:veesix.net/access0"): each a DPDK port
//	                  on the one device PCIDEVICE_<RESOURCE> names
//	                  (ADR 0052 point 2), or role to the device's own
//	                  PCI address ("access0:0000:3b:00.0") on a node
//	                  with no device plugin (ADR 0088 point 4). A
//	                  role whose resource gave
//	                  no single address is refused at its entity.
//	dpdk-vdevs=<if:r;..> kernel interface to role, each a DPDK port on
//	                  a net_af_packet virtual device: the lab's DPDK
//	                  path without hardware (ADR 0052 point 11).
//	                  Either DPDK setting needs launch=true and the
//	                  hugepages (ADR 0052 point 8).
func Open(log *slog.Logger, kv settings.Set, onEpoch func(identity string), onSrgChange, onPortChange func(), onSessionEvent func(*upv1.SessionEvent)) (*Driver, error) {
	if err := kv.Check("api", "stats", "shm", "socket", "punt-queue", "ports",
		"launch", "run-dir", "main-core",
		"plugin-dir", "host-ports", "netns",
		"cpus", "hugepage-size", "hugepages",
		"dpdk-ports", "dpdk-vdevs"); err != nil {
		return nil, err
	}

	queue, err := kv.Int("punt-queue", 0)
	if err != nil {
		return nil, err
	}

	ports, err := parsePorts(kv.String("ports", ""))
	if err != nil {
		return nil, err
	}

	hostPorts, aggregates, err := parseHostPorts(kv.String("host-ports", ""))
	if err != nil {
		return nil, err
	}

	lc := defaultLaunchConfig()
	lc.RunDir = kv.String("run-dir", lc.RunDir)
	lc.PluginDir = kv.String("plugin-dir", "")
	lc.Netns = kv.String("netns", "")
	if lc.MainCore, err = kv.Int("main-core", lc.MainCore); err != nil {
		return nil, err
	}
	if lc.CPUs, err = parseCPUList(kv.String("cpus", ""), ";"); err != nil {
		return nil, fmt.Errorf("setting \"cpus\": %w", err)
	}
	if s := kv.String("hugepage-size", ""); s != "" {
		if lc.HugepageSize, err = parseSize(s); err != nil {
			return nil, fmt.Errorf("setting \"hugepage-size\": %w", err)
		}
		// A page smaller than a buffer holds none (buffer.c refuses
		// "buffer size is greater than page size"); VPP reads the size
		// as a power of two (min_log2 in unformat_log2_page_size).
		if lc.HugepageSize < 4096 || lc.HugepageSize&(lc.HugepageSize-1) != 0 {
			return nil, fmt.Errorf("setting \"hugepage-size\": %s is not a power of two of at least 4K", s)
		}
	}
	if s := kv.String("hugepages", ""); s != "" {
		if lc.Hugepages, err = parseSize(s); err != nil {
			return nil, fmt.Errorf("setting \"hugepages\": %w", err)
		}
		if lc.HugepageSize == 0 {
			return nil, fmt.Errorf("setting \"hugepages\" needs \"hugepage-size\": the budget is counted in pages of that size")
		}
	}

	launch := kv.String("launch", "") == "true"

	dpdk, unbound, err := parseDPDKPorts(kv.String("dpdk-ports", ""))
	if err != nil {
		return nil, fmt.Errorf("setting \"dpdk-ports\": %w", err)
	}
	vdevs, err := parseDPDKVdevs(kv.String("dpdk-vdevs", ""))
	if err != nil {
		return nil, fmt.Errorf("setting \"dpdk-vdevs\": %w", err)
	}
	dpdk = append(dpdk, vdevs...)
	// A role is one kind of port (DPP-26): one device, or the several
	// of one binding (ADR 0111 point 1), never two bindings.
	seen := map[string]bool{}
	for _, role := range hostPorts {
		seen[role] = true
	}
	for _, a := range aggregates {
		if seen[a.Role] {
			return nil, fmt.Errorf("port %q is bound twice: a role is one binding of one kind", a.Role)
		}
		seen[a.Role] = true
	}
	dpdkAggs := dpdkAggregates(dpdk)
	for _, a := range dpdkAggs {
		if seen[a.Role] {
			return nil, fmt.Errorf("port %q is bound twice: a role is one binding of one kind", a.Role)
		}
		seen[a.Role] = true
	}
	aggregates = append(aggregates, dpdkAggs...)
	pci := map[string]bool{}
	for _, p := range dpdk {
		if p.PCI != "" {
			if pci[p.PCI] {
				return nil, fmt.Errorf("device %s is bound twice", p.PCI)
			}
			pci[p.PCI] = true
		}
		if p.Of != "" {
			continue // counted under its role above
		}
		if seen[p.Role] {
			return nil, fmt.Errorf("port %q is bound twice: a role is one device of one kind", p.Role)
		}
		seen[p.Role] = true
	}
	for role := range unbound {
		if seen[role] {
			return nil, fmt.Errorf("port %q is bound twice: a role is one device of one kind", role)
		}
		seen[role] = true
	}
	if len(dpdk) > 0 || len(unbound) > 0 {
		// Only a launched VPP has the dpdk block rendered, and DPDK
		// runs on the hugepages the operator sized (ADR 0052 point 8,
		// amending ADR 0050 point 9's "optional").
		if !launch {
			return nil, fmt.Errorf("dpdk ports need launch=true: vpp attaches a dpdk device only as its startup.conf names it")
		}
		if lc.Hugepages == 0 {
			return nil, fmt.Errorf("dpdk ports need \"hugepage-size\" and \"hugepages\": dpdk runs from the hugepages sized for it, never normal pages")
		}
		lc.DPDK = dpdk
		lc.FilePrefix = dpdkFilePrefix()
	}

	if launch {
		// Settings no VPP life could start with fail the agent here,
		// with the reason, rather than every launch after: a main core
		// outside the set (threads.c aborts, "not available to be used
		// for the main thread in relative mode") and a default buffer
		// pool already beyond the budget, which every life without a
		// DataplaneLaunch entity would run with.
		cpus, err := lc.cpus()
		if err != nil { // covskip: agentAffinity fails only as marked there
			return nil, err
		}
		if lc.MainCore < 0 || lc.MainCore >= len(cpus) {
			return nil, fmt.Errorf("setting \"main-core\": %d is not an index into cpus %s", lc.MainCore, formatCPUList(cpus))
		}
		// The defaults against the receive rings are not such a
		// setting: two mlx5 ports fill the default pool with their
		// rings alone, and the launch settings that size the pool
		// arrive only once the agent has associated. Failing here
		// would leave such a box unable to ever start (osvbng #689);
		// the launch itself refuses a pool the rings fill.
		if err := lc.checkLaunch(settingsOf(nil)); err != nil && !errors.Is(err, errRingsFill) {
			return nil, err
		}
	}
	api := kv.String("api", "/run/vpp/api.sock")
	stats := kv.String("stats", "/run/vpp/stats.sock")
	if launch {
		// The renderer decides where the sockets live; asking for a
		// different one than it renders would be self-inflicted split
		// brain.
		api = lc.RunDir + "/api.sock"
		stats = lc.RunDir + "/stats.sock"
	}

	cfg := Config{
		APISocket:      api,
		StatsSocket:    stats,
		ShmPath:        kv.String("shm", ""),
		SocketPath:     kv.String("socket", ""),
		PuntQueue:      queue,
		OnEpoch:        onEpoch,
		OnSrgChange:    onSrgChange,
		OnPortChange:   onPortChange,
		OnSessionEvent: onSessionEvent,
		LaunchVPP:      launch,
		Launch:         lc,
		HostPorts:      hostPorts,
		Aggregates:     aggregates,
		UnboundPorts:   unbound,
		Netns:          lc.Netns,
	}
	return New(log, cfg, ports), nil
}

// parseHostPorts reads "eth1:access0;eth2:core0": kernel interface to
// port role name, each becoming a driver-created af_packet interface.
//
// "eth1+eth2:access0" binds the role to several interfaces (ADR 0111
// point 1): they are not ports of their own but the members of the
// role's aggregate, returned apart in the binding's order.
func parseHostPorts(spec string) (map[string]string, []aggregate, error) {
	ports := map[string]string{}
	var aggs []aggregate
	if strings.TrimSpace(spec) == "" {
		return ports, nil, nil
	}
	taken := map[string]bool{}
	for _, pair := range strings.Split(spec, ";") {
		ifnames, role, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok || ifnames == "" || role == "" {
			return nil, nil, fmt.Errorf("want host-if:port-name, got %q", pair)
		}
		members := splitMembers(ifnames)
		for _, ifname := range members {
			if ifname == "" {
				return nil, nil, fmt.Errorf("want host-if+host-if:port-name, got %q", pair)
			}
			if taken[ifname] {
				return nil, nil, fmt.Errorf("interface %q is bound twice", ifname)
			}
			taken[ifname] = true
		}
		if len(members) == 1 {
			ports[members[0]] = role
			continue
		}
		agg := aggregate{Role: role}
		for n, ifname := range members {
			agg.Members = append(agg.Members, aggMember{Name: memberName(role, n), HostIf: ifname})
		}
		aggs = append(aggs, agg)
	}
	return ports, aggs, nil
}

// parsePorts reads "1:access0,2:access1". Semicolons are accepted as
// the separator because the settings string itself is comma separated.
func parsePorts(spec string) (map[uint32]string, error) {
	ports := map[uint32]string{}
	if strings.TrimSpace(spec) == "" {
		return ports, nil
	}
	for _, pair := range strings.Split(spec, ";") {
		idx, name, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok || name == "" {
			return nil, fmt.Errorf("want sw_if_index:port-name, got %q", pair)
		}
		n, err := strconv.ParseUint(idx, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("bad sw_if_index in %q: %w", pair, err)
		}
		ports[uint32(n)] = name
	}
	return ports, nil
}

// parseCPUList reads a Linux CPU list ("2,12-14", cpuset(7) "List
// format") with sep between the items, ascending and without
// duplicates. Empty is no list.
func parseCPUList(spec, sep string) ([]int, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	for _, item := range strings.Split(spec, sep) {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(item), "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil, fmt.Errorf("bad cpu list item %q", item)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return nil, fmt.Errorf("bad cpu list item %q", item)
			}
		}
		for c := a; c <= b; c++ {
			seen[c] = true
		}
	}
	cpus := make([]int, 0, len(seen))
	for c := range seen {
		cpus = append(cpus, c)
	}
	sort.Ints(cpus)
	return cpus, nil
}

// formatCPUList writes the list with commas, for messages and logs.
func formatCPUList(cpus []int) string {
	s := make([]string, len(cpus))
	for i, c := range cpus {
		s[i] = strconv.Itoa(c)
	}
	return strings.Join(s, ",")
}

// parseSize reads bytes, or a count with a K, M or G suffix in powers
// of two (VPP's unformat_memory_size reading, the downward API's
// plain bytes).
func parseSize(s string) (uint64, error) {
	shift := 0
	switch {
	case strings.HasSuffix(s, "K"):
		shift = 10
	case strings.HasSuffix(s, "M"):
		shift = 20
	case strings.HasSuffix(s, "G"):
		shift = 30
	}
	digits := s
	if shift > 0 {
		digits = s[:len(s)-1]
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || n == 0 || n > (1<<63)>>shift {
		return 0, fmt.Errorf("%q is not a size (bytes, or with a K, M or G suffix)", s)
	}
	return n << shift, nil
}

// formatSize writes a size in the largest suffix that divides it, the
// form VPP's unformat_log2_page_size reads ("2M", "1G").
func formatSize(n uint64) string {
	switch {
	case n%(1<<30) == 0:
		return fmt.Sprintf("%dG", n>>30)
	case n%(1<<20) == 0:
		return fmt.Sprintf("%dM", n>>20)
	default:
		return fmt.Sprintf("%dK", n>>10)
	}
}
