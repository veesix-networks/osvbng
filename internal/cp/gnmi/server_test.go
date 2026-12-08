// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

const testModule = `module t {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:t";
  prefix t;
  import osvbng-types { prefix vt; }
  import osvbng-extensions { prefix osvbng; }
  revision 2026-10-16 { description "test"; }
  container system {
    leaf hostname { type vt:name; mandatory true; }
    leaf mtu { type uint16 { range "68..9216"; } default 1500; }
    leaf big { type uint64; }
    leaf-list dns { type string; }
    leaf secret { type string; osvbng:sensitive; }
    container st { config false; leaf up { type boolean; } }
  }
  container ports {
    list port {
      key "name";
      leaf name { type vt:name; }
      leaf vlan { type vt:vlan-id; }
      leaf key { type string; osvbng:sensitive; }
    }
  }
}`

type rig struct {
	ds     *config.Datastore
	bus    *bus.Local
	client gpb.GNMIClient
	mi     miv1.ManagementServiceClient
	srv    *Server
}

func newRig(t *testing.T, auth Authenticator) *rig {
	t.Helper()
	s, err := config.Load(append(config.BaseModules(), config.Module{Name: "t", YANG: testModule}))
	if err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 16)
	t.Cleanup(b.Close)
	classify := func(c config.Change) (config.Impact, string) {
		if strings.HasSuffix(c.Path.String(), "/vlan") && c.Op == config.ChangeUpdate {
			return config.EntityDisruptive, "circuits on " + c.Path[1].Keys["name"]
		}
		return config.Hitless, ""
	}
	var ds *config.Datastore
	ds, err = config.Open(slog.Default(), s, config.DatastoreOptions{
		Persistence: config.NewMemory(10),
		Classifiers: []config.Classifier{classify},
		OnCommit: func(*config.Generation) {
			b.Publish(bus.Event{Topic: bus.TopicConfigCommitted})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(slog.Default(), ds, Options{Target: func() string { return "bng1" }, Auth: auth, Bus: b, SampleFloor: 10 * time.Millisecond})
	t.Cleanup(srv.Close)
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	srv.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &rig{ds: ds, bus: b, client: gpb.NewGNMIClient(conn), mi: miv1.NewManagementServiceClient(conn), srv: srv}
}

func gp(s string) *gpb.Path {
	p, err := config.ParsePath(s)
	if err != nil {
		panic(err)
	}
	return fromPath(p)
}

func jsonUpdate(path, js string) *gpb.Update {
	return &gpb.Update{Path: gp(path), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(js)}}}
}

func code(err error) codes.Code { return status.Code(err) }

