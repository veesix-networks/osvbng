// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
)

// stoppingConn is a VPP that stops answering once silent is set: a call
// waits for its reply until its context ends, which is all govpp does
// for one too, whether or not the connection is still open.
type stoppingConn struct {
	*disconnectable
	silent  func() bool
	waiting chan struct{}
}

func (c *stoppingConn) Invoke(ctx context.Context, req, reply api.Message) error {
	if !c.silent() {
		return c.disconnectable.Invoke(ctx, req, reply)
	}
	c.waiting <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

func (c *stoppingConn) NewStream(ctx context.Context, options ...api.StreamOption) (api.Stream, error) {
	s, err := c.disconnectable.NewStream(ctx, options...)
	if err != nil || !c.silent() {
		return s, err
	}
	return &silentStream{Stream: s, ctx: ctx, waiting: c.waiting}, nil
}

type silentStream struct {
	api.Stream
	ctx     context.Context
	waiting chan struct{}
}

func (s *silentStream) RecvMsg() (api.Message, error) {
	s.waiting <- struct{}{}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

// osvbng #871: an agent told to stop stops at once, with a counter
// read and a single request both waiting on VPP. Neither has a context
// of the agent's, only applyTimeout's, and a restarted agent has less
// than that to come back before its group moves.
func TestStopEndsTheCallsInFlight(t *testing.T) {
	f := newFakePlugin(t, 1, 8, 8, 512)
	silent := make(chan struct{})
	conn := &stoppingConn{
		disconnectable: &disconnectable{fakeConn: &fakeConn{reply: func(_, reply api.Message) {
			if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
				r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = shmVersion, true, f.shmPath, f.socketPath
			}
		}}},
		silent: func() bool {
			select {
			case <-silent:
				return true
			default:
				return false
			}
		},
		waiting: make(chan struct{}, 2),
	}
	scriptedVPP(t, conn, nil)
	d := New(slog.Default(), Config{APISocket: "/run/vpp/api.sock", PuntQueue: 8}, map[uint32]string{1: "access0"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	var client apiClient
	waitFor(t, "attach", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		client = d.client
		return d.att != nil && !d.adopting
	})
	d.circuits.putSession(&ipoeSess{ID: "s1", Index: 1, SwIfIndex: 1, IPv4: "10.1.1.10"})
	close(silent)

	ended := make(chan string, 2)
	go func() {
		if got := d.SessionCounters([][2]string{{"ipoe_session", "s1"}}); len(got) != 0 {
			ended <- "a read VPP never answered reported counters"
			return
		}
		ended <- ""
	}()
	go func() {
		call, end := context.WithTimeout(context.Background(), applyTimeout)
		defer end()
		_, err := bng_ipoe.NewServiceClient(client.(*govppClient).conn).BngIpoeCapabilitiesGet(call, &bng_ipoe.BngIpoeCapabilitiesGet{})
		if !errors.Is(err, context.Canceled) {
			ended <- "the request ended with " + err.Error()
			return
		}
		ended <- ""
	}()
	<-conn.waiting
	<-conn.waiting

	stopped := time.Now()
	cancel()
	for range 2 {
		if msg := <-ended; msg != "" {
			t.Fatal(msg)
		}
	}
	if took := time.Since(stopped); took > applyTimeout/5 {
		t.Fatalf("the calls in flight ended %s after the stop", took)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the cancellation", err)
	}
	if !conn.disconnected {
		t.Fatal("api connection left open")
	}
}
