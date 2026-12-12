// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/subscription"
)

// Subscribe (gNMI 3.5) over the shared subscription package (ADR 0061
// point 12): the hub fans commits and state changes out, a Stream
// keeps this RPC's view and drives the ticks, and gnmiSink below
// encodes what the stream decides into Notifications. What is gNMI's
// alone stays here: the SubscriptionList's refusals, the modes and
// the TARGET_DEFINED counter split (OS-17), suppress_redundant
// (CFG-30), the initial updates and sync_response (CFG-28, CFG-34),
// the leaf updates, deletes and defaults (CFG-32, CFG-33), the
// collector's further requests.

// want is one Subscription of the list with the modes the target
// resolved it to: onChange and sample may both be set (TARGET_DEFINED,
// OS-17: the counters leaves sampled, the rest on change).
type want struct {
	path     config.Path
	sub      *gpb.Subscription
	onChange bool
	sample   bool
	target   bool // TARGET_DEFINED: the counters split applies
}

// isCounter: the leaf sits under a container named counters, the one
// convention every counter block in our modules carries (ADR 0044
// point 3).
func isCounter(p config.Path) bool {
	for _, el := range p {
		if el.Name == "counters" {
			return true
		}
	}
	return false
}

// gnmiSink encodes one Subscribe RPC's records.
type gnmiSink struct {
	srv    *Server
	stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse]
	list   *gpb.SubscriptionList
	wants  []want
	ietf   bool
	// lastSent is what suppress_redundant compares a sample with; nil
	// when no want asks for it (CFG-30).
	lastSent map[string]string
}

// send stamps the Notifications from the tree the values were read
// from (notify.go: a counters block carries its own collection time,
// the rest the time of the read).
func (k *gnmiSink) send(tree *config.Tree, upd []*gpb.Update, del []*gpb.Path) error {
	for _, n := range notifications(tree, k.list.Prefix, upd, del, time.Now().UnixNano()) {
		if err := k.stream.Send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Update{Update: n}}); err != nil {
			return err
		}
	}
	return nil
}

// Initial sends the initial updates for every path, then sync_response
// (CFG-28, CFG-29, CFG-34, OS-14); with updates_only, sync_response
// alone. The initial update already told the collector these values,
// so the first suppressed sample must not repeat them (CFG-30).
func (k *gnmiSink) Initial(view *config.Tree) error {
	var initial []*gpb.Update
	for _, w := range k.wants {
		upd, err := leafUpdates(view, w.path, k.ietf)
		if err != nil { // covskip: the paths resolved against the schema, and a walk of a schema path cannot fail
			return err
		}
		initial = append(initial, upd...)
	}
	if !k.list.UpdatesOnly {
		if err := k.send(view, initial, nil); err != nil {
			return err
		}
	}
	if err := k.stream.Send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_SyncResponse{SyncResponse: true}}); err != nil {
		return err
	}
	if k.lastSent != nil {
		suppress(initial, k.lastSent)
	}
	return nil
}

// onChange reports whether a changed path reaches the collector on
// change: under a want in ON_CHANGE, or under a TARGET_DEFINED want
// and not a counter (those ride the sample).
func (k *gnmiSink) onChange(p config.Path) bool {
	for _, w := range k.wants {
		if w.onChange && p.HasPrefix(w.path) && !(w.target && isCounter(p)) {
			return true
		}
	}
	return false
}

// Changed renders a change list against fresh: a removed leaf is a
// delete, or the default as an update where the schema has one
// (CFG-33); a removed entry is one delete at the entry (OS-13);
// anything else is every leaf under the changed path (OS-16).
func (k *gnmiSink) Changed(changes []config.Change, fresh *config.Tree) error {
	var upd []*gpb.Update
	var del []*gpb.Path
	for _, c := range changes {
		if !k.onChange(c.Path) {
			continue
		}
		switch c.Op {
		case config.ChangeDelete:
			if u, ok := defaultUpdate(fresh, c.Path, k.ietf); ok {
				upd = append(upd, u)
			} else {
				del = append(del, fromPath(c.Path))
			}
		default:
			more, err := leafUpdates(fresh, c.Path, k.ietf)
			if err == nil {
				upd = append(upd, more...)
			}
		}
	}
	return k.send(fresh, upd, del)
}

