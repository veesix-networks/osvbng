// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/openconfig/goyang/pkg/yang"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The Action RPC of the mi service (ADR 0044 point 8; design/
// operational-state.md "The Action RPC on the mi service"): one
// rfc7950 action invoked on the node its path names, in the context of
// the operational state (rfc8342 6.2), under gNMI's credentials and
// TLS, audit-logged on every path out (OS-33). The frontend owns the
// steps that are the same for every action (authenticate, resolve,
// the node's existence, the input's types, the output's names and the
// audit line) and the handler owns the act.

// ActionSource is the config component's side: the action a keyed
// path names and the handler that serves it.
type ActionSource interface {
	Action(p config.Path) (node config.Path, action *yang.Entry, h config.ActionHandler, err error)
}

// actionTimeout bounds one action: an ending through the routine
// takes the key's lock and a few journal writes, an announce a send on
// the stream; nothing here waits on a server.
const actionTimeout = 30 * time.Second

// Action implements osvbng.mi.v1.ManagementService.
func (s *Server) Action(ctx context.Context, req *miv1.ActionRequest) (*miv1.ActionResponse, error) {
	principal, err := s.authenticate(ctx, "Action")
	if err != nil {
		return nil, err
	}
	resp, err := s.action(ctx, principal, req)
	// The audit line (OS-33): who, through what, on what, with what
	// result, for the refusal as for the success.
	attrs := []any{"principal", principal, "frontend", "mi", "target", req.GetPath()}
	if in := req.GetInput(); in != "" {
		attrs = append(attrs, "input", in)
	}
	if err != nil {
		s.log.Warn("action refused", append(attrs, "outcome", err.Error())...)
		return nil, err
	}
	s.log.Info("action", append(attrs, "outcome", resp.GetOutput())...)
	return resp, nil
}

func (s *Server) action(ctx context.Context, principal string, req *miv1.ActionRequest) (*miv1.ActionResponse, error) {
	if s.actions == nil {
		return nil, status.Error(codes.Unimplemented, "actions are not served by this instance")
	}
	p, err := config.ParsePath(req.GetPath())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	node, action, h, err := s.actions.Action(p)
	switch {
	case errors.Is(err, config.ErrNoHandler):
		return nil, status.Errorf(codes.Unimplemented, "%v", err)
	case err != nil:
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// rfc8342 6.2: the node MUST exist in the operational state. The
	// assembly a Get of type ALL makes is the operational state: a
	// subscriber entry exists when the pipeline holds its record, a
	// circuit or a group when running holds it.
	tree, err := s.assemble(ctx, true, []config.Path{node})
	if err != nil { // covskip: the path resolved against the schema above
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if _, err := tree.Get(node); err != nil {
		return nil, status.Errorf(codes.NotFound, "%s does not exist in the operational state (rfc8342 6.2)", node)
	}
	in := map[string]any{}
	if raw := req.GetInput(); raw != "" {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&in); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "input is not a JSON object: %v", err)
		}
	}
	input, err := tree.Schema().ActionInput(action, in)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	actx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	out, err := h.Invoke(actx, config.ActionCall{Path: p, Input: input, Principal: principal})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	checked, err := tree.Schema().ActionOutput(action, out)
	if err != nil { // covskip: a handler's output is fixed by its code and proven by its test against the schema
		return nil, status.Errorf(codes.Internal, "handler output: %v", err)
	}
	encoded, err := json.Marshal(tree.Schema().EncodeActionOutput(action, checked, true))
	if err != nil { // covskip: plain strings, numbers and booleans always marshal
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &miv1.ActionResponse{Output: string(encoded)}, nil
}
