// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"testing"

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
