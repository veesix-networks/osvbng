// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// The messages layer (rfc6241 section 4): an <rpc> with a message-id
// and an operation element, an <rpc-reply> repeating the message-id
// and every other attribute of the rpc (4.1, 4.2; NC-8), <ok/> or
// data or one or more <rpc-error> elements in Appendix A's vocabulary
// (4.3; NC-9, NC-10).

// Namespaces the frontend speaks.
const (
	baseNS     = "urn:ietf:params:xml:ns:netconf:base:1.0"
	yangNS     = "urn:ietf:params:xml:ns:yang:1"
	ncmNS      = "urn:ietf:params:xml:ns:yang:ietf-netconf-monitoring"
	ncwdNS     = "urn:ietf:params:xml:ns:yang:ietf-netconf-with-defaults"
	osvbngNS   = "urn:v6n:osvbng:netconf"
	baseCap10  = "urn:ietf:params:netconf:base:1.0"
	baseCap11  = "urn:ietf:params:netconf:base:1.1"
	commitOpts = "urn:v6n:osvbng:netconf:capability:commit-options:1.0"
	// The publication namespaces and capabilities (ADR 0061 point 12):
	// rfc5277's notification element and create-subscription, the
	// two capabilities of its 3.1.1 and 6.3; rfc6470's base events;
	// rfc8639's subscriptions; rfc8641's YANG-push; rfc8072's patch;
	// rfc8342's datastore identities.
	notifNS         = "urn:ietf:params:xml:ns:netconf:notification:1.0"
	ncnNS           = "urn:ietf:params:xml:ns:yang:ietf-netconf-notifications"
	snNS            = "urn:ietf:params:xml:ns:yang:ietf-subscribed-notifications"
	ypNS            = "urn:ietf:params:xml:ns:yang:ietf-yang-push"
	dsNS            = "urn:ietf:params:xml:ns:yang:ietf-datastores"
	notificationCap = "urn:ietf:params:netconf:capability:notification:1.0"
	interleaveCap   = "urn:ietf:params:netconf:capability:interleave:1.0"
)

// elem is one element of a parsed message: its resolved name, its
// attributes, its text, its children, and for the operation element
// and its direct children the tokens of its content, so an edit-config's
// config, a filter and an action's body reach the config package's
// decoders as they were read, with the namespace prefixes in scope.
type elem struct {
	name     xml.Name
	attrs    []xml.Attr
	text     string
	children []*elem
	tokens   []xml.Token
	scope    map[string]string
}

// child is the first child with the local name, in any namespace.
func (e *elem) child(name string) *elem {
	for _, c := range e.children {
		if c.name.Local == name {
			return c
		}
	}
	return nil
}

// childIn is the first child with the name in the namespace.
func (e *elem) childIn(ns, name string) *elem {
	for _, c := range e.children {
		if c.name.Local == name && c.name.Space == ns {
			return c
		}
	}
	return nil
}

