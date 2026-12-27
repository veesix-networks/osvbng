// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2tp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

func mustAddress(t *testing.T, s string) ip_types.Address {
	t.Helper()
	a, err := ip_types.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// bng_l2tp's capability answer read as it is, and an answer without a
// version read as the plugin's absence.
func TestQueryL2tpCapabilities(t *testing.T) {
	ctx := context.Background()
	if _, err := queryL2tpCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("zero answer: %v", err)
	}
	caps, err := queryL2tpCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_l2tp.BngL2tpCapabilitiesGetReply)
		r.APIVersion, r.Lns, r.LacBridge, r.UnderlayIP4, r.ControlPunt, r.MaxTunnels = 1<<16, true, true, true, true, 4096
	}})
	if err != nil || *caps != (L2tpCapabilities{APIVersion: 1 << 16, Lns: true, LacBridge: true, UnderlayIP4: true, ControlPunt: true, MaxTunnels: 4096}) {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}
}

// Every add sends the plugin's fields as the args hold them and
// returns the index the reply carries; every dump reads back the same
// args, so an adopted object compares equal to its entity.
func TestGovppClientL2tpRoundTrip(t *testing.T) {
	ctx := context.Background()
	conn := &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bng_l2tp.BngL2tpTunnelAddReply:
			r.TunnelIndex = 4
		case *bng_l2tp.BngL2tpSessionAddReply:
			r.SessionIndex = 8
		case *bng_l2tp.BngL2tpBridgeAddReply:
			r.SessionIndex = 9
		case *bng_l2tp.BngL2tpCircuitAddReply:
			r.CircuitIndex = 6
		}
	}}
	c := newGovppClient(conn)
	tunnel := l2tpTunnelArgs{Table: 3, Local: "2001:db8::1", Peer: "2001:db8::7", LocalID: 11, PeerID: 22, PeerPort: 1701,
		DF: true, DataChecksum: true, HasDSCP: true, DSCP: 46, Rate: 100, Burst: 20}
	if idx, err := c.L2tpTunnelAdd(ctx, &tunnel); err != nil || idx != 4 {
		t.Fatalf("tunnel add %d %v", idx, err)
	}
	if req := conn.requests[0].(*bng_l2tp.BngL2tpTunnelAdd); req.VrfID != 3 || req.LocalAddress.String() != "2001:db8::1" ||
		req.PeerTunnelID != 22 || !req.HasControlDscp || req.ControlDscp != 46 || req.ControlBurst != 20 {
		t.Fatalf("tunnel add sent %+v", req)
	}
	session := l2tpSessionArgs{TunnelIndex: 4, LocalID: 21, PeerID: 31, IPv4: "10.9.0.5", SLAAC: "2001:db8:9::/64",
		Delegated: "2001:db8:900::/56", IPv6: "2001:db8:9::5", Table: 2, MTU: 1500, MSS4: 1400, MSS6: 1380,
		SendSequence: true, HasDSCP: true, DSCP: 10, Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 1, RxMagic: 2},
		Group: "srg-1", FramedRoutes: "10.9.1.0/24"}
	if idx, err := c.L2tpSessionAdd(ctx, &session); err != nil || idx != 8 {
		t.Fatalf("session add %d %v", idx, err)
	}
	if idx, err := c.L2tpBridgeAdd(ctx, &l2tpBridgeArgs{TunnelIndex: 4, LocalID: 7, PeerID: 9, Access: 500}); err != nil || idx != 9 {
		t.Fatalf("bridge add %d %v", idx, err)
	}
	if idx, err := c.L2tpCircuitAdd(ctx, &l2tpCircuitArgs{Local: "192.0.2.1", Peers: "198.51.100.0/24,203.0.113.9/32", Rate: 5, Burst: 2}); err != nil || idx != 6 {
		t.Fatalf("circuit add %d %v", idx, err)
	}
	if req := conn.requests[3].(*bng_l2tp.BngL2tpCircuitAdd); req.NPeers != 2 || req.SetupRate != 5 {
		t.Fatalf("circuit add sent %+v", req)
	}
	if idx, err := c.L2tpCircuitAdd(ctx, &l2tpCircuitArgs{Local: "192.0.2.2"}); err != nil || idx != 6 {
		t.Fatalf("circuit with no peers %d %v", idx, err)
	}
	for name, del := range map[string]func() error{
		"tunnel del":  func() error { return c.L2tpTunnelDel(ctx, tunnel.key()) },
		"session del": func() error { return c.L2tpSessionDel(ctx, l2tpSessionKey{4, 21}) },
		"circuit del": func() error { return c.L2tpCircuitDel(ctx, l2tpCircuitKey{Local: "192.0.2.1"}) },
		"gate":        func() error { return c.L2tpSetGroupBackup(ctx, "srg-1", true) },
	} {
		if err := del(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	stream := func(msgs ...api.Message) *govppClient {
		return newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}})
	}
	tunnels, err := stream(&bng_l2tp.BngL2tpTunnelDetails{TunnelIndex: 4, VrfID: 3,
		LocalAddress: mustAddress(t, "2001:db8::1"), PeerAddress: mustAddress(t, "2001:db8::7"), LocalTunnelID: 11, PeerTunnelID: 22,
		PeerPort: 1701, Df: true, DataChecksum: true, HasControlDscp: true, ControlDscp: 46, ControlRate: 100, ControlBurst: 20,
	}).L2tpTunnelDump(ctx)
	if err != nil || len(tunnels) != 1 || tunnels[4] != tunnel {
		t.Fatalf("tunnel dump %+v %v", tunnels, err)
	}

	sessions, err := stream(
		&bng_l2tp.BngL2tpSessionDetails{SessionIndex: 8, TunnelIndex: 4, LocalSessionID: 21, PeerSessionID: 31,
			ClientIP4: ip_types.IP4Address{10, 9, 0, 5}, SlaacPrefix: ip_types.IP6Prefix{Address: ip_types.IP6Address{0x20, 0x01, 0x0d, 0xb8, 0, 9}, Len: 64},
			DelegatedPrefix: ip_types.IP6Prefix{Address: ip_types.IP6Address{0x20, 0x01, 0x0d, 0xb8, 0x09, 0x00}, Len: 56},
			ClientIP6:       ip_types.IP6Address{0x20, 0x01, 0x0d, 0xb8, 0, 9, 15: 5},
			VrfID:           2, PppMtu: 1500, Mss4: 1400, Mss6: 1380, SendSequence: true, HasSessionDscp: true, SessionDscp: 10,
			EchoEnabled: true, EchoInterval: 30, EchoMaxMissed: 3, TxMagic: 1, RxMagic: 2, Group: "srg-1",
			FramedRoutes: []ip_types.Prefix{mustPrefix(t, "10.9.1.0/24")}, RxPackets: 3, Tx6Bytes: 600,
			UpPolicer: bng_qos_types.BngQosPolicer{}},
		&bng_l2tp.BngL2tpSessionDetails{SessionIndex: 9, TunnelIndex: 4, LocalSessionID: 7, PeerSessionID: 9, Bridged: true, AccessSessionIndex: 500},
	).L2tpSessionDump(ctx)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("session dump %+v %v", sessions, err)
	}
	if got := sessions[0]; got.Index != 8 || got.Bridged || got.Term != session || got.Counters.RxPackets != 3 || got.Counters.Tx6Bytes != 600 {
		t.Fatalf("terminated %+v\nwant %+v", got.Term, session)
	}
	if got := sessions[1]; !got.Bridged || got.Bridge != (l2tpBridgeArgs{TunnelIndex: 4, LocalID: 7, PeerID: 9, Access: 500}) || got.key() != (l2tpSessionKey{4, 7}) {
		t.Fatalf("bridged %+v", got)
	}
	// The terminated sessions' counters by their indexes (ADR 0097); a
	// bridged session at an index has none of its own, and an index
	// the plugin holds no session at is absent from the answer.
	counted, err := stream(&bng_l2tp.BngL2tpSessionDetails{SessionIndex: 8, RxPackets: 3, Tx6Bytes: 600},
		&bng_l2tp.BngL2tpSessionDetails{SessionIndex: 9, Bridged: true}).L2tpSessionCounters(ctx, []uint32{8, 9, 10})
	if err != nil || len(counted) != 1 || counted[8].RxPackets != 3 || counted[8].Tx6Bytes != 600 {
		t.Fatalf("session counters %+v %v", counted, err)
	}

	circuits, err := stream(&bng_l2tp.BngL2tpCircuitDetails{CircuitIndex: 6, LocalAddress: mustAddress(t, "192.0.2.1"),
		SetupRate: 5, SetupBurst: 2, Peers: []ip_types.Prefix{mustPrefix(t, "198.51.100.0/24"), mustPrefix(t, "203.0.113.9/32")}},
	).L2tpCircuitDump(ctx)
	if err != nil || circuits[6] != (l2tpCircuitArgs{Local: "192.0.2.1", Peers: "198.51.100.0/24,203.0.113.9/32", Rate: 5, Burst: 2}) {
		t.Fatalf("circuit dump %+v %v", circuits, err)
	}

	groups, err := stream(&bng_l2tp.BngL2tpGroupDetails{Group: "srg-1", Backup: true}, &bng_l2tp.BngL2tpGroupDetails{Group: "srg-2"}).L2tpGroupDump(ctx)
	if err != nil || len(groups) != 1 || groups[0] != "srg-1" {
		t.Fatalf("group dump %v %v", groups, err)
	}
	if addressText(ip_types.Address{}) != "" {
		t.Fatal("the zero address is not empty")
	}
}

