// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/goyang/pkg/yang"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var (
	schemaOnce sync.Once
	schema     *config.Schema
)

// builtinSchema is the schema osvbng renders against in the image: the
// goldens are tables and trees of the product's own modules.
func builtinSchema(t *testing.T) *config.Schema {
	t.Helper()
	schemaOnce.Do(func() {
		s, err := builtin.Schema()
		if err != nil {
			t.Fatal(err)
		}
		schema = s
	})
	return schema
}

// The answers are what the CP's Get of type STATE encodes in plain
// JSON (internal/cp/gnmi, EncodeStateJSON): an entry's keys and its
// state container, augmented blocks under their simple names, numbers
// as numbers, an identityref by its bare name. The lab's CLI cases
// hold the same layouts against the running CP beside gnmic.
var answers = map[string]string{
	"/subscriber-management/subscribers/subscriber": `[
	 {"id": "s-1", "state": {"id": "s-1", "access-protocol": "IPOE", "status": "ESTABLISHED", "circuit": "ac-1",
	   "resilience-group": "srg-1", "forwarding-member": "up-1", "mac-address": "02:00:00:00:00:01",
	   "ipv4-address": "100.64.0.10", "established-at": "2026-10-27T10:00:00Z",
	   "counters": {"in-octets": 1200, "out-octets": 3400}, "ipv4-lease": {"address": "100.64.0.10", "pool": "p4"}}},
	 {"id": "s-2", "state": {"id": "s-2", "access-protocol": "PPPOE", "status": "TERMINATING", "circuit": "ac-2",
	   "username": "alice@isp", "forwarding-member": "up-2"}}]`,
	"/access/resilience-groups/resilience-group": `[
	 {"name": "srg-1", "state": {"name": "srg-1", "virtual-mac": "02:aa:00:00:00:01", "active-member": "up-1"},
	  "members": {"member": [
	   {"user-plane": "up-1", "state": {"user-plane": "up-1", "logical-port": ["access0"], "requested-state": "ACTIVE", "operational-state": "ACTIVE", "condition": "UP"}},
	   {"user-plane": "up-2", "state": {"user-plane": "up-2", "logical-port": ["access0", "access1"], "requested-state": "BACKUP", "operational-state": "BACKUP", "condition": "UP"}}]}},
	 {"name": "srg-2", "state": {"name": "srg-2", "virtual-mac": "02:aa:00:00:00:02", "active-member": "up-3"},
	  "members": {"member": [
	   {"user-plane": "up-3", "state": {"user-plane": "up-3", "requested-state": "ACTIVE", "operational-state": "INIT", "condition": "DOWN", "detail": "no report yet"}}]}}]`,
	"/access/resilience-groups/resilience-group[name=srg-1]/members/member": `[
	   {"user-plane": "up-1", "state": {"user-plane": "up-1", "logical-port": ["access0"], "requested-state": "ACTIVE", "operational-state": "ACTIVE", "condition": "UP"}}]`,
	"/subscriber-management/ipv4-pools/ipv4-pool": `[
	 {"name": "p4", "state": {"name": "p4", "prefix": "100.64.0.0/24", "network-instance": "internet", "resilience-group": "srg-1", "allocated": 1, "free": 252}}]`,
	"/subscriber-management/aaa/radius/server-groups/server-group": `[
	 {"name": "rg", "state": {"name": "rg"}, "servers": {"server": [
	   {"address": "10.0.0.5", "state": {"address": "10.0.0.5", "auth-port": 1812, "acct-port": 1813, "secret-key": "<redacted>",
	    "counters": {"access-requests": 4, "access-accepts": 3, "access-rejects": 1}}},
	   {"address": "10.0.0.6", "state": {"address": "10.0.0.6", "auth-port": 1812, "acct-port": 1813, "dead-since": "2026-10-27T09:59:00Z",
	    "counters": {"access-requests": 2, "timeout-access-requests": 2}}}]}}]`,
	"/system/components/component": `[
	 {"name": "access", "state": {"name": "access", "applied-generation": "7", "desired-generation": "7", "last-diff-size": 0, "runs": 9, "failures": 0}},
	 {"name": "ipam", "state": {"name": "ipam", "applied-generation": "6", "desired-generation": "7", "last-diff-size": 2, "runs": 8, "failures": 1, "last-error": "pool p6 overlaps p4"}}]`,
	"/user-planes/user-plane": `[
	 {"name": "up-1", "state": {"name": "up-1", "associated": true, "dataplane": "vpp", "applied-generation": "7", "mirror-generation": "7", "desired-generation": "7", "last-audit-clean": true, "pending-dataplane-restart": false,
	   "refused-entities": 1, "refusals": {"refusal": [{"type": "dataplane_port", "id": "spare0", "state": {"type": "dataplane_port", "id": "spare0", "reason": "this node has no interface ens9", "since": "2026-12-26T09:59:00Z"}}]},
	   "host-findings": ["cpus-not-adaptive-tick", "siblings-not-isolated"],
	   "devices": {"device": [
	    {"name": "0000:41:00.0", "state": {"name": "0000:41:00.0", "pci-address": "0000:41:00.0", "kernel-name": "ens4f0", "driver": "mlx5_core", "mac": "b8:ce:f6:00:00:01", "link-up": true, "numa-node": 1, "port": "access0"}},
	    {"name": "0000:41:00.1", "state": {"name": "0000:41:00.1", "pci-address": "0000:41:00.1", "driver": "vfio-pci", "link-up": false, "numa-node": 1}}]}}}]`,
	"/system": `{"state": {"name": "bng-1", "converged": true},
	 "components": {"component": [{"name": "access", "state": {"name": "access", "applied-generation": "7", "runs": 9}}]}}`,
	"/user-planes/user-plane[name=up-1]": `{"name": "up-1", "state": {"name": "up-1", "associated": true,
	 "capabilities": {"contract-version": "1.4", "access-technology": ["IPOE", "PPPOE"]}, "applied-generation": "7"},
	 "ports": {"port": [{"name": "access0", "state": {"name": "access0", "link-up": true, "speed-mbps": 10000}}]}}`,
	// One subscriber as the detail view reads it, with its BFD session
	// (ADR 0109 point 9, BFD-71).
	"/subscriber-management/subscribers/subscriber[id=s-1]": `{"id": "s-1", "state": {"id": "s-1", "access-protocol": "IPOE", "status": "ESTABLISHED",
	 "circuit": "ac-1", "forwarding-member": "up-1", "ipv4-address": "100.64.0.10",
	 "counters": {"collected-at": "1794139260000000000", "in-octets": 1200, "in-packets": 10, "out-octets": 3400, "out-packets": 20, "probe-reflected-packets": 17},
	 "bfd": {"state": "UP", "remote-state": "UP", "local-diagnostic": "CONTROL_DETECTION_TIME_EXPIRED", "remote-diagnostic": "NONE",
	  "local-discriminator": 3000000007, "remote-discriminator": 42, "transmit-interval": 1000000, "detection-time": 3000000,
	  "detect-multiplier": 3, "remote-detect-multiplier": 3, "last-change": "1794139200000000000",
	  "rx-packets": 120, "tx-packets": 118, "rx-dropped": 2, "down-count": 1}}}`,
	"/system/state/converged": `true`,
	"/system/state/replica": `{"role": "LEADER", "name": "osvbng-cp-0", "holder": "osvbng-cp-0", "term": 3, "acquired-at": "1794139200000000000",
	 "followers": {"follower": [{"name": "osvbng-cp-1", "state": {"name": "osvbng-cp-1", "acknowledged-generation": "41", "lag": "0", "last-ack-at": "1794139260000000000"}}]}}`,
	"/system/config": ``,
	"/": `{"user-planes": {"user-plane": [{"name": "up-1", "state": {"name": "up-1", "description": "",
	 "capabilities": {"transport": []}}}]}, "system": {"state": {"name": "bng-1"}}, "later-module": {"x": 1}}`,
	"osvbng-show:/srg[user-plane=up-1]": `{"groups": [{"id": 1, "state": "active"}]}`,
}