func TestCapabilities(t *testing.T) {
	r := newRig(t, nil)
	resp, err := r.client.Capabilities(context.Background(), &gpb.CapabilityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GNMIVersion != gNMIVersion || len(resp.SupportedEncodings) != 2 {
		t.Fatalf("capabilities %+v", resp)
	}
	found := false
	for _, m := range resp.SupportedModels {
		if m.Name == "t" && m.Version == "2026-10-16" {
			found = true
		}
		// Each module reports its own organization statement: an IETF
		// module the CP loads is not ours.
		if m.Name == "osvbng-types" && m.Organization != "veesix ::networks" {
			t.Fatalf("osvbng-types organization %q", m.Organization)
		}
		if m.Name == "t" && m.Organization != "" {
			t.Fatalf("module t has no organization statement, reported %q", m.Organization)
		}
	}
	if !found {
		t.Fatalf("module t with revision not reported: %+v", resp.SupportedModels)
	}
}

func TestSetThenGet(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	// Update creates the path (CFG-18); one UpdateResult per op in
	// order delete, replace, update (CFG-16).
	resp, err := r.client.Set(ctx, &gpb.SetRequest{
		Replace: []*gpb.Update{jsonUpdate("/ports", `{"port":[{"name":"a","vlan":100}]}`)},
		Update:  []*gpb.Update{jsonUpdate("/system", `{"hostname":"bng1","big":"18446744073709551615"}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Response) != 2 || resp.Response[0].Op != gpb.UpdateResult_REPLACE || resp.Response[1].Op != gpb.UpdateResult_UPDATE {
		t.Fatalf("results %+v", resp.Response)
	}
	// Get: one notification per path, defaults in use, IETF encoding.
	get, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system"), gp("/ports/port[name=a]/vlan")}, Encoding: gpb.Encoding_JSON_IETF})
	if err != nil {
		t.Fatal(err)
	}
	if len(get.Notification) != 2 {
		t.Fatalf("notifications %d", len(get.Notification))
	}
	sys := string(get.Notification[0].Update[0].Val.GetJsonIetfVal())
	if !strings.Contains(sys, `"mtu":1500`) || !strings.Contains(sys, `"big":"18446744073709551615"`) {
		t.Fatalf("system ietf: %s", sys)
	}
	if v := string(get.Notification[1].Update[0].Val.GetJsonIetfVal()); v != "100" {
		t.Fatalf("vlan: %s", v)
	}
	// Plain JSON default encoding: 64-bit as a number.
	get, _ = r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/big")}})
	if v := string(get.Notification[0].Update[0].Val.GetJsonVal()); v != "18446744073709551615" {
		t.Fatalf("plain big: %s", v)
	}
	// Scalar typed value on a leaf.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{{Path: gp("/system/mtu"), Val: &gpb.TypedValue{Value: &gpb.TypedValue_UintVal{UintVal: 9000}}}}}); err != nil {
		t.Fatal(err)
	}
	get, _ = r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/mtu")}})
	if v := string(get.Notification[0].Update[0].Val.GetJsonVal()); v != "9000" {
		t.Fatalf("mtu after uint_val: %s", v)
	}
}

func TestGetErrorsPerBehaviorTable(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h"}`)}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path string
		enc  gpb.Encoding
		want codes.Code
	}{
		{"/system/nope", gpb.Encoding_JSON, codes.InvalidArgument},
		{"/ports/port[name=zz]", gpb.Encoding_JSON, codes.NotFound},
		{"/system", gpb.Encoding_PROTO, codes.Unimplemented},
	}
	for _, c := range cases {
		_, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp(c.path)}, Encoding: c.enc})
		if code(err) != c.want {
			t.Errorf("%s %s: want %s, got %v", c.path, c.enc, c.want, err)
		}
	}
	// STATE type with no state source: nothing of that type exists
	// under the path, which is NotFound as for any absent node.
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system")}, Type: gpb.GetRequest_STATE}); code(err) != codes.NotFound {
		t.Fatalf("state without a source: %v", err)
	}
	// CONFIG type under a config false path: nothing of that type.
	if resp, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/st")}, Type: gpb.GetRequest_CONFIG}); err != nil || len(resp.Notification) != 0 {
		t.Fatalf("config type under state: %v %v", resp, err)
	}
	// Wrong target refused (CFG-35); own target and empty accepted.
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Prefix: &gpb.Path{Target: "other"}, Path: []*gpb.Path{gp("/system")}}); code(err) != codes.InvalidArgument {
		t.Fatalf("other target: %v", err)
	}
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Prefix: &gpb.Path{Target: "bng1"}, Path: []*gpb.Path{gp("/system")}}); err != nil {
		t.Fatalf("own target: %v", err)
	}
}

func TestSetIsAtomicAndReportsPerOperation(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h"}`)}}); err != nil {
		t.Fatal(err)
	}
	// Empty set is fine (CFG-15).
	if _, err := r.client.Set(ctx, &gpb.SetRequest{}); err != nil {
		t.Fatalf("empty set: %v", err)
	}
	// Second op fails: nothing applied, overall Aborted, message names
	// the failing operation with its own code (CFG-24, CFG-25).
	_, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{
		jsonUpdate("/system", `{"mtu":9000}`),
		jsonUpdate("/system", `{"mtu":10}`),
	}})
	if code(err) != codes.Aborted || !strings.Contains(err.Error(), "operation 1 failed: InvalidArgument") {
		t.Fatalf("want Aborted naming op 1 InvalidArgument, got %v", err)
	}
	get, _ := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/mtu")}})
	if v := string(get.Notification[0].Update[0].Val.GetJsonVal()); v != "1500" {
		t.Fatalf("mtu changed by an aborted set: %s", v)
	}
	// Update to an unknown path: NotFound in the op, Aborted overall.
	_, err = r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/nope", `1`)}})
	if code(err) != codes.Aborted || !strings.Contains(err.Error(), "NotFound") {
		t.Fatalf("unknown path: %v", err)
	}
	// Delete of a missing instance is silently accepted (CFG-23);
	// delete of an invalid path is InvalidArgument.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Delete: []*gpb.Path{gp("/ports/port[name=none]")}}); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	_, err = r.client.Set(ctx, &gpb.SetRequest{Delete: []*gpb.Path{gp("/nope")}})
	if code(err) != codes.Aborted || !strings.Contains(err.Error(), "InvalidArgument") {
		t.Fatalf("delete invalid: %v", err)
	}
	// Removing the mandatory hostname is a schema violation.
	_, err = r.client.Set(ctx, &gpb.SetRequest{Delete: []*gpb.Path{gp("/system/hostname")}})
	if code(err) != codes.InvalidArgument {
		t.Fatalf("invalid tree: %v", err)
	}
}

