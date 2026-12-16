// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package sdnotify

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// manager is a service manager's notify socket.
func manager(t *testing.T, name string) *net.UnixConn {
	t.Helper()
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func received(t *testing.T, conn *net.UnixConn) string {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func TestReadySendsOneDatagramToTheManagersSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	conn := manager(t, path)
	t.Setenv("NOTIFY_SOCKET", path)
	if err := Ready("following"); err != nil {
		t.Fatal(err)
	}
	if got := received(t, conn); got != "READY=1\nSTATUS=following" {
		t.Fatalf("the manager received %q", got)
	}
}

func TestReadyReachesAnAbstractSocket(t *testing.T) {
	name := "@osvbng-sdnotify-" + filepath.Base(t.TempDir())
	conn := manager(t, name)
	t.Setenv("NOTIFY_SOCKET", name)
	if err := Ready("leading"); err != nil {
		t.Fatal(err)
	}
	if got := received(t, conn); got != "READY=1\nSTATUS=leading" {
		t.Fatalf("the manager received %q", got)
	}
}

func TestWithoutAManagerReadyDoesNothing(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := Ready("leading"); err != nil {
		t.Fatal(err)
	}
}

func TestReadyFailsWhenTheSocketIsGone(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "absent"))
	if err := Ready("leading"); err == nil {
		t.Fatal("no error for a socket nobody listens on")
	}
}

func TestReadyWhenWaitsForTheCondition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	conn := manager(t, path)
	t.Setenv("NOTIFY_SOCKET", path)
	var asked atomic.Int32
	cond := func() bool { return asked.Add(1) >= 3 }
	if err := ReadyWhen(context.Background(), cond, time.Millisecond, "leading"); err != nil {
		t.Fatal(err)
	}
	if n := asked.Load(); n != 3 {
		t.Fatalf("the condition was asked %d times", n)
	}
	if got := received(t, conn); got != "READY=1\nSTATUS=leading" {
		t.Fatalf("the manager received %q", got)
	}
}

func TestReadyWhenGivesUpWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ReadyWhen(ctx, func() bool { return false }, time.Millisecond, "leading")
	if err != context.Canceled {
		t.Fatalf("err = %v", err)
	}
}