// fake is a CP for the client: Get from answers, Subscribe from a
// script, Action recorded; it keeps what each call carried.
type fake struct {
	gpb.UnimplementedGNMIServer
	miv1.UnimplementedManagementServiceServer
	mu        sync.Mutex
	gets      []*gpb.GetRequest
	auth      []string
	subs      []*gpb.SubscribeRequest
	stream    []*gpb.SubscribeResponse
	actions   []*miv1.ActionRequest
	actionOut string
	actionErr error
	failPath  string
	subErr    error
	// later is what a path answers from its second read on, for a
	// counter that rose between two reads.
	later map[string]string
	reads map[string]int
	// The paged read (rows_test.go): what each Rows carried, the page
	// size in entries (500 when unset), and a CP that has no Rows.
	rowsReqs []*miv1.RowsRequest
	rowsPage int
	noRows   bool
	// rowsRaw is sent as a page's entries as it is, for a page that is
	// not what the CP sends.
	rowsRaw []byte
	// The read of cells (cells_test.go): a fake with cells answers the
	// subscriber list so and keeps what each such Rows carried; without,
	// it is a CP that reads no list as cells. cellsFail ends the stream
	// with an error after its first page.
	cells     bool
	cellReqs  []*miv1.RowsRequest
	cellsFail bool
	// The transaction verbs (configure_test.go): what each call
	// carried, the diff to answer, one error for every verb.
	users   []string
	enters  int
	edits   []*miv1.EditRequest
	deletes []string
	diffs   int
	commits []*miv1.CommitRequest
	changes []*miv1.Change
	txErr   error
	// commitErr fails the commit alone, after its diff was read.
	commitErr error
}

