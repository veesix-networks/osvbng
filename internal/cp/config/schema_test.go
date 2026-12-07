// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"strings"
	"testing"
)

func TestLoadAssemblesModulesAndRevisions(t *testing.T) {
	s := loadTest(t, Module{Name: "taug", YANG: augModule})
	mods := s.Modules()
	if len(mods) != 4 || mods[2].Name != "t" || mods[2].Revision != "2026-10-16" || mods[2].Namespace != "urn:v6n:osvbng:t" {
		t.Fatalf("modules %+v", mods)
	}
	for _, p := range []string{"/system", "/system/hostname", "/ports/port[name=a]/vlan", "/ports/port", "/t:system/t:mtu", "/system/x", "/system/taug:extra"} {
		if _, err := s.Resolve(mustPath(t, p)); err != nil {
			t.Fatalf("resolve %s: %v", p, err)
		}
	}
	e, _ := s.Resolve(mustPath(t, "/system/hostname"))
	if v, ok := s.Ext(e, "validate"); !ok || v != "hostname" {
		t.Fatalf("osvbng:validate not found: %q %v", v, ok)
	}
	sys, _ := s.Resolve(mustPath(t, "/system"))
	if _, ok := s.Children(sys)["x"]; !ok {
		t.Fatal("choice case leaf x not flattened into system's children")
	}
	if _, ok := s.Children(sys)["mode"]; ok {
		t.Fatal("choice node must not appear as a data child")
	}
	if s.IsConfig(s.Children(sys)["st"]) {
		t.Fatal("st is config false")
	}
}

func TestResolveRefusesBadPaths(t *testing.T) {
	s := loadTest(t)
	for _, p := range []string{"/nope", "/system/nope", "/ports/port[nope=1]", "/ports/port/vlan", "/system[name=x]", "/x:system"} {
		if _, err := s.Resolve(mustPath(t, p)); !errors.Is(err, ErrNoSchemaNode) {
			t.Fatalf("%s: want ErrNoSchemaNode, got %v", p, err)
		}
	}
}

func TestFeaturePruning(t *testing.T) {
	s := loadTest(t)
	if _, err := s.Resolve(mustPath(t, "/system/opt")); err == nil {
		t.Fatal("feature-gated leaf present without the feature")
	}
	mods := append(BaseModules(), Module{Name: "t", YANG: testModule})
	s2, err := Load(mods, WithFeatures("f1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Resolve(mustPath(t, "/system/opt")); err != nil {
		t.Fatalf("feature-gated leaf missing with the feature: %v", err)
	}
}

// Every loader refusal from the package doc, each on a one-line module.
func TestLoadRefusals(t *testing.T) {
	head := `module r { yang-version 1.1; namespace "urn:r"; prefix r; import osvbng-extensions { prefix osvbng; } `
	cases := map[string]string{
		"must":          head + `leaf a { type string; must "../b"; } }`,
		"when":          head + `leaf a { type string; when "../b"; } }`,
		"unknown ext":   head + `leaf a { type string; osvbng:nothing "x"; } }`,
		"list no key":   head + `list l { leaf a { type string; } } }`,
		"instance-id":   head + `leaf a { type instance-identifier; } }`,
		"if-feature":    head + `feature f; feature g; leaf a { type string; if-feature "f and g"; } }`,
		"leafref pred":  head + `leaf a { type string; } leaf b { type leafref { path "../a[.='x']"; } } }`,
		"leafref miss":  head + `leaf b { type leafref { path "../zz"; } } }`,
		"bad pattern":   head + `leaf a { type string { pattern "[A-"; } } }`,
		"anydata":       head + `anydata a; }`,
		"top collision": head + `container system { leaf z { type string; } } }`,
	}
	for name, text := range cases {
		mods := append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "r", YANG: text})
		_, err := Load(mods)
		if !errors.Is(err, ErrSchema) {
			t.Errorf("%s: want ErrSchema, got %v", name, err)
		}
		// The collision must be reported as such, not as the leafref
		// in t that happened to resolve into r's container.
		if name == "top collision" && (err == nil || !strings.Contains(err.Error(), `top-level node "system" defined by both t and r`)) {
			t.Errorf("top collision: wrong refusal: %v", err)
		}
	}
	// A cross-module augment adding a mandatory node (CFG-43).
	bad := `module raug { yang-version 1.1; namespace "urn:raug"; prefix raug; import t { prefix t; }
	  augment "/t:system" { leaf m { type string; mandatory true; } } }`
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "raug", YANG: bad})); !errors.Is(err, ErrSchema) {
		t.Errorf("augment mandatory: want ErrSchema, got %v", err)
	}
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}, Module{Name: "t", YANG: testModule})); !errors.Is(err, ErrSchema) {
		t.Errorf("duplicate module: want ErrSchema, got %v", err)
	}
}

func TestLoadErrorNamesTheNode(t *testing.T) {
	text := `module r { yang-version 1.1; namespace "urn:r"; prefix r; container c { leaf a { type string; must "1"; } } }`
	_, err := Load(append(BaseModules(), Module{Name: "r", YANG: text}))
	if err == nil || !strings.Contains(err.Error(), "/r/c/a") {
		t.Fatalf("error must name the node: %v", err)
	}
}
