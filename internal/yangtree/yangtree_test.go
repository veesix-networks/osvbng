// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package yangtree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/builtin"
)

// shapes exercises every RFC 8340 decoration on one module: list keys,
// leaf-lists, mandatory leaves, a presence container, a choice with a
// shorthand and a named case, config false, an rpc and a notification,
// a leafref, a prefixed typedef, a uses expanded in source order
// between literal leaves, and a container an included submodule
// declares (which no statement of the module orders, so it prints
// last).
const shapes = `module shapes {
  yang-version 1.1;
  namespace "urn:test:shapes";
  prefix sh;
  import types { prefix ty; }
  include shapes-sub;
  revision 2026-10-17 { description "test"; }
  grouping named {
    leaf name { type ty:name; }
    leaf description { type string; }
  }
  container top {
    container items {
      list item {
        key "name";
        leaf name { type leafref { path "../config/name"; } }
        container config {
          uses named;
          leaf size { type uint32; mandatory true; }
          leaf-list tag { type string; }
        }
        container state {
          config false;
          uses named;
          leaf size { type uint32; }
          leaf-list tag { type string; }
        }
        leaf note { type string; }
      }
    }
    container extra { presence "extras enabled"; }
    choice mode {
      mandatory true;
      leaf plain { type string; }
      case rich {
        leaf colour { type string; }
      }
    }
    choice optional-mode {
      leaf a { type string; }
    }
  }
  rpc reset {
    input { leaf hard { type boolean; } }
    output { leaf done { type boolean; } }
  }
  notification changed {
    leaf what { type string; }
  }
}`

const shapesSub = `submodule shapes-sub {
  yang-version 1.1;
  belongs-to shapes { prefix sh; }
  container aux {
    leaf flag { type boolean; }
  }
}`

const types = `module types {
  yang-version 1.1;
  namespace "urn:test:types";
  prefix ty;
  typedef name { type string { length "1..64"; } }
}`

// ext augments shapes from another module, once into a config
// container and once into a state container, and carries one node of
// its own so the module tree and the augment sections both print.
const ext = `module ext {
  yang-version 1.1;
  namespace "urn:test:ext";
  prefix ex;
  import shapes { prefix sh; }
  container ext-root {
    leaf enabled { type boolean; }
  }
  augment /sh:top/sh:items/sh:item/sh:state {
    leaf hits { type uint64; }
  }
  augment /sh:top/sh:items/sh:item/sh:config {
    leaf owner { type string; }
  }
  augment /sh:top/sh:items/sh:item/sh:state {
    leaf misses { type uint64; }
  }
}`

const shapesTree = `module: shapes
  +--rw top
  |  +--rw items
  |  |  +--rw item* [name]
  |  |     +--rw name     -> ../config/name
  |  |     +--rw config
  |  |     |  +--rw name?          ty:name
  |  |     |  +--rw description?   string
  |  |     |  +--rw size           uint32
  |  |     |  +--rw tag*           string
  |  |     |  +--rw ex:owner?      string
  |  |     +--ro state
  |  |     |  +--ro name?          ty:name
  |  |     |  +--ro description?   string
  |  |     |  +--ro size?          uint32
  |  |     |  +--ro tag*           string
  |  |     |  +--ro ex:hits?       uint64
  |  |     |  +--ro ex:misses?     uint64
  |  |     +--rw note?    string
  |  +--rw extra!
  |  +--rw (mode)
  |  |  +--:(plain)
  |  |  |  +--rw plain?   string
  |  |  +--:(rich)
  |  |     +--rw colour?   string
  |  +--rw (optional-mode)?
  |     +--:(a)
  |        +--rw a?   string
  +---x reset
  |  +---w input
  |  |  +--rw hard?   boolean
  |  +--ro output
  |     +--ro done?   boolean
  +---n changed
  |  +--ro what?   string
  +--rw aux
     +--rw flag?   boolean
`

const extTree = `module: ext
  +--rw ext-root
     +--rw enabled?   boolean

  augment /sh:top/sh:items/sh:item/sh:state:
    +--ro hits?   uint64

  augment /sh:top/sh:items/sh:item/sh:config:
    +--rw owner?   string

  augment /sh:top/sh:items/sh:item/sh:state:
    +--ro misses?   uint64
`

var all = []Source{
	{Name: "shapes.yang", Text: shapes},
	{Name: "shapes-sub.yang", Text: shapesSub},
	{Name: "types.yang", Text: types},
	{Name: "ext.yang", Text: ext},
}

