// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import "testing"

// The test module exercises every construct the datastore supports:
// typedefs from osvbng-types, extensions, a feature, identities, every
// leaf type family, a choice, state data, presence and non-presence
// containers, a keyed list with unique and max-elements, and leafrefs
// both to a sibling list and to another top-level container.
const testModule = `module t {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:t";
  prefix t;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  revision 2026-10-16 { description "test"; }
  feature f1;
  identity base;
  identity a1 { base base; }
  identity a2 { base base; }
  container system {
    osvbng:help "sys";
    leaf hostname { type vt:name; osvbng:validate "hostname"; mandatory true; }
    leaf mtu { type uint16 { range "68..9216"; } default 1500; }
    leaf opt { type string; if-feature f1; }
    leaf-list dns { type vt:ipv4-address; max-elements 3; }
    leaf big { type uint64; }
    leaf dec { type decimal64 { fraction-digits 2; range "0..10.5"; } }
    leaf e { type empty; }
    leaf u { type union { type uint16; type string; } }
    leaf flags { type bits { bit x { position 0; } bit y { position 3; } } }
    leaf id { type identityref { base base; } }
    leaf b { type boolean; }
    choice mode {
      case a { leaf x { type int8; } }
      case bcase { leaf y { type boolean; } }
    }
    container st { config false; leaf up { type boolean; } }
    container pres { presence "on"; leaf need { type string; mandatory true; } }
  }
  container ports {
    list port {
      key "name";
      unique "index";
      max-elements 4;
      leaf name { type vt:name; }
      leaf index { type uint32; }
      leaf vlan { type vt:vlan-id; }
      leaf uplink { type leafref { path "../../../system/hostname"; } }
      leaf peer { type leafref { path "../../port/name"; } }
    }
  }
}`

// An augmenting module, for RFC 7951 section 4 naming.
const augModule = `module taug {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:taug";
  prefix taug;
  import t { prefix t; }
  revision 2026-10-16 { description "test"; }
  augment "/t:system" { leaf extra { type string; } }
}`

func loadTest(t *testing.T, extra ...Module) *Schema {
	t.Helper()
	mods := append(BaseModules(), Module{Name: "t", YANG: testModule})
	mods = append(mods, extra...)
	s, err := Load(mods)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustPath(t *testing.T, s string) Path {
	t.Helper()
	p, err := ParsePath(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := DecodeJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The same system and ports in the ADR 0030 shape: wrapped lists,
// config and state containers, key leafrefs, the version extension.
// Tests of the component (which loads with the conventions on) and of
// the conventions themselves use this one.
const ocModule = `module oc {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:oc";
  prefix oc;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-10-17 { description "test"; reference "test"; }
  identity KIND { description "k"; }
  identity LOOPBACK { base KIND; description "l"; }
  grouping system-config {
    description "g";
    leaf hostname { type vt:name; osvbng:validate "hostname"; description "h"; }
    leaf mtu { type uint16 { range "68..9216"; } default 1500; description "m"; }
    leaf-list dns { type vt:ipv4-address; max-elements 3; description "d"; }
  }
  container system {
    description "s";
    container config { description "c"; uses system-config; }
    container state {
      config false;
      description "st";
      uses system-config;
      leaf up { type boolean; description "u"; }
    }
  }
  grouping port-config {
    description "g";
    leaf name { type vt:name; description "n"; }
    leaf vlan { type vt:vlan-id; description "v"; }
    leaf kind { type identityref { base KIND; } description "k"; }
    leaf peer { type leafref { path "../../../port/config/name"; } description "p"; }
    leaf uplink { type leafref { path "/system/config/hostname"; } description "u"; }
    leaf mode { type enumeration { enum ACCESS { description "a"; } enum TRUNK { description "t"; } } description "mo"; }
  }
  container ports {
    description "ps";
    list port {
      key "name";
      description "p";
      leaf name { type leafref { path "../config/name"; } description "n"; }
      container config { description "c"; uses port-config; }
      container state { config false; description "st"; uses port-config; }
    }
  }
}`
