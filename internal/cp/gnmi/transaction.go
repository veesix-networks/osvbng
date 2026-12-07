// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The transaction verbs of the mi service (ADR 0019; design/
// cp-config-and-reconcile.md "Datastore and transactions";
// research/gnmi-listener.md GL-13 to GL-18): the datastore's Enter,
// candidate edits, Diff, Validate, Commit and Discard, one candidate
// per principal, the principal from the same metadata as a gNMI Set.
// A gNMI Set is the one-shot form of the same transaction; here the
// candidate outlives the RPC, which is what a one-shot CLI needs
// (design/operational-state.md "configure, set, delete, diff, commit
// and discard"). The edits take candMu: the datastore hands out the
// candidate's tree and two RPCs of one principal must not edit it at
// once.

// candidateError maps the datastore's transaction errors onto codes
// (the commit's as setFailure maps them for a Set, CFG-25).
func candidateError(err error) error {
	var impact *config.ErrImpact
	var locked *config.ErrLocked
	switch {
	case errors.As(err, &impact):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.As(err, &locked):
		// Another frontend's session holds the running lock (RFC 6241
		// 7.5; ADR 0061 point 3).
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.Is(err, config.ErrNoCandidate):
		return status.Error(codes.FailedPrecondition, "no candidate is open; configure first")
	case errors.Is(err, config.ErrCandidateExists):
		return status.Errorf(codes.FailedPrecondition, "%v", err)
	case errors.Is(err, config.ErrInvalid):
		return status.Errorf(codes.InvalidArgument, "%v", err)
	case errors.Is(err, config.ErrConflict):
		return status.Errorf(codes.Aborted, "%v", err)
	}
	return status.Errorf(codes.Internal, "%v", err) // covskip: the datastore's verbs return the errors above
}

// Enter implements osvbng.mi.v1.ManagementService (rfc6241 8.3.1,
// GL-15).
func (s *Server) Enter(ctx context.Context, _ *miv1.EnterRequest) (*miv1.EnterResponse, error) {
	principal, err := s.authenticate(ctx, "Enter")
	if err != nil {
		return nil, err
	}
	if c, err := s.ds.Candidate(principal); err == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%s already holds a candidate opened at generation %d; commit or discard it", principal, c.Base)
	}
	c, err := s.ds.Enter(principal)
	if err != nil { // covskip: the open candidate was refused above; Enter races only another Enter of the same principal
		return nil, candidateError(err)
	}
	s.log.Info("candidate opened", "principal", principal, "frontend", "mi", "base", c.Base)
	return &miv1.EnterResponse{BaseGeneration: c.Base}, nil
}

// edit runs one edit on the principal's candidate under candMu.
func (s *Server) edit(ctx context.Context, rpc string, f func(tree *config.Tree) error) (string, error) {
	principal, err := s.authenticate(ctx, rpc)
	if err != nil {
		return "", err
	}
	s.candMu.Lock()
	defer s.candMu.Unlock()
	c, err := s.ds.Candidate(principal)
	if err != nil {
		return principal, candidateError(err)
	}
	return principal, f(c.Tree())
}

// Edit implements osvbng.mi.v1.ManagementService: a gNMI update's
// semantics on the candidate (gNMI 3.4.4; the same applyUpdate as a
// gNMI Set's, so the value is typed as a Set's would be).
func (s *Server) Edit(ctx context.Context, req *miv1.EditRequest) (*miv1.EditResponse, error) {
	_, err := s.edit(ctx, "Edit", func(tree *config.Tree) error {
		p, err := config.ParsePath(req.GetPath())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "path: %v", err)
		}
		val := &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(req.GetValue())}}
		return opError(applyUpdate(tree, p, val, false), false)
	})
	if err != nil {
		return nil, err
	}
	return &miv1.EditResponse{}, nil
}

// Delete implements osvbng.mi.v1.ManagementService.
func (s *Server) Delete(ctx context.Context, req *miv1.DeleteRequest) (*miv1.DeleteResponse, error) {
	_, err := s.edit(ctx, "Delete", func(tree *config.Tree) error {
		p, err := config.ParsePath(req.GetPath())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "path: %v", err)
		}
		return opError(tree.Delete(p), true)
	})
	if err != nil {
		return nil, err
	}
	return &miv1.DeleteResponse{}, nil
}

// Diff implements osvbng.mi.v1.ManagementService: the candidate against
// running at its base, each change with its impact (ADR 0022).
func (s *Server) Diff(ctx context.Context, _ *miv1.DiffRequest) (*miv1.DiffResponse, error) {
	principal, err := s.authenticate(ctx, "Diff")
	if err != nil {
		return nil, err
	}
	s.candMu.Lock()
	changes, err := s.ds.Diff(principal)
	s.candMu.Unlock()
	if err != nil {
		return nil, candidateError(err)
	}
	resp := &miv1.DiffResponse{}
	for _, a := range changes {
		resp.Changes = append(resp.Changes, &miv1.Change{
			Path: a.Change.Path.String(), Op: a.Change.Op.String(), Old: a.Change.Old, New: a.Change.New,
			Impact: a.Impact.String(), Entity: a.Entity,
		})
	}
	return resp, nil
}

// Validate implements osvbng.mi.v1.ManagementService.
func (s *Server) Validate(ctx context.Context, _ *miv1.ValidateRequest) (*miv1.ValidateResponse, error) {
	principal, err := s.authenticate(ctx, "Validate")
	if err != nil {
		return nil, err
	}
	s.candMu.Lock()
	err = s.ds.Validate(principal)
	s.candMu.Unlock()
	if err != nil {
		return nil, candidateError(err)
	}
	return &miv1.ValidateResponse{}, nil
}

// Commit implements osvbng.mi.v1.ManagementService: the candidate
// through the same validate and impact gate as a Set (GL-14, GL-18),
// refused as a whole when running moved (GL-16). The audit line names
// the principal, the frontend and the outcome as a Set's does.
func (s *Server) Commit(ctx context.Context, req *miv1.CommitRequest) (*miv1.CommitResponse, error) {
	principal, err := s.authenticate(ctx, "Commit")
	if err != nil {
		return nil, err
	}
	creq := config.CommitRequest{Principal: principal, Frontend: "mi", Message: req.GetMessage()}
	for _, name := range req.GetAcknowledgeImpact() {
		imp, ok := config.ParseImpact(name)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unknown impact class %q", name)
		}
		creq.Acknowledge = append(creq.Acknowledge, imp)
	}
	s.candMu.Lock()
	g, err := s.ds.Commit(creq)
	s.candMu.Unlock()
	if err != nil {
		s.log.Warn("commit refused", "principal", principal, "frontend", "mi", "outcome", err.Error())
		return nil, candidateError(err)
	}
	s.log.Info("committed", "principal", principal, "frontend", "mi", "generation", g.Number, "message", req.GetMessage())
	return &miv1.CommitResponse{Generation: g.Number}, nil
}

// Discard implements osvbng.mi.v1.ManagementService (rfc6241 8.3.4.2,
// GL-17).
func (s *Server) Discard(ctx context.Context, _ *miv1.DiscardRequest) (*miv1.DiscardResponse, error) {
	principal, err := s.authenticate(ctx, "Discard")
	if err != nil {
		return nil, err
	}
	s.candMu.Lock()
	defer s.candMu.Unlock()
	if _, err := s.ds.Candidate(principal); err != nil {
		return nil, candidateError(err)
	}
	s.ds.Discard(principal)
	s.log.Info("candidate discarded", "principal", principal, "frontend", "mi")
	return &miv1.DiscardResponse{}, nil
}
