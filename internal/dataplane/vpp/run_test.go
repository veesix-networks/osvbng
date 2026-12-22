// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2gw"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2tp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
)

// scriptedVPP swaps the API connector for the test's lifetime.
func scriptedVPP(t *testing.T, conn vppConn, err error) {
	t.Helper()
	prev := connectVPP
	connectVPP = func(string) (vppConn, error) { return conn, err }
	t.Cleanup(func() { connectVPP = prev })
}

// disconnectable is a fakeConn Run can tear down.
type disconnectable struct {
	*fakeConn
	disconnected bool
}

func (d *disconnectable) Disconnect() { d.disconnected = true }

// Everything that can stop Run before the attachment exists is an
// error from Run, with the stage named: the VPP launch, the API
// connection, the capability query, the path resolution, the
// adoption.
func TestRunRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("launch cannot make its run dir", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		os.WriteFile(file, nil, 0o600)
		lc := defaultLaunchConfig()
		lc.RunDir = filepath.Join(file, "run")
		d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc}, nil)
		mustFail(t, d.Run(ctx), "launch:")
	})
	t.Run("api socket refuses", func(t *testing.T) {
		scriptedVPP(t, nil, errors.New("connection refused"))
		d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock"}, nil)
		mustFail(t, d.Run(ctx), "connect vpp api /run/vpp/api.sock")
	})
	// The connector Run ships with, not a scripted one: a socket path
	// no VPP made is the same refusal, from the binary API client.
	t.Run("no vpp behind the api socket", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "api.sock")
		d := New(slog.Default(), Config{APISocket: sock}, nil)
		mustFail(t, d.Run(ctx), "connect vpp api "+sock+": ")
	})
	t.Run("capability query refused", func(t *testing.T) {
		conn := &disconnectable{fakeConn: &fakeConn{invokeErr: errVPP}}
		scriptedVPP(t, conn, nil)
		d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock"}, nil)
		mustFail(t, d.Run(ctx), "bng_punt_capabilities_get")
		if !conn.disconnected {
			t.Fatal("connection left open after the refusal")
		}
	})
	t.Run("nowhere to attach", func(t *testing.T) {
		d := New(slog.Default(), Config{}, nil)
		mustFail(t, d.Run(ctx), "no shm path")
	})
	t.Run("host ports need the api", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 8, 512)
		cfg := f.config()
		cfg.HostPorts = map[string]string{"eth1": "access0"}
		d := New(slog.Default(), cfg, nil)
		mustFail(t, d.Run(ctx), "host-ports and dpdk ports need the api socket")
	})
	t.Run("establish ports refused", func(t *testing.T) {
		d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
		mustFail(t, d.establishPorts(ctx, &fakeAPI{failNext: "host_if"}), "host port eth1")
	})
}

// The capability query's answer is where the region lives when the
// configuration does not say, and is what Capabilities reports.
func TestRunResolvesPathsFromCapabilities(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	// The punt plugin answers; the pppoe query is left unanswered (a
	// zero reply), which is the VPP without bng_pppoe.
	// cgnat answers too (ADR 0062): its capabilities ride beside the
	// punt plugin's and its exhaustion events are watched.
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bngpunt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		case *cgnat.CgnatCapabilitiesGetReply:
			r.APIVersion, r.CpCentric, r.MaxPools, r.MaxMappings, r.FilteringEif, r.ExhaustedEvent = 1<<16, true, 64, 1<<16, true, true
		}
	}}}
	scriptedVPP(t, conn, nil)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8}, map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	if caps := d.PuntCapabilities(); caps.ShmPath != f.shmPath || !caps.Ready || caps.Nat == nil || !caps.Nat.CpCentric {
		t.Fatalf("capabilities %+v", caps)
	}
	// Without bng_ipoe and bng_pppoe the Hello claims the three VLAN
	// transports, the server CPRi (bng_punt's own, ADR 0039) and no
	// access technology (ADR 0032 point 5, ADR 0036 point 6).
	adv := d.Capabilities()
	if adv.GetDataplane() != "vpp" || adv.GetLcpEchoOffload() || len(adv.GetAccessTechnologies()) != 0 ||
		adv.GetPluginVersions()["bng_punt"] != "shm-v5" || !adv.GetServerCpri() {
		t.Fatalf("advertised %v", adv)
	}
	// bng_punt 1.1 answers its api version (ADR 0047), advertised
	// beside the shm protocol's.
	d.mu.Lock()
	d.caps.APIVersion = 1<<16 | 1
	d.mu.Unlock()
	if v := d.Capabilities().GetPluginVersions()["bng_punt"]; v != "1.1 shm-v5" {
		t.Fatalf("bng_punt advertised as %q", v)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the cancellation", err)
	}
	if !conn.disconnected {
		t.Fatal("api connection left open")
	}
}