// attr is the value of the attribute with the local name in no
// namespace, and whether it is present.
func (e *elem) attr(name string) (string, bool) {
	for _, a := range e.attrs {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

// request is a parsed <rpc>.
type request struct {
	messageID string
	attrs     []xml.Attr // every attribute of the rpc element, echoed
	op        *elem
	// prefixes are the xmlns declarations on the rpc element by
	// namespace, so an echoed prefixed attribute keeps its prefix.
	prefixes map[string]string
}

// maxDepth bounds the nesting a message may carry; deeper is not a
// configuration anyone writes and is refused as too-big.
const maxDepth = 64

// parseRPC reads one message. A document that is not well-formed, not
// an <rpc> in the base namespace, or that holds more than one
// operation is an rpcError the session answers (base:1.1) or ends on
// (base:1.0, NC-10).
func parseRPC(msg []byte) (*request, *rpcError) {
	dec := xml.NewDecoder(bytes.NewReader(msg))
	dec.Strict = true
	req := &request{prefixes: map[string]string{}}
	var stack []*frame
	var root *elem
	// The operation element (depth 1), its children (depth 2: an
	// edit-config's config, a filter, a source) and their children
	// (depth 3: a copy-config's or validate's inline config) collect
	// the tokens of their content, so a body reaches the config
	// package's decoders as it was read.
	record := func(tok xml.Token) {
		for i, fr := range stack {
			if i >= 1 && i <= 3 {
				fr.e.tokens = append(fr.e.tokens, xml.CopyToken(tok))
			}
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errMalformed(err.Error())
		}
		switch tk := tok.(type) {
		case xml.Directive:
			return nil, errMalformed("document type declarations are not allowed (rfc6241 3.2)")
		case xml.StartElement:
			if len(stack) >= maxDepth {
				return nil, &rpcError{typ: "rpc", tag: "too-big", message: "the message nests deeper than this server reads"}
			}
			e := &elem{name: tk.Name, attrs: append([]xml.Attr(nil), tk.Attr...)}
			if len(stack) == 0 {
				if root != nil {
					return nil, errMalformed("more than one root element")
				}
				if tk.Name.Space != baseNS || tk.Name.Local != "rpc" {
					return nil, errMalformed("the message is not an rpc in " + baseNS)
				}
				root = e
				for _, a := range tk.Attr {
					if a.Name.Space == "xmlns" {
						req.prefixes[a.Value] = a.Name.Local
					}
				}
			} else {
				parent := stack[len(stack)-1]
				parent.e.children = append(parent.e.children, e)
				if len(stack) <= 3 {
					e.scope = scopeOf(stack, tk.Attr)
				}
			}
			record(tok)
			stack = append(stack, &frame{e: e})
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(tk)) != "" {
					return nil, errMalformed("text outside the rpc element")
				}
				continue
			}
			stack[len(stack)-1].text.Write(tk)
			record(tok)
		case xml.EndElement:
			fr := stack[len(stack)-1]
			fr.e.text = fr.text.String()
			stack = stack[:len(stack)-1]
			record(tok)
		}
	}
	if root == nil {
		return nil, errMalformed("empty message")
	}
	if len(root.children) != 1 {
		return nil, errMalformed(fmt.Sprintf("an rpc carries one operation, this one %d", len(root.children)))
	}
	req.op = root.children[0]
	req.attrs = root.attrs
	if id, ok := root.attr("message-id"); ok {
		req.messageID = id
		return req, nil
	}
	// 4.3's example: the one reply that may omit the message-id.
	return req, &rpcError{typ: "rpc", tag: "missing-attribute", message: "rpc without a message-id (rfc6241 4.1)",
		info: []infoElem{{"bad-attribute", "message-id"}, {"bad-element", "rpc"}}}
}

// frame is one open element while parsing a message.
type frame struct {
	e    *elem
	text strings.Builder
}

// scopeOf collects the namespace prefixes declared on the open elements
// and on the one being opened.
func scopeOf(stack []*frame, attrs []xml.Attr) map[string]string {
	scope := map[string]string{}
	for _, fr := range stack {
		for _, a := range fr.e.attrs {
			addNS(scope, a)
		}
	}
	for _, a := range attrs {
		addNS(scope, a)
	}
	return scope
}

func addNS(scope map[string]string, a xml.Attr) {
	switch {
	case a.Name.Space == "xmlns":
		scope[a.Name.Local] = a.Value
	case a.Name.Space == "" && a.Name.Local == "xmlns":
		scope[""] = a.Value
	}
}

// infoElem is one element of an rpc-error's error-info.
type infoElem struct {
	name string
	text string
}

// rpcError is one <rpc-error> (rfc6241 4.3, Appendix A). infoXML is
// an error-info body given whole: the yang-data of rfc8639 2.4.6 and
// rfc8641 3.8 (rfc8640 7), written after the info elements.
type rpcError struct {
	typ     string // transport, rpc, protocol, application
	tag     string
	appTag  string
	path    string
	message string
	info    []infoElem
	infoXML string
}

func (e *rpcError) Error() string {
	if e.message == "" {
		return e.tag
	}
	return e.tag + ": " + e.message
}

// The Appendix A vocabulary the server produces, one constructor per
// error-tag with its mandatory error-info.
func errMalformed(msg string) *rpcError {
	return &rpcError{typ: "rpc", tag: "malformed-message", message: msg}
}

func errInvalidValue(msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "invalid-value", message: msg}
}

func errMissingElement(name, msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "missing-element", message: msg, info: []infoElem{{"bad-element", name}}}
}

func errBadElement(name, path, msg string) *rpcError {
	return &rpcError{typ: "application", tag: "bad-element", path: path, message: msg, info: []infoElem{{"bad-element", name}}}
}

