// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp"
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
// instance ignored); cp.Shows is the list. A show is read by Get and by
// Subscribe (serveShows).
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
		e, err := showElem(req.Prefix, gp)
		if err != nil {
			return nil, err
		}
		_, n, err := s.runShow(ctx, req.Prefix, gp, e, ietf)
		if err != nil {
			return nil, err
		}
		resp.Notification = append(resp.Notification, n)
	}
	return resp, nil
}

// showElem is the one element a show path names, with its user-plane
// key.
func showElem(prefix, gp *gpb.Path) (*gpb.PathElem, error) {
	elems := append(append([]*gpb.PathElem(nil), prefix.GetElem()...), gp.GetElem()...)
	if len(elems) != 1 || elems[0].GetKey()["user-plane"] == "" {
		return nil, status.Error(codes.InvalidArgument, "a show path is one element with a user-plane key")
	}
	return elems[0], nil
}

// runShow runs one show and renders its answer as one Notification;
// out is the stack's JSON as it came, which suppress_redundant
// compares.
func (s *Server) runShow(ctx context.Context, prefix, gp *gpb.Path, e *gpb.PathElem, ietf bool) (out string, n *gpb.Notification, err error) {
	sctx, cancel := context.WithTimeout(ctx, showTimeout)
	out, err = s.show(sctx, e.GetName(), e.GetKey()["user-plane"], e.GetKey()["network-instance"])
	cancel()
	if err != nil {
		return "", nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return "", nil, status.Errorf(codes.Internal, "the stack's answer is not JSON: %v", err)
	}
	tv, _ := typedValue(v, ietf) // a value that decoded always marshals again
	return out, &gpb.Notification{
		Timestamp: time.Now().UnixNano(),
		Prefix:    prefix,
		Update:    []*gpb.Update{{Path: gp, Val: tv}},
	}, nil
}

// showFloor is the lowest sample interval of a show subscription
// (#579, research/gnmi-show-ldp-subscribe.md option 2): a sample is a
// vtysh run or a dataplane dump on the UP across the SCi, not a read of
// the CP's memory, so its floor sits well above the schema's.
const showFloor = 10 * time.Second

// showSub is one Subscription of a show list.
type showSub struct {
	path      *gpb.Path
	elem      *gpb.PathElem
	interval  time.Duration
	suppress  bool
	heartbeat time.Duration
	// last and lastAt are the JSON last sent and when, which
	// suppress_redundant and heartbeat_interval compare with.
	last   string
	lastAt time.Time
}

