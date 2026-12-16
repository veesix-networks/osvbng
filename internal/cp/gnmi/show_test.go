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
	"google.golang.org/grpc/codes"
)

func showPath(name string, keys map[string]string) *gpb.Path {
	return &gpb.Path{Origin: ShowOrigin, Elem: []*gpb.PathElem{{Name: name, Key: keys}}}
}

// ADR 0038 point 8 over gNMI: a Get on the show origin runs the show on
// the named UP and returns the stack's JSON as the value, one
// notification per path; everything that is not a show path, or a show
// asked as configuration, is refused.
func TestGetShows(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-summary", map[string]string{"user-plane": "up1"})}}); code(err) != codes.Unimplemented {
		t.Fatalf("no show function: %v", err)
	}
	var asked [][3]string
	r.srv.show = func(_ context.Context, show, up, instance string) (string, error) {
		asked = append(asked, [3]string{show, up, instance})
		if up == "down" {
			return "", errors.New("up-lab-9 is not associated")
		}
		if up == "garbled" {
			return "not json", nil
		}
		return `{"ipv4Unicast":{"peerCount":1}}`, nil
	}
	resp, err := r.client.Get(ctx, &gpb.GetRequest{Encoding: gpb.Encoding_JSON_IETF, Path: []*gpb.Path{
		showPath("bgp-summary", map[string]string{"user-plane": "up1"}),
		{Elem: []*gpb.PathElem{{Name: "ospf-neighbors", Key: map[string]string{"user-plane": "up1", "network-instance": "internet"}}}},
	}, Prefix: &gpb.Path{Origin: ShowOrigin}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Notification) != 2 || string(resp.Notification[0].Update[0].Val.GetJsonIetfVal()) != `{"ipv4Unicast":{"peerCount":1}}` {
		t.Fatalf("response %v", resp)
	}
	if asked[1] != [3]string{"ospf-neighbors", "up1", "internet"} {
		t.Fatalf("asked %v", asked)
	}
	plain, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-neighbors", map[string]string{"user-plane": "up1"})}})
	if err != nil || plain.Notification[0].Update[0].Val.GetJsonVal() == nil {
		t.Fatalf("json encoding: %v %v", plain, err)
	}

	refused := []struct {
		req  *gpb.GetRequest
		code codes.Code
	}{
		{&gpb.GetRequest{Type: gpb.GetRequest_CONFIG, Path: []*gpb.Path{showPath("bgp-summary", map[string]string{"user-plane": "up1"})}}, codes.InvalidArgument},
		{&gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-summary", map[string]string{"user-plane": "up1"}), gp("/system")}}, codes.InvalidArgument},
		{&gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-summary", nil)}}, codes.InvalidArgument},
		{&gpb.GetRequest{Path: []*gpb.Path{{Origin: ShowOrigin, Elem: []*gpb.PathElem{{Name: "a"}, {Name: "b"}}}}}, codes.InvalidArgument},
		{&gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-summary", map[string]string{"user-plane": "down"})}}, codes.Unavailable},
		{&gpb.GetRequest{Path: []*gpb.Path{showPath("bgp-summary", map[string]string{"user-plane": "garbled"})}}, codes.Internal},
	}
	for i, c := range refused {
		if _, err := r.client.Get(ctx, c.req); code(err) != c.code {
			t.Fatalf("case %d: %v, want %s", i, err, c.code)
		}
	}
}

// showList is a show subscription list of one path.
func showList(mode gpb.SubscriptionList_Mode, sub *gpb.Subscription) *gpb.SubscriptionList {
	if sub.Path == nil {
		sub.Path = showPath("bgp-summary", map[string]string{"user-plane": "up1"})
	}
	return &gpb.SubscriptionList{Mode: mode, Subscription: []*gpb.Subscription{sub}}
}

// #579, GSH-3 to GSH-9: Subscribe on the show origin. Every refusal is
// made before anything is sent.
func TestSubscribeShowRefusals(t *testing.T) {
	r := newRig(t, nil)
	r.srv.showFloor = 20 * time.Millisecond
	sample := gpb.SubscriptionMode_SAMPLE
	cases := []struct {
		name string
		list *gpb.SubscriptionList
		want codes.Code
	}{
		{"no show function", showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{}), codes.Unimplemented},
		{"mixed with the schema", &gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/system")}, {Path: showPath("bgp-summary", map[string]string{"user-plane": "up1"})}}}, codes.InvalidArgument},
		{"no user-plane", showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{Path: showPath("bgp-summary", nil)}), codes.InvalidArgument},
		{"unknown show", showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{Path: showPath("nosuch", map[string]string{"user-plane": "up1"})}), codes.Unimplemented},
		{"on change", showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_ON_CHANGE}), codes.Unimplemented},
		{"target defined with an interval", showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_TARGET_DEFINED, SampleInterval: uint64(time.Second)}), codes.InvalidArgument},
		{"below the floor", showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: sample, SampleInterval: uint64(time.Millisecond)}), codes.InvalidArgument},
		{"poll", showList(gpb.SubscriptionList_POLL, &gpb.Subscription{}), codes.Unimplemented},
	}
	for i, c := range cases {
		if i == 1 {
			r.srv.show = func(context.Context, string, string, string) (string, error) { return `{}`, nil }
		}
		st, cancel := newSubStream(t, 0, io.EOF, subscribe(c.list))
		err := r.srv.Subscribe(st)
		cancel()
		if code(err) != c.want || st.count() != 0 {
			t.Errorf("%s: %v after %d messages, want %s", c.name, err, st.count(), c.want)
		}
	}
}

