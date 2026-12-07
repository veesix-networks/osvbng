// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The state module with two actions: one on the config false list
// entry (the subscriber's shape, served by a provider), one on the
// config true container (the circuit's and the group's shape, held
// by running).
const actionModule = `module ao {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:ao";
  prefix ao;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-10-28 { description "test"; reference "test"; }
  container ports {
    description "ps";
    action audit { description "no component serves this one"; }
    list port {
      key "name";
      description "p";
      leaf name { type leafref { path "../config/name"; } description "n"; }
      container config { description "c"; leaf name { type vt:name; description "n"; } }
      container state { config false; description "s"; leaf name { type vt:name; description "n"; } }
      action bounce {
        description "b";
        input { leaf message { type string; description "m"; } leaf times { type uint8; description "t"; } }
        output { leaf bounced { type uint32; description "b"; } leaf-list members { type string; description "m"; } }
      }
    }
  }
  container inventory {
    config false;
    description "i";
    container items {
      description "w";
      list item {
        key "id";
        description "e";
        leaf id { type leafref { path "../state/id"; } description "k"; }
        container state { description "s"; leaf id { type vt:name; description "i"; } }
        action reset {
          description "r";
          output { leaf outcome { type enumeration { enum DONE { description "d"; } } description "o"; } }
        }
      }
    }
  }
}`

type itemsProvider struct{ ids []string }

func (itemsProvider) Prefix() config.Path { return config.MustParsePath("/inventory") }
func (p itemsProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	for _, id := range p.ids {
		if err := v.Set(config.MustParsePath("/inventory/items/item[id="+id+"]/state/id"), id); err != nil {
			return err
		}
	}
	return nil
}

type recordingHandler struct {
	path config.Path
	mu   sync.Mutex
	got  []config.ActionCall
	out  map[string]any
	err  error
}

func (h *recordingHandler) Action() config.Path { return h.path }
func (h *recordingHandler) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, call)
	return h.out, h.err
}

// A logger whose lines the test reads back (the audit line).
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(strings.TrimSpace(l.buf.String()), "\n")
}