// A new attach forgets the groups of the dataplane life before it: the
// new VPP does not hold them, and only adoption says what it does.
func TestRunForgetsTheLastLifesGroups(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		}
	}}}
	scriptedVPP(t, conn, nil)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8}, map[uint32]string{1: "access0"})
	d.putSrg(&srgState{id: "srg-1", ports: []string{"access0"}, active: true})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	if len(d.SrgStatuses()) != 0 {
		t.Fatalf("a group of the last life survived the attach: %v", d.SrgStatuses())
	}
	cancel()
	<-done
}

// With bng_pppoe answering, the Hello earns PPPoE and the echo offload
// (ADR 0032 point 5) and the attachment opens the keepalive watch; a
// watch the connection refuses is logged and the epoch goes on.
func TestRunQueriesBngPppoeAndWatchesKeepalives(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bngpunt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		case *bng_pppoe.BngPppoeCapabilitiesGetReply:
			r.APIVersion, r.LcpEchoOffload, r.IPv4, r.IPv6, r.MaxSessions = 1<<16|2, true, true, true, 4096
		case *bng_ipoe.BngIpoeCapabilitiesGetReply:
			r.APIVersion, r.IPv4, r.IPv6, r.AntiSpoof, r.MaxSessions = 1<<16|1, true, true, true, 8192
		case *bng_srg.BngSrgCapabilitiesGetReply:
			r.APIVersion, r.ArpResponder, r.NaResponder, r.RaSender, r.MaxGroups = 1<<16|1, true, true, true, 4096
		case *bng_qos.BngQosCapabilitiesGetReply:
			r.APIVersion, r.Policer, r.MaxPolicers = 1<<16, true, 131072
		case *bng_l2tp.BngL2tpCapabilitiesGetReply:
			// Loaded without bng_punt's redirect: the version is shown
			// and nothing L2TP is advertised; its keepalive watch opens.
			r.APIVersion, r.Lns, r.LcpEchoOffload = 1<<16, true, true
		}
	}}}
	scriptedVPP(t, conn, nil)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8}, map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	// Both plugins answered: IPoE and PPPoE, the smaller session limit,
	// IPv6 because both say so; bng_qos answered but the session plugins
	// predate the policer on their adds, so qos_policer stays off (ADR
	// 0060 point 8).
	adv := d.Capabilities()
	if !adv.GetLcpEchoOffload() || adv.GetMaxSessions() != 4096 || adv.GetPluginVersions()["bng_pppoe"] != "1.2" ||
		adv.GetPluginVersions()["bng_ipoe"] != "1.1" || adv.GetPluginVersions()["bng_srg"] != "1.1" ||
		adv.GetPluginVersions()["bng_qos"] != "1.0" || adv.GetQosPolicer() || adv.GetPluginVersions()["bng_l2tp"] != "1.0" ||
		!adv.GetIpv6() || !adv.GetNdOffload() || len(adv.GetAccessTechnologies()) != 2 ||
		adv.GetAccessTechnologies()[0] != upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE ||
		adv.GetAccessTechnologies()[1] != upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE {
		t.Fatalf("advertised %v", adv)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

// tableVPP is a tableConn Run can tear down.
type tableVPP struct{ *tableConn }

func (tableVPP) Disconnect() {}

// A VPP whose message table holds the vxlan patch's message is read as
// terminating vxlan at the attach (ADR 0091 point 2), and the Hello
// advertises TRANSPORT_VXLAN; the adoption that follows dumps its
// tunnels and the epoch begins.
func TestRunReadsTheVxlanPatch(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := tableVPP{&tableConn{known: []string{"vxlan_tunnel_update"}, fakeConn: fakeConn{reply: func(_, reply api.Message) {
		if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		}
	}}}}
	scriptedVPP(t, conn, nil)
	epochs := make(chan string, 1)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8, OnEpoch: func(id string) { epochs <- id }},
		map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-epochs:
	case err := <-done:
		t.Fatalf("Run ended before the epoch: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no epoch")
	}
	if !d.PuntCapabilities().Vxlan || !slices.Contains(d.Capabilities().GetTransports(), upv1.Transport_TRANSPORT_VXLAN) {
		t.Fatalf("vxlan not taken from the message table: %+v", d.Capabilities().GetTransports())
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

// Liveness: a region file replaced under the attachment ends the
// epoch, and so does an API socket that stopped answering while the
// region stayed; a broken eventfd is its own error.
func TestRunNoticesADeadDataplane(t *testing.T) {
	t.Run("region replaced", func(t *testing.T) {
		t.Parallel()
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := New(slog.Default(), f.config(), map[uint32]string{1: "access0"})
		done := make(chan error, 1)
		go func() { done <- d.Run(context.Background()) }()
		waitFor(t, "attach", func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.att != nil
		})
		os.Remove(f.shmPath)
		os.WriteFile(f.shmPath, make([]byte, 64), 0o600)
		select {
		case err := <-done:
			mustFail(t, err, "vpp restarted")
		case <-time.After(3 * livenessInterval):
			t.Fatal("replaced region went unnoticed")
		}
	})
	t.Run("api socket died", func(t *testing.T) {
		t.Parallel()
		f := newFakePlugin(t, 1, 8, 8, 512)
		conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
			if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
				r.ShmVersion, r.Ready = shmVersion, true
			}
		}}}
		scriptedVPP(t, conn, nil)
		cfg := f.config()
		cfg.APISocket = filepath.Join(t.TempDir(), "api.sock")
		d := New(slog.Default(), cfg, map[uint32]string{1: "access0"})
		done := make(chan error, 1)
		go func() { done <- d.Run(context.Background()) }()
		select {
		case err := <-done:
			mustFail(t, err, "vpp died")
		case <-time.After(3 * livenessInterval):
			t.Fatal("dead api went unnoticed")
		}
	})
	t.Run("eventfd broke", func(t *testing.T) {
		t.Parallel()
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := New(slog.Default(), f.config(), map[uint32]string{1: "access0"})
		done := make(chan error, 1)
		go func() { done <- d.Run(context.Background()) }()
		waitFor(t, "attach", func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.att != nil
		})
		d.mu.Lock()
		d.att.puntEvent.Close()
		d.mu.Unlock()
		select {
		case err := <-done:
			mustFail(t, err, "punt eventfd")
		case <-time.After(2 * livenessInterval):
			t.Fatal("closed eventfd went unnoticed")
		}
	})
}