func TestImpactAcknowledgementExtension(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{
		jsonUpdate("/system", `{"hostname":"h"}`),
		jsonUpdate("/ports", `{"port":[{"name":"a","vlan":100}]}`),
	}}); err != nil {
		t.Fatal(err)
	}
	retag := &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/ports/port[name=a]/vlan", `200`)}}
	_, err := r.client.Set(ctx, retag)
	if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "circuits on a") {
		t.Fatalf("unacknowledged disruptive set: %v", err)
	}
	opts, _ := proto.Marshal(&miv1.SetOptions{AcknowledgeImpact: []string{"entity-disruptive"}, Message: "retag a"})
	retag.Extension = []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_RegisteredExt{RegisteredExt: &gnmi_ext.RegisteredExtension{
		Id: gnmi_ext.ExtensionID_EID_EXPERIMENTAL, Msg: opts}}}}
	if _, err := r.client.Set(ctx, retag); err != nil {
		t.Fatalf("acknowledged set: %v", err)
	}
	h := r.ds.History()
	if h[len(h)-1].Message != "retag a" || h[len(h)-1].Frontend != "gnmi" {
		t.Fatalf("history %+v", h[len(h)-1])
	}
}

func TestCommitConfirmedExtension(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"base"}`)}}); err != nil {
		t.Fatal(err)
	}
	commit := func(id string, d time.Duration) *gnmi_ext.Extension {
		return &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{Id: id,
			Action: &gnmi_ext.Commit_Commit{Commit: &gnmi_ext.CommitRequest{RollbackDuration: durationpb.New(d)}}}}}
	}
	action := func(id string, a any) *gnmi_ext.Extension {
		c := &gnmi_ext.Commit{Id: id}
		switch x := a.(type) {
		case *gnmi_ext.CommitConfirm:
			c.Action = &gnmi_ext.Commit_Confirm{Confirm: x}
		case *gnmi_ext.CommitCancel:
			c.Action = &gnmi_ext.Commit_Cancel{Cancel: x}
		case *gnmi_ext.CommitSetRollbackDuration:
			c.Action = &gnmi_ext.Commit_SetRollbackDuration{SetRollbackDuration: x}
		}
		return &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: c}}
	}
	hostname := func() string {
		get, _ := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/hostname")}})
		return string(get.Notification[0].Update[0].Val.GetJsonVal())
	}
	// Commit with a long rollback, confirm with the id.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"risky"`)}, Extension: []*gnmi_ext.Extension{commit("c1", time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	// A plain Set while pending is FailedPrecondition, and so is a
	// second commit (spec 3.2.1).
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"x"`)}}); code(err) != codes.FailedPrecondition {
		t.Fatalf("set while pending: %v", err)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"x"`)}, Extension: []*gnmi_ext.Extension{commit("c2", time.Hour)}}); code(err) != codes.FailedPrecondition {
		t.Fatalf("commit while pending: %v", err)
	}
	// Wrong id on confirm is InvalidArgument (spec 3.2.2).
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{action("c9", &gnmi_ext.CommitConfirm{})}}); code(err) != codes.InvalidArgument {
		t.Fatalf("confirm wrong id: %v", err)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{action("c1", &gnmi_ext.CommitConfirm{})}}); err != nil {
		t.Fatal(err)
	}
	if hostname() != `"risky"` {
		t.Fatal("confirmed commit not kept")
	}
	// Confirm with nothing pending is FailedPrecondition.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{action("c1", &gnmi_ext.CommitConfirm{})}}); code(err) != codes.FailedPrecondition {
		t.Fatalf("confirm nothing pending: %v", err)
	}
	// Commit, shorten the rollback to 20 ms, let it revert.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"short"`)}, Extension: []*gnmi_ext.Extension{commit("c2", time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{action("c2", &gnmi_ext.CommitSetRollbackDuration{RollbackDuration: durationpb.New(20 * time.Millisecond)})}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for hostname() != `"risky"` && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hostname() != `"risky"` {
		t.Fatal("rollback duration expiry did not revert")
	}
	// Commit then cancel.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"cancelme"`)}, Extension: []*gnmi_ext.Extension{commit("c3", time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{action("c3", &gnmi_ext.CommitCancel{})}}); err != nil {
		t.Fatal(err)
	}
	if hostname() != `"risky"` {
		t.Fatal("cancel did not revert")
	}
	// A zero duration on set-rollback-duration is InvalidArgument; a
	// commit extension without an id is InvalidArgument.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"a"`)}, Extension: []*gnmi_ext.Extension{commit("", time.Hour)}}); code(err) != codes.InvalidArgument {
		t.Fatalf("commit without id: %v", err)
	}
}