// OS-31, OS-32, OS-33 (ADR 0044 point 8; rfc7950 7.15; rfc8342 6.2):
// the Action RPC runs under gNMI's credentials, resolves the path onto
// the schema's action, refuses an action on a node absent from the
// operational state with NotFound, types the input, hands the
// principal and the input to the handler, encodes the output, and
// writes the audit line with principal, frontend, target and outcome
// for the success and for every refusal.
func TestActionRPCAuthAuditAndNotFound(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 16)
	t.Cleanup(b.Close)
	bounce := &recordingHandler{path: config.MustParsePath("/ports/port/bounce"), out: map[string]any{"bounced": uint32(2), "members": []string{"up-1", "up-2"}}}
	reset := &recordingHandler{path: config.MustParsePath("/inventory/items/item/reset"), err: status.Error(codes.FailedPrecondition, "nothing pending")}
	comp, err := config.New(slog.Default(), b, config.ComponentOptions{Persistence: config.NewMemory(10)},
		config.Registration{Component: "ao", Modules: []config.Module{{Name: "ao", YANG: actionModule}},
			State: []config.StateProvider{itemsProvider{ids: []string{"a"}}}, Actions: []config.ActionHandler{bounce, reset}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	t.Cleanup(func() { _ = comp.Stop(context.Background()) })
	sink := &logSink{}
	log := slog.New(slog.NewJSONHandler(sink, nil))
	auth := &StaticAuth{Passwords: map[string]string{"op": "secret"}, Tokens: map[string]string{"tok1": "controller"}}
	srv := New(log, comp.Datastore(), Options{Bus: b, Auth: auth, State: comp, Actions: comp})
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
	mi := miv1.NewManagementServiceClient(conn)
	// A port in running, the item from the provider.
	if _, err := comp.Datastore().Transaction(config.CommitRequest{Principal: "t", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.MustParsePath("/ports/port[name=p1]"), map[string]any{"config": map[string]any{"name": "p1"}}, true)
	}); err != nil {
		t.Fatal(err)
	}

	bg := context.Background()
	if _, err := mi.Action(bg, &miv1.ActionRequest{Path: "/ports/port[name=p1]/bounce"}); code(err) != codes.Unauthenticated {
		t.Fatalf("no credentials: %v", err)
	}
	op := metadata.AppendToOutgoingContext(bg, "username", "op", "password", "secret")
	tok := metadata.AppendToOutgoingContext(bg, "authorization", "Bearer tok1")

	// The success: input typed, principal and keyed path handed over,
	// output encoded per RFC 7951.
	resp, err := mi.Action(op, &miv1.ActionRequest{Path: "/ports/port[name=p1]/bounce", Input: `{"message": "drain", "times": 3}`})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetOutput() != `{"bounced":2,"members":["up-1","up-2"]}` {
		t.Fatalf("output %s", resp.GetOutput())
	}
	bounce.mu.Lock()
	call := bounce.got[0]
	bounce.mu.Unlock()
	if call.Principal != "op" || call.Path.String() != "/ports/port[name=p1]/bounce" || call.Input["message"] != "drain" || call.Input["times"] != "3" {
		t.Fatalf("call %+v", call)
	}

	// The refusals, each with its code: an absent node (NotFound,
	// rfc8342 6.2) for a port not in running and an item the provider
	// does not hold; no such action (InvalidArgument); a bad path; an
	// input leaf the action does not declare or a value its type
	// refuses; the handler's own status passed through.
	for name, c := range map[string]struct {
		path, input string
		want        codes.Code
	}{
		"absent port":         {"/ports/port[name=p9]/bounce", "", codes.NotFound},
		"absent item":         {"/inventory/items/item[id=z]/reset", "", codes.NotFound},
		"no such action":      {"/ports/port[name=p1]/flap", "", codes.InvalidArgument},
		"keys missing":        {"/ports/port/bounce", "", codes.InvalidArgument},
		"bad path":            {"ports/port/bounce", "", codes.InvalidArgument},
		"unknown input":       {"/ports/port[name=p1]/bounce", `{"size": 1}`, codes.InvalidArgument},
		"bad input value":     {"/ports/port[name=p1]/bounce", `{"times": 300}`, codes.InvalidArgument},
		"input not an object": {"/ports/port[name=p1]/bounce", `[1]`, codes.InvalidArgument},
		"handler's status":    {"/inventory/items/item[id=a]/reset", "", codes.FailedPrecondition},
		"no component serves": {"/ports/audit", "", codes.Unimplemented},
	} {
		_, err := mi.Action(tok, &miv1.ActionRequest{Path: c.path, Input: c.input})
		if code(err) != c.want {
			t.Fatalf("%s: %v, want %s", name, err, c.want)
		}
	}
	// A handler's error with no status is Internal.
	bounce.mu.Lock()
	bounce.err = errors.New("lost the plot")
	bounce.mu.Unlock()
	if _, err := mi.Action(tok, &miv1.ActionRequest{Path: "/ports/port[name=p1]/bounce"}); code(err) != codes.Internal {
		t.Fatalf("plain handler error: %v", err)
	}
	// An instance serving no actions refuses with Unimplemented.
	bare := New(log, comp.Datastore(), Options{Auth: auth})
	direct := metadata.NewIncomingContext(bg, metadata.Pairs("username", "op", "password", "secret"))
	if _, err := bare.Action(direct, &miv1.ActionRequest{Path: "/ports/port[name=p1]/bounce"}); code(err) != codes.Unimplemented {
		t.Fatalf("no actions: %v", err)
	}

	// The audit line (OS-33): one per call, the success with its
	// output, each refusal with its reason, the principal of the
	// credentials used.
	deadline := time.Now().Add(2 * time.Second)
	var audit []string
	for time.Now().Before(deadline) {
		audit = audit[:0]
		for _, l := range sink.lines() {
			if strings.Contains(l, `"frontend":"mi"`) {
				audit = append(audit, l)
			}
		}
		if len(audit) >= 13 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(audit) != 13 {
		t.Fatalf("%d audit lines:\n%s", len(audit), strings.Join(audit, "\n"))
	}
	ok := audit[0]
	for _, want := range []string{`"msg":"action"`, `"principal":"op"`, `"target":"/ports/port[name=p1]/bounce"`, `"input":"{\"message\": \"drain\", \"times\": 3}"`, `"outcome":"{\"bounced\":2,\"members\":[\"up-1\",\"up-2\"]}"`} {
		if !strings.Contains(ok, want) {
			t.Fatalf("audit line lacks %s: %s", want, ok)
		}
	}
	refused := 0
	for _, l := range audit[1:] {
		if strings.Contains(l, `"msg":"action refused"`) && strings.Contains(l, `"principal":"controller"`) && strings.Contains(l, `"outcome":"rpc error`) {
			refused++
		}
	}
	if refused != 11 {
		t.Fatalf("%d refusals audited:\n%s", refused, strings.Join(audit, "\n"))
	}
	if last := audit[len(audit)-1]; !strings.Contains(last, "not served by this instance") {
		t.Fatalf("the bare instance's refusal: %s", last)
	}
}