func (f *fake) seen(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.auth = append(f.auth, strings.Join(md.Get("authorization"), ","))
	f.users = append(f.users, strings.Join(md.Get("username"), ","))
}

func (f *fake) Get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.gets = append(f.gets, req)
	p := fromGNMI(nil, req.Path[0]).String()
	if o := req.Path[0].Origin; o != "" {
		p = o + ":" + p
	}
	if p == f.failPath {
		return nil, status.Error(codes.Unavailable, "the CP is going away")
	}
	js, ok := answers[p]
	if f.reads == nil {
		f.reads = map[string]int{}
	}
	f.reads[p]++
	if next, moved := f.later[p]; moved && f.reads[p] > 1 {
		js = next
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "%s has no value", p)
	}
	if js == "" {
		return &gpb.GetResponse{}, nil
	}
	return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: []*gpb.Update{{Path: req.Path[0],
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(js)}}}}}}}, nil
}

func (f *fake) Subscribe(stream grpc.BidiStreamingServer[gpb.SubscribeRequest, gpb.SubscribeResponse]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.subs = append(f.subs, req)
	script, subErr := f.stream, f.subErr
	f.mu.Unlock()
	for _, r := range script {
		if err := stream.Send(r); err != nil {
			return err
		}
	}
	return subErr
}

func (f *fake) Action(ctx context.Context, req *miv1.ActionRequest) (*miv1.ActionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.actions = append(f.actions, req)
	if f.actionErr != nil {
		return nil, f.actionErr
	}
	return &miv1.ActionResponse{Output: f.actionOut}, nil
}

// serve runs f on a loopback port, TLS when creds is set.
func serve(t *testing.T, f *fake, creds credentials.TransportCredentials) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}
	g := grpc.NewServer(opts...)
	gpb.RegisterGNMIServer(g, f)
	miv1.RegisterManagementServiceServer(g, f)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	return lis.Addr().String()
}

func run(t *testing.T, ctx context.Context, args ...string) (string, string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	code := Run(ctx, loaded(builtinSchema(t)), args, &out, &errw)
	return out.String(), errw.String(), code
}

// loaded is a schema already built, as Run asks for one.
func loaded(s *config.Schema) func() (*config.Schema, error) {
	return func() (*config.Schema, error) { return s, nil }
}

// golden compares got with testdata/<name>.golden; -update rewrites it.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs\n got:\n%s\nwant:\n%s", name, got, want)
	}
}

