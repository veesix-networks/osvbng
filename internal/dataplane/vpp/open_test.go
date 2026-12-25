// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"encoding/binary"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/settings"
)

func open(t *testing.T, kv string) (*Driver, error) {
	t.Helper()
	set, err := settings.Parse(kv)
	if err != nil {
		t.Fatal(err)
	}
	return Open(slog.Default(), set, nil, nil, nil, nil)
}

// Every driver setting is checked at Open: an unknown key, a number
// that is not one, a port map that is malformed, each refused with
// the setting named, so a typo in -dataplane-config fails the agent
// instead of silently running with a default.
func TestOpenRefusesBadSettings(t *testing.T) {
	saved := bufferNodes
	t.Cleanup(func() { bufferNodes = saved })
	bufferNodes = func() int { return 1 }
	for kv, want := range map[string]string{
		"nope=1":          "nope",
		"punt-queue=many": "punt-queue",
		"ports=x":         "sw_if_index:port-name",
		"host-ports=eth1": "host-if:port-name",
		"main-core=zero":  "main-core",
		// The sizing is the CP's (ADR 0048 point 5): the old keys are
		// unknown now, never silently ignored.
		"buffers=65536":  "buffers",
		"workers=2":      "workers",
		"heap=1G":        "heap",
		"auto-workers=4": `"auto-workers": "4" is not true or false`,
		// ADR 0050 points 8 and 9.
		"cpus=2;x":                                   `"cpus": bad cpu list item "x"`,
		"cpus=5-3":                                   `"cpus": bad cpu list item "5-3"`,
		"hugepage-size=2X":                           `"hugepage-size": "2X" is not a size`,
		"hugepage-size=3M":                           "3M is not a power of two of at least 4K",
		"hugepage-size=2K":                           "2K is not a power of two of at least 4K",
		"hugepages=lots,hugepage-size=2M":            `"hugepages": "lots" is not a size`,
		"hugepages=268435456":                        `"hugepages" needs "hugepage-size"`,
		"launch=true,cpus=2;12;14,main-core=3":       `"main-core": 3 is not an index into cpus 2,12,14`,
		"launch=true,cpus=2,main-core=-1":            `"main-core": -1 is not an index`,
		"launch=true,hugepage-size=2M,hugepages=16M": "16384 packet buffers take 39845888 bytes of 2M hugepages, the hugepages budget is 16777216 bytes",
	} {
		if _, err := open(t, kv); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q named", kv, err, want)
		}
	}
}

// The cpuset and hugepage settings reach the launch config: the list
// in ascending order, the sizes in bytes.
func TestOpenReadsPlacementAndHugepages(t *testing.T) {
	saved := bufferNodes
	t.Cleanup(func() { bufferNodes = saved })
	bufferNodes = func() int { return 1 }
	d, err := open(t, "launch=true,cpus=14;2;12-13,main-core=1,hugepage-size=2M,hugepages=268435456")
	if err != nil {
		t.Fatal(err)
	}
	lc := d.cfg.Launch
	if !slices.Equal(lc.CPUs, []int{2, 12, 13, 14}) || lc.MainCore != 1 || lc.HugepageSize != 2<<20 || lc.Hugepages != 256<<20 {
		t.Fatalf("launch config %+v", lc)
	}
	if got := formatCPUList(lc.CPUs); got != "2,12,13,14" {
		t.Fatalf("format %q", got)
	}
	if n, err := parseSize("1G"); err != nil || n != 1<<30 {
		t.Fatalf("1G = %d, %v", n, err)
	}
	if n, err := parseSize("4K"); err != nil || n != 4096 || formatSize(n) != "4K" {
		t.Fatalf("4K = %d, %v", n, err)
	}
	if cpus, err := parseCPUList("", ";"); err != nil || cpus != nil {
		t.Fatalf("empty = %v, %v", cpus, err)
	}
}

