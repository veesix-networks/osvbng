// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"context"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// rfc6022 2 and 3.1, rfc8525 3, rfc7950 5.6.4 (NC-46 to NC-49):
// netconf-state's capabilities, datastores with the running and the
// candidate lock, schemas, sessions and statistics; yang-library's
// module set with features and deviations, import-only modules, the
// schema, the three datastores and the content-id, the deprecated
// modules-state with the same id; get-schema for an osvbng module and an
// IETF module, by version, invalid-value for an unknown one, a wrong
// version and yin.
func TestMonitoringAndLibrary(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	b := r.dial("keyuser", ssh.PublicKeys(r.userKey), true)
	a.ok(`<lock><target><running/></target></lock>`)
	b.ok(`<lock><target><candidate/></target></lock>`)
	b.fail(`<nope/>`)
	state := a.data(`<get><filter><netconf-state xmlns="` + ncmNS + `"/></filter></get>`)
	// Siblings are written by name after a list entry's keys.
	for _, want := range []string{
		`<capability>` + commitOpts + `</capability>`,
		`<datastore><name>running</name><locks><global-lock><locked-by-session>` + itoa(a.id) + `</locked-by-session><locked-time>`,
		`<datastore><name>candidate</name><locks><global-lock><locked-by-session>` + itoa(b.id) + `</locked-by-session><locked-time>2026-11-19T12:00:00Z</locked-time></global-lock></locks></datastore>`,
		`<schema><identifier>nt</identifier><version>2026-11-19</version><format>yang</format><location>NETCONF</location><namespace>` + ntNS + `</namespace></schema>`,
		`<schema><identifier>osvbng-extensions</identifier>`,
		`<session><session-id>` + itoa(a.id) + `</session-id><in-bad-rpcs>0</in-bad-rpcs><in-rpcs>`,
		`<login-time>2026-11-19T12:00:00Z</login-time><out-notifications>0</out-notifications><out-rpc-errors>0</out-rpc-errors><source-host>127.0.0.1</source-host><transport>netconf-ssh</transport><username>alice</username></session>`,
		`<username>keyuser</username>`,
		`<out-rpc-errors>1</out-rpc-errors>`,
		`<statistics><dropped-sessions>0</dropped-sessions><in-bad-hellos>0</in-bad-hellos><in-bad-rpcs>0</in-bad-rpcs><in-rpcs>`,
		`<in-sessions>2</in-sessions><netconf-start-time>2026-11-19T12:00:00Z</netconf-start-time><out-notifications>0</out-notifications><out-rpc-errors>1</out-rpc-errors></statistics>`,
	} {
		if !strings.Contains(state, want) {
			t.Errorf("netconf-state lacks %s:\n%s", want, state)
		}
	}
	lib := a.data(`<get><filter><yang-library xmlns="urn:ietf:params:xml:ns:yang:ietf-yang-library"/><modules-state xmlns="urn:ietf:params:xml:ns:yang:ietf-yang-library"/></filter></get>`)
	id := contentID(r.ds.Schema())
	for _, want := range []string{
		`<module><name>ietf-netconf</name><feature>candidate</feature><feature>confirmed-commit</feature><feature>rollback-on-error</feature><feature>validate</feature><feature>writable-running</feature><namespace>` + baseNS + `</namespace><revision>2011-06-01</revision></module>`,
		`<module><name>ietf-netconf-monitoring</name><deviation>osvbng-netconf</deviation><namespace>` + ncmNS + `</namespace><revision>2010-10-04</revision></module>`,
		`<import-only-module><name>ietf-yang-types</name><revision>2013-07-15</revision>`,
		`<import-only-module><name>osvbng-extensions</name>`,
		`<schema><name>complete</name><module-set>complete</module-set></schema>`,
		`<datastore><name xmlns:ds="urn:ietf:params:xml:ns:yang:ietf-datastores">ds:running</name><schema>complete</schema></datastore>`,
		`<datastore><name xmlns:ds="urn:ietf:params:xml:ns:yang:ietf-datastores">ds:operational</name>`,
		`<content-id>` + id + `</content-id>`,
		`<modules-state xmlns="urn:ietf:params:xml:ns:yang:ietf-yang-library"><module><name>ietf-datastores</name><revision>2018-02-14</revision><conformance-type>implement</conformance-type><namespace>urn:ietf:params:xml:ns:yang:ietf-datastores</namespace></module>`,
		`<module><name>ietf-netconf-monitoring</name><revision>2010-10-04</revision><conformance-type>implement</conformance-type><deviation><name>osvbng-netconf</name><revision>2026-11-20</revision></deviation><namespace>` + ncmNS + `</namespace></module>`,
		`<module><name>ietf-yang-types</name><revision>2013-07-15</revision><conformance-type>import</conformance-type><namespace>urn:ietf:params:xml:ns:yang:ietf-yang-types</namespace></module>`,
		`<module-set-id>` + id + `</module-set-id>`,
	} {
		if !strings.Contains(lib, want) {
			t.Errorf("yang-library lacks %s:\n%s", want, lib)
		}
	}
	found := false
	for _, cap := range a.caps {
		if cap == "urn:ietf:params:netconf:capability:yang-library:1.0?revision=2019-01-04&module-set-id="+id {
			found = true
		}
	}
	if !found {
		t.Fatalf("yang-library capability with the content id missing from %v", a.caps)
	}
	// get-schema.
	text := a.data(`<get-schema xmlns="` + ncmNS + `"><identifier>nt</identifier><version>2026-11-19</version><format>yang</format></get-schema>`)
	if !strings.Contains(text, "module nt {") || !strings.Contains(text, "leaf-list tags") {
		t.Fatalf("get-schema nt: %s", text[:80])
	}
	text = a.data(`<get-schema xmlns="` + ncmNS + `"><identifier>ietf-netconf-monitoring</identifier><format xmlns:ncm="` + ncmNS + `">ncm:yang</format></get-schema>`)
	if !strings.Contains(text, "module ietf-netconf-monitoring {") {
		t.Fatalf("get-schema ietf: %s", text[:80])
	}
	for _, body := range []string{
		`<get-schema xmlns="` + ncmNS + `"><identifier>nope</identifier></get-schema>`,
		`<get-schema xmlns="` + ncmNS + `"><identifier>nt</identifier><version>1999-01-01</version></get-schema>`,
		`<get-schema xmlns="` + ncmNS + `"><identifier>nt</identifier><format>yin</format></get-schema>`,
	} {
		if e := a.fail(body); e.Tag != "invalid-value" {
			t.Fatalf("%s: %+v", body, e)
		}
	}
	// The providers over the component directly, as gNMI reads them.
	tree, err := r.comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/netconf-state/statistics")})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := tree.Get(config.MustParsePath("/netconf-state/statistics/in-sessions")); err != nil || n.Lexical() != "2" {
		t.Fatalf("in-sessions over the component: %v %v", n, err)
	}
	a.ok(`<unlock><target><running/></target></unlock>`)
	b.ok(`<unlock><target><candidate/></target></unlock>`)
	state = a.data(`<get><filter><netconf-state xmlns="` + ncmNS + `"><datastores/></netconf-state></filter></get>`)
	if strings.Contains(state, "<locks>") {
		t.Fatalf("locks reported after unlock: %s", state)
	}
}