// Every table is the schema's: the keys, then the state leaves in
// source order, a leaf-list joined, an absent leaf "-", the entries in
// the CP's order; a list read across a wildcarded parent carries the
// parent's key first; an empty list (NotFound) is the header alone.
func TestTablesFromTheSchema(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	for _, c := range []struct{ golden, arg string }{
		{"subscribers-list", "/subscriber-management/subscribers/subscriber"},
		{"members-across-groups", "/access/resilience-groups/resilience-group/members/member"},
		{"members-of-one-group", "/access/resilience-groups/resilience-group[name=srg-1]/members/member"},
		{"empty-list", "/subscriber-management/ipv6-pools/ipv6-pool"},
		{"view-subscribers", "subscribers"},
		{"view-srg", "srg"},
		{"view-user-planes", "user-planes"},
		{"view-pools", "pools"},
		{"view-radius", "radius"},
		{"view-components", "components"},
		{"view-replica", "replica"},
	} {
		out, errw, code := run(t, context.Background(), "-addr", addr, "show", c.arg)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", c.arg, code, errw)
		}
		golden(t, c.golden, out)
	}
	// A list read across a wildcard is one Get of the list above it,
	// of type STATE in plain JSON; nothing else is read.
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := fromGNMI(nil, f.gets[1].Path[0]).String(); got != "/access/resilience-groups/resilience-group" {
		t.Errorf("wildcard read %s", got)
	}
	for _, g := range f.gets {
		if g.Type != gpb.GetRequest_STATE || g.Encoding != gpb.Encoding_JSON {
			t.Errorf("get %v type %v encoding %v", g.Path, g.Type, g.Encoding)
		}
	}
}

// A container or an entry is a tree in source order, an entry's keys
// in its header; a leaf is its value; a UP show is its JSON.
func TestTreeInSourceOrder(t *testing.T) {
	addr := serve(t, &fake{}, nil)
	for _, c := range []struct{ golden, arg string }{
		{"tree-system", "/system"},
		{"tree-user-plane", "/user-planes/user-plane[name=up-1]"},
		{"tree-subscriber-bfd", "/subscriber-management/subscribers/subscriber[id=s-1]"},
		{"tree-leaf", "/system/state/converged"},
		{"tree-show", "osvbng-show:/srg[user-plane=up-1]"},
	} {
		out, errw, code := run(t, context.Background(), "-addr", addr, "show", c.arg)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", c.arg, code, errw)
		}
		golden(t, c.golden, out)
	}
	// An absent node is the CP's NotFound, exit 1.
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "/user-planes/user-plane[name=up-9]"); code != 1 || !strings.Contains(errw, "NotFound") {
		t.Errorf("absent entry: exit %d %q", code, errw)
	}
	// A container nothing is under is an answer: no dead peer prints
	// nothing and exits 0, where a leaf with no value is still NotFound.
	if out, errw, code := run(t, context.Background(), "-addr", addr, "show", "/subscriber-management/l2tp/dead-peers"); code != 0 || out != "" {
		t.Errorf("empty container: exit %d out %q err %q", code, out, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", addr, "show", "/subscriber-management/l2tp/statistics/state/counters/tunnels-opened"); code != 1 || !strings.Contains(errw, "NotFound") {
		t.Errorf("leaf with no value: exit %d %q", code, errw)
	}
}

// Paths the schema refuses never reach the CP.
func TestPathsRefusedBeforeTheCall(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	for _, arg := range []string{
		"/nothing",
		"nothing",
		"system nothing",
		"/system[name=x]",
		"/user-planes/user-plane[id=x]",
		"/user-planes/user-plane/state",
		"/access/resilience-groups/resilience-group/members/member[user-plane=up-1]",
		"other:/x",
	} {
		if _, _, code := run(t, context.Background(), "-addr", addr, "show", arg); code != 1 {
			t.Errorf("%s: exit %d", arg, code)
		}
	}
	if len(f.gets) != 0 {
		t.Errorf("%d reads reached the CP", len(f.gets))
	}
}

// Every view resolves to a list and every column is a leaf of it.
func TestViewsAgainstTheSchema(t *testing.T) {
	s := builtinSchema(t)
	for name, tables := range views {
		for _, tb := range tables {
			p, err := config.ParsePath(tb.path)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			plan, ok, err := planList(s, p)
			if tb.columns == nil {
				// A tree view names a container.
				if e, rerr := s.Resolve(p); err != nil || ok || rerr != nil || e == nil || !e.IsDir() || e.IsList() {
					t.Fatalf("view %s: %s is not a container (%v %v)", name, tb.path, err, rerr)
				}
				continue
			}
			if err != nil || !ok {
				t.Fatalf("view %s: %s is not a list (%v)", name, tb.path, err)
			}
			if _, err := selectColumns(s, plan.lists, tb.columns); err != nil {
				t.Errorf("view %s: %v", name, err)
			}
		}
	}
	plan, _, _ := planList(s, config.MustParsePath("/system/components/component"))
	for _, bad := range []string{"nothing", "counters/runs", "state"} {
		if _, err := selectColumns(s, plan.lists, []string{bad}); err == nil {
			t.Errorf("column %s accepted", bad)
		}
	}
}