func TestAuthentication(t *testing.T) {
	r := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "secret"}, Tokens: map[string]string{"tok1": "controller"}})
	bg := context.Background()
	if _, err := r.client.Capabilities(bg, &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("no credentials: %v", err)
	}
	bad := metadata.AppendToOutgoingContext(bg, "username", "op", "password", "wrong")
	if _, err := r.client.Capabilities(bad, &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("bad password: %v", err)
	}
	badTok := metadata.AppendToOutgoingContext(bg, "authorization", "Bearer nope")
	if _, err := r.client.Capabilities(badTok, &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("bad token: %v", err)
	}
	good := metadata.AppendToOutgoingContext(bg, "username", "op", "password", "secret")
	if _, err := r.client.Set(good, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h"}`)}}); err != nil {
		t.Fatal(err)
	}
	if h := r.ds.History(); h[0].Principal != "op" {
		t.Fatalf("principal recorded as %q", h[0].Principal)
	}
	tok := metadata.AppendToOutgoingContext(bg, "authorization", "Bearer tok1")
	if _, err := r.client.Set(tok, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/mtu", `9000`)}}); err != nil {
		t.Fatal(err)
	}
	if h := r.ds.History(); h[1].Principal != "controller" {
		t.Fatalf("token principal recorded as %q", h[1].Principal)
	}
}

func TestListenerCredentialsRules(t *testing.T) {
	if _, err := ListenerCredentials("0.0.0.0:9339", "", "", "", false); err == nil {
		t.Fatal("plaintext without the loopback flag accepted")
	}
	if _, err := ListenerCredentials("0.0.0.0:9339", "", "", "", true); err == nil {
		t.Fatal("insecure on a non-loopback address accepted")
	}
	if c, err := ListenerCredentials("127.0.0.1:9339", "", "", "", true); err != nil || c != nil {
		t.Fatalf("loopback insecure: %v %v", c, err)
	}
	if _, err := ListenerCredentials("0.0.0.0:9339", "cert.pem", "", "", false); err == nil {
		t.Fatal("certificate without key accepted")
	}
}

func recvUpdates(t *testing.T, stream gpb.GNMI_SubscribeClient, untilSync bool) (map[string]string, bool) {
	t.Helper()
	got := map[string]string{}
	for {
		resp, err := stream.Recv()
		if err != nil {
			return got, false
		}
		switch r := resp.Response.(type) {
		case *gpb.SubscribeResponse_Update:
			for _, u := range r.Update.Update {
				got[u.Path.String()] = string(u.Val.GetJsonVal()) + string(u.Val.GetJsonIetfVal())
			}
			for _, d := range r.Update.Delete {
				got[d.String()] = "<deleted>"
			}
			if !untilSync {
				return got, true
			}
		case *gpb.SubscribeResponse_SyncResponse:
			return got, true
		case *gpb.SubscribeResponse_Error:
			t.Fatalf("stream error %v", r.Error)
		}
	}
}

