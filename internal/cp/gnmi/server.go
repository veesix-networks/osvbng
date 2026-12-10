// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gnmi is the gNMI frontend of the configuration datastore and
// of the operational state its components provide (ADR 0019, ADR 0006,
// ADR 0044): Capabilities, Get, Set and Subscribe over the openconfig
// gNMI service, each behavior cited to the gNMI specification section
// and ledger row it implements (context/research/config-datastore.md,
// context/research/operational-state.md). It is a frontend and holds
// no state of its own beyond open subscriptions: every Set is one
// datastore transaction (gNMI 3.4.3, CFG-17), every Get reads running
// and assembles the state the request covers from the components'
// providers at that moment, every Subscribe watches commits and the
// owners' state.changed events.
//
// Resilience contract (rule 10): nothing here survives or needs to;
// a client reconnects to whichever CP replica serves and sees the
// same running tree from the shared persistence and the state that
// replica's components hold.
package gnmi

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/subscription"
)

// gNMIVersion is the service version the gnmi.proto this server was
// generated from declares (openconfig/gnmi v0.14.1), reported by
// Capabilities (CFG-8).
const gNMIVersion = "0.10.0"

// Options for New.
type Options struct {
	// Target is this instance's name for the path target field
	// (gNMI 2.2.2.1, CFG-35): requests naming another target are
	// refused so a misrouted controller request fails loudly.
	// It is read per request because the name is configuration
	// (system/name, reconciled by the system component), not a flag;
	// nil accepts only the empty target.
	Target func() string
	Auth   Authenticator
	// Bus delivers config.committed, which drives ON_CHANGE
	// subscriptions; nil disables them (tests of Get and Set).
	Bus bus.Bus
	// SampleFloor is the lowest sample interval the target supports
	// (CFG-30: interval 0 asks for it). Default one second.
	SampleFloor time.Duration
	// Show answers Gets on the ShowOrigin (show.go); nil refuses them.
	Show ShowFunc
	// State assembles the operational state under a set of prefixes
	// (the config component, ADR 0044 point 1); nil serves no state,
	// so every config false path reads absent.
	State StateSource
	// Actions resolves the mi service's Action RPC onto the schema's
	// actions and their handlers (action.go; the config component);
	// nil refuses every action with Unimplemented.
	Actions ActionSource
}

// StateSource is the config component's assembly: the state under
// every prefix, re-exports and providers, into base (nil for state
// alone, a clone of running for both).
type StateSource interface {
	State(ctx context.Context, base *config.Tree, prefixes []config.Path) (*config.Tree, error)
}

// Server implements gnmi.GNMIServer over one datastore.
type Server struct {
	gpb.UnimplementedGNMIServer
	miv1.UnimplementedManagementServiceServer
	log    *slog.Logger
	ds     *config.Datastore
	target func() string
	auth   Authenticator
	floor  time.Duration
	// showFloor is showFloor (show.go); a field so tests sample faster.
	showFloor time.Duration
	hub       *subscription.Hub
	show      ShowFunc
	state     StateSource
	actions   ActionSource
	// candMu serializes the candidate edits of the mi service
	// (transaction.go): the datastore hands out a candidate's tree.
	candMu sync.Mutex
}

// authenticate is the one path every RPC's credentials take: the
// authenticator's verdict, and on a refusal the audit line (GL-22)
// naming the username attempted and the peer, never the password or
// the token.
func (s *Server) authenticate(ctx context.Context, rpc string) (string, error) {
	principal, err := s.auth.Authenticate(ctx)
	if err != nil {
		md, _ := metadata.FromIncomingContext(ctx)
		attrs := []any{"rpc", rpc, "outcome", err.Error()}
		if user := first(md, "username"); user != "" {
			attrs = append(attrs, "username", user)
		}
		if first(md, "authorization") != "" {
			attrs = append(attrs, "token", "present")
		}
		if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
			attrs = append(attrs, "peer", p.Addr.String())
		}
		s.log.Warn("gnmi refused", attrs...)
		return "", err
	}
	return principal, nil
}

