// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The reverse function as an operator's action (rfc7422 2: "the CGN
// SHOULD provide a method for administrators to test both mapping
// functions"; CGN-69; ADR 0062 point 2): nat/reverse over gNMI and
// NETCONF through the mi service's Action RPC, as the circuit's
// clear-sessions is (ADR 0044 point 8), and `osvbng nat reverse` on the
// CLI. The forward function is the allocation itself, read in the
// subscriber's state; its inverse is TestReverseInvertsForward.

var reversePath = config.MustParsePath("/nat/reverse")

// ReverseAction serves nat/reverse from the allocator's running
// generation and live mappings.
func (a *Allocator) ReverseAction() config.ActionHandler { return reverseAction{a: a} }

type reverseAction struct{ a *Allocator }

func (reverseAction) Action() config.Path { return reversePath }

func (h reverseAction) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	addrText, _ := call.Input["outside-address"].(string)
	portText, _ := call.Input["port"].(string)
	addr, err := netip.ParseAddr(addrText)
	if err != nil || !addr.Is4() {
		return nil, status.Errorf(codes.InvalidArgument, "outside-address %q is not an IPv4 address", addrText)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return nil, status.Errorf(codes.InvalidArgument, "port %q is not a port", portText)
	}
	ans := h.a.Reverse(addr, port)
	h.a.log.Info("nat reverse", "principal", call.Principal, "outside", addr.String(), "port", port, "pool", ans.Pool,
		"allocation", ans.Allocation, "network-instance", ans.NetworkInstance, "inside", ans.InsideAddress, "session", ans.SessionID, "reason", ans.Reason)
	out := map[string]any{"allocation": ans.Allocation}
	set := func(name, v string) {
		if v != "" {
			out[name] = v
		}
	}
	set("pool", ans.Pool)
	set("inside-address", ans.InsideAddress)
	set("session-id", ans.SessionID)
	set("circuit", ans.Circuit)
	set("reason", ans.Reason)
	if ans.InsideAddress != "" {
		out["network-instance"] = orDefaultName(ans.NetworkInstance)
	}
	if ans.Allocation == "" { // covskip: Reverse always sets the allocation
		return nil, fmt.Errorf("reverse answered nothing")
	}
	return out, nil
}