func errUnknownElement(name, path, msg string) *rpcError {
	return &rpcError{typ: "application", tag: "unknown-element", path: path, message: msg, info: []infoElem{{"bad-element", name}}}
}

func errUnknownNamespace(name, ns, path, msg string) *rpcError {
	return &rpcError{typ: "application", tag: "unknown-namespace", path: path, message: msg,
		info: []infoElem{{"bad-element", name}, {"bad-namespace", ns}}}
}

func errBadAttribute(attr, element, msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "bad-attribute", message: msg, info: []infoElem{{"bad-attribute", attr}, {"bad-element", element}}}
}

func errUnknownAttribute(attr, element, msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "unknown-attribute", message: msg, info: []infoElem{{"bad-attribute", attr}, {"bad-element", element}}}
}

func errInUse(msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "in-use", message: msg}
}

// errLockDenied carries the holder's session-id, zero for a holder
// that is not a NETCONF session (Appendix A).
func errLockDenied(holder uint32, msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "lock-denied", message: msg, info: []infoElem{{"session-id", fmt.Sprint(holder)}}}
}

func errDataExists(path string) *rpcError {
	return &rpcError{typ: "application", tag: "data-exists", path: path, message: "the data already exists (rfc6241 7.2 create)"}
}

func errDataMissing(path, msg string) *rpcError {
	return &rpcError{typ: "application", tag: "data-missing", path: path, message: msg}
}

func errOperationFailed(appTag, msg string) *rpcError {
	return &rpcError{typ: "application", tag: "operation-failed", appTag: appTag, message: msg}
}

func errOperationNotSupported(msg string) *rpcError {
	return &rpcError{typ: "protocol", tag: "operation-not-supported", message: msg}
}

// reply builds an <rpc-reply>: the message-id and every attribute of
// the rpc repeated (4.2), then the body: <ok/>, data, or the errors.
func (r *request) reply(body string, errs []*rpcError) []byte {
	var b bytes.Buffer
	b.WriteString(`<rpc-reply xmlns="` + baseNS + `"`)
	if r != nil {
		for _, a := range r.attrs {
			switch {
			case a.Name.Space == "" && a.Name.Local == "xmlns":
				// The default namespace is the base; ours is written.
			case a.Name.Space == "xmlns":
				b.WriteString(` xmlns:` + a.Name.Local + `="` + escapeAttr(a.Value) + `"`)
			case a.Name.Space == "":
				b.WriteString(" " + a.Name.Local + `="` + escapeAttr(a.Value) + `"`)
			default:
				if prefix, ok := r.prefixes[a.Name.Space]; ok {
					b.WriteString(" " + prefix + ":" + a.Name.Local + `="` + escapeAttr(a.Value) + `"`)
				}
			}
		}
	}
	b.WriteString(">")
	if len(errs) == 0 {
		b.WriteString(body)
	}
	for _, e := range errs {
		e.write(&b)
	}
	b.WriteString("</rpc-reply>")
	return b.Bytes()
}

func (e *rpcError) write(b *bytes.Buffer) {
	b.WriteString("<rpc-error><error-type>" + e.typ + "</error-type><error-tag>" + e.tag + "</error-tag><error-severity>error</error-severity>")
	if e.appTag != "" {
		b.WriteString("<error-app-tag>" + escapeText(e.appTag) + "</error-app-tag>")
	}
	if e.path != "" {
		b.WriteString("<error-path>" + escapeText(e.path) + "</error-path>")
	}
	if e.message != "" {
		b.WriteString(`<error-message xml:lang="en">` + escapeText(e.message) + "</error-message>")
	}
	if len(e.info) > 0 || e.infoXML != "" {
		b.WriteString("<error-info>")
		for _, i := range e.info {
			b.WriteString("<" + i.name + ">" + escapeText(i.text) + "</" + i.name + ">")
		}
		b.WriteString(e.infoXML)
		b.WriteString("</error-info>")
	}
	b.WriteString("</rpc-error>")
}

func escapeText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s)) //nolint:errcheck // a bytes.Buffer never fails
	return b.String()
}

func escapeAttr(s string) string {
	return strings.ReplaceAll(escapeText(s), `"`, "&quot;")
}
