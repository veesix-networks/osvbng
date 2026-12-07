// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// The branches the main cases leave: validate on the three sources
// (8.6.4.1; NC-33), the remaining edit-config shapes (an entry given by
// its keys alone, remove of a present node, a leaf under
// default-operation none, a create of a new leaf-list value beside
// others, rollback-on-error succeeding, a tree verb's refusal), the
// test-only edit of running with a walker error and a verifier error,
// a lock held by a non-NETCONF owner (session-id 0), the parameter
// refusals of lock, unlock and delete-config, a copy-config whose
// inline config the tree refuses, and the frontend's own candidate
// lookups.
func TestValidateAndEdgeCases(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	// validate.
	a.ok(`<validate><source><running/></source></validate>`)
	a.ok(`<validate><source><candidate/></source></validate>`)
	a.ok(editCandidate(sysHost("invalid")))
	e := a.fail(`<validate><source><candidate/></source></validate>`)
	if e.Tag != "operation-failed" || !strings.Contains(e.Message, "hostname invalid is refused") {
		t.Fatalf("invalid candidate: %+v", e)
	}
	a.ok(`<discard-changes/>`)
	a.ok(`<validate><source><config>` + sysHost("fine") + `</config></source></validate>`)
	if e := a.fail(`<validate><source><config>` + sysHost("invalid") + `</config></source></validate>`); e.Tag != "operation-failed" {
		t.Fatalf("invalid inline: %+v", e)
	}
	if e := a.fail(`<validate><source><config><nope xmlns="` + ntNS + `"/></config></source></validate>`); e.Tag != "unknown-element" {
		t.Fatalf("unknown inline: %+v", e)
	}
	if e := a.fail(`<validate><source><config>` + port("p1", `<config><name>p2</name></config>`) + `</config></source></validate>`); e.Tag != "bad-element" {
		t.Fatalf("inline the tree refuses: %+v", e)
	}
	if e := a.fail(`<validate/>`); e.Tag != "missing-element" {
		t.Fatalf("validate without a source: %+v", e)
	}
	// A commit the verifier refuses.
	a.ok(editCandidate(sysHost("invalid")))
	if e := a.fail(`<commit/>`); e.Tag != "operation-failed" || !strings.Contains(e.Message, "hostname invalid is refused") {
		t.Fatalf("commit the verifier refuses: %+v", e)
	}
	a.ok(`<discard-changes/>`)
	// Edit shapes.
	a.ok(editCandidate(`<ports xmlns="` + ntNS + `"><port><name>p4</name></port></ports>`))
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p4</name></port></ports></filter></get-config>`); !strings.Contains(got, "<name>p4</name>") {
		t.Fatalf("entry by its keys alone: %s", got)
	}
	a.ok(editCandidate(`<ports xmlns="` + ntNS + `"><port nc:operation="remove"><name>p4</name></port></ports>`))
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p4</name></port></ports></filter></get-config>`); got != "" {
		t.Fatalf("remove of a present entry: %s", got)
	}
	a.ok(editCandidate(sysHost("ignored"), `<default-operation>none</default-operation>`))
	if got := a.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); strings.Contains(got, "ignored") {
		t.Fatalf("a leaf under none was applied: %s", got)
	}
	a.ok(editCandidate(port("p1", `<config><tags nc:operation="create">z</tags></config>`)))
	a.ok(editCandidate(port("p1", `<config><tags nc:operation="replace">y</tags></config>`), `<error-option>rollback-on-error</error-option>`))
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></filter></get-config>`); !strings.Contains(got, "<tags>y</tags><tags>z</tags>") {
		t.Fatalf("leaf-list values: %s", got)
	}
	if e := a.fail(editCandidate(port("p1", `<config><name>p2</name></config>`))); e.Tag != "bad-element" {
		t.Fatalf("a key mirror the tree refuses: %+v", e)
	}
	// test-only on running with a walker error and with a verifier
	// error.
	if e := a.fail(editRunning(`<ports xmlns="`+ntNS+`"><port nc:operation="delete"><name>p9</name></port></ports>`, `<test-option>test-only</test-option>`)); e.Tag != "data-missing" {
		t.Fatalf("test-only walker error: %+v", e)
	}
	if e := a.fail(editRunning(sysHost("invalid"), `<test-option>test-only</test-option>`)); e.Tag != "operation-failed" {
		t.Fatalf("test-only verifier error: %+v", e)
	}
	if e := a.fail(editRunning(sysHost("invalid"))); e.Tag != "operation-failed" {
		t.Fatalf("running edit the verifier refuses: %+v", e)
	}
	// A lock held by something that is not a NETCONF session.
	if err := r.ds.Lock("cli"); err != nil {
		t.Fatal(err)
	}
	if e := a.fail(`<lock><target><running/></target></lock>`); e.Tag != "lock-denied" || !strings.Contains(e.Info.Inner, "<session-id>0</session-id>") {
		t.Fatalf("lock held by a non-NETCONF owner: %+v", e)
	}
	if err := r.ds.Unlock("cli"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ body, tag string }{
		{`<get-config/>`, "missing-element"},
		{`<lock><target><startup/></target></lock>`, "invalid-value"},
		{`<unlock><target><startup/></target></unlock>`, "invalid-value"},
		{`<lock/>`, "missing-element"},
		{`<delete-config/>`, "missing-element"},
		{`<delete-config><target><startup/></target></delete-config>`, "invalid-value"},
		{`<copy-config><target><candidate/></target><source><config>` + port("p1", `<config><name>p2</name></config>`) + `</config></source></copy-config>`, "bad-element"},
		{`<copy-config><target><running/></target><source><config>` + port("p1", `<config><name>p2</name></config>`) + `</config></source></copy-config>`, "bad-element"},
	} {
		if e := a.fail(c.body); e.Tag != c.tag {
			t.Errorf("%s: %+v, want %s", c.body, e, c.tag)
		}
	}
	// xmlSafe's character classes.
	for user, ok := range map[string]bool{"": false, "\xff": false, "a\tb": true, "e": true, "f\U00010000": true, "g\x01": false, "plain": true} {
		if xmlSafe(user) != ok {
			t.Errorf("xmlSafe(%q) = %v", user, !ok)
		}
	}
	// The framer's partial-header paths, and extra LFs before the HASH.
	for _, partial := range []string{"\n", "\n#4", "\n#4\nab"} {
		f := newFramer(bytes.NewBufferString(partial))
		f.chunked = true
		if _, err := f.read(); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("partial %q: %v", partial, err)
		}
	}
	f := newFramer(bytes.NewBufferString("\n\nx"))
	f.chunked = true
	if _, err := f.read(); !errors.Is(err, errFraming) {
		t.Errorf("LFs then no HASH: %v", err)
	}
	f = newFramer(bytes.NewBufferString("\n\n#4\n<a/>\n##\n"))
	f.chunked = true
	if msg, err := f.read(); err != nil || string(msg) != "<a/>" {
		t.Errorf("LFs before the HASH: %q %v", msg, err)
	}
}

// A session over a plain pipe, apart from SSH: the peer is not a
// host:port, a client that goes away before the hello is written ends
// the session, and one that goes away before reading a reply ends it
// on the write.
func TestSessionOverPipe(t *testing.T) {
	r := newRig(t)
	// Gone before the hello.
	server, client := net.Pipe()
	client.Close()
	before := r.sink.count(`"msg":"netconf session ended"`)
	r.srv.runSession(server, "alice", "pipe")
	if r.sink.count(`"msg":"netconf session ended"`) != before+1 || !strings.Contains(r.sink.text(), `"reason":"hello: io: read/write on closed pipe"`) {
		t.Fatalf("hello write failure: %s", r.sink.text())
	}
	// Gone before reading a reply.
	server, client = net.Pipe()
	done := make(chan struct{})
	go func() {
		r.srv.runSession(server, "alice", "pipe")
		close(done)
	}()
	fr := newFramer(client)
	if _, err := fr.read(); err != nil {
		t.Fatal(err)
	}
	if err := fr.write([]byte(`<hello xmlns="` + baseNS + `"><capabilities><capability>` + baseCap10 + `</capability></capabilities></hello>`)); err != nil {
		t.Fatal(err)
	}
	if err := fr.write([]byte(`<rpc message-id="1" xmlns="` + baseNS + `"><get-config><source><running/></source></get-config></rpc>`)); err != nil {
		t.Fatal(err)
	}
	client.Close()
	<-done
	if !strings.Contains(r.sink.text(), `"reason":"write: io: read/write on closed pipe"`) {
		t.Fatalf("reply write failure: %s", r.sink.text())
	}
	// The source-host of a peer without a port.
	sess := &session{peer: "pipe"}
	if sess.sourceHost() != "pipe" {
		t.Fatal("sourceHost of a bare peer")
	}
}
