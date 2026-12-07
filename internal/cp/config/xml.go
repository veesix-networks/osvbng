// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// The XML codec of the tree (ADR 0061 point 8; design/
// cp-config-and-reconcile.md "The NETCONF frontend"; ledger NC-50,
// NC-7, NC-17, NC-52), the same walk of Node and yang.Entry as
// codec.go with a different serializer, written to rfc7950's XML
// encoding rules: every element in its module's namespace (7.1.3), a
// container (7.5.7), a leaf (7.6.6), each leaf-list entry (7.7.8) and
// each list entry (7.8.5) as one element, a list entry's keys first in
// key order, a choice's case nodes without a wrapper (7.9.5), the
// value as the canonical lexical form of its type (section 9), an
// identityref qualified by a prefix declared on the element when the
// identity's module is not the element's (9.10.3). The decoder reads a
// data document element by element against the schema and gives the
// frontend an XMLNode tree carrying the edit-config operation
// attribute (rfc6241 7.2) and, for the edit, the JSON-shaped value
// MergeJSON and ReplaceJSON take, so one merge serves both encodings.

// ncBaseNS is the NETCONF base namespace the operation attribute lives
// in (rfc6241 3.1).
const ncBaseNS = "urn:ietf:params:xml:ns:netconf:base:1.0"

// EncodeXML writes the subtree at p as XML elements: every top-level
// node for the root path, every entry for a list path without keys,
// every value for a leaf-list, one element otherwise. The first
// element written declares its namespace, since the writer does not
// know the caller's enclosing default; below it a namespace is
// declared only where the module changes. The stored tree is written
// as it is, which is rfc6243's explicit mode; WithDefaults gives the
// report-all tree.
func (t *Tree) EncodeXML(w io.Writer, p Path) error {
	n, err := t.Get(p)
	if err != nil {
		return err
	}
	xw := &xmlWriter{w: w, t: t}
	switch {
	case n.entry == nil:
		xw.children(n, nil, "")
	case n.entry.IsLeaf():
		xw.leaf(n.entry, n.lex, n.member, "")
	case n.entry.IsLeafList():
		for _, v := range n.values {
			xw.leaf(n.entry, v, 0, "")
		}
	case n.entry.IsList() && n.entries != nil:
		for _, en := range n.Entries() {
			xw.node(en, "")
		}
	default:
		xw.node(n, "")
	}
	return xw.err
}

// WithDefaults is a copy of the tree in which every configuration leaf
// absent from an existing container or list entry carries its schema
// default (rfc6243 3.1, report-all; rfc7950 7.6.1), the tree a
// report-all retrieval filters and encodes. rfc6243 4.5.1 has the
// defaults in place before the filter runs, which is why this is a
// tree and not an encoder flag.
func (t *Tree) WithDefaults() *Tree {
	c := t.Clone()
	c.fillDefaults(c.root, nil)
	return c
}

func (t *Tree) fillDefaults(n *Node, e *yang.Entry) {
	for name, child := range t.s.Children(e) {
		cn := n.children[name]
		switch {
		case cn == nil:
			if !child.IsLeaf() || !t.s.IsConfig(child) {
				continue
			}
			def, ok := child.SingleDefaultValue()
			if !ok {
				continue
			}
			lex, member, err := t.s.parseLexical(child, def)
			if err != nil { // covskip: a default the loader accepted parses as its own type
				continue
			}
			n.children[name] = &Node{entry: child, parent: n, name: name, lex: lex, member: member}
		case child.IsList() && cn.entries != nil:
			for _, en := range cn.entries {
				t.fillDefaults(en, child)
			}
		case child.IsContainer():
			t.fillDefaults(cn, child)
		}
	}
}

// xmlWriter serializes with the namespace in scope tracked by hand:
// encoding/xml's encoder declares xmlns on every element it is given a
// namespace for, which doubles the size of a 50k-session answer.
type xmlWriter struct {
	w   io.Writer
	t   *Tree
	err error
}

func (xw *xmlWriter) write(s string) {
	if xw.err != nil {
		return
	}
	_, xw.err = io.WriteString(xw.w, s)
}

// start opens an element, declaring its namespace when it differs from
// the enclosing one, plus any extra attributes (an identityref's
// prefix declaration).
func (xw *xmlWriter) start(name, ns, parentNS string, extra string) {
	xw.write("<" + name)
	if ns != parentNS {
		xw.write(` xmlns="` + ns + `"`)
	}
	xw.write(extra)
	xw.write(">")
}

