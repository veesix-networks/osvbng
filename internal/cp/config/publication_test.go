// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The generic pieces publication added (ADR 0061 point 12;
// research/netconf.md "Addendum", what the datastore and the loader
// grow): the generation's lock owner, the confirmed-commit events, the
// import-only modules, a standard module's must and when, and the
// uses-augments goyang drops.

// A generation records the lock owner the commit carried, the one
// frontend-neutral identity of the requester; none for a frontend
// without locks.
func TestGenerationRecordsLockOwner(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "ems", "a")
	g, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/3"})
	if err != nil {
		t.Fatal(err)
	}
	if g.LockOwner != "netconf/3" {
		t.Fatalf("lock owner %q", g.LockOwner)
	}
	g2, err := d.Transaction(CommitRequest{Principal: "op", Frontend: "gnmi"}, func(tree *Tree) error {
		return tree.SetLexical(mustPath(t, "/system/hostname"), "b")
	})
	if err != nil {
		t.Fatal(err)
	}
	if g2.LockOwner != "" {
		t.Fatalf("a frontend without locks recorded %q", g2.LockOwner)
	}
	if got, _ := d.Generation(g.Number); got.LockOwner != "netconf/3" {
		t.Fatal("the history lost the lock owner")
	}
}

// Every step of a confirmed commit raises its event (RFC 6241 8.4 in
// rfc6470's vocabulary): start with the timeout, extend by a follow-up
// and by SetTimeout, complete by the confirming commit and by Confirm,
// cancel by CancelCommit, timeout by the timer; the request's identity
// on the steps a request takes, the issuer's on the rest.
func TestConfirmedCommitEvents(t *testing.T) {
	var events []ConfirmEvent
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) {
		o.OnConfirm = func(ev ConfirmEvent) { events = append(events, ev) }
	})
	var fired []func()
	d.after = func(_ time.Duration, f func()) *time.Timer {
		fired = append(fired, f)
		return time.NewTimer(time.Hour)
	}
	setHost(t, d, "ems", "base")
	if _, err := d.Commit(CommitRequest{Principal: "ems"}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("a plain commit raised %v", events)
	}
	// start, extend by a follow-up confirmed commit, complete by the
	// confirming commit.
	setHost(t, d, "ems", "one")
	if _, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/1", Confirmed: true, Timeout: 30 * time.Second}); err != nil {
		t.Fatal(err)
	}
	token, _, _ := d.Pending()
	setHost(t, d, "ems", "two")
	if _, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/1", Confirmed: true, Timeout: 40 * time.Second, Token: token}); err != nil {
		t.Fatal(err)
	}
	token, _, _ = d.Pending() // a follow-up without ConfirmToken gets a new one
	setHost(t, d, "op", "three")
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "gnmi", Token: token}); err != nil {
		t.Fatal(err)
	}
	// start, extend by SetTimeout, complete by Confirm.
	setHost(t, d, "ems", "four")
	if _, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/2", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	token, _, _ = d.Pending()
	if err := d.SetTimeout(token, 50*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := d.Confirm(token); err != nil {
		t.Fatal(err)
	}
	// start, cancel.
	setHost(t, d, "ems", "five")
	if _, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/2", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	token, _, _ = d.Pending()
	if _, err := d.CancelCommit(token); err != nil {
		t.Fatal(err)
	}
	// start, timeout.
	setHost(t, d, "ems", "six")
	if _, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", LockOwner: "netconf/2", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	fired[len(fired)-1]()
	want := []struct {
		kind    ConfirmEventKind
		owner   string
		timeout time.Duration
	}{
		{ConfirmStart, "netconf/1", 30 * time.Second}, {ConfirmExtend, "netconf/1", 40 * time.Second}, {ConfirmComplete, "", 0},
		{ConfirmStart, "netconf/2", DefaultConfirmTimeout}, {ConfirmExtend, "netconf/2", 50 * time.Second}, {ConfirmComplete, "netconf/2", 50 * time.Second},
		{ConfirmStart, "netconf/2", DefaultConfirmTimeout}, {ConfirmCancel, "netconf/2", DefaultConfirmTimeout},
		{ConfirmStart, "netconf/2", DefaultConfirmTimeout}, {ConfirmTimeout, "netconf/2", DefaultConfirmTimeout},
	}
	if len(events) != len(want) {
		t.Fatalf("%d events, want %d: %+v", len(events), len(want), events)
	}
	for i, w := range want {
		ev := events[i]
		if ev.Kind != w.kind || ev.LockOwner != w.owner || ev.Timeout != w.timeout {
			t.Errorf("event %d: %+v, want %s %q %s", i, ev, w.kind, w.owner, w.timeout)
		}
	}
	if events[2].Principal != "op" || events[2].Frontend != "gnmi" {
		t.Fatalf("the confirming commit's identity: %+v", events[2])
	}
	if events[5].Principal != "ems" || events[5].Frontend != "netconf" {
		t.Fatalf("Confirm names the issuer: %+v", events[5])
	}
	if ConfirmEventKind(99).String() != "?" {
		t.Fatal("an unknown kind prints ?")
	}
}