// Sampled sends every leaf under the SAMPLE wants, the counters alone
// under TARGET_DEFINED, less what suppress_redundant drops.
func (k *gnmiSink) Sampled(fresh *config.Tree) error {
	var upd []*gpb.Update
	for _, w := range k.wants {
		if !w.sample {
			continue
		}
		more, _ := leafUpdates(fresh, w.path, k.ietf) // covskip: the paths resolved against the schema above
		for _, u := range more {
			if w.target && !isCounter(toPathOf(u.Path)) {
				continue
			}
			upd = append(upd, u)
		}
	}
	if k.lastSent != nil {
		upd = suppress(upd, k.lastSent)
	}
	return k.send(fresh, upd, nil)
}

// Heartbeat resends every leaf under every want.
func (k *gnmiSink) Heartbeat(fresh *config.Tree) error {
	var upd []*gpb.Update
	for _, w := range k.wants {
		more, _ := leafUpdates(fresh, w.path, k.ietf) // covskip: as above
		upd = append(upd, more...)
	}
	return k.send(fresh, upd, nil)
}

// serve handles one Subscribe RPC (gNMI 3.5).
func (s *Server) serve(stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	list := first.GetSubscribe()
	if list == nil {
		// CFG-26: the first message must carry a SubscriptionList.
		return status.Error(codes.InvalidArgument, "the first SubscribeRequest must carry a SubscriptionList")
	}
	if len(list.Subscription) == 0 {
		return status.Error(codes.InvalidArgument, "SubscriptionList without subscriptions")
	}
	paths := []*gpb.Path{list.Prefix}
	for _, sub := range list.Subscription {
		paths = append(paths, sub.Path)
	}
	if err := s.checkTarget(paths...); err != nil {
		return err
	}
	ietf, err := encodingOK(list.Encoding)
	if err != nil {
		return err
	}
	switch list.Mode {
	case gpb.SubscriptionList_POLL:
		// CFG-31: deferred.
		return status.Error(codes.Unimplemented, "POLL subscriptions are not supported")
	case gpb.SubscriptionList_ONCE, gpb.SubscriptionList_STREAM:
	default:
		return status.Errorf(codes.InvalidArgument, "subscription mode %s", list.Mode)
	}
	for _, sub := range list.Subscription {
		if isShow(list.Prefix, sub.Path) {
			return s.serveShows(stream, list, ietf)
		}
	}
	var wants []want
	var all []config.Path
	for _, sub := range list.Subscription {
		p, err := toPath(list.Prefix, sub.Path)
		if err != nil {
			return err
		}
		// CFG-27, OS-15: any syntactically valid path in the schema may
		// be subscribed, present or not.
		if _, err := s.ds.Schema().Resolve(p); err != nil {
			if errors.Is(err, config.ErrNoSchemaNode) {
				return status.Errorf(codes.Unimplemented, "%v", err)
			}
			return status.Errorf(codes.InvalidArgument, "%v", err) // covskip: every Resolve failure is ErrNoSchemaNode today; kept for a schema that grows other refusals
		}
		w := want{path: p, sub: sub}
		switch sub.Mode {
		case gpb.SubscriptionMode_TARGET_DEFINED:
			if sub.SampleInterval != 0 {
				// gNMI 3.5.1.5.2: the target chooses; a sample
				// interval on a TARGET_DEFINED subscription is refused
				// (OS-17).
				return status.Error(codes.InvalidArgument, "sample_interval is the target's to choose under TARGET_DEFINED")
			}
			w.onChange, w.sample, w.target = true, true, true
		case gpb.SubscriptionMode_SAMPLE:
			w.sample = true
		default:
			w.onChange = true
		}
		wants = append(wants, w)
		all = append(all, p)
	}
	sink := &gnmiSink{srv: s, stream: stream, list: list, wants: wants, ietf: ietf}
	assemble := func(ctx context.Context, paths []config.Path) (*config.Tree, error) {
		t, err := s.assemble(ctx, true, paths)
		if err != nil { // covskip: the paths resolved against the schema above
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return t, nil
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	if list.Mode == gpb.SubscriptionList_ONCE {
		view, err := assemble(ctx, all)
		if err != nil { // covskip: the paths resolved against the schema above
			return err
		}
		return sink.Initial(view)
	}

	// STREAM: ON_CHANGE from commits and state.changed, SAMPLE on a
	// timer, with heartbeat and suppress_redundant (CFG-29, CFG-30,
	// OS-11, OS-12), the terms resolved before anything is sent.
	st := &subscription.Stream{Name: "gnmi", Paths: all, Assemble: assemble, Sink: sink}
	for _, w := range wants {
		if w.onChange {
			st.OnChange = true
		}
		if w.sample {
			st.SamplePaths = append(st.SamplePaths, w.path)
			interval := time.Duration(w.sub.SampleInterval)
			if interval == 0 {
				// CFG-30: 0 asks for the floor; TARGET_DEFINED samples
				// its counters at the floor too.
				interval = s.floor
			}
			if interval < s.floor {
				return status.Errorf(codes.InvalidArgument, "sample_interval %s below the supported floor %s", interval, s.floor)
			}
			if st.Sample == 0 {
				st.Sample = interval
			}
			if w.sub.SuppressRedundant && sink.lastSent == nil {
				sink.lastSent = map[string]string{}
			}
		}
		if hb := time.Duration(w.sub.HeartbeatInterval); hb > 0 && st.Heartbeat == 0 {
			st.Heartbeat = hb
		}
	}
	recvErr := watchRequests(stream, stream.Send)
	runErr := make(chan error, 1)
	go func() { runErr <- st.Run(ctx, s.hub) }()
	select {
	case err := <-recvErr:
		cancel()
		<-runErr
		return err
	case err := <-runErr:
		return err
	}
}

// watchRequests reads the collector's further requests: a second
// SubscriptionList on this RPC is answered with an error message and
// the RPC stays open (CFG-26); the collector's EOF (nil) or error,
// delivered once, ends it.
func watchRequests(stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse], send func(*gpb.SubscribeResponse) error) <-chan error {
	recvErr := make(chan error, 1)
	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					recvErr <- nil
				} else {
					recvErr <- err
				}
				return
			}
			if req.GetSubscribe() != nil {
				_ = send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Error{Error: &gpb.Error{
					Code: uint32(codes.InvalidArgument), Message: "subscriptions are set once per RPC; open another Subscribe RPC",
				}}})
			}
			if req.GetPoll() != nil {
				_ = send(&gpb.SubscribeResponse{Response: &gpb.SubscribeResponse_Error{Error: &gpb.Error{
					Code: uint32(codes.Unimplemented), Message: "POLL is not supported",
				}}})
			}
		}
	}()
	return recvErr
}