// A VPP this driver launched and saw end leaves its exit with the
// reaper; the liveness check that finds the API gone says how it ended
// ("signal: aborted" for an os_panic), not only that it died.
func TestRunSaysHowTheLaunchedVPPEnded(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
			r.ShmVersion, r.Ready = shmVersion, true
		}
	}}}
	scriptedVPP(t, conn, nil)
	cfg := f.config()
	cfg.APISocket = filepath.Join(t.TempDir(), "api.sock")
	d := New(slog.Default(), cfg, map[uint32]string{1: "access0"})
	d.vppExit = "signal: aborted"
	done := make(chan error, 1)
	go func() { done <- d.Run(context.Background()) }()
	select {
	case err := <-done:
		mustFail(t, err, "vpp died (signal: aborted)")
	case <-time.After(3 * livenessInterval):
		t.Fatal("dead api went unnoticed")
	}
}

// With bng_l2gw answering at the attach (ADR 0091 point 5) the driver
// holds its capabilities, and the Hello names its version and earns
// L2GW because its trigger reaches bng_punt.
func TestRunQueriesBngL2gw(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bngpunt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		case *bng_l2gw.BngL2gwCapabilitiesGetReply:
			r.APIVersion, r.Punt = 1<<16|2, true
		}
	}}}
	scriptedVPP(t, conn, nil)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8}, map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	if p := d.PuntCapabilities().L2gw; p == nil || *p != (L2gwCapabilities{APIVersion: 1<<16 | 2, Punt: true}) {
		t.Fatalf("bng_l2gw capabilities %+v", p)
	}
	adv := d.Capabilities()
	if adv.GetPluginVersions()["bng_l2gw"] != "1.2" || !slices.Contains(adv.GetAccessTechnologies(), upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW) {
		t.Fatalf("advertised %v", adv)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

// A descriptor is data from another process: one pointing outside the
// region is dropped and counted, never dereferenced.
func TestDescriptorOutsideTheRegionIsRejected(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	d := startDriver(t, f, map[uint32]string{1: "access0"})
	r := f.puntRing(0)
	desc := r.desc(0)
	binary.LittleEndian.PutUint32(desc[0:], uint32(len(f.region)))
	binary.LittleEndian.PutUint16(desc[8:], 64)
	d.mu.Lock()
	att := d.att
	d.mu.Unlock()
	d.handleDescriptor(att, &att.puntRings[0], 0)
	if d.Stats().TranslateFail != 1 {
		t.Fatalf("stats %+v, want one translate failure", d.Stats())
	}
}

func ipv4Payload() []byte {
	p := make([]byte, 28)
	p[0] = 0x45
	copy(p[16:20], []byte{10, 1, 1, 10})
	return p
}

func TestInjectEdges(t *testing.T) {
	t.Run("not attached", func(t *testing.T) {
		d := New(slog.Default(), Config{}, nil)
		mustFail(t, d.Inject(&cpriv1.CpFrame{}), "not attached")
	})
	t.Run("circuit on a port the registry lost", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := startDriver(t, f, map[uint32]string{1: "access0"})
		d.circuits.put(&circuit{ACID: "ac-g", PortName: "ghost", SwIfIndex: 50})
		mustFail(t, d.Inject(&cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}}}), "unresolved")
	})
	t.Run("port without a mac", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := startDriver(t, f, map[uint32]string{1: "access0"})
		frame := &cpriv1.CpFrame{
			Target:    &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}}}},
			ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload(),
		}
		mustFail(t, d.Inject(frame), "no local MAC")
	})
	t.Run("cp originated frame takes the circuit's tags", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := startDriver(t, f, map[uint32]string{1: "access0"})
		d.circuits.addParent(1, "access0", net.HardwareAddr{2, 0xfe, 0, 0, 0, 1})
		d.circuits.put(&circuit{ACID: "ac-q", PortName: "access0", SwIfIndex: 101, OwnsSubif: true, SubID: 100<<12 | 200})
		frame := &cpriv1.CpFrame{Target: &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{AcId: "ac-q"}}, ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload()}
		if err := d.Inject(frame); err != nil {
			t.Fatal(err)
		}
		out := f.readEgress()
		if len(out) != 1 || out[0].SwIfIndex != 1 {
			t.Fatalf("egress %+v", out)
		}
		outer, inner := vlanTags(out[0].Payload)
		if outer != 100 || inner != 200 {
			t.Fatalf("tags %d/%d, want the circuit's 100/200", outer, inner)
		}
	})
	t.Run("egress ring full", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 1, 512)
		d := startDriver(t, f, map[uint32]string{1: "access0"})
		d.circuits.addParent(1, "access0", net.HardwareAddr{2, 0xfe, 0, 0, 0, 1})
		frame := &cpriv1.CpFrame{
			Target:    &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}}}},
			ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload(),
		}
		if err := d.Inject(frame); err != nil {
			t.Fatal(err)
		}
		mustFail(t, d.Inject(frame), "egress ring full")
		if d.Stats().InjectDrops != 1 || d.Stats().Injected != 1 {
			t.Fatalf("stats %+v", d.Stats())
		}
	})
	t.Run("egress signal fails", func(t *testing.T) {
		f := newFakePlugin(t, 1, 8, 8, 512)
		d := startDriver(t, f, map[uint32]string{1: "access0"})
		d.circuits.addParent(1, "access0", net.HardwareAddr{2, 0xfe, 0, 0, 0, 1})
		d.mu.Lock()
		d.att.egressEvent.Close()
		d.mu.Unlock()
		frame := &cpriv1.CpFrame{
			Target:    &cpriv1.CpFrame_Circuit{Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0"}}}},
			ClientMac: "02:00:00:00:00:42", Payload: ipv4Payload(),
		}
		mustFail(t, d.Inject(frame), "signal egress")
	})
}