// The keepalive watch, as bng_pppoe's: registered after the watch
// opens, the plugin's events typed and anything else dropped, refused
// when either half fails.
func TestWatchL2tpKeepalives(t *testing.T) {
	ctx := context.Background()
	if _, err := newGovppClient(&fakeConn{}).WatchL2tpKeepalives(ctx); err == nil || !strings.Contains(err.Error(), "bng_l2tp_keepalive_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 4)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchL2tpKeepalives(ctx); err == nil ||
		!strings.Contains(err.Error(), "want_bng_l2tp_keepalive_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 4)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchL2tpKeepalives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*bng_l2tp.WantBngL2tpKeepaliveEvents); !ok || !reg.EnableDisable || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	w.events <- &bng_l2tp.BngL2tpGroupDetails{}
	w.events <- &bng_l2tp.BngL2tpKeepaliveEvent{SessionIndex: 8, TunnelIndex: 4, LocalSessionID: 21, Missed: 3}
	close(w.events)
	if ev, ok := <-out; !ok || ev != (l2tpKeepalive{SessionIndex: 8, Missed: 3}) {
		t.Fatalf("event %+v %v", ev, ok)
	}
	if _, ok := <-out; ok {
		t.Fatal("the channel outlived the watch")
	}
}

// L2TP-SPREAD-5: a user plane with a ConnectX port has the kernel give
// the cards L2TP's port at its first tunnel or circuit, once a life;
// one with no ConnectX port asks for nothing, and a refusal is logged
// and stops no tunnel.
func TestTheCardsAreGivenL2tpsPortOnceWhereAPortIsAConnectX(t *testing.T) {
	was := registerL2TPPort
	t.Cleanup(func() { registerL2TPPort = was })
	// The sysfs and the kernel's call are the test's from its first
	// line: the addresses below are real cards' on a lab node, and none
	// of them is asked anything.
	wasRoot, wasOff := sysRoot, tunnelPortOffloadOff
	t.Cleanup(func() { sysRoot, tunnelPortOffloadOff = wasRoot, wasOff })
	root := t.TempDir()
	sysRoot = root
	tunnelPortOffloadOff = func(string) error { return nil }
	asked := 0
	var refuse error
	registerL2TPPort = func() error { asked++; return refuse }
	with := func(ports ...dpdkPort) *Driver {
		lc := defaultLaunchConfig()
		lc.DPDK = ports
		return New(slog.Default(), Config{Launch: lc}, nil)
	}
	connectx := dpdkPort{PCI: "0000:12:00.0", Role: "core0", Kernel: mlx5KernelDriver}
	intel := dpdkPort{PCI: "0000:37:00.0", Role: "access0"}

	d := with(intel, connectx)
	d.l2tpMu.Lock()
	d.cardsReadL2TP()
	d.cardsReadL2TP()
	d.l2tpMu.Unlock()
	if asked != 1 {
		t.Errorf("asked %d times with a ConnectX port, want once a life", asked)
	}

	asked = 0
	d = with(intel)
	d.l2tpMu.Lock()
	d.cardsReadL2TP()
	d.l2tpMu.Unlock()
	if asked != 0 {
		t.Errorf("asked %d times with no ConnectX port, want never", asked)
	}

	// Its Intel card's other port, on the kernel's driver, is told to
	// take no tunnel port before the port is given.
	for _, dir := range []string{"0000:37:00.0", "0000:37:00.1/net/ens2f1np1", "0000:12:00.1/net/ens1f1np1"} {
		if err := os.MkdirAll(filepath.Join(root, "sys/bus/pci/devices", dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var off []string
	tunnelPortOffloadOff = func(ifname string) error {
		if asked != 0 {
			t.Error("the port was given before the other card was told")
		}
		off = append(off, ifname)
		return nil
	}
	asked = 0
	d = with(intel, connectx)
	d.l2tpMu.Lock()
	d.cardsReadL2TP()
	d.l2tpMu.Unlock()
	if len(off) != 1 || off[0] != "ens2f1np1" {
		t.Errorf("told %v to take no tunnel port, want the Intel card's other port alone", off)
	}
	// A card that will not be told is said, and the port is given all
	// the same: the tunnel arrives on one queue and a worker spreads it.
	tunnelPortOffloadOff = func(string) error { return errors.New("operation not permitted") }
	asked = 0
	d = with(intel, connectx)
	d.l2tpMu.Lock()
	d.cardsReadL2TP()
	d.l2tpMu.Unlock()
	if asked != 1 {
		t.Errorf("the port was asked for %d times behind a card that refused, want once", asked)
	}

	asked = 0
	refuse = errors.New("something else has UDP 1701")
	d = with(connectx)
	d.l2tpMu.Lock()
	d.cardsReadL2TP()
	d.cardsReadL2TP()
	d.l2tpMu.Unlock()
	if asked != 1 {
		t.Errorf("a refusal was asked %d times, want once", asked)
	}
}