func New(log *slog.Logger, ds *config.Datastore, opts Options) *Server {
	s := &Server{log: log, ds: ds, target: opts.Target, auth: opts.Auth, floor: opts.SampleFloor, showFloor: showFloor, show: opts.Show, state: opts.State, actions: opts.Actions}
	if s.auth == nil {
		s.auth = NoAuth{Principal: "anonymous"}
	}
	if s.target == nil {
		s.target = func() string { return "" }
	}
	if s.floor <= 0 {
		s.floor = time.Second
	}
	s.hub = subscription.NewHub(log, opts.Bus)
	return s
}

// assemble is the frontend's one read of state: running (when with
// configuration) plus the state under the prefixes, as of now.
func (s *Server) assemble(ctx context.Context, withConfig bool, prefixes []config.Path) (*config.Tree, error) {
	var base *config.Tree
	if withConfig {
		base, _ = s.ds.Running()
	}
	if s.state == nil {
		if base == nil {
			base = config.NewTree(s.ds.Schema())
		}
		return base, nil
	}
	return s.state.State(ctx, base, prefixes)
}

// Register attaches the gNMI service and the mi service (action.go) to
// a gRPC server: one listener, one set of credentials (ADR 0019).
func (s *Server) Register(g *grpc.Server) {
	gpb.RegisterGNMIServer(g, s)
	miv1.RegisterManagementServiceServer(g, s)
}

// Close stops watching commits.
func (s *Server) Close() { s.hub.Close() }

func (s *Server) checkTarget(paths ...*gpb.Path) error {
	own := s.target()
	for _, p := range paths {
		if p != nil && p.Target != "" && p.Target != own {
			return status.Errorf(codes.InvalidArgument, "target %q is not this instance (%q)", p.Target, own)
		}
	}
	return nil
}

// Capabilities reports the loaded modules with revisions, the two
// JSON encodings, and the service version (gNMI 3.2.2, CFG-8).
func (s *Server) Capabilities(ctx context.Context, _ *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	if _, err := s.authenticate(ctx, "Capabilities"); err != nil {
		return nil, err
	}
	resp := &gpb.CapabilityResponse{
		SupportedEncodings: []gpb.Encoding{gpb.Encoding_JSON, gpb.Encoding_JSON_IETF},
		GNMIVersion:        gNMIVersion,
	}
	for _, m := range s.ds.Schema().Modules() {
		resp.SupportedModels = append(resp.SupportedModels, &gpb.ModelData{
			Name: m.Name, Organization: m.Organization, Version: m.Revision,
		})
	}
	return resp, nil
}

