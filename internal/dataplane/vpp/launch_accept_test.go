// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// standInVPP writes a launch binary that is this test binary run
// again as TestStandInVPP, and returns its path. A shell stand-in can
// make a file named api.sock and cannot bind a socket, and what the
// launch waits for is a socket's two steps: VPP binds, then listens.
// how is what the stand-in does after its bind: "listen" after gap,
// "exit" after gap, "never"; and "gone" for one whose file comes and
// goes, over and over: made once, it had come and gone on a busy machine
// before the launch watched the directory, which then saw none at all.
func standInVPP(t *testing.T, dir, how string, gap time.Duration) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OSVBNG_STAND_IN_VPP", how)
	t.Setenv("OSVBNG_STAND_IN_GAP", gap.String())
	stub := filepath.Join(dir, "stand-in-vpp")
	script := "#!/bin/sh\nOSVBNG_STAND_IN_SOCK=\"$(dirname \"$2\")/api.sock\" exec " + exe + " -test.run '^TestStandInVPP$'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub
}

// TestStandInVPP is the stand-in's body and no test of its own: it
// returns at once unless standInVPP's script started it.
func TestStandInVPP(t *testing.T) {
	sock := os.Getenv("OSVBNG_STAND_IN_SOCK")
	if sock == "" {
		return
	}
	gap, _ := time.ParseDuration(os.Getenv("OSVBNG_STAND_IN_GAP"))
	for end := time.Now().Add(gap); os.Getenv("OSVBNG_STAND_IN_VPP") == "gone"; {
		if os.WriteFile(sock, nil, 0o600) != nil || os.Remove(sock) != nil || time.Now().After(end) {
			os.Exit(0)
		}
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		os.Exit(3)
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: sock}); err != nil {
		os.Exit(3)
	}
	switch os.Getenv("OSVBNG_STAND_IN_VPP") {
	case "listen":
		time.Sleep(gap)
		if err := unix.Listen(fd, 5); err != nil {
			os.Exit(3)
		}
		time.Sleep(2 * time.Second)
	case "exit":
		time.Sleep(gap)
	case "never":
		time.Sleep(5 * time.Second)
	}
	os.Exit(0)
}

// osvbng #824: VPP binds its API socket and listens a moment later,
// and a connect between the two is refused. The launch returned at
// the bind, the attachment's connect was refused and the retry
// launched a second VPP beside the first. The launch is over when the
// socket accepts: with 300 ms between the stand-in's bind and its
// listen, it returns after the listen and a connect made then is
// taken.
func TestLaunchIsOverWhenTheApiSocketAccepts(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	gap := 300 * time.Millisecond
	lc.Binary = standInVPP(t, dir, "listen", gap)
	d := New(slog.Default(), Config{Launch: lc}, nil)
	began := time.Now()
	if err := d.launchVPP(); err != nil {
		t.Fatalf("launch: %v", err)
	}
	if took := time.Since(began); took < gap {
		t.Errorf("the launch returned after %v, before the socket listened at %v", took, gap)
	}
	conn, err := net.Dial("unix", filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatalf("a connect after the launch returned: %v", err)
	}
	conn.Close()
}

// A VPP that binds and never listens, and one that exits between the
// two, are failed launches, each by its name, and the first is killed
// so that none is left running.
func TestLaunchFailsWhenTheApiSocketNeverAccepts(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir

	lc.Binary = standInVPP(t, dir, "exit", 100*time.Millisecond)
	d := New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "exited before its api socket accepted")

	prev := launchTimeout
	launchTimeout = 300 * time.Millisecond
	t.Cleanup(func() { launchTimeout = prev })
	lc.Binary = standInVPP(t, dir, "never", 0)
	d = New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "never accepted")
	d.mu.Lock()
	reaped := d.reaped
	d.mu.Unlock()
	select {
	case <-reaped:
	case <-time.After(3 * time.Second):
		t.Fatal("the vpp that never listened was left running")
	}
}

// A socket file that goes again is no refusal to wait out: the launch
// ends with the error the connect gave.
func TestLaunchFailsWhenTheApiSocketIsGone(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir
	lc.Binary = standInVPP(t, dir, "gone", 30*time.Second)
	d := New(slog.Default(), Config{Launch: lc}, nil)
	err := d.launchVPP()
	d.mu.Lock()
	reaped := d.reaped
	d.mu.Unlock()
	<-reaped // it writes in the directory the test removes
	if err == nil || !strings.Contains(err.Error(), "no such file or directory") {
		t.Fatalf("launch with its socket gone = %v, want the connect's error", err)
	}
}