// Every verb names an action the schema holds, keyed by the list it
// acts on.
func TestVerbsAgainstTheSchema(t *testing.T) {
	s := builtinSchema(t)
	for _, v := range verbs {
		if _, _, err := s.Action(v.path([]string{"x", "y"}), true); err != nil {
			t.Errorf("%v: %v", v.words, err)
		}
	}
}

// The verbs call the Action RPC with the keyed path and the message,
// and print the output as a tree; a refusal is the status, exit 1.
func TestActionVerbs(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	for _, c := range []struct {
		args       []string
		path, in   string
		out, print string
	}{
		{[]string{"clear", "subscriber", "s-1", "-m", "ticket 42"}, "/subscriber-management/subscribers/subscriber[id=s-1]/clear", `{"message":"ticket 42"}`, `{"outcome":"TERMINATING"}`, "outcome: TERMINATING\n"},
		{[]string{"clear", "circuit", "ac-1"}, "/access/circuits/circuit[id=ac-1]/clear-sessions", `{}`, `{"sessions-ended":2,"bindings-released":1}`, "sessions-ended: 2\nbindings-released: 1\n"},
		{[]string{"announce", "srg-1"}, "/access/resilience-groups/resilience-group[name=srg-1]/announce", `{}`, `{"announced-to":["up-1"]}`, "announced-to: up-1\n"},
		{[]string{"nat", "reverse", "203.0.113.1", "2001"}, "/nat/reverse", `{"outside-address":"203.0.113.1","port":"2001"}`,
			`{"pool":"det","allocation":"DETERMINISTIC","network-instance":"default","inside-address":"100.64.0.5","session-id":"s-1"}`,
			"pool: det\nallocation: DETERMINISTIC\nnetwork-instance: default\ninside-address: 100.64.0.5\nsession-id: s-1\n"},
	} {
		f.actionOut = c.out
		out, errw, code := run(t, context.Background(), append([]string{"-addr", addr}, c.args...)...)
		if code != 0 {
			t.Fatalf("%v: exit %d %s", c.args, code, errw)
		}
		last := f.actions[len(f.actions)-1]
		if last.Path != c.path || last.Input != c.in {
			t.Errorf("%v: called %s %s", c.args, last.Path, last.Input)
		}
		if out != c.print {
			t.Errorf("%v: printed %q", c.args, out)
		}
	}
	f.actionErr = status.Error(codes.FailedPrecondition, "no member holds srg-9 active")
	if _, errw, code := run(t, context.Background(), "-addr", addr, "announce", "srg-9"); code != 1 || errw != "osvbng: FailedPrecondition: no member holds srg-9 active\n" {
		t.Errorf("refusal: exit %d %q", code, errw)
	}
	f.actionErr, f.actionOut = nil, "not json"
	if _, _, code := run(t, context.Background(), "-addr", addr, "announce", "srg-1"); code != 1 {
		t.Errorf("bad output: exit %d", code)
	}
}

// watch prints a line per update and per delete, and sync, from one
// ON_CHANGE subscription of the path in plain JSON.
func TestWatchLines(t *testing.T) {
	ts := time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC).UnixNano()
	prefix := toGNMI(config.MustParsePath("/subscriber-management/subscribers/subscriber[id=s-1]"))
	jv := func(s string) *gpb.TypedValue {
		return &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(s)}}
	}
	f := &fake{stream: []*gpb.SubscribeResponse{
		{Response: &gpb.SubscribeResponse_Update{Update: &gpb.Notification{Timestamp: ts, Prefix: prefix,
			Update: []*gpb.Update{{Path: toGNMI(config.MustParsePath("/state/status")), Val: jv(`"ESTABLISHED"`)}}}}},
		{Response: &gpb.SubscribeResponse_SyncResponse{SyncResponse: true}},
		{Response: &gpb.SubscribeResponse_Update{Update: &gpb.Notification{Timestamp: ts + int64(time.Second), Prefix: prefix,
			Update: []*gpb.Update{{Path: toGNMI(config.MustParsePath("/state/status")), Val: jv(`"TERMINATING"`)}}}}},
		{Response: &gpb.SubscribeResponse_Update{Update: &gpb.Notification{Timestamp: ts + 2*int64(time.Second),
			Delete: []*gpb.Path{prefix}}}},
	}}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "watch", "/subscriber-management/subscribers")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errw)
	}
	golden(t, "watch", out)
	sub := f.subs[0].GetSubscribe()
	if sub.Mode != gpb.SubscriptionList_STREAM || sub.Encoding != gpb.Encoding_JSON || sub.Subscription[0].Mode != gpb.SubscriptionMode_ON_CHANGE {
		t.Errorf("subscription %v", sub)
	}
	// A value that is not JSON ends the watch with an error.
	f.stream = []*gpb.SubscribeResponse{{Response: &gpb.SubscribeResponse_Update{Update: &gpb.Notification{
		Update: []*gpb.Update{{Path: prefix, Val: &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "x"}}}}}}}}
	if _, _, code := run(t, context.Background(), "-addr", addr, "watch", "/subscriber-management/subscribers"); code != 1 {
		t.Errorf("non-JSON value: exit %d", code)
	}
	if _, _, code := run(t, context.Background(), "-addr", addr, "watch", "/nothing"); code != 1 {
		t.Errorf("unknown path: exit %d", code)
	}
}

