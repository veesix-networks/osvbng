// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// subStream scripts the collector side of a Subscribe RPC: Recv plays
// the requests then returns recvErr, or blocks until the context ends
// when recvErr is nil; Send fails at the n-th call. Over bufconn the
// send failures and the receive error only happen by timing (ADR
// 0027).
type subStream struct {
	grpc.ServerStream
	ctx     context.Context
	reqs    chan *gpb.SubscribeRequest
	recvErr error
	failAt  int

	mu    sync.Mutex
	sends int
	sent  []*gpb.SubscribeResponse
}

var errCollectorGone = errors.New("collector gone")

func (s *subStream) Context() context.Context { return s.ctx }

func (s *subStream) Recv() (*gpb.SubscribeRequest, error) {
	select {
	case r, ok := <-s.reqs:
		if !ok {
			return nil, s.recvErr
		}
		return r, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *subStream) Send(r *gpb.SubscribeResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends++
	s.sent = append(s.sent, r)
	if s.sends == s.failAt {
		return errCollectorGone
	}
	return nil
}

func (s *subStream) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends
}

func (s *subStream) wait(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.count() < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if s.count() < n {
		t.Fatalf("only %d messages sent, want %d", s.count(), n)
	}
}

func subscribe(list *gpb.SubscriptionList, more ...*gpb.SubscribeRequest) *gpb.SubscribeRequest {
	return &gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}
}

func newSubStream(t *testing.T, failAt int, recvErr error, reqs ...*gpb.SubscribeRequest) (*subStream, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := &subStream{ctx: ctx, reqs: make(chan *gpb.SubscribeRequest, len(reqs)), recvErr: recvErr, failAt: failAt}
	for _, r := range reqs {
		st.reqs <- r
	}
	if recvErr != nil {
		close(st.reqs)
	}
	return st, cancel
}

func serveAsync(r *rig, st *subStream) chan error {
	done := make(chan error, 1)
	go func() { done <- r.srv.Subscribe(st) }()
	return done
}

func streamList(path string, mode gpb.SubscriptionMode) *gpb.SubscriptionList {
	return &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM,
		Subscription: []*gpb.Subscription{{Path: gp(path), Mode: mode}}}
}

