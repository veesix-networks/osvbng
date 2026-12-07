// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// A conventions-shaped module with two actions: one on a config false
// list entry (the subscriber's shape), one on a config true container.
const actionModule = `module am {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:am";
  prefix am;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-10-28 { description "test"; reference "test"; }
  container system {
    description "s";
    container config { description "c"; leaf hostname { type vt:name; description "h"; } }
    container state { config false; description "st"; leaf hostname { type vt:name; description "h"; } }
    action ping {
      description "p";
      input { leaf count { type uint8 { range "1..10"; } description "n"; } }
      output { leaf replies { type uint32; description "r"; } leaf-list names { type string; description "ns"; } leaf-list codes { type uint8; description "cs"; } leaf ok { type boolean; description "o"; } }
    }
    action bare { description "neither input nor output"; }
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
          input { leaf message { type string; description "m"; } }
          output { leaf outcome { type enumeration { enum DONE { description "d"; } enum NOTHING { description "n"; } } description "o"; } }
        }
      }
    }
  }
}`

type echoHandler struct {
	path  Path
	calls []ActionCall
	out   map[string]any
	err   error
}

func (h *echoHandler) Action() Path { return h.path }
func (h *echoHandler) Invoke(_ context.Context, call ActionCall) (map[string]any, error) {
	h.calls = append(h.calls, call)
	return h.out, h.err
}

