// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.fd.io/govpp/api"
	"golang.org/x/sys/unix"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/memclnt"
)

// standIn starts a process to play the attached VPP and reaps it as
// launchVPP's waiter does, so its pid goes once it exits.
func standIn(t *testing.T, script string) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	// Long enough for a trap to be set before the test signals.
	time.Sleep(200 * time.Millisecond)
	return cmd.Process.Pid
}

// ADR 0049 points 4 and 5: a driver that does not launch VPP refuses
// the restart and advertises it cannot; one with nothing attached
// refuses too; a failed control ping leaves the pid unknown.
func TestRestartDataplaneRefusals(t *testing.T) {
	off := New(slog.Default(), Config{}, nil)
	mustFail(t, off.RestartDataplane(context.Background()), "does not launch")
	if off.Capabilities().GetDataplaneRestart() {
		t.Fatal("a driver that does not launch vpp advertised the restart")
	}
	on := New(slog.Default(), Config{LaunchVPP: true}, nil)
	if !on.Capabilities().GetDataplaneRestart() {
		t.Fatal("a launching driver did not advertise the restart")
	}
	mustFail(t, on.RestartDataplane(context.Background()), "no vpp attached")
	on.learnPID(context.Background(), &fakeConn{invokeErr: errors.New("ping lost")})
	mustFail(t, on.RestartDataplane(context.Background()), "no vpp attached")
}

// DPR-5: Run learns the attached VPP's pid from its control ping; the
// restart sends it SIGTERM, waits for it to go and ends the attachment
// at once, so Run returns for the caller's next Run to launch.
func TestRestartDataplaneStopsTheAttachedVPP(t *testing.T) {
	pid := standIn(t, "exec sleep 60")
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bng_punt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready = shmVersion, true
		case *memclnt.ControlPingReply:
			r.VpePID = uint32(pid)
		}
	}}}
	scriptedVPP(t, conn, nil)
	// A listener on the run directory's api socket is the live VPP
	// ensureVPP attaches to instead of launching.
	runDir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(runDir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := f.config()
	cfg.LaunchVPP = true
	cfg.Launch = defaultLaunchConfig()
	cfg.Launch.RunDir = runDir
	cfg.APISocket = filepath.Join(runDir, "api.sock")
	d := New(slog.Default(), cfg, map[uint32]string{1: "access0"})
	done := make(chan error, 1)
	go func() { done <- d.Run(context.Background()) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil && d.endAttach != nil
	})
	d.mu.Lock()
	learned := d.vppPID
	d.mu.Unlock()
	if learned != pid {
		t.Fatalf("learned pid %d, the stand-in is %d", learned, pid)
	}
	// The operator's restart is ridden out however young the VPP is:
	// the taps' carrier stays held.
	k := &fakeKernel{vrfs: map[string]uint32{}}
	q, _ := k.HoldTap("ci-lo0")
	d.kernelMu.Lock()
	d.taps = map[string]io.Closer{"ci-lo0": q}
	d.kernelMu.Unlock()
	if err := d.RestartDataplane(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !waitExit(context.Background(), pid, 0) {
		t.Fatal("the stand-in is still running")
	}
	defer func() {
		if len(k.holding) != 1 {
			t.Fatalf("the operator's restart let the taps' carrier go: %v", k.holding)
		}
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errStoppedForRestart) {
			t.Fatalf("Run = %v, want the restart", err)
		}
	case <-time.After(livenessInterval):
		t.Fatal("the attachment outlived the restart")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.vppPID != 0 || d.endAttach != nil {
		t.Fatal("the ended attachment's pid and end were kept")
	}
}

