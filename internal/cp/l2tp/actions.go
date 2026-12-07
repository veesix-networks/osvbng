// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The tunnel's clear action (ADR 0075 point 13; design/l2tp.md row
// C14, "Admin Tunnel Close"): the tunnel sends one StopCCN, which ends
// every session on it with no CDN per session (rfc2661 5.7, row S19),
// each through the one teardown routine as the tunnel reports it. The
// answer is how many sessions the tunnel held when it was cleared.

// ClearAction serves l2tp/tunnels/tunnel[id]/clear.
func (c *Component) ClearAction() config.ActionHandler { return clearAction{c} }

type clearAction struct{ c *Component }

func (clearAction) Action() config.Path {
	return config.MustParsePath("/subscriber-management/l2tp/tunnels/tunnel/clear")
}

func (a clearAction) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	id := call.Path[3].Keys["id"]
	a.c.mu.Lock()
	ht := a.c.tunnels[id]
	a.c.mu.Unlock()
	// A tunnel that went between the lookup and the clear is as gone as
	// one that was never there (rfc8342 6.2: the node existed a moment
	// ago).
	if ht != nil {
		if ended, ok := ht.t.clear(); ok {
			a.c.log.Info("l2tp: tunnel cleared by the operator", "tunnel", id, "principal", call.Principal, "sessions", ended)
			return map[string]any{"sessions-ended": uint32(ended)}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "no l2tp tunnel %s", id)
}
