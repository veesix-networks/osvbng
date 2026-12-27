// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.fd.io/govpp/adapter"
	"golang.org/x/sys/unix"
)

// What someone who helps an operator has to know of this node (ADR 0134,
// osvbng #912), read from files and from VPP's statistics memory: VPP's own
// command line would hold the workers while it answers.

// supportLogTail is how much of VPP's log goes with a capture, its end.
const supportLogTail = 256 << 10

type supportShow struct {
	Host      supportHost       `json:"host"`
	Dataplane supportDataplane  `json:"dataplane"`
	Devices   []supportDevice   `json:"devices"`
	Counters  map[string]uint64 `json:"counters"`
}

type supportHost struct {
	Kernel      string            `json:"kernel"`
	CommandLine string            `json:"command_line"`
	CPU         string            `json:"cpu"`
	CPUsOnline  string            `json:"cpus_online"`
	Isolated    string            `json:"cpus_isolated"`
	NUMA        map[string]string `json:"numa_node_cpus"`
	Hugepages   map[string]string `json:"hugepages"`
	Memory      string            `json:"memory"`
	Findings    []string          `json:"findings"`
}

type supportDataplane struct {
	Config string `json:"startup_conf"`
	Log    string `json:"log"`
}

type supportDevice struct {
	Name     string `json:"name"`
	Kernel   string `json:"kernel_name,omitempty"`
	Driver   string `json:"driver"`
	Version  string `json:"driver_version,omitempty"`
	Firmware string `json:"firmware,omitempty"`
	Port     string `json:"port,omitempty"`
	NUMA     int32  `json:"numa_node"`
	Slot     string `json:"slot,omitempty"`
	SlotMost string `json:"slot_most,omitempty"`
	LinkUp   bool   `json:"link_up"`
}

// driverInfo is what a kernel interface's driver says of itself and its
// firmware; a variable since a test has no such interface.
var driverInfo = func(ifname string) (version, firmware string) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil { // covskip: the kernel refuses a datagram socket only for want of descriptors or memory
		return "", ""
	}
	defer unix.Close(fd)
	info, err := unix.IoctlGetEthtoolDrvinfo(fd, ifname)
	if err != nil {
		return "", ""
	}
	return unix.ByteSliceToString(info.Version[:]), unix.ByteSliceToString(info.Fw_version[:])
}

func (d *Driver) showSupport() supportShow {
	under := func(p string) string { return readSys(filepath.Join(sysRoot, p)) }
	h := supportHost{Kernel: under("proc/sys/kernel/osrelease"), CommandLine: under("proc/cmdline"),
		CPUsOnline: under("sys/devices/system/cpu/online"), Isolated: under("sys/devices/system/cpu/isolated"),
		NUMA: map[string]string{}, Hugepages: map[string]string{}, Findings: d.HostFindings()}
	for line := range strings.Lines(under("proc/cpuinfo")) {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
			h.CPU = strings.TrimSpace(value)
			break
		}
	}
	for line := range strings.Lines(under("proc/meminfo")) {
		if value, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			h.Memory = strings.TrimSpace(value)
		}
	}
	nodes, _ := filepath.Glob(filepath.Join(sysRoot, "sys/devices/system/node/node[0-9]*"))
	for _, n := range nodes {
		h.NUMA[filepath.Base(n)] = readSys(filepath.Join(n, "cpulist"))
		pages, _ := filepath.Glob(filepath.Join(n, "hugepages/hugepages-*"))
		for _, p := range pages {
			h.Hugepages[filepath.Base(n)+" "+strings.TrimPrefix(filepath.Base(p), "hugepages-")] =
				readSys(filepath.Join(p, "free_hugepages")) + " free of " + readSys(filepath.Join(p, "nr_hugepages"))
		}
	}
	out := supportShow{Host: h, Counters: map[string]uint64{}, Devices: []supportDevice{},
		Dataplane: supportDataplane{Config: readSys(filepath.Join(d.cfg.Launch.RunDir, "startup.conf")),
			Log: tail(filepath.Join(d.cfg.Launch.RunDir, "vpp.log"), supportLogTail)}}
	for _, dev := range d.HostDevices() {
		s := supportDevice{Name: dev.GetPciAddress(), Kernel: dev.GetKernelName(), Driver: dev.GetDriver(), Port: dev.GetPort(),
			NUMA: dev.GetNumaNode(), LinkUp: dev.GetLinkUp()}
		if s.Name != "" {
			at := filepath.Join(sysRoot, "sys/bus/pci/devices", s.Name)
			s.Slot = strings.TrimSpace(readSys(filepath.Join(at, "current_link_speed")) + " x" + readSys(filepath.Join(at, "current_link_width")))
			s.SlotMost = strings.TrimSpace(readSys(filepath.Join(at, "max_link_speed")) + " x" + readSys(filepath.Join(at, "max_link_width")))
		} else {
			s.Name = s.Kernel
		}
		if s.Kernel != "" {
			s.Version, s.Firmware = driverInfo(s.Kernel)
		}
		out.Devices = append(out.Devices, s)
	}
	sc := statsClient(d.cfg.StatsSocket)
	if sc.Connect() != nil {
		return out // the log says why there is no dataplane
	}
	defer sc.Disconnect()
	entries, _ := sc.DumpStats("^/interfaces/", "^/sys/", "^/buffer-pools/", "^/mem/")
	for _, e := range entries {
		if n := sum(e.Data); n > 0 {
			out.Counters[string(e.Name)] = n
		}
	}
	return out
}

// sum is a statistic over every thread, packets for one that counts octets
// as well.
func sum(s adapter.Stat) uint64 {
	switch v := s.(type) {
	case adapter.ScalarStat:
		return uint64(max(v, 0))
	case adapter.GaugeStat:
		return uint64(max(v, 0))
	case adapter.CombinedCounterStat:
		var n uint64
		for _, thread := range v {
			for _, c := range thread {
				n += c.Packets()
			}
		}
		return n
	}
	return total(s)
}

// tail is the last most octets of a file, from the start of a line.
func tail(path string, most int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil { // covskip: the file was opened just now
		return ""
	}
	buf := make([]byte, min(most, st.Size()))
	n, _ := f.ReadAt(buf, st.Size()-int64(len(buf)))
	buf = buf[:n]
	if st.Size() > most {
		buf = buf[slices.Index(buf, '\n')+1:]
	}
	return string(buf)
}