// Get serializes each requested path (gNMI 3.3): one Notification per
// path, never collapsed (CFG-11); the type filter of 3.3.1 (CFG-12,
// OS-18): CONFIG from running, STATE and OPERATIONAL from the state
// the components provide at this moment (OS-1), ALL from running with
// that state filled in; defaults in use are reported (3.3.4); errors
// per the behavior table (CFG-13).
func (s *Server) Get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	if _, err := s.authenticate(ctx, "Get"); err != nil {
		return nil, err
	}
	if err := s.checkTarget(append([]*gpb.Path{req.Prefix}, req.Path...)...); err != nil {
		return nil, err
	}
	ietf, err := encodingOK(req.Encoding)
	if err != nil {
		return nil, err
	}
	if len(req.Path) > 0 && isShow(req.Prefix, req.Path[0]) {
		return s.getShows(ctx, req, ietf)
	}
	var paths []config.Path
	for _, gp := range req.Path {
		p, err := toPath(req.Prefix, gp)
		if err != nil {
			return nil, err
		}
		if _, err := s.ds.Schema().Resolve(p); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		paths = append(paths, p)
	}
	var tree *config.Tree
	switch req.Type {
	case gpb.GetRequest_CONFIG:
		tree, _ = s.ds.Running()
	case gpb.GetRequest_STATE, gpb.GetRequest_OPERATIONAL:
		if tree, err = s.assemble(ctx, false, paths); err != nil { // covskip: every path resolved above
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	default:
		if tree, err = s.assemble(ctx, true, paths); err != nil { // covskip: every path resolved above
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	}
	now := time.Now().UnixNano()
	resp := &gpb.GetResponse{}
	for i, gp := range req.Path {
		p := paths[i]
		e, _ := tree.Schema().Resolve(p)
		if req.Type == gpb.GetRequest_CONFIG && e != nil && !tree.Schema().IsConfig(e) {
			// Nothing of type CONFIG under a config false path.
			return &gpb.GetResponse{}, nil
		}
		var tv *gpb.TypedValue
		var val any
		switch req.Type {
		case gpb.GetRequest_STATE:
			val, err = tree.EncodeStateJSON(p, ietf, false)
		case gpb.GetRequest_OPERATIONAL:
			val, err = tree.EncodeStateJSON(p, ietf, true)
		default:
			val, err = tree.EncodeJSON(p, ietf, true)
		}
		switch {
		case err == nil:
			if tv, err = typedValue(val, ietf); err != nil { // covskip: a value the tree encoded always marshals back to JSON
				return nil, status.Errorf(codes.Internal, "%v", err)
			}
		case errors.Is(err, config.ErrNoNode):
			// gNMI 3.3.1: a leaf that is unset but has a schema
			// default is returned as if it were set (CFG-11); a
			// state node nothing provides is absent (OS-19).
			u, ok := defaultUpdate(tree, p, ietf)
			if !ok || req.Type == gpb.GetRequest_STATE || req.Type == gpb.GetRequest_OPERATIONAL {
				return nil, status.Errorf(codes.NotFound, "%s has no value", p)
			}
			tv = u.Val
		default: // covskip: the path resolved against the schema above, so the encoders can only report an absent node
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		// A path at or under a counters block is stamped with the
		// block's collection time (notify.go, OS-10).
		ts := now
		if at, _, ok := collectedAt(tree, p); ok {
			ts = at
		}
		resp.Notification = append(resp.Notification, &gpb.Notification{
			Timestamp: ts,
			Prefix:    req.Prefix,
			Update:    []*gpb.Update{{Path: gp, Val: tv}},
		})
	}
	return resp, nil
}

// setOptions is what the SetRequest's extensions asked for.
type setOptions struct {
	acknowledge []config.Impact
	message     string
	commit      *gnmi_ext.Commit
}

func parseExtensions(exts []*gnmi_ext.Extension) (setOptions, error) {
	var o setOptions
	for _, ext := range exts {
		switch e := ext.Ext.(type) {
		case *gnmi_ext.Extension_Commit:
			if o.commit != nil {
				return o, status.Error(codes.InvalidArgument, "more than one commit extension")
			}
			o.commit = e.Commit
		case *gnmi_ext.Extension_RegisteredExt:
			if e.RegisteredExt.Id != gnmi_ext.ExtensionID_EID_EXPERIMENTAL {
				continue
			}
			var so miv1.SetOptions
			if err := proto.Unmarshal(e.RegisteredExt.Msg, &so); err != nil {
				return o, status.Errorf(codes.InvalidArgument, "SetOptions extension: %v", err)
			}
			for _, name := range so.AcknowledgeImpact {
				imp, ok := config.ParseImpact(name)
				if !ok {
					return o, status.Errorf(codes.InvalidArgument, "unknown impact class %q", name)
				}
				o.acknowledge = append(o.acknowledge, imp)
			}
			o.message = so.Message
		}
	}
	return o, nil
}

// Set applies one transaction (gNMI 3.4): delete, then replace, then
// update, in message order (CFG-14); an empty request is not an error
// (CFG-15); one UpdateResult per operation in order (CFG-16); all or
// nothing (CFG-17, CFG-18); errors per 3.4.7 (CFG-24, CFG-25); the
// commit-confirmed extension per its specification; the impact
// acknowledgement per ADR 0022 (CFG-45).
func (s *Server) Set(ctx context.Context, req *gpb.SetRequest) (*gpb.SetResponse, error) {
	principal, err := s.authenticate(ctx, "Set")
	if err != nil {
		return nil, err
	}
	paths := []*gpb.Path{req.Prefix}
	paths = append(paths, req.Delete...)
	for _, u := range req.Replace {
		paths = append(paths, u.Path)
	}
	for _, u := range req.Update {
		paths = append(paths, u.Path)
	}
	if err := s.checkTarget(paths...); err != nil {
		return nil, err
	}
	if len(req.UnionReplace) > 0 {
		return nil, status.Error(codes.Unimplemented, "union_replace is not supported")
	}
	opts, err := parseExtensions(req.Extension)
	if err != nil {
		return nil, err
	}
	nops := len(req.Delete) + len(req.Replace) + len(req.Update)

	// Commit-confirmed extension actions other than commit carry no
	// operations: the specification says a commit cannot be amended.
	if opts.commit != nil {
		if opts.commit.Id == "" {
			return nil, status.Error(codes.InvalidArgument, "commit extension without an id")
		}
		switch a := opts.commit.Action.(type) {
		case *gnmi_ext.Commit_Confirm, *gnmi_ext.Commit_Cancel, *gnmi_ext.Commit_SetRollbackDuration:
			if nops > 0 {
				return nil, status.Error(codes.InvalidArgument, "confirm, cancel and set-rollback-duration take no operations")
			}
			return s.commitAction(opts.commit, a)
		case *gnmi_ext.Commit_Commit:
			if _, _, pending := s.ds.Pending(); pending {
				return nil, status.Error(codes.FailedPrecondition, "a confirmed commit is already pending (gnmi-commit-confirmed 3.2.1)")
			}
		default:
			return nil, status.Error(codes.InvalidArgument, "commit extension without an action")
		}
	} else if _, _, pending := s.ds.Pending(); pending && nops > 0 {
		return nil, status.Error(codes.FailedPrecondition, "a confirmed commit is pending; confirm or cancel it first (gnmi-commit-confirmed 3.2.1)")
	}

	resp := &gpb.SetResponse{Prefix: req.Prefix, Timestamp: time.Now().UnixNano()}
	if nops == 0 {
		return resp, nil
	}
	results := make([]*gpb.UpdateResult, 0, nops)
	for _, p := range req.Delete {
		results = append(results, &gpb.UpdateResult{Path: p, Op: gpb.UpdateResult_DELETE})
	}
	for _, u := range req.Replace {
		results = append(results, &gpb.UpdateResult{Path: u.Path, Op: gpb.UpdateResult_REPLACE})
	}
	for _, u := range req.Update {
		results = append(results, &gpb.UpdateResult{Path: u.Path, Op: gpb.UpdateResult_UPDATE})
	}
	resp.Response = results

	creq := config.CommitRequest{Principal: principal, Frontend: "gnmi", Message: opts.message, Acknowledge: opts.acknowledge}
	if opts.commit != nil {
		creq.Confirmed = true
		creq.ConfirmToken = opts.commit.Id
		if d := opts.commit.GetCommit().GetRollbackDuration(); d != nil {
			creq.Timeout = d.AsDuration()
		}
	}
	failedOp := -1
	_, err = s.ds.Transaction(creq, func(tree *config.Tree) error {
		i := 0
		for _, p := range req.Delete {
			cp, err := toPath(req.Prefix, p)
			if err == nil {
				err = tree.Delete(cp)
			}
			if err != nil {
				failedOp = i
				return opError(err, true)
			}
			i++
		}
		for _, u := range req.Replace {
			cp, err := toPath(req.Prefix, u.Path)
			if err == nil {
				err = applyUpdate(tree, cp, u.Val, true)
			}
			if err != nil {
				failedOp = i
				return opError(err, false)
			}
			i++
		}
		for _, u := range req.Update {
			cp, err := toPath(req.Prefix, u.Path)
			if err == nil {
				err = applyUpdate(tree, cp, u.Val, false)
			}
			if err != nil {
				failedOp = i
				return opError(err, false)
			}
			i++
		}
		return nil
	})
	if err != nil {
		return s.setFailure(resp, failedOp, err)
	}
	return resp, nil
}

// opError maps a tree error onto the gNMI 3.4.7 codes (CFG-25): an
// unparseable or unknown path is InvalidArgument for a delete and
// NotFound for an update or replace; a bad value is InvalidArgument.
func opError(err error, isDelete bool) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, config.ErrNoSchemaNode) {
		if isDelete {
			return status.Errorf(codes.InvalidArgument, "%v", err)
		}
		return status.Errorf(codes.NotFound, "%v", err)
	}
	return status.Errorf(codes.InvalidArgument, "%v", err)
}

