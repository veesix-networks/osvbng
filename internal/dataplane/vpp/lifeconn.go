// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"

	"go.fd.io/govpp/api"
)

// lifeConn is a connection whose calls end when it does. govpp's own
// do not: a call waiting for its reply when the connection is closed
// waits on until its own context ends, and the driver's calls bound
// themselves by applyTimeout and nothing else. An agent told to stop
// during a counter read therefore took five seconds to stop, longer
// than the CP waits for a restarted agent, and the resilience group
// moved to the other member for no reason (osvbng #871).
//
// life ends just before the connection is closed. An event watch is
// not a call and keeps the context it was given.
type lifeConn struct {
	api.Connection
	life context.Context
}

func (c lifeConn) Invoke(ctx context.Context, req, reply api.Message) error {
	return c.Connection.Invoke(c.bound(ctx), req, reply)
}

func (c lifeConn) NewStream(ctx context.Context, options ...api.StreamOption) (api.Stream, error) {
	return c.Connection.NewStream(c.bound(ctx), options...)
}

// bound is ctx, ended by the connection's life as well. The hold on
// life goes with ctx, which every caller cancels when its call is
// over: a stream has no other end that all of its error paths reach.
func (c lifeConn) bound(ctx context.Context) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	release := context.AfterFunc(c.life, cancel)
	context.AfterFunc(ctx, func() { release() })
	return ctx
}