// A VPP that ignores SIGTERM past the bound is killed; the attachment
// still ends.
func TestRestartDataplaneKillsAVPPThatIgnoresSigterm(t *testing.T) {
	prev := stopTimeout
	stopTimeout = 300 * time.Millisecond
	t.Cleanup(func() { stopTimeout = prev })
	pid := standIn(t, `trap "" TERM; while :; do sleep 1; done`)
	d := New(slog.Default(), Config{LaunchVPP: true}, nil)
	ended := false
	d.vppPID, d.endAttach = pid, func() { ended = true }
	if err := d.RestartDataplane(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ended || !waitExit(context.Background(), pid, 0) {
		t.Fatalf("ended %v, the stand-in still running", ended)
	}
}

// A VPP there is no room to start stops none that runs: four workers in
// a container's 64 MB of shared memory.
func TestRestartDataplaneKeepsTheRunningVPPWhenTheNextWouldNotStart(t *testing.T) {
	realRoom := roomFor
	t.Cleanup(func() { roomFor = realRoom })
	roomFor = func(string) (uint64, error) { return 64 << 20, nil }
	pid := standIn(t, "exec sleep 60")
	d := New(slog.Default(), Config{LaunchVPP: true}, nil)
	ended := false
	d.vppPID, d.endAttach = pid, func() { ended = true }
	d.desired = &upv1.DataplaneLaunch{Workers: 4}
	mustFail(t, d.RestartDataplane(context.Background()), "left as it is: punt region refused")
	if ended || waitExit(context.Background(), pid, 0) {
		t.Fatal("the running vpp was stopped for one that cannot start")
	}
}

// A VPP that has ended is gone whether or not anyone has reaped it:
// the exit is the process's own event (osvbng #1012), where a poll of
// the pid took a zombie for a VPP still running and refused the
// restart for as long as nobody reaped it. A pid the agent may not
// signal is an error and the attachment is kept.
func TestRestartDataplaneFailures(t *testing.T) {
	prev := stopTimeout
	stopTimeout = 5 * time.Second
	t.Cleanup(func() { stopTimeout = prev })
	cmd := exec.Command("/bin/sh", "-c", "exec sleep 60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	d := New(slog.Default(), Config{LaunchVPP: true}, nil)
	ended := false
	d.vppPID, d.endAttach = cmd.Process.Pid, func() { ended = true }
	began := time.Now()
	if err := d.RestartDataplane(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ended {
		t.Fatal("the attachment outlived a vpp that had ended")
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the restart waited %v for a vpp that ended at its signal", took)
	}
	if os.Geteuid() != 0 { // as root the signal to pid 1 would be delivered
		d.vppPID = 1
		mustFail(t, d.RestartDataplane(context.Background()), "sigterm 1")
	}
}

// A VPP that dies under its attachment ends the attachment when the
// kernel reports the exit, as a death and not the operator's restart,
// and long before the liveness check would have looked (rule 15: the
// relaunch is started by the exit, DRI-3).
func TestAVPPThatDiesEndsTheAttachmentAtOnce(t *testing.T) {
	pid := standIn(t, "exec sleep 60")
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bng_punt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready = shmVersion, true
		case *memclnt.ControlPingReply:
			r.VpePID = uint32(pid)
		}
	}}}
	scriptedVPP(t, conn, nil)
	runDir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(runDir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := f.config()
	cfg.LaunchVPP = true
	cfg.Launch = defaultLaunchConfig()
	cfg.Launch.RunDir = runDir
	cfg.APISocket = filepath.Join(runDir, "api.sock")
	d := New(slog.Default(), cfg, map[uint32]string{1: "access0"})
	done := make(chan error, 1)
	go func() { done <- d.Run(context.Background()) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil && d.endAttach != nil
	})
	// A queue held on a mirror tap: this VPP has not run HealthyLife,
	// so its death is a failed relaunch and the carrier is let go
	// (ADR 0120 point 7 and its amendment).
	k := &fakeKernel{vrfs: map[string]uint32{}}
	q, _ := k.HoldTap("ci-lo0")
	d.kernelMu.Lock()
	d.taps = map[string]io.Closer{"ci-lo0": q}
	d.kernelMu.Unlock()
	killed := time.Now()
	if err := unix.Kill(pid, unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || errors.Is(err, errStoppedForRestart) || !strings.Contains(err.Error(), "vpp died") {
			t.Fatalf("Run = %v, want the death", err)
		}
		if took := time.Since(killed); took > 200*time.Millisecond {
			t.Fatalf("the attachment ended %s after the kill", took)
		}
	case <-time.After(livenessInterval):
		t.Fatal("the attachment waited for the liveness check")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.died || d.stopAsked || d.vppPID != 0 {
		t.Fatal("the ended attachment's exit state was kept")
	}
	if len(d.taps) != 0 || len(k.holding) != 0 {
		t.Fatalf("a vpp that died young kept its taps' carrier: %v", k.holding)
	}
}
