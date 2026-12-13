// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"

	"github.com/veesix-networks/osvbng/internal/contract"
)

// ReconnectCap bounds the connection's own retry while the CP is away:
// the first attempt a second after a failure (ADR 0010: the agents
// retry every second), then grpc's growth, never longer than this
// between attempts. grpc's default cap is 120 s, which is longer than
// the CP's takeover and the labs' fault window together.
const ReconnectCap = 4 * time.Second

// Dial opens a client connection to the CP at one of the addresses,
// comma separated and tried in order (ADR 0055 point 7, CPT-17): the
// replica that leads is the one that listens, so a refused connection
// is the next address at once, and a connection that drops goes back
// to the first. A manual resolver hands the list to pick_first, which
// is what gives the order; the cluster's one Service name is a list
// of one.
//
// A stream opened on the connection waits for it to connect rather
// than failing at once (WaitForReady), so the moment the CP is back
// is the moment the agent is on it: tests/12 found a CP stopped for
// 13 s re-associated 31 s after the stop, past the lab's 20 s fault
// window, because Retry's fail-fast attempt at 15 s landed inside the
// connection's own backoff and its next was 16 s later. With the wait
// the attempt in flight is the one that lands, and the connection's
// cap bounds how late it can be. Retry's backoff then paces streams
// the CP refused or ended, not a CP that is away.
//
// A CP whose host died says nothing, so the connection carries the
// contract's keepalive: it is closed when the CP stops answering, and
// the next address is tried like any dropped connection's.
func Dial(addresses string) (*grpc.ClientConn, error) {
	var addrs []resolver.Address
	for _, a := range strings.Split(addresses, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			return nil, errors.New("an empty CP address in the list")
		}
		addrs = append(addrs, resolver.Address{Addr: a})
	}
	r := manual.NewBuilderWithScheme("osvbng-cp")
	r.InitialState(resolver.State{Addresses: addrs})
	bo := backoff.DefaultConfig
	bo.BaseDelay, bo.MaxDelay = time.Second, ReconnectCap
	conn, err := grpc.NewClient("osvbng-cp:///cp",
		grpc.WithResolvers(r),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig":[{"pick_first":{}}]}`),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: bo, MinConnectTimeout: 5 * time.Second}),
		grpc.WithKeepaliveParams(contract.Keepalive),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil { // covskip: the target and the service config are fixed strings NewClient accepts, and the addresses are opaque to it until the first RPC
		return nil, fmt.Errorf("dial %s: %w", addresses, err)
	}
	return conn, nil
}
