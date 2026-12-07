// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"net"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// boundDevice reads SO_BINDTODEVICE back from a socket (socket(7):
// readable since Linux 3.8), empty for an unbound one.
func boundDevice(t *testing.T, conn *net.UDPConn) string {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dev string
	var getErr error
	if err := raw.Control(func(fd uintptr) {
		dev, getErr = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
	}); err != nil {
		t.Fatal(err)
	}
	if getErr != nil {
		t.Fatal(getErr)
	}
	return dev
}

// RVRF-1, RVRF-6 (research/radius-vrf.md; vrf.rst Applications, Linux
// 5.7 commit c427bfec18f2): the server's socket is bound to the named
// device before its address bind, without a capability (this test runs
// unprivileged), and the request is answered through it; the source
// address binds inside the device's scope.
func TestSocketBindsToTheInterface(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, `, "source-address": "127.0.0.2", "bind-interface": "lo"`)))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	s := pr.current().groups["g1"].servers[0]
	if dev := boundDevice(t, s.conn); dev != "lo" {
		t.Fatalf("socket bound to %q, want lo", dev)
	}
	srv.mu.Lock()
	from := srv.from[0]
	srv.mu.Unlock()
	if !from.IP.Equal(net.IPv4(127, 0, 0, 2)) || !rfc2865.NASIPAddress_Get(srv.received()[0]).Equal(net.IPv4(127, 0, 0, 2)) {
		t.Fatalf("from %v nas-ip %v", from, rfc2865.NASIPAddress_Get(srv.received()[0]))
	}
}

// RVRF-9 (Decisions 3): a device the namespace lacks is the socket
// error of that server, named, counted, and the next server of the
// group is tried; the binding is never dropped to reach the server.
func TestBindInterfaceAbsentIsRefusedByName(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, `, "bind-interface": "vrfnone0"`), serverJSON("127.0.0.2", srv.port, "")))
	s := pr.current().groups["g1"].servers[0]
	if _, err := s.open(pr); err == nil || !strings.Contains(err.Error(), "bind-interface vrfnone0") || !strings.Contains(err.Error(), "no such device") {
		t.Fatalf("open: %v", err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatalf("second server not tried after the bind failure: %v", err)
	}
	if pr.counted()["g1/127.0.0.1/socket-errors"] != 1 || pr.counted()["g1/127.0.0.2/access-accepts"] != 1 {
		t.Fatalf("counters %v", pr.counted())
	}
	if s.conn != nil {
		t.Fatal("the server opened a socket without its binding")
	}
}

// RVRF-10: the binding's change is a new socket at the next send, the
// old one finishing in flight; the same binding again keeps it.
func TestBindInterfaceChangeIsANewSocket(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, ds := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, `, "bind-interface": "lo"`)))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	s := pr.current().groups["g1"].servers[0]
	first := s.conn
	// A merge keeps an absent leaf; the removal is a delete of its path,
	// the gNMI Set delete an operator sends.
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.1]/config/bind-interface"))
	}); err != nil {
		t.Fatal(err)
	}
	if pr.current(); s.conn != nil {
		t.Fatal("the binding removed kept the bound socket")
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if s.conn == first || boundDevice(t, s.conn) != "" {
		t.Fatalf("socket %p bound to %q after the leaf was removed", s.conn, boundDevice(t, s.conn))
	}
	if err := commit(t, ds, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", srv.port, `, "timeout": 2`))); err != nil {
		t.Fatal(err)
	}
	if pr.current(); s.conn == nil {
		t.Fatal("an unrelated change reset the socket")
	}
}

// RVRF-4 (Decisions 5): the dynamic authorization listener is bound to
// its device the same way, a Disconnect answered through it, and an
// absent device is the bind failure retried every second, by name.
func TestDasBindsToTheInterface(t *testing.T) {
	rig := startDAS(t, `, "bind-interface": "lo"`, "")
	rig.d.mu.Lock()
	conn, bound := rig.d.conn, rig.d.bound
	rig.d.mu.Unlock()
	if dev := boundDevice(t, conn); dev != "lo" || !strings.HasSuffix(bound, "%lo") {
		t.Fatalf("listener bound to %q as %q", dev, bound)
	}
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	reply, _ := c.exchange(t, req)
	if p := checkReply(t, reply, req, dacSecret); p.Code != radius.CodeDisconnectACK {
		t.Fatalf("reply %v", p.Code)
	}
	if err := commit(t, rig.comp.Datastore(), `{"subscriber-management": {"aaa": {"radius": {"dynamic-authorization": {"config": {"bind-interface": "vrfnone0"}}}}}}`); err != nil {
		t.Fatal(err)
	}
	waitBound(t, rig.d, false)
	rig.d.sync()
	rig.d.mu.Lock()
	failed := rig.d.failed
	rig.d.mu.Unlock()
	if !strings.HasSuffix(failed, "%vrfnone0") {
		t.Fatalf("failed endpoint %q", failed)
	}
}
