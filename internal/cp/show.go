// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Shows names the on-demand reads a frontend may ask of a UP, as the
// gNMI show origin spells them: the routing stack's (ADR 0038 point 8)
// and the dataplane's own (ADR 0044 point 5, OS-39: its groups'
// counters, its PPPoE sessions and backup gate, its node error
// counters), each the driver's dump passed through as JSON and never a
// control input.
var Shows = map[string]upv1.RoutingShowQuery_Kind{
	"bgp-summary":      upv1.RoutingShowQuery_KIND_BGP_SUMMARY,
	"bgp-neighbors":    upv1.RoutingShowQuery_KIND_BGP_NEIGHBORS,
	"ospf-neighbors":   upv1.RoutingShowQuery_KIND_OSPF_NEIGHBORS,
	"ospfv3-neighbors": upv1.RoutingShowQuery_KIND_OSPFV3_NEIGHBORS,
	"ldp-neighbors":    upv1.RoutingShowQuery_KIND_LDP_NEIGHBORS,
	"srg":              upv1.RoutingShowQuery_KIND_SRG,
	"pppoe-sessions":   upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS,
	"pppoe-groups":     upv1.RoutingShowQuery_KIND_PPPOE_GROUPS,
	"errors":           upv1.RoutingShowQuery_KIND_ERRORS,
	"punt":             upv1.RoutingShowQuery_KIND_PUNT,
	"support":          upv1.RoutingShowQuery_KIND_SUPPORT,
}

// Show asks one associated UP for an on-demand read and waits for its
// answer. The answer is the driver's own JSON, passed through for the
// operator; the CP interprets none of it. An unknown show, a UP that is
// not associated, a full queue and an expired context are errors,
// never a stale answer.
func (s *Server) Show(ctx context.Context, show, logicalUP, instance string) (string, error) {
	kind, ok := Shows[show]
	if !ok {
		return "", fmt.Errorf("show: unknown show %q", show)
	}
	r, err := s.ask(ctx, kind, logicalUP, instance)
	return r.GetJson(), err
}

// Load asks one associated UP how its dataplane's work is shared (ADR
// 0134).
func (s *Server) Load(ctx context.Context, logicalUP string) (*upv1.DataplaneLoad, error) {
	r, err := s.ask(ctx, upv1.RoutingShowQuery_KIND_LOAD, logicalUP, "")
	return r.GetLoad(), err
}

// ask sends one UP a query and waits for its reply.
func (s *Server) ask(ctx context.Context, kind upv1.RoutingShowQuery_Kind, logicalUP, instance string) (*upv1.RoutingShowReply, error) {
	s.mu.Lock()
	a, ok := s.assoc[logicalUP]
	s.showSeq++
	id := strconv.FormatUint(s.showSeq, 10)
	reply := make(chan *upv1.RoutingShowReply, 1)
	if ok {
		if s.shows == nil {
			s.shows = map[string]chan *upv1.RoutingShowReply{}
		}
		s.shows[id] = reply
	}
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("show: %s is not associated", logicalUP)
	}
	defer func() {
		s.mu.Lock()
		delete(s.shows, id)
		s.mu.Unlock()
	}()
	select {
	case a.routingShows <- &upv1.RoutingShowQuery{Id: id, Kind: kind, InstanceId: instance}:
	default:
		return nil, fmt.Errorf("show: %s query channel full", logicalUP)
	}
	select {
	case r := <-reply:
		if r.GetError() != "" {
			return nil, errors.New(r.GetError())
		}
		return r, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("show: %s did not answer: %w", logicalUP, ctx.Err())
	}
}

// showAnswered hands a UP's reply to the caller waiting on its id; a
// reply nobody waits for any more (the caller gave up) is dropped.
func (s *Server) showAnswered(r *upv1.RoutingShowReply) {
	s.mu.Lock()
	ch, ok := s.shows[r.GetId()]
	s.mu.Unlock()
	if ok {
		select {
		case ch <- r:
		default:
		}
	}
}