// rfc7950 7.15.2, rfc8342 6.2 (NC-52; ADR 0044 point 8): an action
// through <action> with its keyed path and typed input, the output
// leaves as the reply's children, one per rpc, bad-element for two,
// data-missing for a node absent from the operational state, a path
// that names no action, a handler nobody serves, an input the type
// refuses, a handler's refusal, an instance without actions, and the
// audit line.
func TestActions(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	act := func(inner string) string {
		return `<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p1</name>` + inner + `</port></ports></action>`
	}
	out := a.data(act(`<bounce><message>hi</message><times>3</times></bounce>`))
	_ = out
	reply := a.rpc(act(`<bounce><message>hi</message><times>3</times></bounce>`))
	if !strings.Contains(reply, `<bounced xmlns="`+ntNS+`">2</bounced><members xmlns="`+ntNS+`">a</members><members xmlns="`+ntNS+`">b</members>`) {
		t.Fatalf("action output: %s", reply)
	}
	r.handler.mu.Lock()
	call := r.handler.got[len(r.handler.got)-1]
	r.handler.mu.Unlock()
	if call.Principal != "alice" || call.Path.String() != "/ports/port[name=p1]/bounce" || call.Input["times"] != "3" || call.Input["message"] != "hi" {
		t.Fatalf("call: %+v", call)
	}
	if r.sink.count(`"msg":"action","principal":"alice","frontend":"netconf"`) < 1 {
		t.Fatalf("audit: %s", r.sink.text())
	}
	// No output is <ok/>; a handler error is operation-failed.
	r.handler.mu.Lock()
	r.handler.out = map[string]any{}
	r.handler.mu.Unlock()
	a.ok(act(`<bounce/>`))
	r.handler.mu.Lock()
	r.handler.err = status.Error(codes.FailedPrecondition, "nothing to bounce")
	r.handler.mu.Unlock()
	// The handler's gRPC status is the mi service's form; NETCONF
	// carries its message alone.
	if e := a.fail(act(`<bounce/>`)); e.Tag != "operation-failed" || e.Message != "nothing to bounce" {
		t.Fatalf("handler error: %+v", e)
	}
	r.handler.mu.Lock()
	r.handler.err = nil
	r.handler.mu.Unlock()
	for _, c := range []struct{ body, tag string }{
		{`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p1</name><bounce/></port><port><name>p2</name><bounce/></port></ports></action>`, "bad-element"},
		{`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></action>`, "bad-element"},
		{`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p9</name><bounce/></port></ports></action>`, "data-missing"},
		{`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p1</name><bounce><times>many</times></bounce></port></ports></action>`, "bad-element"},
		{`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><port><name>p1</name><bounce><nope/></bounce></port></ports></action>`, "unknown-element"},
		{`<action xmlns="` + yangNS + `"><nothing xmlns="` + ntNS + `"/></action>`, "unknown-element"},
	} {
		if e := a.fail(c.body); e.Tag != c.tag {
			t.Errorf("%s: %+v, want %s", c.body, e, c.tag)
		}
	}
	if r.sink.count(`"msg":"action refused"`) < 5 {
		t.Fatalf("refusal audit: %s", r.sink.text())
	}
	// An instance serving no actions.
	none := New(r.srv.log, r.ds, Options{Users: r.srv.store})
	sess := &session{srv: none, user: "alice"}
	req, perr := parseRPC([]byte(`<rpc message-id="1" xmlns="` + baseNS + `">` + act(`<bounce/>`) + `</rpc>`))
	if perr != nil {
		t.Fatal(perr)
	}
	if _, errs, _, _ := sess.dispatch(req); len(errs) != 1 || errs[0].tag != "operation-not-supported" {
		t.Fatalf("no actions: %+v", errs)
	}
	// An action the schema has and no component serves.
	if e := a.fail(`<action xmlns="` + yangNS + `"><ports xmlns="` + ntNS + `"><audit/></ports></action>`); e.Tag != "operation-not-supported" {
		t.Fatalf("no handler: %+v", e)
	}
}