// toPathOf reads a rendered gNMI path back into the datastore's form;
// the frontend rendered it, so it parses.
func toPathOf(p *gpb.Path) config.Path {
	out, _ := toPath(nil, p)
	return out
}

func moduleOf(name string) string {
	if i := strings.IndexByte(name, ':'); i >= 0 {
		return name[:i+1]
	}
	return ""
}

// leafUpdates renders every leaf under p as one Update (CFG-32: no
// aggregation). An absent path yields nothing (CFG-27).
func leafUpdates(tree *config.Tree, p config.Path, ietf bool) ([]*gpb.Update, error) {
	var out []*gpb.Update
	var walkErr error
	err := tree.Leaves(p, func(lp config.Path, n *config.Node) {
		val, err := tree.EncodeJSON(lp, ietf, false)
		if err != nil { // covskip: Leaves hands over paths that exist, which EncodeJSON always renders
			walkErr = err
			return
		}
		tv, err := typedValue(val, ietf)
		if err != nil { // covskip: a value the tree encoded always marshals back to JSON
			walkErr = err
			return
		}
		out = append(out, &gpb.Update{Path: fromPath(lp), Val: tv})
	})
	if err != nil {
		if errors.Is(err, config.ErrNoNode) {
			return nil, nil
		}
		return nil, err
	}
	return out, walkErr
}

// defaultUpdate reports a deleted leaf's schema default as an update
// when it has one.
func defaultUpdate(tree *config.Tree, p config.Path, ietf bool) (*gpb.Update, bool) {
	e, err := tree.Schema().Resolve(p)
	if err != nil || e == nil || !e.IsLeaf() {
		return nil, false
	}
	parent := p[:len(p)-1]
	val, err := tree.EncodeJSON(parent, ietf, true)
	if err != nil {
		return nil, false
	}
	obj, ok := val.(map[string]any)
	if !ok { // covskip: the parent of a leaf is a container or a list entry, which always encodes as an object
		return nil, false
	}
	for name, v := range obj {
		if strings.TrimPrefix(name, moduleOf(name)) == e.Name {
			tv, err := typedValue(v, ietf)
			if err != nil { // covskip: a value the tree encoded always marshals back to JSON
				return nil, false
			}
			return &gpb.Update{Path: fromPath(p), Val: tv}, true
		}
	}
	return nil, false
}

// suppress drops updates whose value has not changed since the last
// one sent (suppress_redundant, CFG-30).
func suppress(upd []*gpb.Update, last map[string]string) []*gpb.Update {
	var out []*gpb.Update
	for _, u := range upd {
		key := u.Path.String()
		val := u.Val.String()
		if last[key] == val {
			continue
		}
		last[key] = val
		out = append(out, u)
	}
	return out
}