// The launch stand-ins: a conf path that cannot be written, a binary
// that does not exist, one that exits before its socket appears, and
// one that never opens it.
func TestLaunchVPPFailures(t *testing.T) {
	dir := t.TempDir()
	lc := defaultLaunchConfig()
	lc.RunDir = dir

	os.Mkdir(filepath.Join(dir, "startup.conf"), 0o755)
	d := New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "launch:")
	os.Remove(filepath.Join(dir, "startup.conf"))

	// A punt region there is no room for is refused before any VPP: a
	// container's 64 MB of shared memory holds a VPP of three workers
	// and not of four, its 512 MB in the compose file and the chart one
	// of fifty-nine, and one that cannot be read refuses nothing.
	realRoom := roomFor
	t.Cleanup(func() { roomFor = realRoom })
	for _, c := range []struct {
		room    uint64
		workers uint32
		fits    bool
	}{{64 << 20, 3, true}, {64 << 20, 4, false}, {512 << 20, 59, true}, {512 << 20, 60, false}} {
		roomFor = func(string) (uint64, error) { return c.room, nil }
		if err := checkPuntRegion("/dev/shm/osvbng-punt", c.workers); (err == nil) != c.fits {
			t.Errorf("%d workers in %d MB: %v, want fits %v", c.workers, c.room>>20, err, c.fits)
		}
	}
	// The files a VPP without workers was seen to hold, to the page: the
	// next one fits in exactly what it leaves.
	if got, want := puntRegionBytes(0), uint64(16957632+16916480+139264); got-want >= 4096 {
		t.Errorf("a VPP without workers takes %d bytes, held %d", got, want)
	}
	roomFor = func(string) (uint64, error) { return 64 << 20, nil }
	if err := checkPuntRegion("/dev/shm/osvbng-punt", 8); !errors.Is(err, errPuntRegion) ||
		!strings.Contains(err.Error(), "/dev/shm has room for 64 MB and VPP with 8 workers needs 98 MB") {
		t.Errorf("eight workers in 64 MB: %v, want the region's refusal", err)
	}
	d = New(slog.Default(), Config{Launch: lc}, nil)
	d.desired = &upv1.DataplaneLaunch{Workers: 8}
	mustFail(t, d.launchVPP(), "punt region refused")
	roomFor = realRoom
	if err := checkPuntRegion("/nowhere/osvbng-punt", 8); err != nil {
		t.Errorf("a filesystem that cannot be read: %v", err)
	}
	// What the ended VPP's region and API files hold is room for the
	// next one's.
	old := filepath.Join(dir, "old")
	if err := os.Mkdir(old, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"region", "vpe-api"} {
		if err := os.WriteFile(filepath.Join(old, name), make([]byte, 32<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	with, err := roomFor(filepath.Join(old, "region"))
	if err != nil {
		t.Fatal(err)
	}
	without, _ := roomFor(filepath.Join(dir, "no-region"))
	// Others write to this filesystem too, so the two free figures are
	// not quite one instant's.
	if with < without+(48<<20) {
		t.Errorf("room %d with 64 MB of an ended VPP's files in place, %d without", with, without)
	}
	os.RemoveAll(old)

	lc.Binary = filepath.Join(dir, "no-such-vpp")
	d = New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "launch "+lc.Binary)

	lc.Binary = "/bin/true"
	d = New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "exited before its api socket")

	stuck := filepath.Join(dir, "stuck-vpp")
	os.WriteFile(stuck, []byte("#!/bin/sh\nsleep 5\n"), 0o755)
	prev := launchTimeout
	launchTimeout = 300 * time.Millisecond
	t.Cleanup(func() { launchTimeout = prev })
	lc.Binary = stuck
	d = New(slog.Default(), Config{Launch: lc}, nil)
	mustFail(t, d.launchVPP(), "never appeared")
	if !strings.Contains(readFile(t, filepath.Join(dir, "startup.conf")), "socket-name "+dir+"/api.sock") {
		t.Fatal("rendered conf not written where the launch reads it")
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