func render(t *testing.T, srcs []Source, models ...string) (string, error) {
	t.Helper()
	var b strings.Builder
	err := Render(&b, srcs, models)
	return b.String(), err
}

func TestRenderPrintsEveryDecorationInSourceOrder(t *testing.T) {
	got, err := render(t, all, "shapes")
	if err != nil {
		t.Fatal(err)
	}
	if got != shapesTree {
		t.Errorf("tree differs\n got:\n%s\nwant:\n%s", got, shapesTree)
	}
}

func TestRenderPrintsAugmentSectionsAfterTheModuleTree(t *testing.T) {
	got, err := render(t, all, "ext.yang")
	if err != nil {
		t.Fatal(err)
	}
	if got != extTree {
		t.Errorf("tree differs\n got:\n%s\nwant:\n%s", got, extTree)
	}
}

// Nodes several modules augment into one container (the circuit's
// config takes the core's, ipoe's and pppoe's) print in one order
// every run; goyang's own order followed a map.
func TestRenderOrdersAugmentsFromSeveralModulesStably(t *testing.T) {
	var srcs []Source
	for _, m := range builtin.Modules() {
		srcs = append(srcs, Source{Name: m.Name, Text: m.YANG})
	}
	var first string
	for i := 0; i < 8; i++ {
		var b strings.Builder
		if err := Render(&b, srcs, []string{"osvbng-access"}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = b.String()
		} else if b.String() != first {
			t.Fatalf("run %d printed a different tree", i)
		}
	}
	if !strings.Contains(first, "osvbng-ipoe:untrusted") || strings.Index(first, "osvbng-ipoe:untrusted") > strings.Index(first, "osvbng-pppoe:pppoe-profile") {
		t.Errorf("augments not by module name:\n%s", first)
	}
}

func TestRenderSelectsByModuleOrFileNameInTheOrderAsked(t *testing.T) {
	got, err := render(t, all, "ext", "types.yang")
	if err != nil {
		t.Fatal(err)
	}
	want := extTree + "\nmodule: types\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderWithNoSelectorPrintsEveryModuleByName(t *testing.T) {
	got, err := render(t, all)
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, l := range strings.Split(got, "\n") {
		if strings.HasPrefix(l, "module: ") {
			heads = append(heads, strings.TrimPrefix(l, "module: "))
		}
	}
	if strings.Join(heads, ",") != "ext,shapes,types" {
		t.Errorf("modules printed %v, want ext,shapes,types", heads)
	}
}

func TestRenderRefusesAnUnknownSelectorNamingWhatIsLoaded(t *testing.T) {
	_, err := render(t, all, "aaa.yang")
	if err == nil || !strings.Contains(err.Error(), `no module "aaa.yang"; loaded: ext, shapes, types`) {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderReportsAParseErrorByItsSource(t *testing.T) {
	_, err := render(t, []Source{{Name: "broken.yang", Text: "module broken {"}})
	if err == nil || !strings.HasPrefix(err.Error(), "parse broken.yang: ") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderReportsAMissingImport(t *testing.T) {
	_, err := render(t, []Source{{Name: "shapes.yang", Text: shapes}, {Name: "shapes-sub.yang", Text: shapesSub}})
	if err == nil || !strings.Contains(err.Error(), "no such module: types") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadDirsCollectsYangFilesRecursivelyAndSkipsTheRest(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("shapes.yang", shapes)
	write("shapes-sub.yang", shapesSub)
	write("sub/types.yang", types)
	write("notes.md", "not yang")
	srcs, err := ReadDirs([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range srcs {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "shapes-sub.yang,shapes.yang,types.yang" {
		t.Errorf("sources %v", names)
	}
	if srcs[2].Text != types {
		t.Errorf("text of types.yang not read")
	}
	if _, err := render(t, srcs, "shapes"); err != nil {
		t.Errorf("sources from disk do not render: %v", err)
	}
}

func TestReadDirsRefusesADirectoryWithNoModules(t *testing.T) {
	_, err := ReadDirs([]string{t.TempDir()})
	if err == nil || !strings.HasPrefix(err.Error(), "no .yang files under ") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadDirsReportsAMissingDirectory(t *testing.T) {
	_, err := ReadDirs([]string{filepath.Join(t.TempDir(), "absent")})
	if err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadDirsReportsAnUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "secret.yang")
	if err := os.WriteFile(p, []byte(types), 0o000); err != nil {
		t.Fatal(err)
	}
	_, err := ReadDirs([]string{dir})
	if err == nil || !strings.Contains(err.Error(), "secret.yang") {
		t.Fatalf("err = %v", err)
	}
}