func TestSubscribeOnceAndOnChange(t *testing.T) {
	r := newRig(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{
		jsonUpdate("/system", `{"hostname":"h","mtu":9000}`),
		jsonUpdate("/ports", `{"port":[{"name":"a","vlan":100}]}`),
	}}); err != nil {
		t.Fatal(err)
	}
	// ONCE: per-leaf updates, sync_response, close (CFG-28, CFG-32).
	once, err := r.client.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := once.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/system")}, {Path: gp("/ports")}}}}}); err != nil {
		t.Fatal(err)
	}
	got, synced := recvUpdates(t, once, true)
	if !synced || len(got) != 4 || got[gp("/system/mtu").String()] != "9000" {
		t.Fatalf("once got %v synced=%v", got, synced)
	}
	if _, err := once.Recv(); err == nil {
		t.Fatal("ONCE stream did not close after sync_response")
	}
	// STREAM ON_CHANGE: initial, sync, then only the changed leaves,
	// with a delete for a removed entry and the default for a leaf
	// returning to it (CFG-29, CFG-33).
	stream, err := r.client.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{{Path: gp("/system"), Mode: gpb.SubscriptionMode_ON_CHANGE}, {Path: gp("/ports"), Mode: gpb.SubscriptionMode_ON_CHANGE}}}}}); err != nil {
		t.Fatal(err)
	}
	if got, synced := recvUpdates(t, stream, true); !synced || len(got) != 4 {
		t.Fatalf("initial %v", got)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{
		Delete: []*gpb.Path{gp("/ports/port[name=a]"), gp("/system/mtu")},
		Update: []*gpb.Update{jsonUpdate("/system/hostname", `"h2"`)},
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = recvUpdates(t, stream, false)
	if got[gp("/system/hostname").String()] != `"h2"` {
		t.Fatalf("on-change hostname: %v", got)
	}
	if got[gp("/system/mtu").String()] != "1500" {
		t.Fatalf("leaf returning to default must be an update with the default: %v", got)
	}
	if got[gp("/ports/port[name=a]").String()] != "<deleted>" {
		t.Fatalf("entry delete missing: %v", got)
	}
	// A second SubscriptionList on the same RPC: error message, RPC
	// stays open (CFG-26).
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Subscription: []*gpb.Subscription{{Path: gp("/system")}}}}}); err != nil {
		t.Fatal(err)
	}
	resp, err := stream.Recv()
	if err != nil || resp.GetError() == nil || resp.GetError().Code != uint32(codes.InvalidArgument) {
		t.Fatalf("second list: %v %v", resp, err)
	}
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system/hostname", `"h3"`)}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := recvUpdates(t, stream, false); got[gp("/system/hostname").String()] != `"h3"` {
		t.Fatalf("stream dead after the refused second list: %v", got)
	}
}

func TestSubscribeSampleAndErrors(t *testing.T) {
	r := newRig(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h"}`)}}); err != nil {
		t.Fatal(err)
	}
	stream, _ := r.client.Subscribe(ctx)
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_STREAM, UpdatesOnly: true,
		Subscription: []*gpb.Subscription{{Path: gp("/system/hostname"), Mode: gpb.SubscriptionMode_SAMPLE, SampleInterval: 0}}}}}); err != nil {
		t.Fatal(err)
	}
	// updates_only: sync_response first (CFG-34), then samples at the floor.
	resp, err := stream.Recv()
	if err != nil || !resp.GetSyncResponse() {
		t.Fatalf("first message must be sync_response: %v %v", resp, err)
	}
	// The Set's commit event can still be in flight on the bus when the
	// subscription registers, so the first update may be its change
	// notification. Nothing else commits, so the second can only be a
	// sample: two updates prove the timer, whichever came first.
	for i := 0; i < 2; i++ {
		got, _ := recvUpdates(t, stream, false)
		if got[gp("/system/hostname").String()] != `"h"` {
			t.Fatalf("update %d: %v", i, got)
		}
	}
	// Below-floor interval refused (CFG-30); POLL unimplemented (CFG-31);
	// first message without a list InvalidArgument (CFG-26); unknown
	// path Unimplemented; absent path accepted (CFG-27).
	for _, c := range []struct {
		list *gpb.SubscriptionList
		want codes.Code
	}{
		{&gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{{Path: gp("/system"), Mode: gpb.SubscriptionMode_SAMPLE, SampleInterval: 1}}}, codes.InvalidArgument},
		{&gpb.SubscriptionList{Mode: gpb.SubscriptionList_POLL, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}, codes.Unimplemented},
		{nil, codes.InvalidArgument},
		{&gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/nope")}}}, codes.Unimplemented},
		{&gpb.SubscriptionList{Mode: gpb.SubscriptionList_ONCE, Subscription: []*gpb.Subscription{{Path: gp("/ports/port[name=zz]")}}}, codes.OK},
	} {
		s, _ := r.client.Subscribe(ctx)
		req := &gpb.SubscribeRequest{}
		if c.list != nil {
			req.Request = &gpb.SubscribeRequest_Subscribe{Subscribe: c.list}
		} else {
			req.Request = &gpb.SubscribeRequest_Poll{Poll: &gpb.Poll{}}
		}
		if err := s.Send(req); err != nil {
			t.Fatal(err)
		}
		var rerr error
		for {
			_, rerr = s.Recv()
			if rerr != nil {
				break
			}
		}
		if errors.Is(rerr, context.Canceled) {
			continue
		}
		if c.want == codes.OK {
			if !errors.Is(rerr, io.EOF) && status.Code(rerr) != codes.OK {
				t.Errorf("absent path: want clean close, got %v", rerr)
			}
			continue
		}
		if status.Code(rerr) != c.want {
			t.Errorf("want %s, got %v", c.want, rerr)
		}
	}
}
