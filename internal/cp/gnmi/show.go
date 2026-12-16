// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"encoding/json"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ShowOrigin is the path origin of the on-demand reads of a UP (ADR
// 0038 point 8, ADR 0044 point 5). They are not the YANG model: the
// routing stack's peer detail and the dataplane's own counters are the
// driver's JSON passed through, which a non-OpenConfig origin says
// honestly (gNMI 2.2.2.1: the origin names the schema a path belongs
// to). A path is one element naming the show with the UP and,
// optionally, the network instance as keys:
//
//	osvbng-show:/bgp-summary[user-plane=up-lab-1][network-instance=internet]
//	osvbng-show:/srg[user-plane=up-lab-1]
//
// Shows are bgp-summary, bgp-neighbors, ospf-neighbors,
// ospfv3-neighbors and ldp-neighbors (the routing stack's, the default
// instance the one with no key) and srg,
// pppoe-sessions, pppoe-groups, errors and punt (the dataplane's,
// instance ignored); cp.Shows is the list.
const ShowOrigin = "osvbng-show"

// ShowFunc runs one show on a UP; the CP's association server answers
// it through the UP's routing or dataplane driver.
type ShowFunc func(ctx context.Context, show, userPlane, instance string) (string, error)

// showTimeout bounds one show: the UP runs vtysh or a binapi dump,
// which answer in milliseconds when the stack and the dataplane are
// well.
const showTimeout = 15 * time.Second

func isShow(prefix, p *gpb.Path) bool {
	return p.GetOrigin() == ShowOrigin || (p.GetOrigin() == "" && prefix.GetOrigin() == ShowOrigin)
}

// getShows answers a Get whose paths all carry the show origin, one
// Notification per path as for the configuration (CFG-11).
func (s *Server) getShows(ctx context.Context, req *gpb.GetRequest, ietf bool) (*gpb.GetResponse, error) {
	if s.show == nil {
		return nil, status.Error(codes.Unimplemented, "shows are not served by this instance")
	}
	if req.Type == gpb.GetRequest_CONFIG {
		return nil, status.Error(codes.InvalidArgument, "a show is state, not configuration")
	}
	resp := &gpb.GetResponse{}
	for _, gp := range req.Path {
		if !isShow(req.Prefix, gp) {
			return nil, status.Error(codes.InvalidArgument, "a show cannot be mixed with configuration paths in one Get")
		}
		elems := append(append([]*gpb.PathElem(nil), req.Prefix.GetElem()...), gp.GetElem()...)
		if len(elems) != 1 || elems[0].GetKey()["user-plane"] == "" {
			return nil, status.Error(codes.InvalidArgument, "a show path is one element with a user-plane key")
		}
		e := elems[0]
		sctx, cancel := context.WithTimeout(ctx, showTimeout)
		out, err := s.show(sctx, e.GetName(), e.GetKey()["user-plane"], e.GetKey()["network-instance"])
		cancel()
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "%v", err)
		}
		var v any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			return nil, status.Errorf(codes.Internal, "the stack's answer is not JSON: %v", err)
		}
		tv, _ := typedValue(v, ietf) // a value that decoded always marshals again
		resp.Notification = append(resp.Notification, &gpb.Notification{
			Timestamp: time.Now().UnixNano(),
			Prefix:    req.Prefix,
			Update:    []*gpb.Update{{Path: gp, Val: tv}},
		})
	}
	return resp, nil
}