// serveShows answers a Subscribe whose paths all carry the show origin
// (#579): ONCE runs each show once (gNMI 3.5.1.5.1); STREAM samples
// each at its own interval, no lower than the show floor (3.5.1.5.2).
// A show has no change event, so ON_CHANGE is refused and
// TARGET_DEFINED is a sample at the floor; POLL was refused before.
func (s *Server) serveShows(stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse], list *gpb.SubscriptionList, ietf bool) error {
	if s.show == nil {
		return status.Error(codes.Unimplemented, "shows are not served by this instance")
	}
	var subs []*showSub
	for _, sub := range list.Subscription {
		if !isShow(list.Prefix, sub.Path) {
			return status.Error(codes.InvalidArgument, "a show cannot be mixed with schema paths in one subscription")
		}
		e, err := showElem(list.Prefix, sub.Path)
		if err != nil {
			return err
		}
		if _, ok := cp.Shows[e.GetName()]; !ok {
			// gNMI 3.5.1.3: a path outside every module the target
			// supports is refused, as a schema path is (CFG-27).
			return status.Errorf(codes.Unimplemented, "unknown show %q", e.GetName())
		}
		w := &showSub{path: sub.Path, elem: e, suppress: sub.SuppressRedundant, heartbeat: time.Duration(sub.HeartbeatInterval)}
		if list.Mode == gpb.SubscriptionList_STREAM {
			switch sub.Mode {
			case gpb.SubscriptionMode_SAMPLE:
				w.interval = time.Duration(sub.SampleInterval)
			case gpb.SubscriptionMode_TARGET_DEFINED:
				if sub.SampleInterval != 0 {
					return status.Error(codes.InvalidArgument, "sample_interval is the target's to choose under TARGET_DEFINED")
				}
			default:
				return status.Error(codes.Unimplemented, "a show has no change event: subscribe to it in SAMPLE mode")
			}
			if w.interval == 0 {
				w.interval = s.showFloor // 3.5.1.5.2: 0 asks for the lowest the target supports
			}
			if w.interval < s.showFloor {
				return status.Errorf(codes.InvalidArgument, "sample_interval %s below the floor of a show %s", w.interval, s.showFloor)
			}
		}
		subs = append(subs, w)
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	// The sample loops and the request watcher share the stream, whose
	// Send is not safe for concurrent use.
	var mu sync.Mutex
	send := func(r *gpb.SubscribeResponse) error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(r)
	}
	syncResp := &gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_SyncResponse{SyncResponse: true}}
	if list.Mode == gpb.SubscriptionList_ONCE {
		if !list.UpdatesOnly {
			for _, w := range subs {
				// A show that fails fails the RPC, as its Get does.
				_, n, err := s.runShow(ctx, list.Prefix, w.path, w.elem, ietf)
				if err != nil {
					return err
				}
				if err := send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Update{Update: n}}); err != nil {
					return err
				}
			}
		}
		return send(syncResp) // 3.5.1.5.1, then the RPC closes
	}
	// STREAM: the first round, then sync_response (3.5.1.4); with
	// updates_only the first update is the next sample (3.5.1.2).
	if !list.UpdatesOnly {
		for _, w := range subs {
			if err := s.sampleShow(ctx, list.Prefix, w, ietf, send); err != nil {
				return err
			}
		}
	}
	if err := send(syncResp); err != nil {
		return err
	}
	// One channel for whichever ends the RPC first, the collector or a
	// sample's send. A collector that goes ends both at once, and a
	// select between two channels then took either: which was random,
	// and so was whether a run of the tests had been through each.
	recvErr := watchRequests(stream, send)
	runErr := make(chan error, len(subs)+1)
	go func() { runErr <- <-recvErr }()
	var wg sync.WaitGroup
	for _, w := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runErr <- s.sampleLoop(ctx, list.Prefix, w, ietf, send)
		}()
	}
	err := <-runErr
	cancel()
	wg.Wait() // nothing may Send once the handler has returned
	return err
}

// sampleLoop samples one show at its interval. A Ticker drops the
// ticks that come while a sample still runs, so a slow stack never
// piles vtysh runs up behind one subscription (option 3).
func (s *Server) sampleLoop(ctx context.Context, prefix *gpb.Path, w *showSub, ietf bool, send func(*gpb.SubscribeResponse) error) error {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := s.sampleShow(ctx, prefix, w, ietf, send); err != nil {
				return err
			}
		}
	}
}

// sampleShow runs one sample and sends it, less what
// suppress_redundant drops (3.5.1.5.2: an unchanged value is not sent,
// but one update goes per heartbeat_interval regardless). A show that
// fails sends nothing and keeps the RPC (3.5.1.3: an absent path does
// not close it); the error is the collector's send alone.
func (s *Server) sampleShow(ctx context.Context, prefix *gpb.Path, w *showSub, ietf bool, send func(*gpb.SubscribeResponse) error) error {
	out, n, err := s.runShow(ctx, prefix, w.path, w.elem, ietf)
	if err != nil {
		s.log.Debug("show sample failed", "show", w.elem.GetName(), "user-plane", w.elem.GetKey()["user-plane"], "err", err)
		return nil
	}
	now := time.Now()
	if w.suppress && out == w.last && (w.heartbeat == 0 || now.Sub(w.lastAt) < w.heartbeat) {
		return nil
	}
	w.last, w.lastAt = out, now
	return send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Update{Update: n}})
}
