// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The handshake with bng_punt refuses, in order: no event socket, a
// region file it cannot open, one it cannot map (empty), one whose
// header it does not understand (TestAttachRefusesAForeignRegion).
func TestAttachRefusals(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	if _, err := attach(f.shmPath, filepath.Join(t.TempDir(), "none.sock")); err == nil {
		t.Fatal("attached without an event socket")
	}
	if _, err := attach(filepath.Join(t.TempDir(), "none"), f.socketPath); err == nil {
		t.Fatal("attached without a region file")
	}
	empty := filepath.Join(t.TempDir(), "empty")
	os.WriteFile(empty, nil, 0o600)
	mustFail(t, func() error { _, err := attach(empty, f.socketPath); return err }(), "mmap")
}

// A peer that is not bng_punt: one that hangs up, one that sends no
// descriptors, one that sends the wrong number. The fds it did send
// are closed rather than leaked.
func TestRecvEventFDsRefusesOtherPeers(t *testing.T) {
	serve := func(t *testing.T, handle func(*net.UnixConn)) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "evt")
		lis, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lis.Close() })
		go func() {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			handle(conn.(*net.UnixConn))
			conn.Close()
		}()
		return path
	}

	hangup := serve(t, func(*net.UnixConn) {})
	if _, _, err := recvEventFDs(hangup); err == nil {
		t.Fatal("accepted a peer that hung up")
	}

	noRights := serve(t, func(c *net.UnixConn) { c.Write([]byte{'V'}) })
	mustFail(t, func() error { _, _, err := recvEventFDs(noRights); return err }(), "expected 1 control message")

	// The receive buffer holds two descriptors, so a third is truncated
	// by the kernel; one is what a different protocol looks like.
	one := serve(t, func(c *net.UnixConn) {
		c.WriteMsgUnix([]byte{'V'}, unix.UnixRights(mustEventfd(t)), nil)
	})
	mustFail(t, func() error { _, _, err := recvEventFDs(one); return err }(), "expected 2 eventfds, got 1")
}

// The attachment's identity and liveness come from the region file:
// a closed file has neither, a vanished one is dead.
func TestAttachmentIdentityAndLiveness(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	a, err := attach(f.shmPath, f.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.identity() == "" || !a.regionAlive(f.shmPath) {
		t.Fatal("live attachment without identity")
	}
	if a.regionAlive(filepath.Join(t.TempDir(), "gone")) {
		t.Fatal("alive against a missing file")
	}
	if _, err := a.frameBytes(puntDesc{DataOffset: 0, DataLength: 65535}); err == nil {
		t.Fatal("descriptor longer than a slot accepted")
	}
	a.shmFile.Close()
	if a.identity() != "" || a.regionAlive(f.shmPath) {
		t.Fatal("closed region file still identifies or lives")
	}
}