// GSH-3, GSH-7: ONCE runs each show once, then sync_response, and the
// RPC ends; a show that fails fails the RPC as its Get does;
// updates_only sends the sync_response alone.
func TestSubscribeShowOnce(t *testing.T) {
	r := newRig(t, nil)
	var asked []string
	r.srv.show = func(_ context.Context, show, up, _ string) (string, error) {
		asked = append(asked, show)
		if up == "down" {
			return "", errors.New("down is not associated")
		}
		return `{"peers":1}`, nil
	}
	list := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Encoding: gpb.Encoding_JSON_IETF, Subscription: []*gpb.Subscription{
		{Path: showPath("bgp-summary", map[string]string{"user-plane": "up1"})},
		{Path: showPath("ospf-neighbors", map[string]string{"user-plane": "up1"})},
	}}
	st, cancel := newSubStream(t, 0, nil, subscribe(list))
	err := r.srv.Subscribe(st)
	cancel()
	if err != nil || st.count() != 3 || !st.sent[2].GetSyncResponse() ||
		string(st.sent[1].GetUpdate().Update[0].Val.GetJsonIetfVal()) != `{"peers":1}` {
		t.Fatalf("once: %v %v", err, st.sent)
	}
	if len(asked) != 2 || asked[1] != "ospf-neighbors" {
		t.Fatalf("asked %v", asked)
	}

	st, cancel = newSubStream(t, 0, nil, subscribe(showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{Path: showPath("bgp-summary", map[string]string{"user-plane": "down"})})))
	err = r.srv.Subscribe(st)
	cancel()
	if code(err) != codes.Unavailable {
		t.Fatalf("failed show: %v", err)
	}
	st, cancel = newSubStream(t, 1, nil, subscribe(showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{})))
	err = r.srv.Subscribe(st)
	cancel()
	if !errors.Is(err, errCollectorGone) {
		t.Fatalf("failed send: %v", err)
	}

	list = showList(gpb.SubscriptionList_ONCE, &gpb.Subscription{})
	list.UpdatesOnly = true
	asked = nil
	st, cancel = newSubStream(t, 0, nil, subscribe(list))
	err = r.srv.Subscribe(st)
	cancel()
	if err != nil || st.count() != 1 || !st.sent[0].GetSyncResponse() || len(asked) != 0 {
		t.Fatalf("updates_only: %v %v %v", err, st.sent, asked)
	}
}

