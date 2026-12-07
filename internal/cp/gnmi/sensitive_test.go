// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// osvbng:sensitive over gNMI (ADR 0061, amendment of 2026-12-02): a
// principal that may write the configuration reads a secret as stored,
// on the leaf, on its container, on a whole list and in Subscribe, so
// that a Get fed back to a Set leaves every secret as it was. The
// frontend once replaced the value with a placeholder, which a Set of
// what was read then stored as the secret.
func TestSensitiveLeavesReadAsStored(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{
		jsonUpdate("/system", `{"hostname":"bng1","secret":"hunter2"}`),
		jsonUpdate("/ports", `{"port":[{"name":"a","vlan":100,"key":"k1"},{"name":"b","vlan":200}]}`),
	}}); err != nil {
		t.Fatal(err)
	}
	get, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/secret"), gp("/system"), gp("/ports")}, Encoding: gpb.Encoding_JSON_IETF})
	if err != nil {
		t.Fatal(err)
	}
	vals := make([][]byte, 0, 3)
	for _, n := range get.Notification {
		vals = append(vals, n.Update[0].Val.GetJsonIetfVal())
	}
	if string(vals[0]) != `"hunter2"` || !strings.Contains(string(vals[1]), `"secret":"hunter2"`) || !strings.Contains(string(vals[2]), `"key":"k1"`) {
		t.Fatalf("values %q", vals)
	}
	// The round trip: what Get returned for the two containers replaces
	// them, and running holds what it held.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Replace: []*gpb.Update{
		{Path: gp("/system"), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: vals[1]}}},
		{Path: gp("/ports"), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: vals[2]}}},
	}}); err != nil {
		t.Fatal(err)
	}
	tree, _ := r.ds.Running()
	var sys struct {
		Secret string `json:"secret"`
	}
	if err := tree.Decode(config.MustParsePath("/system"), &sys); err != nil || sys.Secret != "hunter2" {
		t.Fatalf("the secret after the round trip: %q %v", sys.Secret, err)
	}
	if n, err := tree.Get(config.MustParsePath("/ports/port[name=a]/key")); err != nil || n.Lexical() != "k1" {
		t.Fatalf("the list entry's key after the round trip: %v %v", n, err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := r.client.Subscribe(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}}}); err != nil {
		t.Fatal(err)
	}
	got, _ := recvUpdates(t, stream, true)
	if got[gp("/system/secret").String()] != `"hunter2"` || got[gp("/system/hostname").String()] != `"bng1"` {
		t.Fatalf("subscribe %v", got)
	}
}