func (xw *xmlWriter) node(n *Node, parentNS string) {
	e := n.entry
	ns := xw.t.s.nsOf[xw.t.s.moduleOf(e)]
	switch {
	case e.IsLeaf():
		xw.leaf(e, n.lex, n.member, parentNS)
	case e.IsLeafList():
		for _, v := range n.values {
			xw.leaf(e, v, 0, parentNS)
		}
	case e.IsList() && n.entries != nil:
		for _, en := range n.Entries() {
			xw.node(en, parentNS)
		}
	default:
		// A container or a list entry.
		xw.start(e.Name, ns, parentNS, "")
		xw.children(n, e, ns)
		xw.write("</" + e.Name + ">")
	}
}

// children writes a container's or entry's children: a list entry's
// keys first in key order (rfc7950 7.8.5), the rest by name, as the
// JSON encoder orders them.
func (xw *xmlWriter) children(n *Node, e *yang.Entry, ns string) {
	var names []string
	if e != nil && e.IsList() {
		names = append(names, strings.Fields(e.Key)...)
	}
	rest := make([]string, 0, len(n.children))
	for name := range n.children {
		if e == nil || !e.IsList() || !isKeyName(e, name) {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	names = append(names, rest...)
	for _, name := range names {
		if cn := n.children[name]; cn != nil {
			xw.node(cn, ns)
		}
	}
}

// leaf writes one leaf or leaf-list value: an empty element for the
// empty type, the lexical text otherwise, an identityref qualified by
// a prefix declared on the element when its module is not the
// element's (rfc7950 9.10.3).
func (xw *xmlWriter) leaf(e *yang.Entry, lex string, member int, parentNS string) {
	s := xw.t.s
	mod := s.moduleOf(e)
	ns := s.nsOf[mod]
	typ := s.effectiveType(e, lex, member)
	if typ.Kind == yang.Yempty {
		xw.write("<" + e.Name)
		if ns != parentNS {
			xw.write(` xmlns="` + ns + `"`)
		}
		xw.write("/>")
		return
	}
	text, extra := lex, ""
	if typ.Kind == yang.Yidentityref {
		idMod, name, _ := strings.Cut(lex, ":")
		if idMod == mod {
			text = name
		} else {
			prefix := s.prefixOf[idMod]
			extra = ` xmlns:` + prefix + `="` + s.nsOf[idMod] + `"`
			text = prefix + ":" + name
		}
	}
	xw.start(e.Name, ns, parentNS, extra)
	var buf bytes.Buffer
	xml.EscapeText(&buf, []byte(text)) //nolint:errcheck // a bytes.Buffer never fails
	xw.write(buf.String())
	xw.write("</" + e.Name + ">")
}

// effectiveType is the type a stored value is encoded by: a leafref's
// target type, a union's member that accepted the value (the recorded
// member for a leaf, the first lexical match for a leaf-list value),
// the leaf's own type otherwise. It mirrors encodeValue's resolution.
func (s *Schema) effectiveType(e *yang.Entry, lex string, member int) *yang.YangType {
	t := e.Type
	if t.Kind == yang.Yleafref {
		if target := s.leafrefs[e]; target != nil {
			return s.effectiveType(target, lex, member)
		}
		return t // covskip: Load resolves every leafref or refuses the schema
	}
	if t.Kind != yang.Yunion {
		return t
	}
	if member >= 0 && member < len(t.Type) {
		if _, _, err := s.canon(e, t.Type[member], input{lex: lex}); err == nil {
			return t.Type[member]
		}
	}
	for _, m := range t.Type {
		if _, _, err := s.canon(e, m, input{lex: lex}); err == nil {
			return m
		}
	}
	return t // covskip: a stored value was accepted by some member when it was parsed
}

// XMLNode is one element of a decoded data document, resolved against
// the schema: a container, a list entry (Path carries its keys), a
// leaf or one leaf-list value (Lexical canonical), or the document
// root (Entry nil). Operation is the rfc6241 7.2 operation attribute
// on this element, empty when absent. An action node (DecodeAction)
// has the action's entry, IsAction set, Path ending in the action's
// name, and its input leaves as Children.
type XMLNode struct {
	Entry     *yang.Entry
	Path      Path
	Operation string
	Lexical   string
	IsAction  bool
	Children  []*XMLNode
	member    int
	s         *Schema
}

// JSON renders the node's subtree as the value MergeJSON and
// ReplaceJSON take at its path, in rfc7951 JSON_IETF shape: a leaf's
// value, a one-element array for a leaf-list value, an object for a
// container or list entry with every leaf-list and list collected
// into arrays, names qualified where the module changes.
func (n *XMLNode) JSON() any {
	e := n.Entry
	switch {
	case e != nil && e.IsLeaf():
		return n.s.encodeValue(e, e.Type, n.Lexical, n.member, true)
	case e != nil && e.IsLeafList():
		return []any{n.s.encodeValue(e, e.Type, n.Lexical, 0, true)}
	}
	parentMod := ""
	if e != nil {
		parentMod = n.s.moduleOf(e)
	}
	obj := map[string]any{}
	for _, c := range n.Children {
		ce := c.Entry
		key := ce.Name
		if cm := n.s.moduleOf(ce); e == nil || cm != parentMod {
			key = cm + ":" + ce.Name
		}
		switch {
		case ce.IsLeaf():
			obj[key] = c.JSON()
		case ce.IsLeafList():
			arr, _ := obj[key].([]any)
			obj[key] = append(arr, n.s.encodeValue(ce, ce.Type, c.Lexical, 0, true))
		case ce.IsList():
			arr, _ := obj[key].([]any)
			obj[key] = append(arr, c.JSON())
		default:
			obj[key] = c.JSON()
		}
	}
	return obj
}

// XMLErrorKind names what a decode refused, in the terms the NETCONF
// frontend maps onto rfc6241 Appendix A's error-tags.
type XMLErrorKind int

const (
	// XMLMalformed: not well-formed XML, or a DTD (rfc6241 3.2).
	XMLMalformed XMLErrorKind = iota
	// XMLUnknownElement: an element no module defines at that level.
	XMLUnknownElement
	// XMLUnknownNamespace: an element without a namespace, or in a
	// namespace that is not its node's module (rfc6241 7.2 "placed in
	// the data model's namespace").
	XMLUnknownNamespace
	// XMLBadElement: a value the leaf's type refuses, text inside a
	// container, an element under a leaf.
	XMLBadElement
	// XMLBadAttribute: an operation attribute outside rfc6241 7.2's
	// five values.
	XMLBadAttribute
	// XMLUnknownAttribute: an attribute the data model has none of.
	XMLUnknownAttribute
	// XMLMissingElement: a list entry without one of its keys.
	XMLMissingElement
)

// XMLError is a decode refusal. At is the element path it happened at
// by element names, without list keys (they are read after the start
// tag), the shape an rpc-error's error-path takes; empty for a
// document that is not well-formed.
type XMLError struct {
	Kind XMLErrorKind
	At   string
	Msg  string
}

func (e *XMLError) Error() string {
	if e.At == "" {
		return e.Msg
	}
	return e.At + ": " + e.Msg
}

// DecodeXML reads a data document, zero or more top-level elements,
// into an XMLNode tree under a root node. The document arrives as the
// tokens a frontend read out of its message (the content of an
// edit-config's config element, copied with xml.CopyToken since a
// decoder reuses its byte slices) with the namespace prefixes the
// enclosing elements declared in scope, so an identityref prefixed
// from the rpc element still resolves. Every element is resolved
// against the schema and must sit in its module's namespace; every
// leaf value is parsed by its type so a refused value is an error at
// decode, before anything is merged (the typing edit-config's
// test-then-set relies on).
func (s *Schema) DecodeXML(toks []xml.Token, scope map[string]string) (*XMLNode, error) {
	return s.decodeXML(&tokenSlice{toks: toks}, scope, false)
}

// DecodeAction reads an rfc7950 7.15.2 action document: the data nodes
// from the top with their keys, ending in the action's element whose
// children are its input leaves. The frontend finds the action node
// with Actions.
func (s *Schema) DecodeAction(toks []xml.Token, scope map[string]string) (*XMLNode, error) {
	return s.decodeXML(&tokenSlice{toks: toks}, scope, true)
}

// tokenSlice is what the decoders read: the tokens the rpc parser
// already pulled from the stream, so the decoders see no transport or
// syntax error of their own, only the document's shape.
type tokenSlice struct {
	toks []xml.Token
	i    int
}

func (t *tokenSlice) next() (xml.Token, bool) {
	if t.i >= len(t.toks) {
		return nil, false
	}
	tok := t.toks[t.i]
	t.i++
	return tok, true
}

// Actions lists the action nodes of a decoded action document.
func (n *XMLNode) Actions() []*XMLNode {
	var out []*XMLNode
	if n.IsAction {
		out = append(out, n)
	}
	for _, c := range n.Children {
		out = append(out, c.Actions()...)
	}
	return out
}

// xmlFrame is one open element while decoding.
type xmlFrame struct {
	node  *XMLNode
	at    string            // the element path by names, for errors
	scope map[string]string // prefix to namespace, "" the default
	text  strings.Builder
}

func (s *Schema) decodeXML(dec *tokenSlice, scope map[string]string, allowAction bool) (*XMLNode, error) {
	root := &XMLNode{s: s}
	top := &xmlFrame{node: root, scope: make(map[string]string, len(scope))}
	for k, v := range scope {
		top.scope[k] = v
	}
	stack := []*xmlFrame{top}
	for {
		tok, ok := dec.next()
		if !ok {
			break
		}
		top := stack[len(stack)-1]
		switch tk := tok.(type) {
		case xml.Directive:
			return nil, &XMLError{Kind: XMLMalformed, Msg: "document type declarations are not allowed (rfc6241 3.2)"}
		case xml.CharData:
			pe := top.node.Entry
			if pe != nil && (pe.IsLeaf() || pe.IsLeafList()) {
				top.text.Write(tk)
			} else if strings.TrimSpace(string(tk)) != "" {
				return nil, &XMLError{Kind: XMLBadElement, At: top.at, Msg: "text where elements are expected"}
			}
		case xml.StartElement:
			frame, err := s.openElement(top, tk, allowAction)
			if err != nil {
				return nil, err
			}
			stack = append(stack, frame)
		case xml.EndElement:
			if err := s.closeElement(top); err != nil {
				return nil, err
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) != 1 { // covskip: the strict decoder reports an unclosed element as its own error
		return nil, &XMLError{Kind: XMLMalformed, Msg: "unclosed element"}
	}
	if err := s.assignPaths(root, Path{}, ""); err != nil {
		return nil, err
	}
	return root, nil
}

// openElement resolves a start tag against its parent's schema node.
func (s *Schema) openElement(parent *xmlFrame, se xml.StartElement, allowAction bool) (*xmlFrame, error) {
	pn := parent.node
	pe := pn.Entry
	frame := &xmlFrame{at: parent.at + "/" + se.Name.Local, scope: make(map[string]string, len(parent.scope))}
	for k, v := range parent.scope {
		frame.scope[k] = v
	}
	var op string
	for _, a := range se.Attr {
		switch {
		case a.Name.Space == "xmlns":
			frame.scope[a.Name.Local] = a.Value
		case a.Name.Space == "" && a.Name.Local == "xmlns":
			frame.scope[""] = a.Value
		case a.Name.Space == ncBaseNS && a.Name.Local == "operation":
			switch a.Value {
			case "merge", "replace", "create", "delete", "remove":
				op = a.Value
			default:
				return nil, &XMLError{Kind: XMLBadAttribute, At: frame.at,
					Msg: fmt.Sprintf("operation %q is not merge, replace, create, delete or remove (rfc6241 7.2)", a.Value)}
			}
		default:
			return nil, &XMLError{Kind: XMLUnknownAttribute, At: frame.at, Msg: "attribute " + a.Name.Local + " is not part of the data model"}
		}
	}
	if pe != nil && (pe.IsLeaf() || pe.IsLeafList()) {
		return nil, &XMLError{Kind: XMLBadElement, At: frame.at, Msg: "a leaf holds a value, not elements"}
	}
	if pn.IsAction {
		var leaf *yang.Entry
		if pe.RPC.Input != nil {
			leaf = pe.RPC.Input.Dir[se.Name.Local]
		}
		if leaf == nil {
			return nil, &XMLError{Kind: XMLUnknownElement, At: frame.at, Msg: "the action has no input leaf " + se.Name.Local}
		}
		if want := s.nsOf[s.moduleOf(pe)]; se.Name.Space != want {
			return nil, &XMLError{Kind: XMLUnknownNamespace, At: frame.at, Msg: namespaceMsg(se.Name.Space, want)}
		}
		frame.node = &XMLNode{Entry: leaf, s: s}
		pn.Children = append(pn.Children, frame.node)
		return frame, nil
	}
	child := s.Children(pe)[se.Name.Local]
	isAction := false
	if child == nil && allowAction && pe != nil {
		child = s.actions[pe][se.Name.Local]
		isAction = child != nil
	}
	if child == nil {
		return nil, &XMLError{Kind: XMLUnknownElement, At: frame.at, Msg: "no such element in the data model"}
	}
	if want := s.nsOf[s.moduleOf(child)]; se.Name.Space != want {
		return nil, &XMLError{Kind: XMLUnknownNamespace, At: frame.at, Msg: namespaceMsg(se.Name.Space, want)}
	}
	frame.node = &XMLNode{Entry: child, Operation: op, IsAction: isAction, s: s}
	pn.Children = append(pn.Children, frame.node)
	return frame, nil
}

func namespaceMsg(got, want string) string {
	if got == "" {
		return "element without a namespace; the data model's is " + want + " (rfc6241 7.2)"
	}
	return "namespace " + got + " is not the data model's " + want
}

// closeElement parses a leaf's text by its type, resolving an
// identityref's prefix through the namespace declarations in scope
// (rfc7950 9.10.3); a non-string value is trimmed, a string kept as
// written.
func (s *Schema) closeElement(f *xmlFrame) error {
	e := f.node.Entry
	if e == nil || !(e.IsLeaf() || e.IsLeafList()) {
		return nil
	}
	text := f.text.String()
	typ := e.Type
	if typ.Kind == yang.Yleafref {
		typ = s.leafrefs[e].Type
	}
	if typ.Kind != yang.Ystring {
		text = strings.TrimSpace(text)
	}
	if hasIdentityref(typ) {
		text = s.resolveIdentityPrefix(text, f.scope)
	}
	lex, member, err := s.parseLexical(e, text)
	if err != nil {
		return &XMLError{Kind: XMLBadElement, At: f.at, Msg: err.Error()}
	}
	f.node.Lexical, f.node.member = lex, member
	return nil
}

// hasIdentityref reports a type that is, or has a union member that
// is, an identityref: the one type whose XML text carries a prefix.
func hasIdentityref(t *yang.YangType) bool {
	if t.Kind == yang.Yidentityref {
		return true
	}
	for _, m := range t.Type {
		if hasIdentityref(m) {
			return true
		}
	}
	return false
}

// resolveIdentityPrefix turns "prefix:name" into "module:name" when the
// prefix is declared in scope and names a loaded module's namespace;
// anything else is returned as written (a bare name, or a string that
// happens to hold a colon).
func (s *Schema) resolveIdentityPrefix(text string, scope map[string]string) string {
	prefix, name, ok := strings.Cut(text, ":")
	if !ok {
		return text
	}
	ns, declared := scope[prefix]
	if !declared {
		return text
	}
	if mod, known := s.modOf[ns]; known {
		return mod + ":" + name
	}
	return text
}

// assignPaths gives every node its data path once the document is
// read, since a list entry's keys are children seen after its start
// tag; an entry missing a key is refused here.
func (s *Schema) assignPaths(n *XMLNode, at Path, names string) error {
	for _, c := range n.Children {
		e := c.Entry
		el := Elem{Name: e.Name}
		here := names + "/" + e.Name
		if e.IsList() && !c.IsAction {
			el.Keys = map[string]string{}
			for _, k := range strings.Fields(e.Key) {
				var kv *XMLNode
				for _, cc := range c.Children {
					if cc.Entry.Name == k {
						kv = cc
						break
					}
				}
				if kv == nil {
					return &XMLError{Kind: XMLMissingElement, At: here, Msg: "list entry without its key " + k + " (rfc7950 7.8.2)"}
				}
				el.Keys[k] = kv.Lexical
			}
		}
		c.Path = append(append(Path(nil), at...), el)
		if c.IsAction {
			for _, in := range c.Children {
				in.Path = append(append(Path(nil), c.Path...), Elem{Name: in.Entry.Name})
			}
			continue
		}
		if err := s.assignPaths(c, c.Path, here); err != nil {
			return err
		}
	}
	return nil
}

// ErrNoValue is returned by DeleteValue when the leaf-list holds no
// such value.
var ErrNoValue = errors.New("no such leaf-list value")

// DeleteValue removes one value from a leaf-list (an edit-config
// delete or remove on a leaf-list entry, rfc6241 7.2, applies to the
// one value the element names); an absent value is ErrNoValue and the
// caller decides whether that is an error. A leaf-list left empty is
// removed.
func (t *Tree) DeleteValue(p Path, lex string) error {
	e, err := t.s.Resolve(p)
	if err != nil {
		return err
	}
	if !e.IsLeafList() {
		return fmt.Errorf("%s is not a leaf-list", p)
	}
	canon, _, err := t.s.parseLexical(e, lex)
	if err != nil {
		return err
	}
	n, _, err := t.walk(p, false)
	if err != nil { // covskip: the path resolved, so its keys parse
		return err
	}
	if n == nil {
		return fmt.Errorf("%w: %s %q", ErrNoValue, p, lex)
	}
	for i, v := range n.values {
		if v == canon {
			n.values = append(n.values[:i], n.values[i+1:]...)
			if len(n.values) == 0 {
				delete(n.parent.children, n.name)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: %s %q", ErrNoValue, p, lex)
}