// GSH-4, GSH-5, GSH-6, GSH-8, GSH-9: STREAM samples at the interval
// asked (0 is the floor), a failed sample sends nothing and keeps the
// RPC, suppress_redundant drops an unchanged sample until the
// heartbeat, a second SubscriptionList is an error message on an RPC
// that stays.
func TestSubscribeShowSample(t *testing.T) {
	r := newRig(t, nil)
	r.srv.showFloor = 20 * time.Millisecond
	var mu sync.Mutex
	answer, runs := `{"state":"Established"}`, 0
	r.srv.show = func(context.Context, string, string, string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		runs++
		if answer == "" {
			return "", errors.New("up1 did not answer")
		}
		return answer, nil
	}
	setAnswer := func(a string) {
		mu.Lock()
		answer = a
		mu.Unlock()
	}

	// Initial update, sync_response, then a sample per interval.
	st, cancel := newSubStream(t, 0, nil, subscribe(showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_TARGET_DEFINED})))
	done := serveAsync(r, st)
	st.wait(t, 4)
	if st.sent[0].GetUpdate() == nil || !st.sent[1].GetSyncResponse() || st.sent[3].GetUpdate() == nil {
		t.Fatalf("stream: %v", st.sent)
	}
	// A sample that fails sends nothing; the RPC stays and the next
	// answer is delivered.
	setAnswer("")
	n := st.count()
	time.Sleep(80 * time.Millisecond)
	if st.count() != n {
		t.Fatalf("a failed sample was sent")
	}
	setAnswer(`{"state":"Idle"}`)
	st.wait(t, n+1)
	st.mu.Lock()
	last := st.sent[len(st.sent)-1]
	st.mu.Unlock()
	if string(last.GetUpdate().Update[0].Val.GetJsonVal()) != `{"state":"Idle"}` {
		t.Fatalf("after the failure: %v", last)
	}
	st.reqs <- subscribe(showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{}))
	deadline := time.Now().Add(5 * time.Second)
	for {
		st.mu.Lock()
		found := false
		for _, m := range st.sent {
			if m.GetError().GetCode() == uint32(codes.InvalidArgument) {
				found = true
			}
		}
		st.mu.Unlock()
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a second SubscriptionList was not answered with an error")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("end: %v", err)
	}

	// suppress_redundant: the unchanged samples are dropped, a change
	// is sent; with a heartbeat one goes per heartbeat regardless.
	list := showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_SAMPLE, SuppressRedundant: true})
	st, cancel = newSubStream(t, 0, nil, subscribe(list))
	done = serveAsync(r, st)
	st.wait(t, 2)
	time.Sleep(100 * time.Millisecond)
	if st.count() != 2 {
		t.Fatalf("%d messages: unchanged samples were not suppressed", st.count())
	}
	setAnswer(`{"state":"Established"}`)
	st.wait(t, 3)
	cancel()
	<-done
	list = showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_SAMPLE, SuppressRedundant: true, HeartbeatInterval: uint64(50 * time.Millisecond)})
	st, cancel = newSubStream(t, 0, nil, subscribe(list))
	done = serveAsync(r, st)
	st.wait(t, 4)
	cancel()
	<-done

	// updates_only: no first round, the first update is the next
	// sample; a send that fails ends the RPC.
	list = showList(gpb.SubscriptionList_STREAM, &gpb.Subscription{Mode: gpb.SubscriptionMode_SAMPLE, SampleInterval: uint64(30 * time.Millisecond)})
	list.UpdatesOnly = true
	st, cancel = newSubStream(t, 2, nil, subscribe(list))
	if err := r.srv.Subscribe(st); !errors.Is(err, errCollectorGone) || !st.sent[0].GetSyncResponse() {
		t.Fatalf("updates_only: %v %v", err, st.sent)
	}
	cancel()
	st, cancel = newSubStream(t, 1, nil, subscribe(list))
	if err := r.srv.Subscribe(st); !errors.Is(err, errCollectorGone) {
		t.Fatalf("sync_response not sent: %v", err)
	}
	cancel()
	list.UpdatesOnly = false
	st, cancel = newSubStream(t, 1, nil, subscribe(list))
	if err := r.srv.Subscribe(st); !errors.Is(err, errCollectorGone) {
		t.Fatalf("first round not sent: %v", err)
	}
	cancel()
}