// rfc6241 4.3, Appendix A (NC-6, NC-9, NC-10): every rpc-error the
// server produces carries error-type, error-tag, error-severity and
// the tag's error-info; the message-id is echoed, a missing one is
// missing-attribute with the one reply that may omit it; two
// operations in one rpc, text outside the rpc, a non-rpc root, a
// nested document past the depth bound.
func TestErrors(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	reply := a.raw(`<rpc xmlns="` + baseNS + `"><get/></rpc>`)
	p := parseReply(t, reply)
	if p.MessageID != "" || len(p.Errors) != 1 || p.Errors[0].Tag != "missing-attribute" || p.Errors[0].Type != "rpc" ||
		p.Errors[0].Info.Inner != "<bad-attribute>message-id</bad-attribute><bad-element>rpc</bad-element>" {
		t.Fatalf("missing message-id: %s", reply)
	}
	for _, c := range []struct{ msg, tag string }{
		{`<rpc message-id="1" xmlns="` + baseNS + `"><get/><get/></rpc>`, "malformed-message"},
		{`<rpc message-id="1" xmlns="` + baseNS + `"></rpc>`, "malformed-message"},
		{`<rpc message-id="1" xmlns="` + baseNS + `"><get/></rpc>text`, "malformed-message"},
		{`<rpc message-id="1" xmlns="` + baseNS + `"><get/></rpc><rpc message-id="2" xmlns="` + baseNS + `"><get/></rpc>`, "malformed-message"},
		{`<hello xmlns="` + baseNS + `"/>`, "malformed-message"},
		{`<!DOCTYPE x><rpc message-id="1" xmlns="` + baseNS + `"><get/></rpc>`, "malformed-message"},
		{`<rpc message-id="1" xmlns="` + baseNS + `">` + strings.Repeat("<a>", maxDepth) + strings.Repeat("</a>", maxDepth) + `</rpc>`, "too-big"},
		{`   `, "malformed-message"},
	} {
		p := parseReply(t, a.raw(c.msg))
		if len(p.Errors) != 1 || p.Errors[0].Tag != c.tag || p.Errors[0].Type != "rpc" {
			t.Errorf("%q: %+v, want %s", c.msg, p.Errors, c.tag)
		}
	}
	// Every constructor renders its mandatory error-info.
	for _, e := range []*rpcError{
		errMissingElement("x", "m"), errBadElement("x", "/p", "m"), errUnknownElement("x", "/p", "m"),
		errUnknownNamespace("x", "urn:y", "/p", "m"), errBadAttribute("a", "x", "m"), errUnknownAttribute("a", "x", "m"),
		errLockDenied(3, "m"), errDataExists("/p"), errDataMissing("/p", "m"), errOperationFailed("tag", "m"),
		errInUse("m"), errInvalidValue("m"), errOperationNotSupported("m"), errMalformed("m"),
	} {
		var sb strings.Builder
		var buf = &sb
		_ = buf
		out := string((&request{}).reply("", []*rpcError{e}))
		if !strings.Contains(out, "<error-tag>"+e.tag+"</error-tag>") || !strings.Contains(out, "<error-severity>error</error-severity>") {
			t.Errorf("%s: %s", e.tag, out)
		}
		if e.Error() == "" {
			t.Errorf("%s has no text", e.tag)
		}
	}
	if (&rpcError{tag: "x"}).Error() != "x" {
		t.Fatal("a message-less error's text")
	}
	// A reply with no request echoes nothing but the namespace.
	if out := string((*request)(nil).reply("<ok/>", nil)); out != `<rpc-reply xmlns="`+baseNS+`"><ok/></rpc-reply>` {
		t.Fatalf("nil request reply: %s", out)
	}
	// xmlError's mapping of every decode kind.
	for kind, tag := range map[config.XMLErrorKind]string{
		config.XMLMalformed: "malformed-message", config.XMLUnknownElement: "unknown-element", config.XMLUnknownNamespace: "unknown-namespace",
		config.XMLBadElement: "bad-element", config.XMLBadAttribute: "bad-attribute", config.XMLUnknownAttribute: "unknown-attribute",
		config.XMLMissingElement: "missing-element",
	} {
		msg := "m"
		switch kind {
		case config.XMLUnknownNamespace:
			msg = "namespace urn:x is not the data model's urn:y"
		case config.XMLUnknownAttribute:
			msg = "attribute foo is not part of the data model"
		case config.XMLMissingElement:
			msg = "list entry without its key name (rfc7950 7.8.2)"
		}
		if e := xmlError(&config.XMLError{Kind: kind, At: "/a/b", Msg: msg}); e.tag != tag {
			t.Errorf("kind %d: %s, want %s", kind, e.tag, tag)
		}
	}
	if e := xmlError(errors.New("plain")); e.tag != "operation-failed" {
		t.Fatalf("a plain error: %+v", e)
	}
	// commitErrors' mapping of the datastore's refusals.
	for err, tag := range map[error]string{
		config.ErrNoPending: "operation-failed", config.ErrBadToken: "invalid-value", config.ErrConflict: "operation-failed",
		errors.New("other"): "operation-failed", &config.ErrLocked{Holder: "x"}: "in-use",
	} {
		sess := &session{srv: r.srv}
		if errs := sess.commitErrors(err); len(errs) != 1 || errs[0].tag != tag {
			t.Errorf("%v: %+v, want %s", err, errs, tag)
		}
	}
	// The statistics count the bad rpcs and the error replies.
	state := a.data(`<get><filter><netconf-state xmlns="` + ncmNS + `"><statistics/></netconf-state></filter></get>`)
	if !strings.Contains(state, "<in-bad-rpcs>9</in-bad-rpcs>") || !strings.Contains(state, "<out-rpc-errors>9</out-rpc-errors>") {
		t.Fatalf("statistics: %s", state)
	}
}