// setFailure fills the per-operation results (CFG-24: the failing
// operation carries its error, the others Aborted) and returns the
// overall status: Aborted for a failed operation or a conflict,
// FailedPrecondition for unacknowledged impact, InvalidArgument for a
// configuration the schema or a verifier rejects.
func (s *Server) setFailure(resp *gpb.SetResponse, failedOp int, err error) (*gpb.SetResponse, error) {
	var impact *config.ErrImpact
	var locked *config.ErrLocked
	switch {
	case errors.As(err, &impact):
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.As(err, &locked):
		// Another frontend's session holds the running lock (RFC 6241
		// 7.5; ADR 0061 point 3): the Set waits for its unlock.
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.Is(err, config.ErrInvalid):
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	case errors.Is(err, config.ErrConflict):
		return nil, status.Errorf(codes.Aborted, "%v", err)
	}
	st, _ := status.FromError(err)
	for i, r := range resp.Response {
		if i == failedOp {
			r.Message = &gpb.Error{Code: uint32(st.Code()), Message: st.Message()}
		} else {
			r.Message = &gpb.Error{Code: uint32(codes.Aborted), Message: "transaction aborted"}
		}
	}
	return nil, status.Errorf(codes.Aborted, "operation %d failed: %s: %s", failedOp, st.Code(), st.Message())
}