// Over TLS the CA verifies the CP and the token rides every call as a
// bearer; a token is refused before dialing the plaintext listener.
func TestClientOverTLSWithToken(t *testing.T) {
	dir := t.TempDir()
	cert, caFile := selfSigned(t, dir)
	f := &fake{actionOut: `{"outcome":"DELETED"}`}
	addr := serve(t, f, credentials.NewServerTLSFromCert(&cert))
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	if _, errw, code := run(t, context.Background(), "-addr", addr, "-ca", caFile, "-token-file", tok, "show", "/system/state/converged"); code != 0 {
		t.Fatalf("tls show: exit %d %s", code, errw)
	}
	if _, errw, code := run(t, context.Background(), "-addr", addr, "-ca", caFile, "-token-file", tok, "clear", "subscriber", "s-1"); code != 0 {
		t.Fatalf("tls action: exit %d %s", code, errw)
	}
	for _, a := range f.auth {
		if a != "Bearer s3cret" {
			t.Errorf("authorization %q", a)
		}
	}
	// Without the CA, the certificate does not verify.
	if _, _, code := run(t, context.Background(), "-addr", addr, "-ca", filepath.Join(dir, "token"), "show", "/system"); code != 1 {
		t.Errorf("a CA file with no certificate: exit %d", code)
	}
	plain := serve(t, &fake{}, nil)
	if _, errw, code := run(t, context.Background(), "-addr", plain, "-token-file", tok, "show", "/system"); code != 1 || !strings.Contains(errw, "a token needs TLS") {
		t.Errorf("token over plaintext: exit %d %q", code, errw)
	}
	for _, args := range [][]string{
		{"-addr", addr, "-ca", filepath.Join(dir, "missing"), "show", "/system"},
		{"-addr", addr, "-ca", caFile, "-token-file", filepath.Join(dir, "missing"), "show", "/system"},
		{"-addr", "no-port", "show", "/system"},
	} {
		if _, _, code := run(t, context.Background(), args...); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, nil, 0o600)
	if _, _, code := run(t, context.Background(), "-addr", addr, "-ca", caFile, "-token-file", empty, "show", "/system"); code != 1 {
		t.Errorf("empty token: exit %d", code)
	}
}

