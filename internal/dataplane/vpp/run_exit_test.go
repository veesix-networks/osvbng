// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/memclnt"
)

// attachedTo runs a driver against a scripted VPP whose control ping
// names pid as its process, and returns once it is attached. The
// plugins answer with BFD on IPoE sessions and the neighbour probe, so
// the attachment opens both watches.
func attachedTo(t *testing.T, ctx context.Context, pid int, before func(*Driver)) (*Driver, chan error) {
	t.Helper()
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *bngpunt.BngPuntCapabilitiesGetReply:
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
		case *memclnt.ControlPingReply:
			r.VpePID = uint32(pid)
		case *bng_ipoe.BngIpoeCapabilitiesGetReply:
			r.APIVersion, r.IPv4, r.Bfd, r.GroupGate, r.MaxSessions = 1<<16|10, true, true, true, 8192
		case *bng_srg.BngSrgCapabilitiesGetReply:
			r.APIVersion, r.RaSender, r.NdProbe, r.MaxGroups = 1<<16|9, true, true, 4096
		}
	}}}
	scriptedVPP(t, conn, nil)
	// A driver that launches its VPP learns the process it attached to
	// (learnPID). The run directory's socket answers, so this life is
	// attached to and nothing is launched.
	lc := defaultLaunchConfig()
	lc.RunDir = t.TempDir()
	lis, err := net.Listen("unix", filepath.Join(lc.RunDir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lis.Close() })
	d := New(slog.Default(), Config{LaunchVPP: true, Launch: lc, APISocket: filepath.Join(lc.RunDir, "api.sock"), PuntQueue: 8}, map[uint32]string{1: "access0"})
	if before != nil {
		before(d)
	}
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.att != nil
	})
	return d, done
}

// Rule 15 (DRI-3): the attached VPP's exit ends the attachment the
// moment the kernel knows of it, with no wait for the liveness check.
// A VPP this agent launched is reaped first, so Run says how it ended,
// and an attachment that ends by its context leaves the watch with it.
func TestTheAttachedVPPsExitEndsTheAttachmentAtOnce(t *testing.T) {
	vpp := exec.Command("sleep", "60")
	if err := vpp.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	d, done := attachedTo(t, context.Background(), vpp.Process.Pid, func(d *Driver) {
		d.reapedPID, d.reaped, d.vppExit = vpp.Process.Pid, reaped, "signal: killed"
	})
	if !d.ipoeBfd() || !d.PuntCapabilities().Srg.NdProbe {
		t.Fatalf("the plugins' answers: %+v", d.PuntCapabilities())
	}
	began := time.Now()
	vpp.Process.Kill()
	go func() {
		vpp.Wait()
		close(reaped)
	}()
	select {
	case err := <-done:
		mustFail(t, err, "vpp died (signal: killed)")
	case <-time.After(livenessInterval):
		t.Fatal("the exit waited for the liveness check")
	}
	if took := time.Since(began); took > livenessInterval/2 {
		t.Fatalf("the exit ended the attachment after %s", took)
	}

	// The attachment ends first: the watch of a VPP that runs on goes
	// with it.
	vpp = exec.Command("sleep", "60")
	if err := vpp.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vpp.Process.Kill(); vpp.Wait() })
	ctx, cancel := context.WithCancel(context.Background())
	_, done = attachedTo(t, ctx, vpp.Process.Pid, nil)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

// ADR 0111: a VPP whose lacp plugin does not answer is attached to all
// the same, with no aggregation advertised.
func TestAVPPWithoutLacpIsAttachedWithoutAggregation(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	conn := &disconnectable{fakeConn: &fakeConn{streamErr: errVPP, reply: func(_, reply api.Message) {
		if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
			r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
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
	if d.PuntCapabilities().Aggregation || d.Capabilities().GetPortAggregation() {
		t.Fatal("aggregation advertised with no lacp plugin")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}
