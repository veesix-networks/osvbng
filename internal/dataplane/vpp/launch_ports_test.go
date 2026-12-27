// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// ADR 0127 point 3: a launch starts with the devices the configuration
// holds, binds them, and records them beside startup.conf for an agent
// that adopts this VPP. Each step that fails is the launch's error
// before any VPP is started: devices no binding can be made of, a
// record that cannot be written, rings the packet buffers cannot fill,
// and a socket of the life before that cannot be removed.
func TestALaunchStopsBeforeAnyVPPWhenItsPortsCannotBeHeld(t *testing.T) {
	fakeSys(t, map[string]string{"0000:41:00.0": mlx5KernelDriver, "0000:41:00.1": mlx5KernelDriver}, "ens4")
	// The addresses are the test's: no card of the host is asked about.
	savedGive := giveUpRoCE
	giveUpRoCE = func(string) (bool, error) { return false, nil }
	t.Cleanup(func() { giveUpRoCE = savedGive })
	launching := func() (*Driver, string) {
		lc := defaultLaunchConfig()
		lc.RunDir = t.TempDir()
		lc.Hugepages = 1 << 30
		lc.Binary = filepath.Join(lc.RunDir, "no-such-vpp")
		return New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil), lc.RunDir
	}

	// One interface in two roles is no binding.
	d, dir := launching()
	d.heldPorts = map[string][]string{"lan0": {"ens4"}, "lan1": {"ens4"}}
	mustFail(t, d.launchVPP(), "launch: ")
	if _, err := os.Stat(filepath.Join(dir, portsRecord)); err == nil {
		t.Fatal("ports that were not bound were recorded")
	}

	// The devices are bound and recorded, and the launch goes on to
	// the VPP there is none of.
	d, dir = launching()
	d.heldPorts = map[string][]string{"lan0": {"ens4"}}
	mustFail(t, d.launchVPP(), "launch "+filepath.Join(dir, "no-such-vpp"))
	var recorded map[string][]string
	raw, _ := os.ReadFile(filepath.Join(dir, portsRecord))
	if err := json.Unmarshal(raw, &recorded); err != nil || len(recorded) != 1 || recorded["lan0"][0] != "ens4" || d.launchedPorts["lan0"][0] != "ens4" {
		t.Fatalf("the record: %s, launched with %v", raw, d.launchedPorts)
	}

	// The record's place is taken by a directory.
	d, dir = launching()
	if err := os.Mkdir(filepath.Join(dir, portsRecord), 0o755); err != nil {
		t.Fatal(err)
	}
	mustFail(t, d.launchVPP(), "launch: ")

	// More receive descriptors than there are packet buffers.
	d, _ = launching()
	d.heldPorts = map[string][]string{"access0": {"0000:41:00.0"}, "core0": {"0000:41:00.1"}}
	d.desired = &upv1.DataplaneLaunch{Workers: 16, PacketBuffers: 16384}
	if err := d.launchVPP(); !errors.Is(err, errRingsFill) {
		t.Fatalf("rings the buffers cannot fill: %v", err)
	}

	// A socket of the life before that will not go.
	d, dir = launching()
	if err := os.MkdirAll(filepath.Join(dir, "api.sock", "kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustFail(t, d.launchVPP(), "launch: remove ")
}

// An agent that adopts a VPP binds as that life was launched, from the
// record beside its startup.conf; a record no binding can be made of
// is said and the adoption goes on with the node's own.
func TestAnAdoptedLifesRecordedPortsThatCannotBeBoundAreSaid(t *testing.T) {
	fakeSys(t, nil, "ens4")
	lc := defaultLaunchConfig()
	lc.RunDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(lc.RunDir, portsRecord), []byte(`{"lan0":["ens4"],"lan1":["ens4"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	d := New(slog.New(slog.NewTextHandler(&logged, nil)), Config{LaunchVPP: true, Launch: lc}, nil)
	d.readLaunchRecord()
	if !strings.Contains(logged.String(), "the adopted dataplane's ports") {
		t.Fatalf("the record's refusal was not said: %s", logged.String())
	}
}
