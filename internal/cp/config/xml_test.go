// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
)

// A module with an action and an identityref from another module, for
// the XML codec's prefix handling and DecodeAction.
const xmlModule = `module x {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:x";
  prefix x;
  import t { prefix t; }
  revision 2026-11-19 { description "test"; }
  identity kind;
  identity fast { base kind; }
  container boxes {
    list box {
      key "id";
      leaf id { type string; }
      leaf kind { type identityref { base kind; } }
      leaf tkind { type identityref { base t:base; } }
      leaf-list tags { type string; }
      leaf on { type boolean; }
      leaf-list ids { type identityref { base t:base; } }
      leaf uk { type union { type identityref { base t:base; } type string; } }
      leaf ref { type leafref { path "../on"; } }
      leaf-list mix { type union { type uint8; type string; } }
      container st { config false; leaf up { type boolean; } }
      action poke {
        input { leaf times { type uint8; } leaf-list who { type string; } leaf hard { type boolean; } leaf-list nums { type uint8; } }
        output { leaf done { type boolean; } }
      }
    }
  }
}`

func xmlTree(t *testing.T) *Tree {
	t.Helper()
	s := loadTest(t, Module{Name: "taug", YANG: augModule}, Module{Name: "x", YANG: xmlModule})
	tr := NewTree(s)
	in := `{"t:system":{"hostname":"bng1","mtu":1500,"big":"18446744073709551615","dec":"1.5","e":[null],
	  "u":"seven","flags":"y x","id":"t:a2","b":false,"x":-3,"taug:extra":"a<b&c"},
	  "t:ports":{"port":[{"name":"a","index":1,"vlan":100},{"name":"b","index":2}]},
	  "x:boxes":{"box":[{"id":"one","kind":"x:fast","tkind":"t:a1","tags":["p","q"],"on":true,"ids":["t:a1","t:a2"],"uk":"t:a2","ref":true,"mix":[7,"seven"]}]}}`
	if err := tr.MergeJSON(Path{}, mustJSON(t, in), true); err != nil {
		t.Fatal(err)
	}
	return tr
}