// OS-31 (rfc7950 7.15, ADR 0044 point 8): the loader keeps an action
// beside the node it is defined on, out of the data tree (no data path
// names it, no Get or Set reaches it), resolves a keyed path onto it,
// types its input and output against the leaves it declares, and the
// conventions check it as a node (YM-1, YM-3, YM-13); an rpc at the
// module's top is still refused silently as before.
func TestLoaderKeepsActionsOutOfTheDataTree(t *testing.T) {
	s, err := Load(append(BaseModules(), Module{Name: "am", YANG: actionModule}), WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	// An action with neither input nor output is an action too (goyang
	// gives it no RPC block; the loader knows it by its statement).
	got := s.Actions()
	if len(got) != 3 || got[0].String() != "/inventory/items/item/reset" || got[1].String() != "/system/bare" || got[2].String() != "/system/ping" {
		t.Fatalf("actions %v", got)
	}
	_, bare, err := s.Action(MustParsePath("/system/bare"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActionInput(bare, map[string]any{"x": "1"}); err == nil {
		t.Fatal("an action with no input took a leaf")
	}
	if out, err := s.ActionOutput(bare, nil); err != nil || len(s.EncodeActionOutput(bare, out, true)) != 0 {
		t.Fatalf("no output: %v %v", out, err)
	}
	for _, p := range []string{"/system/ping", "/inventory/items/item[id=a]/reset"} {
		if _, err := s.Resolve(MustParsePath(p)); err == nil {
			t.Fatalf("%s resolved as a data path", p)
		}
	}
	if kids := s.Children(s.top["system"]); kids["ping"] != nil {
		t.Fatal("the action is a data child")
	}
	node, a, err := s.Action(MustParsePath("/inventory/items/item[id=a]/reset"), true)
	if err != nil || node.String() != "/inventory/items/item[id=a]" || a.Name != "reset" {
		t.Fatalf("resolve: %v %v %v", node, a, err)
	}
	for _, bad := range []string{"/system", "/system/pong", "/inventory/items/item/reset", "/system/ping[x=1]", "/nowhere/ping"} {
		if _, _, err := s.Action(MustParsePath(bad), true); !errors.Is(err, ErrNoSchemaNode) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	// The input typed as a leaf is: a number for uint8 in range, a
	// string for the message, a leaf the input does not declare refused.
	_, ping, _ := s.Action(MustParsePath("/system/ping"), true)
	if _, _, err := s.Action(MustParsePath("/inventory/items/item/reset"), false); err != nil {
		t.Fatalf("keyless schema path: %v", err)
	}
	in, err := s.ActionInput(ping, map[string]any{"count": json.Number("3")})
	if err != nil || in["count"] != "3" {
		t.Fatalf("input %v %v", in, err)
	}
	if _, err := s.ActionInput(ping, map[string]any{"count": json.Number("11")}); err == nil || !strings.Contains(err.Error(), "range") {
		t.Fatalf("out of range accepted: %v", err)
	}
	if _, err := s.ActionInput(ping, map[string]any{"size": "x"}); err == nil || !strings.Contains(err.Error(), "no input leaf size") {
		t.Fatalf("unknown input accepted: %v", err)
	}
	if _, err := s.ActionInput(a, nil); err != nil {
		t.Fatalf("empty input: %v", err)
	}
	// The output the same way, then encoded per RFC 7951.
	out, err := s.ActionOutput(ping, map[string]any{"replies": uint32(2), "names": []string{"x", "y"}, "ok": true})
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := json.Marshal(s.EncodeActionOutput(ping, out, true))
	if string(enc) != `{"names":["x","y"],"ok":true,"replies":2}` {
		t.Fatalf("encoded %s", enc)
	}
	if _, err := s.ActionOutput(ping, map[string]any{"replies": "x"}); err == nil {
		t.Fatal("a bad output value accepted")
	}
	// A leaf-list as JSON decodes it, a scalar where a list belongs, a
	// list item its type refuses.
	if out, err := s.ActionOutput(ping, map[string]any{"codes": []any{json.Number("7")}}); err != nil || len(out["codes"].([]any)) != 1 {
		t.Fatalf("codes %v %v", out, err)
	}
	if _, err := s.ActionOutput(ping, map[string]any{"codes": json.Number("7")}); err == nil || !strings.Contains(err.Error(), "needs a list") {
		t.Fatalf("a scalar leaf-list: %v", err)
	}
	if _, err := s.ActionOutput(ping, map[string]any{"codes": []any{json.Number("300")}}); err == nil {
		t.Fatal("an item out of range accepted")
	}
	if _, err := s.ActionOutput(a, map[string]any{"outcome": "done"}); err == nil {
		t.Fatal("an enum outside the set accepted")
	}
	// The conventions on the action itself.
	head := `module b { yang-version 1.1; namespace "urn:v6n:osvbng:b"; prefix b;
	  import osvbng-extensions { prefix osvbng; }
	  organization "t"; contact "t"; description "t";
	  osvbng:version "0.1.0"; revision 2026-10-17 { description "t"; reference "t"; }`
	shape := `container a { description "a"; container config { description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } %s }`
	for name, c := range map[string]struct{ body, want string }{
		"undescribed":        {`action go { input { leaf m { type string; description "m"; } } }`, "action without a description"},
		"camel":              {`action goNow { description "g"; }`, "YM-3"},
		"undescribed leaf":   {`action go { description "g"; input { leaf m { type string; } } }`, "YM-1"},
		"lowercase enum":     {`action go { description "g"; output { leaf o { type enumeration { enum done { description "d"; } } description "o"; } } }`, "YM-13"},
		"container in input": {`action go { description "g"; input { container deep { description "d"; } } }`, "holds leaves only"},
	} {
		err := loadConventions(t, "b", head+"\n"+strings.Replace(shape, "%s", c.body, 1)+"\n}")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Outside the conventions an input may hold a container, which no
	// handler can be given.
	loose, err := Load(append(BaseModules(), Module{Name: "l", YANG: `module l { yang-version 1.1; namespace "urn:l"; prefix l;
	  container a { action go { input { container c { leaf x { type string; } } } } } }`}))
	if err != nil {
		t.Fatal(err)
	}
	_, goAction, _ := loose.Action(MustParsePath("/a/go"), true)
	if _, err := loose.ActionInput(goAction, map[string]any{"c": map[string]any{}}); err == nil || !strings.Contains(err.Error(), "not a leaf") {
		t.Fatalf("a container input: %v", err)
	}
	// A top-level rpc is dropped, as rpc and notification always were.
	if _, err := Load(append(BaseModules(), Module{Name: "b", YANG: head + ` rpc r { description "r"; } container a { description "a"; container config { description "c"; leaf x { type string; description "x"; } } container state { config false; description "s"; leaf x { type string; description "x"; } } } }`}), WithConventions()); err != nil {
		t.Fatal(err)
	}
}

// The component registers handlers against the schema: a handler for
// a path that names no action, or a second handler for one action, is
// refused at registration; an action no handler serves is ErrNoHandler
// at invocation; the keyed path resolves to the handler by its
// keyless form.
func TestComponentActionHandlers(t *testing.T) {
	b := bus.NewLocal(slog.Default(), 8)
	t.Cleanup(b.Close)
	mods := []Module{{Name: "am", YANG: actionModule}}
	reset := &echoHandler{path: MustParsePath("/inventory/items/item/reset"), out: map[string]any{"outcome": "DONE"}}
	for _, p := range []string{"/system/pong", "/nowhere/pong"} {
		if _, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(4)},
			Registration{Component: "am", Modules: mods, Actions: []ActionHandler{&echoHandler{path: MustParsePath(p)}}}); err == nil {
			t.Fatalf("a handler for %s registered", p)
		}
	}
	comp, err := New(slog.Default(), b, ComponentOptions{Persistence: NewMemory(4)},
		Registration{Component: "am", Modules: mods, Actions: []ActionHandler{reset}})
	if err != nil {
		t.Fatal(err)
	}
	if err := comp.AddActions(&echoHandler{path: reset.path}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("a second handler: %v", err)
	}
	node, a, h, err := comp.Action(MustParsePath("/inventory/items/item[id=a]/reset"))
	if err != nil || node.String() != "/inventory/items/item[id=a]" || a.Name != "reset" || h != reset {
		t.Fatalf("resolve: %v %v %v %v", node, a, h, err)
	}
	if _, _, _, err := comp.Action(MustParsePath("/system/ping")); !errors.Is(err, ErrNoHandler) {
		t.Fatalf("unserved: %v", err)
	}
	if _, _, _, err := comp.Action(MustParsePath("/system/pong")); !errors.Is(err, ErrNoSchemaNode) {
		t.Fatalf("unknown: %v", err)
	}
}