func setHostname(t *testing.T, r *rig, name string) {
	t.Helper()
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"`+name+`"}`)}}); err != nil {
		t.Fatal(err)
	}
}

func TestSubscribeListRefusals(t *testing.T) {
	r := newRig(t, nil)
	cases := []struct {
		name string
		list *gpb.SubscriptionList
		want codes.Code
	}{
		{"no subscriptions", &gpb.SubscriptionList{}, codes.InvalidArgument},
		{"foreign target", &gpb.SubscriptionList{Prefix: &gpb.Path{Target: "other"}, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}, codes.InvalidArgument},
		{"encoding", &gpb.SubscriptionList{Encoding: gpb.Encoding_PROTO, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}, codes.Unimplemented},
		{"element path", &gpb.SubscriptionList{Subscription: []*gpb.Subscription{{Path: &gpb.Path{Element: []string{"system"}}}}}, codes.InvalidArgument},
		{"mode", &gpb.SubscriptionList{Mode: gpb.SubscriptionList_Mode(9), Subscription: []*gpb.Subscription{{Path: gp("/system")}}}, codes.InvalidArgument},
	}
	for _, c := range cases {
		st, cancel := newSubStream(t, 0, io.EOF, subscribe(c.list))
		err := r.srv.Subscribe(st)
		cancel()
		if code(err) != c.want {
			t.Errorf("%s: %v, want %s", c.name, err, c.want)
		}
	}
}

func TestSubscribeEndsOnEachFailedSend(t *testing.T) {
	r := newRig(t, nil)
	setHostname(t, r, "h")
	// ONCE: the initial update is send 1, sync_response send 2.
	for failAt := 1; failAt <= 2; failAt++ {
		st, cancel := newSubStream(t, failAt, io.EOF, subscribe(&gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}))
		err := r.srv.Subscribe(st)
		cancel()
		if !errors.Is(err, errCollectorGone) || st.count() != failAt {
			t.Fatalf("send %d failing: %v after %d sends", failAt, err, st.count())
		}
	}
	// STREAM ON_CHANGE: the change notification is send 3.
	st, cancel := newSubStream(t, 3, nil, subscribe(streamList("/system", gpb.SubscriptionMode_ON_CHANGE)))
	done := serveAsync(r, st)
	st.wait(t, 2)
	setHostname(t, r, "h2")
	if err := <-done; !errors.Is(err, errCollectorGone) {
		t.Fatalf("change send failing: %v", err)
	}
	cancel()
	// SAMPLE: the first sample is send 3.
	st, cancel = newSubStream(t, 3, nil, subscribe(streamList("/system", gpb.SubscriptionMode_SAMPLE)))
	done = serveAsync(r, st)
	if err := <-done; !errors.Is(err, errCollectorGone) {
		t.Fatalf("sample send failing: %v", err)
	}
	cancel()
	// Heartbeat: the first heartbeat is send 3.
	list := streamList("/system", gpb.SubscriptionMode_ON_CHANGE)
	list.Subscription[0].HeartbeatInterval = uint64(10 * time.Millisecond)
	st, cancel = newSubStream(t, 3, nil, subscribe(list))
	done = serveAsync(r, st)
	if err := <-done; !errors.Is(err, errCollectorGone) {
		t.Fatalf("heartbeat send failing: %v", err)
	}
	cancel()
}

func TestSubscribeEndsWithTheCollectorsErrorOrCleanlyOnEof(t *testing.T) {
	r := newRig(t, nil)
	st, cancel := newSubStream(t, 0, errCollectorGone, subscribe(streamList("/system", gpb.SubscriptionMode_ON_CHANGE)))
	if err := r.srv.Subscribe(st); !errors.Is(err, errCollectorGone) {
		t.Fatalf("collector error: %v", err)
	}
	cancel()
	st, cancel = newSubStream(t, 0, errCollectorGone) // gone before the first request
	if err := r.srv.Subscribe(st); !errors.Is(err, errCollectorGone) {
		t.Fatalf("collector error before the list: %v", err)
	}
	cancel()
	// A POLL after the list is answered with an error message; EOF then
	// ends the RPC cleanly.
	st, cancel = newSubStream(t, 0, io.EOF, subscribe(streamList("/system", gpb.SubscriptionMode_ON_CHANGE)),
		&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Poll{Poll: &gpb.Poll{}}})
	if err := r.srv.Subscribe(st); err != nil {
		t.Fatalf("eof: %v", err)
	}
	cancel()
	polled := false
	for _, m := range st.sent {
		if e := m.GetError(); e != nil && e.Code == uint32(codes.Unimplemented) {
			polled = true
		}
	}
	if !polled {
		t.Fatal("POLL was not refused")
	}
}

// TARGET_DEFINED is ON_CHANGE for configuration; changes outside the
// subscribed path, including a different list key, are not delivered;
// suppress_redundant drops unchanged samples.
func TestSubscribeFilteringAndSuppression(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{Update: []*gpb.Update{
		jsonUpdate("/system", `{"hostname":"h"}`),
		jsonUpdate("/ports", `{"port":[{"name":"a","vlan":1},{"name":"b","vlan":2}]}`),
	}}); err != nil {
		t.Fatal(err)
	}
	st, cancel := newSubStream(t, 0, nil, subscribe(streamList("/ports/port[name=a]", gpb.SubscriptionMode_TARGET_DEFINED)))
	done := serveAsync(r, st)
	st.wait(t, 2)
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{
		Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h2"}`)},
		Delete: []*gpb.Path{gp("/ports/port[name=b]")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{Delete: []*gpb.Path{gp("/ports/port[name=a]/vlan")}}); err != nil {
		t.Fatal(err)
	}
	st.wait(t, 3)
	if n := st.count(); n != 3 {
		t.Fatalf("%d messages: changes outside the subscription were delivered", n)
	}
	if got := st.sent[2].GetUpdate().GetDelete(); len(got) != 1 || !proto.Equal(got[0], gp("/ports/port[name=a]/vlan")) {
		t.Fatalf("change delivered: %v", st.sent[2])
	}
	cancel()
	<-done

	list := streamList("/system/hostname", gpb.SubscriptionMode_SAMPLE)
	list.Subscription[0].SuppressRedundant = true
	st, cancel = newSubStream(t, 0, nil, subscribe(list))
	done = serveAsync(r, st)
	st.wait(t, 2)
	time.Sleep(60 * time.Millisecond) // several sample intervals
	if n := st.count(); n != 2 {
		t.Fatalf("%d messages: unchanged samples were not suppressed", n)
	}
	setHostname(t, r, "h3")
	st.wait(t, 3)
	cancel()
	<-done
}