// The root is a tree of every module by name; a name the client's
// schema lacks (a newer CP) still prints, as JSON; an empty string
// and an empty leaf-list print as such. The CP's failures are the
// exit code, never a partial table.
func TestEdges(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	_, port, _ := net.SplitHostPort(addr)
	out, errw, code := run(t, context.Background(), "-addr", "localhost:"+port, "show", "/")
	if code != 0 {
		t.Fatalf("root: exit %d %s", code, errw)
	}
	golden(t, "tree-root", out)
	f.failPath = "/subscriber-management/ipv4-pools/ipv4-pool"
	for _, args := range [][]string{
		{"show", "pools"},
		{"show", "osvbng-show:/srg[x"},
		{"show", "osvbng-show:/srg[user-plane=up-9]"},
		{"watch", "nope"},
	} {
		if _, _, code := run(t, context.Background(), append([]string{"-addr", addr}, args...)...); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	// A container the CP holds nothing under prints nothing, by its
	// plain name or its module's.
	for _, path := range []string{"/osvbng-system:system", "/system/config"} {
		if out, errw, code := run(t, context.Background(), "-addr", addr, "show", path); code != 0 || out != "" {
			t.Errorf("show %s: exit %d out %q err %q", path, code, out, errw)
		}
	}
	f.subErr = status.Error(codes.ResourceExhausted, "too many streams")
	if _, errw, code := run(t, context.Background(), "-addr", addr, "watch", "/system"); code != 1 || !strings.Contains(errw, "ResourceExhausted") {
		t.Errorf("stream refused: exit %d %q", code, errw)
	}
	// A CP that is not there.
	lis, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := lis.Addr().String()
	lis.Close()
	for _, verb := range []string{"show", "watch"} {
		if _, _, code := run(t, context.Background(), "-addr", dead, verb, "/system"); code != 1 {
			t.Errorf("%s with no CP: exit %d", verb, code)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"show", "/a", "b"},
		{"watch"},
		{"clear"},
		{"clear", "subscriber"},
		{"clear", "subscriber", "s-1", "extra"},
		{"clear", "subscriber", "s-1", "-x"},
		{"nat", "reverse", "203.0.113.1"},
		{"frob"},
		{"-nope"},
	} {
		if _, _, code := run(t, context.Background(), args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	out, _, code := run(t, context.Background(), "show")
	if code != 0 || out != "components, pools, radius, replica, srg, subscribers, user-planes, workers\n" {
		t.Errorf("view list: %d %q", code, out)
	}
}

// selfSigned writes a CA-less self-signed certificate for 127.0.0.1
// and returns it with the PEM file a client trusts.
func selfSigned(t *testing.T, dir string) (tls.Certificate, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "osvbng-cp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, ca
}

// A Get's reply is one message: `show subscribers` with more
// subscribers than fit gRPC's default of 4 MiB is printed whole,
// every row of it (found at 65,000 subscribers on the load rig, where
// the reply is 56 MiB). A show of a list reads pages since osvbng #785
// and no message of it is that large; the one message is still what a
// CP from before that answers, and what a tree of a large node is.
func TestAListLargerThanTheDefaultMessageIsShown(t *testing.T) {
	const n = 40000
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id": "s-%d", "state": {"id": "s-%d", "access-protocol": "IPOE", "status": "ESTABLISHED", "circuit": "ac-1", "mac-address": "02:00:00:00:00:01", "ipv4-address": "100.64.0.10"}}`, i, i)
	}
	b.WriteString("]")
	if b.Len() < 5<<20 {
		t.Fatalf("the reply is %d octets, under the default limit", b.Len())
	}
	const path = "/subscriber-management/subscribers/subscriber"
	small := answers[path]
	answers[path] = b.String()
	t.Cleanup(func() { answers[path] = small })
	addr := serve(t, &fake{noRows: true}, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "show", "subscribers")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errw)
	}
	if rows := strings.Count(out, "ESTABLISHED"); rows != n {
		t.Fatalf("%d rows of %d", rows, n)
	}
}

// UPL-10: a counter is what it rose by, for the row of the same keys; a row
// that was not there, or a counter that started again, has none, and what is
// not a counter is as it reads.
func TestRiseIsOfTheSameRow(t *testing.T) {
	entry := func(queue, worker, packets string) row {
		return row{parents: []string{"up-1"}, entry: map[string]any{"queue": json.Number(queue),
			"state": map[string]any{"worker": json.Number(worker), "counters": map[string]any{"in-packets": packets}}}}
	}
	plan := listPlan{lists: []*yang.Entry{{Key: "queue"}}}
	cols := []column{{name: "worker", path: []string{"state", "worker"}}, {name: "in-packets", path: []string{"state", "counters", "in-packets"}}}
	now := []row{entry("1", "4", "150"), entry("0", "3", "18446744073709551615"), entry("2", "5", "7"), entry("3", "6", "9")}
	rise(plan, cols, []row{entry("0", "3", "18446744073709551610"), entry("1", "4", "100"), entry("2", "5", "8")}, now)
	var out strings.Builder
	if err := writeTable(&out, cols, now); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out.String()); !slices.Equal(got, []string{"worker", "in-packets", "4", "50", "3", "5", "5", "-", "6", "-"}) {
		t.Fatalf("rise %v", got)
	}
}