func (s *Server) commitAction(c *gnmi_ext.Commit, action any) (*gpb.SetResponse, error) {
	var err error
	switch a := action.(type) {
	case *gnmi_ext.Commit_Confirm:
		err = s.ds.Confirm(c.Id)
	case *gnmi_ext.Commit_Cancel:
		_, err = s.ds.CancelCommit(c.Id)
	case *gnmi_ext.Commit_SetRollbackDuration:
		d := a.SetRollbackDuration.GetRollbackDuration()
		if d == nil || d.AsDuration() <= 0 {
			return nil, status.Error(codes.InvalidArgument, "rollback duration must be greater than zero (gnmi-commit-confirmed 3.2.4)")
		}
		err = s.ds.SetTimeout(c.Id, d.AsDuration())
	}
	switch {
	case err == nil:
		return &gpb.SetResponse{Timestamp: time.Now().UnixNano()}, nil
	case errors.Is(err, config.ErrNoPending):
		return nil, status.Error(codes.FailedPrecondition, "no confirmed commit is pending")
	case errors.Is(err, config.ErrBadToken):
		return nil, status.Errorf(codes.InvalidArgument, "commit id %q does not match the pending commit", c.Id)
	}
	return nil, status.Errorf(codes.Internal, "%v", err) // covskip: confirm, cancel and the timeout report no error beyond the two above
}

// Subscribe is in subscribe.go.
func (s *Server) Subscribe(stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse]) error {
	if _, err := s.authenticate(stream.Context(), "Subscribe"); err != nil {
		return err
	}
	return s.serve(stream)
}