// An import-only module lends its typedefs and keeps its data nodes
// out of the tree, so a top-level name it shares with another module
// is no collision; the library knows it as import-only.
func TestImportOnlyModules(t *testing.T) {
	lib := `module lib { yang-version 1.1; namespace "urn:lib"; prefix lib;
	  typedef name { type string { length "1..8"; } }
	  container system { leaf other { type string; } } }`
	user := `module u { yang-version 1.1; namespace "urn:u"; prefix u; import lib { prefix lib; }
	  container things { leaf n { type lib:name; } } }`
	mods := append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "lib", YANG: lib, Standard: true, ImportOnly: true}, Module{Name: "u", YANG: user})
	s, err := Load(mods)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(mustPath(t, "/things/n")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(mustPath(t, "/system/other")); err == nil {
		t.Fatal("an import-only module's data node is in the tree")
	}
	if _, ok := s.ModuleText("lib"); !ok {
		t.Fatal("an import-only module's text is not kept for get-schema")
	}
	found := false
	for _, m := range s.Modules() {
		if m.Name == "lib" && m.ImportOnly {
			found = true
		}
	}
	if !found {
		t.Fatal("the module list does not mark it import-only")
	}
	tree := NewTree(s)
	if err := tree.SetLexical(mustPath(t, "/things/n"), "toolongname"); err == nil {
		t.Fatal("the imported type's constraint was not applied")
	}
	// Not import-only, the same module collides.
	mods = append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "lib", YANG: lib, Standard: true})
	if _, err := Load(mods); err == nil || !strings.Contains(err.Error(), "defined by both") {
		t.Fatalf("collision: %v", err)
	}
}

// A standard module's must and when are accepted and an osvbng module's
// refused; a uses statement's augment lands under its target, from a
// grouping used directly and through a module augment.
func TestStandardModuleMustWhenAndUsesAugment(t *testing.T) {
	std := `module std { yang-version 1.1; namespace "urn:std"; prefix std;
	  grouping inner { choice kind { case a { leaf a1 { type string; } } case b { leaf b1 { type string; } } } }
	  grouping outer { uses inner { augment "kind/a" { leaf a2 { type string; when "../a1"; } leaf a3 { type empty; } container a4 { leaf a5 { type string; } } } } }
	  container top { leaf x { type string; must "../y"; } leaf y { type string; when "true()"; } list entry { key n; leaf n { type string; } uses outer; } } }`
	aug := `module au { yang-version 1.1; namespace "urn:au"; prefix au; import std { prefix std; }
	  grouping more { choice how { case fast { container fast { presence "f"; leaf speed { type uint8; } } } } }
	  grouping policy { uses more { augment "how/fast/fast" { leaf burst { type uint8; } } } }
	  augment "/std:top/std:entry" { uses policy; } }`
	mods := append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "std", YANG: std, Standard: true}, Module{Name: "au", YANG: aug, Standard: true})
	s, err := Load(mods)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/top/x", "/top/y", "/top/entry[n=1]/a1", "/top/entry[n=1]/a2", "/top/entry[n=1]/a3", "/top/entry[n=1]/a4/a5", "/top/entry[n=1]/fast/speed", "/top/entry[n=1]/fast/burst"} {
		if _, err := s.Resolve(mustPath(t, p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	e, _ := s.Resolve(mustPath(t, "/top/entry[n=1]/fast/burst"))
	if s.ModuleOf(e) != "au" || s.Namespace("au") != "urn:au" || s.Prefix("au") != "au" {
		t.Fatalf("a uses-augment's leaf belongs to its module: %s", s.ModuleOf(e))
	}
	// The same must in an osvbng module is refused as before.
	bad := `module v { yang-version 1.1; namespace "urn:v"; prefix v; container c { leaf x { type string; must "../y"; } leaf y { type string; } } }`
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "v", YANG: bad})); !errors.Is(err, ErrSchema) {
		t.Fatalf("must in an osvbng module: %v", err)
	}
	// A uses-augment naming a node the grouping lacks is a refusal,
	// directly and through a grouping that uses the grouping.
	broken := `module br { yang-version 1.1; namespace "urn:br"; prefix br;
	  grouping g { leaf a { type string; } }
	  container c { uses g { augment "nope" { leaf b { type string; } } } } }`
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "br", YANG: broken, Standard: true})); !errors.Is(err, ErrSchema) {
		t.Fatalf("uses augment with a missing target: %v", err)
	}
	nested := `module br2 { yang-version 1.1; namespace "urn:br2"; prefix br2;
	  grouping g { leaf a { type string; } }
	  grouping g2 { uses g { augment "nope" { leaf b { type string; } } } }
	  container c { uses g2; } }`
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "br2", YANG: nested, Standard: true})); !errors.Is(err, ErrSchema) {
		t.Fatalf("nested uses augment with a missing target: %v", err)
	}
}

// A component without a bus (the datastore tests' shape) takes a
// confirmed commit's step without publishing it.
func TestConfirmedCommitWithoutBus(t *testing.T) {
	(&Component{log: slog.Default()}).confirmed(ConfirmEvent{Kind: ConfirmStart})
}