func encode(t *testing.T, tr *Tree, p string, defaults bool) string {
	t.Helper()
	if defaults {
		tr = tr.WithDefaults()
	}
	var buf bytes.Buffer
	if err := tr.EncodeXML(&buf, mustPath(t, p)); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// NC-50: every node kind in rfc7950's XML shape, namespaces per module
// declared where the module changes, keys first, empty as an empty
// element, an identityref bare in its own module and prefixed from
// another, text escaped; defaults with and without (NC-54); a leaf, a
// leaf-list, a list and an entry as the subtree asked for.
func TestEncodeXML(t *testing.T) {
	tr := xmlTree(t)
	got := encode(t, tr, "/", false)
	// Top-level nodes and siblings by name, a list entry's keys first.
	want := `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><ids xmlns:t="urn:v6n:osvbng:t">t:a1</ids><ids xmlns:t="urn:v6n:osvbng:t">t:a2</ids><kind>fast</kind><mix>7</mix><mix>seven</mix><on>true</on><ref>true</ref><tags>p</tags><tags>q</tags><tkind xmlns:t="urn:v6n:osvbng:t">t:a1</tkind><uk xmlns:t="urn:v6n:osvbng:t">t:a2</uk></box></boxes>` +
		`<ports xmlns="urn:v6n:osvbng:t"><port><name>a</name><index>1</index><vlan>100</vlan></port><port><name>b</name><index>2</index></port></ports>` +
		`<system xmlns="urn:v6n:osvbng:t"><b>false</b><big>18446744073709551615</big><dec>1.50</dec><e/><extra xmlns="urn:v6n:osvbng:taug">a&lt;b&amp;c</extra><flags>x y</flags><hostname>bng1</hostname><id>a2</id><mtu>1500</mtu><u>seven</u><x>-3</x></system>`
	if got != want {
		t.Fatalf("root\n got %s\nwant %s", got, want)
	}
	// Defaults (WithDefaults, rfc6243 3.1): a container with a
	// defaulted absent leaf reports it, a list entry too, a leaf
	// without a default is not invented, and the stored tree is left
	// as it was (explicit mode).
	tr2 := NewTree(tr.s)
	if err := tr2.MergeJSON(Path{}, mustJSON(t, `{"t:system":{"hostname":"h"},"t:ports":{"port":[{"name":"a"}]}}`), true); err != nil {
		t.Fatal(err)
	}
	if got := encode(t, tr2, "/", true); got != `<ports xmlns="urn:v6n:osvbng:t"><port><name>a</name></port></ports><system xmlns="urn:v6n:osvbng:t"><hostname>h</hostname><mtu>1500</mtu></system>` {
		t.Fatalf("defaults: %s", got)
	}
	if got := encode(t, tr2, "/system", false); got != `<system xmlns="urn:v6n:osvbng:t"><hostname>h</hostname></system>` {
		t.Fatalf("explicit: %s", got)
	}
	if got := encode(t, tr, "/boxes", true); got != encode(t, tr, "/boxes", false) {
		t.Fatalf("a tree without defaulted leaves changed: %s", got)
	}
	// Subtrees: a leaf, a leaf-list, a list without keys, one entry.
	cases := map[string]string{
		"/system/hostname":        `<hostname xmlns="urn:v6n:osvbng:t">bng1</hostname>`,
		"/system/e":               `<e xmlns="urn:v6n:osvbng:t"/>`,
		"/boxes/box[id=one]/tags": `<tags xmlns="urn:v6n:osvbng:x">p</tags><tags xmlns="urn:v6n:osvbng:x">q</tags>`,
		"/ports/port":             `<port xmlns="urn:v6n:osvbng:t"><name>a</name><index>1</index><vlan>100</vlan></port><port xmlns="urn:v6n:osvbng:t"><name>b</name><index>2</index></port>`,
		"/ports/port[name=b]":     `<port xmlns="urn:v6n:osvbng:t"><name>b</name><index>2</index></port>`,
	}
	for p, want := range cases {
		if got := encode(t, tr, p, false); got != want {
			t.Errorf("%s\n got %s\nwant %s", p, got, want)
		}
	}
	if err := tr.EncodeXML(&bytes.Buffer{}, mustPath(t, "/ports/port[name=zz]")); !errors.Is(err, ErrNoNode) {
		t.Fatalf("absent entry: %v", err)
	}
	// A writer that fails surfaces its error once.
	if err := tr.EncodeXML(failWriter{}, Path{}); err == nil || err.Error() != "closed" {
		t.Fatalf("failing writer: %v", err)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// xs feeds the decoders from a reader, as the frontend's parser feeds
// them from the tokens it read: a document that is not well-formed is
// the parser's malformed-message before any decoder sees it.
type xs struct{ s *Schema }

func readTokens(r io.Reader) ([]xml.Token, error) {
	dec := xml.NewDecoder(r)
	dec.Strict = true
	var toks []xml.Token
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return toks, nil
		}
		if err != nil {
			return nil, &XMLError{Kind: XMLMalformed, Msg: err.Error()}
		}
		toks = append(toks, xml.CopyToken(tok))
	}
}

func (x xs) DecodeXML(r io.Reader) (*XMLNode, error) {
	toks, err := readTokens(r)
	if err != nil {
		return nil, err
	}
	return x.s.DecodeXML(toks, nil)
}

func (x xs) DecodeAction(r io.Reader) (*XMLNode, error) {
	toks, err := readTokens(r)
	if err != nil {
		return nil, err
	}
	return x.s.DecodeAction(toks, nil)
}

func parseFilterR(r io.Reader) (*Filter, error) {
	toks, err := readTokens(r)
	if err != nil {
		return nil, err
	}
	return ParseFilter(toks)
}

// NC-50, NC-17, NC-7: what EncodeXML wrote decodes to the same tree
// through MergeJSON of the nodes' JSON; namespaces are checked per
// element; the operation attribute surfaces per element; a DTD, an
// unknown element, a wrong namespace, a bad value, a foreign attribute,
// text in a container, an element under a leaf and an entry without
// its key are each refused by kind with the path.
func TestDecodeXML(t *testing.T) {
	tr := xmlTree(t)
	doc := encode(t, tr, "/", false)
	root, err := xs{tr.s}.DecodeXML(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	back := NewTree(tr.s)
	if err := back.MergeJSON(Path{}, root.JSON(), true); err != nil {
		t.Fatal(err)
	}
	if d := tr.Diff(back); len(d) != 0 {
		t.Fatalf("round trip differs: %v", d)
	}
	// Paths: a list entry carries its keys, its children hang off it.
	var box *XMLNode
	for _, c := range root.Children {
		if c.Entry.Name == "boxes" {
			box = c.Children[0]
		}
	}
	if box == nil || box.Path.String() != "/boxes/box[id=one]" || box.Children[1].Path.String() != "/boxes/box[id=one]/ids" {
		t.Fatalf("entry paths: %v", box)
	}
	// The operation attribute, on an element and inherited by nothing.
	root, err = xs{tr.s}.DecodeXML(strings.NewReader(`<system xmlns="urn:v6n:osvbng:t" xmlns:nc="urn:ietf:params:xml:ns:netconf:base:1.0">` +
		`<hostname nc:operation="replace">h</hostname><dns nc:operation="delete">10.0.0.1</dns><dns>10.0.0.2</dns><e/></system>`))
	if err != nil {
		t.Fatal(err)
	}
	sys := root.Children[0]
	if sys.Operation != "" || sys.Children[0].Operation != "replace" || sys.Children[1].Operation != "delete" || sys.Children[2].Operation != "" {
		t.Fatalf("operations: %+v", sys.Children)
	}
	if sys.Children[1].Lexical != "10.0.0.1" || sys.Children[3].Entry.Name != "e" || sys.Children[3].Lexical != "" {
		t.Fatalf("leaf-list value or empty: %+v", sys.Children)
	}
	// A leaf-list node's JSON is a one-element array; the entry's JSON
	// qualifies a child from another module.
	if arr, ok := sys.Children[1].JSON().([]any); !ok || len(arr) != 1 || arr[0] != "10.0.0.1" {
		t.Fatalf("leaf-list json: %v", sys.Children[1].JSON())
	}
	root, _ = xs{tr.s}.DecodeXML(strings.NewReader(`<system xmlns="urn:v6n:osvbng:t"><extra xmlns="urn:v6n:osvbng:taug">v</extra></system>`))
	if obj := root.Children[0].JSON().(map[string]any); obj["taug:extra"] != "v" {
		t.Fatalf("qualified child: %v", obj)
	}
	// An identityref by a prefix other than the module's own, and a
	// union whose text is an identity-looking string.
	root, err = xs{tr.s}.DecodeXML(strings.NewReader(`<boxes xmlns="urn:v6n:osvbng:x" xmlns:tt="urn:v6n:osvbng:t"><box><id>i</id><tkind>tt:a2</tkind><kind>fast</kind></box></boxes>`))
	if err != nil {
		t.Fatal(err)
	}
	if kids := root.Children[0].Children[0].Children; kids[1].Lexical != "t:a2" || kids[2].Lexical != "x:fast" {
		t.Fatalf("identityrefs: %q %q", kids[1].Lexical, kids[2].Lexical)
	}
	// A string keeps its whitespace; a number is trimmed; a prefixed
	// string whose prefix is not in scope stays as written.
	root, err = xs{tr.s}.DecodeXML(strings.NewReader(`<system xmlns="urn:v6n:osvbng:t"><hostname>bng1</hostname><mtu> 1400 </mtu><u>zz:q</u></system>`))
	if err != nil {
		t.Fatal(err)
	}
	if kids := root.Children[0].Children; kids[1].Lexical != "1400" || kids[2].Lexical != "zz:q" {
		t.Fatalf("trimming: %q %q", kids[1].Lexical, kids[2].Lexical)
	}
	// A union without an identityref member leaves a prefixed string
	// alone; one with such a member resolves the prefix for the
	// identity and keeps a plain string; a leafref follows its target.
	root, _ = xs{tr.s}.DecodeXML(strings.NewReader(`<system xmlns="urn:v6n:osvbng:t" xmlns:q="urn:v6n:osvbng:x"><u>q:name</u></system>`))
	if kids := root.Children[0].Children; kids[0].Lexical != "q:name" {
		t.Fatalf("string union with a prefix: %q", kids[0].Lexical)
	}
	root, err = xs{tr.s}.DecodeXML(strings.NewReader(`<boxes xmlns="urn:v6n:osvbng:x" xmlns:tt="urn:v6n:osvbng:t"><box><id>i</id><uk>tt:a2</uk><ref> true </ref></box>` +
		`<box><id>j</id><uk>plain</uk></box></boxes>`))
	if err != nil {
		t.Fatal(err)
	}
	if kids := root.Children[0].Children[0].Children; kids[1].Lexical != "t:a2" || kids[2].Lexical != "true" {
		t.Fatalf("identity union and leafref: %q %q", kids[1].Lexical, kids[2].Lexical)
	}
	if kids := root.Children[0].Children[1].Children; kids[1].Lexical != "plain" {
		t.Fatalf("string member of the identity union: %q", kids[1].Lexical)
	}
	// An empty document decodes to an empty root.
	if root, err := (xs{tr.s}).DecodeXML(strings.NewReader("")); err != nil || len(root.Children) != 0 {
		t.Fatalf("empty: %v %v", root, err)
	}
	refusals := []struct {
		doc  string
		kind XMLErrorKind
		at   string
	}{
		{`<!DOCTYPE x><system xmlns="urn:v6n:osvbng:t"/>`, XMLMalformed, ""},
		{`<system xmlns="urn:v6n:osvbng:t"><hostname>a</system>`, XMLMalformed, ""},
		{`<nothing xmlns="urn:v6n:osvbng:t"/>`, XMLUnknownElement, "/nothing"},
		{`<system xmlns="urn:v6n:osvbng:t"><nope/></system>`, XMLUnknownElement, "/system/nope"},
		{`<system/>`, XMLUnknownNamespace, "/system"},
		{`<system xmlns="urn:v6n:osvbng:x"/>`, XMLUnknownNamespace, "/system"},
		{`<system xmlns="urn:v6n:osvbng:t"><mtu>huge</mtu></system>`, XMLBadElement, "/system/mtu"},
		{`<system xmlns="urn:v6n:osvbng:t">text</system>`, XMLBadElement, "/system"},
		{`<system xmlns="urn:v6n:osvbng:t"><hostname><x/></hostname></system>`, XMLBadElement, "/system/hostname/x"},
		{`<system xmlns="urn:v6n:osvbng:t" foo="bar"/>`, XMLUnknownAttribute, "/system"},
		{`<system xmlns="urn:v6n:osvbng:t" xmlns:nc="urn:ietf:params:xml:ns:netconf:base:1.0" nc:operation="smash"/>`, XMLBadAttribute, "/system"},
		{`<ports xmlns="urn:v6n:osvbng:t"><port><index>1</index></port></ports>`, XMLMissingElement, "/ports/port"},
		// An identityref by a prefix nobody declared, and by a prefix
		// declared to a namespace no module has.
		{`<boxes xmlns="urn:v6n:osvbng:x"><box><id>i</id><kind>zz:fast</kind></box></boxes>`, XMLBadElement, "/boxes/box/kind"},
		{`<boxes xmlns="urn:v6n:osvbng:x" xmlns:zz="urn:other"><box><id>i</id><kind>zz:fast</kind></box></boxes>`, XMLBadElement, "/boxes/box/kind"},
	}
	for _, c := range refusals {
		_, err := xs{tr.s}.DecodeXML(strings.NewReader(c.doc))
		var xe *XMLError
		if !errors.As(err, &xe) || xe.Kind != c.kind {
			t.Errorf("%s: %v, want kind %d", c.doc, err, c.kind)
			continue
		}
		if c.at != "" && !strings.HasPrefix(xe.Error(), c.at+": ") {
			t.Errorf("%s: error at %q, want %s", c.doc, xe.Error(), c.at)
		}
		if c.at == "" && (xe.At != "" || xe.Error() != xe.Msg) {
			t.Errorf("%s: a malformed document carries a path: %q", c.doc, xe.Error())
		}
	}
	// DecodeAction: the keyed path to the action, its input leaves
	// typed, an unknown input leaf, an input in the wrong namespace,
	// and an action named where none is allowed.
	act := `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><poke><times>3</times><who>a</who><who>b</who><hard>true</hard></poke></box></boxes>`
	root, err = xs{tr.s}.DecodeAction(strings.NewReader(act))
	if err != nil {
		t.Fatal(err)
	}
	actions := root.Actions()
	if len(actions) != 1 || actions[0].Path.String() != "/boxes/box[id=one]/poke" || !actions[0].IsAction {
		t.Fatalf("actions: %+v", actions)
	}
	in := map[string][]string{}
	for _, c := range actions[0].Children {
		in[c.Entry.Name] = append(in[c.Entry.Name], c.Lexical)
	}
	typed, err := tr.s.ActionInputLexical(actions[0].Entry, in)
	if err != nil || typed["times"] != "3" || typed["hard"] != "true" || len(typed["who"].([]any)) != 2 {
		t.Fatalf("typed input: %v %v", typed, err)
	}
	if actions[0].Children[0].Path.String() != "/boxes/box[id=one]/poke/times" {
		t.Fatalf("input path: %s", actions[0].Children[0].Path)
	}
	for _, bad := range []map[string][]string{
		{"nope": {"1"}},
		{"times": {"1", "2"}},
		{"hard": {"maybe"}},
		{"nums": {"1", "big"}},
	} {
		if _, err := tr.s.ActionInputLexical(actions[0].Entry, bad); err == nil {
			t.Errorf("input %v accepted", bad)
		}
	}
	if _, err := tr.s.ActionInputLexical(actions[0].Entry, map[string][]string{"who": {"x", "y"}, "times": {"9"}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		doc  string
		kind XMLErrorKind
	}{
		{`<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><poke><nope>1</nope></poke></box></boxes>`, XMLUnknownElement},
		{`<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><poke><times xmlns="urn:v6n:osvbng:t">1</times></poke></box></boxes>`, XMLUnknownNamespace},
		{`<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><poke><times>many</times></poke></box></boxes>`, XMLBadElement},
	} {
		_, err := xs{tr.s}.DecodeAction(strings.NewReader(c.doc))
		var xe *XMLError
		if !errors.As(err, &xe) || xe.Kind != c.kind {
			t.Errorf("%s: %v, want kind %d", c.doc, err, c.kind)
		}
	}
	if _, err := (xs{tr.s}).DecodeXML(strings.NewReader(act)); err == nil {
		t.Fatal("an action element accepted as data")
	}
	// DeleteValue: one value, the last value removes the leaf-list, an
	// absent value, a leaf, a bad value and an unknown path.
	tr3 := xmlTree(t)
	p := mustPath(t, "/boxes/box[id=one]/tags")
	if err := tr3.DeleteValue(p, "p"); err != nil {
		t.Fatal(err)
	}
	if n, _ := tr3.Get(p); len(n.Values()) != 1 || n.Values()[0] != "q" {
		t.Fatalf("after delete: %v", n.Values())
	}
	if err := tr3.DeleteValue(p, "zz"); !errors.Is(err, ErrNoValue) {
		t.Fatalf("absent value: %v", err)
	}
	if err := tr3.DeleteValue(p, "q"); err != nil {
		t.Fatal(err)
	}
	if _, err := tr3.Get(p); !errors.Is(err, ErrNoNode) {
		t.Fatal("empty leaf-list kept")
	}
	if err := tr3.DeleteValue(p, "q"); !errors.Is(err, ErrNoValue) {
		t.Fatalf("absent leaf-list: %v", err)
	}
	if err := tr3.DeleteValue(mustPath(t, "/system/hostname"), "x"); err == nil {
		t.Fatal("a leaf accepted")
	}
	if err := tr3.DeleteValue(mustPath(t, "/system/dns"), "nope"); err == nil {
		t.Fatal("a bad value accepted")
	}
	if err := tr3.DeleteValue(mustPath(t, "/system/nothing"), "x"); !errors.Is(err, ErrNoSchemaNode) {
		t.Fatalf("unknown path: %v", err)
	}
}

// NC-38: rfc6241 6.4.1 to 6.4.8 over an osvbng-shaped tree: no filter is
// the caller's whole tree, an empty filter nothing, a selection node a
// subtree, a selection under a containment one leaf per entry, a
// content match one entry whole, content match plus selections the
// named leaves, three subtrees with one failing, the namespace
// wildcard, a namespace that is not the node's, an attribute match, a
// content match on a container, a leaf with nested elements, an
// unknown element, a leaf-list content match, and a malformed filter.
func TestSubtreeFilter(t *testing.T) {
	tr := xmlTree(t)
	s := tr.s
	run := func(filter string) string {
		t.Helper()
		f, err := parseFilterR(strings.NewReader(filter))
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := tr.Filter(f).EncodeXML(&buf, Path{}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	const tns = ` xmlns="urn:v6n:osvbng:t"`
	cases := []struct{ name, filter, want string }{
		{"6.4.2 empty", ``, ``},
		{"6.4.3 selection of a subtree", `<ports` + tns + `/>`, `<ports` + tns + `><port><name>a</name><index>1</index><vlan>100</vlan></port><port><name>b</name><index>2</index></port></ports>`},
		{"6.4.3 selection of the list", `<ports` + tns + `><port/></ports>`, `<ports` + tns + `><port><name>a</name><index>1</index><vlan>100</vlan></port><port><name>b</name><index>2</index></port></ports>`},
		{"6.4.4 one leaf per entry", `<ports` + tns + `><port><index/></port></ports>`, `<ports` + tns + `><port><name>a</name><index>1</index></port><port><name>b</name><index>2</index></port></ports>`},
		{"6.4.5 one entry by content", `<ports` + tns + `><port><name>b</name></port></ports>`, `<ports` + tns + `><port><name>b</name><index>2</index></port></ports>`},
		{"6.4.6 named leaves of one entry", `<ports` + tns + `><port><name>a</name><vlan/></port></ports>`, `<ports` + tns + `><port><name>a</name><vlan>100</vlan></port></ports>`},
		{"6.4.7 three subtrees, one failing", `<ports` + tns + `><port><name>a</name><index/></port><port><name>b</name><vlan>5</vlan><index/></port></ports><system` + tns + `><mtu/></system>`,
			`<ports` + tns + `><port><name>a</name><index>1</index></port></ports><system` + tns + `><mtu>1500</mtu></system>`},
		{"6.2.1 namespace wildcard", `<system><hostname/></system>`, `<system` + tns + `><hostname>bng1</hostname></system>`},
		{"6.2.1 another module's namespace", `<system xmlns="urn:v6n:osvbng:x"/>`, ``},
		{"6.2.2 attribute match", `<system` + tns + ` foo="1"/>`, ``},
		{"6.2.5 content on a container", `<system` + tns + `>text</system>`, ``},
		{"6.2.5 leaf with nested elements", `<system` + tns + `><hostname><x/></hostname><mtu/></system>`, `<system` + tns + `><mtu>1500</mtu></system>`},
		{"unknown element", `<system` + tns + `><nope/></system>`, ``},
		{"content match false", `<system` + tns + `><hostname>other</hostname><mtu/></system>`, ``},
		{"content match on an absent leaf", `<system` + tns + `><dns>1.1.1.1</dns></system>`, ``},
		{"content match the type refuses", `<ports` + tns + `><port><index>zz</index></port></ports>`, ``},
		{"leaf-list content match", `<boxes xmlns="urn:v6n:osvbng:x"><box><tags>q</tags><on/></box></boxes>`, `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><on>true</on><tags>p</tags><tags>q</tags></box></boxes>`},
		{"identity content match by prefix is bare", `<boxes xmlns="urn:v6n:osvbng:x"><box><kind>fast</kind><id/></box></boxes>`, `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><kind>fast</kind></box></boxes>`},
		{"leaf-list content match false", `<boxes xmlns="urn:v6n:osvbng:x"><box><tags>zz</tags></box></boxes>`, ``},
		{"selection of an absent node", `<system` + tns + `><dns/></system>`, ``},
		{"containment of an absent container", `<system` + tns + `><pres><need/></pres></system>`, ``},
		{"containment into a container", `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id><st><up/></st></box></boxes>`, `<boxes xmlns="urn:v6n:osvbng:x"><box><id>one</id></box></boxes>`},
	}
	for _, c := range cases {
		if got := run(c.filter); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.name, got, c.want)
		}
	}
	f, _ := parseFilterR(strings.NewReader(""))
	if !f.Empty() {
		t.Fatal("empty filter not empty")
	}
	f, _ = parseFilterR(strings.NewReader(`<a><b/></a>`))
	if f.Empty() {
		t.Fatal("filter with a node reads empty")
	}
	for _, bad := range []string{`<a>text<b/></a>`, `<a><b></a>`, `<!DOCTYPE a><a/>`} {
		if _, err := parseFilterR(strings.NewReader(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	// Standard modules skip the conventions; an osvbng module keeps them;
	// the module texts and namespaces are kept for get-schema and the
	// codec.
	if _, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule}), WithConventions()); err == nil {
		t.Fatal("the test module passed the conventions")
	}
	ss, err := Load(append(BaseModules(), Module{Name: "t", YANG: testModule, Standard: true}), WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := ss.ModuleText("t"); !ok || text != testModule {
		t.Fatal("module text not kept")
	}
	if _, ok := ss.ModuleText("nope"); ok {
		t.Fatal("unknown module has text")
	}
	if ss.Namespace("t") != "urn:v6n:osvbng:t" {
		t.Fatalf("namespace: %q", ss.Namespace("t"))
	}
	if m, ok := ss.ModuleByNamespace("urn:v6n:osvbng:t"); !ok || m != "t" {
		t.Fatalf("module by namespace: %q %v", m, ok)
	}
	_ = s
}