// launch=true pins the API socket to the run dir it renders, whatever
// api= says: a different one would be self-inflicted split brain.
func TestOpenLaunchOwnsTheApiSocket(t *testing.T) {
	d, err := open(t, "launch=true,run-dir=/tmp/vpp-x,api=/elsewhere.sock,stats=/elsewhere-stats.sock,ports=1:access0,host-ports=eth1:access0")
	if err != nil {
		t.Fatal(err)
	}
	if d.cfg.APISocket != "/tmp/vpp-x/api.sock" || d.cfg.StatsSocket != "/tmp/vpp-x/stats.sock" || !d.cfg.LaunchVPP || d.cfg.HostPorts["eth1"] != "access0" {
		t.Fatalf("config %+v", d.cfg)
	}
	d, err = open(t, "api=/run/vpp/other.sock,stats=/run/vpp/other-stats.sock")
	if err != nil || d.cfg.APISocket != "/run/vpp/other.sock" || d.cfg.StatsSocket != "/run/vpp/other-stats.sock" || len(d.cfg.HostPorts) != 0 {
		t.Fatalf("config %+v, %v", d.cfg, err)
	}
	d, err = open(t, "")
	if err != nil || d.cfg.StatsSocket != "/run/vpp/stats.sock" {
		t.Fatalf("default stats socket %+v, %v", d.cfg, err)
	}
}

// validHeader lays out the smallest region the driver accepts, so
// each refusal below breaks exactly one rule.
func validHeader() (header, []byte) {
	h := header{
		Magic: shmMagic, Version: shmVersion, NPuntRings: 1, PuntRingSize: 2,
		PuntRingStride: ringHeaderSize + 2*puntDescSize, PuntRingOffset: headerSize,
		EgressRingSize: 2, SlotSize: 64,
	}
	h.EgressRingOffset = h.PuntRingOffset + h.PuntRingStride
	h.PuntDataOffset = h.EgressRingOffset + ringHeaderSize + 2*egressDescSize
	h.EgressDataOffset = h.PuntDataOffset + 2*64
	region := make([]byte, h.EgressDataOffset+2*64)
	return h, region
}

func writeHeader(region []byte, h header) {
	le := binary.LittleEndian
	le.PutUint64(region[0:], h.Magic)
	le.PutUint32(region[8:], h.Version)
	le.PutUint32(region[16:], h.NPuntRings)
	le.PutUint32(region[20:], h.PuntRingSize)
	le.PutUint32(region[24:], h.PuntRingStride)
	le.PutUint32(region[28:], h.PuntRingOffset)
	le.PutUint32(region[32:], h.EgressRingOffset)
	le.PutUint32(region[36:], h.EgressRingSize)
	le.PutUint32(region[40:], h.PuntDataOffset)
	le.PutUint32(region[44:], h.EgressDataOffset)
	le.PutUint32(region[48:], h.SlotSize)
}

func TestParseHeaderLayoutRefusals(t *testing.T) {
	h, region := validHeader()
	writeHeader(region, h)
	if _, err := parseHeader(region); err != nil {
		t.Fatalf("the reference layout is refused: %v", err)
	}
	for name, tc := range map[string]struct {
		mutate func(*header)
		want   string
	}{
		"punt ring not a power of two":   {func(h *header) { h.PuntRingSize = 3 }, "powers of 2"},
		"egress ring not a power of two": {func(h *header) { h.EgressRingSize = 6 }, "powers of 2"},
		"no punt rings":                  {func(h *header) { h.NPuntRings = 0 }, "no punt rings"},
		"zero slot size":                 {func(h *header) { h.SlotSize = 0 }, "zero slot size"},
		"egress data past the region":    {func(h *header) { h.EgressRingSize = 1 << 20 }, "layout needs"},
		"punt rings past the region":     {func(h *header) { h.PuntRingStride = 1 << 20 }, "punt rings do not fit"},
	} {
		h, region := validHeader()
		tc.mutate(&h)
		writeHeader(region, h)
		if _, err := parseHeader(region); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
