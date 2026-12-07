// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// rfc6241 8.1 and rfc6242 3.1, 4.1 to 4.3 (NC-2, NC-8, NC-24, NC-42,
// NC-43): the server's hello carries the capability set and a
// session-id and is framed end-of-message; a base:1.1 client is
// chunked after the hellos, a base:1.0 client stays end-of-message; a
// client hello with a session-id, with no common base or that is not a
// hello ends the session; a malformed chunk header, a leading zero in
// a chunk-size and an oversized message close the channel; the reply
// repeats the message-id and every other attribute of the rpc.
func TestHelloAndFraming(t *testing.T) {
	r := newRig(t)
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	if c.id == 0 {
		t.Fatal("hello without a session-id")
	}
	want := []string{baseCap10, baseCap11, "urn:ietf:params:netconf:capability:candidate:1.0", "urn:ietf:params:netconf:capability:confirmed-commit:1.1",
		"urn:ietf:params:netconf:capability:with-defaults:1.0?basic-mode=explicit&also-supported=report-all", commitOpts,
		ntNS + "?module=nt&revision=2026-11-19", ncmNS + "?module=ietf-netconf-monitoring&revision=2010-10-04&deviations=osvbng-netconf",
		baseNS + "?module=ietf-netconf&revision=2011-06-01&features=writable-running,candidate,confirmed-commit,rollback-on-error,validate"}
	for _, w := range want {
		found := false
		for _, cap := range c.caps {
			if cap == w {
				found = true
			}
		}
		if !found {
			t.Errorf("hello lacks %s", w)
		}
	}
	for _, cap := range c.caps {
		if strings.Contains(cap, "ietf-yang-library?") || strings.Contains(cap, ":startup:") || strings.Contains(cap, ":xpath:") || strings.Contains(cap, ":url:") {
			t.Errorf("hello advertises %s", cap)
		}
		if strings.HasPrefix(cap, "urn:ietf:params:netconf:capability:yang-library:1.0?revision=2019-01-04&module-set-id=") && len(cap) < 90 {
			t.Errorf("yang-library capability without an id: %s", cap)
		}
	}
	// Chunked both ways (the client's framer is chunked after the hello).
	reply := c.rpc(`<get-config><source><running/></source></get-config>`)
	if !strings.Contains(reply, `message-id="1"`) || !strings.Contains(reply, "<hostname>bng1</hostname>") {
		t.Fatalf("chunked get-config: %s", reply)
	}
	// Extra attributes of the rpc come back, prefixed ones with their
	// prefix and declaration (4.2).
	reply = c.raw(`<rpc message-id="7" xmlns="` + baseNS + `" xmlns:ex="urn:example" ex:user-id="fred" tag="x"><get-config><source><running/></source></get-config></rpc>`)
	for _, w := range []string{`message-id="7"`, `xmlns:ex="urn:example"`, `ex:user-id="fred"`, `tag="x"`} {
		if !strings.Contains(reply, w) {
			t.Errorf("reply lacks %s: %s", w, reply)
		}
	}
	// A base:1.0 client stays end-of-message.
	c10 := r.dial("alice", ssh.Password("alice-s3cret"), false)
	if c10.fr.chunked {
		t.Fatal("test client chunked at 1.0")
	}
	if reply := c10.rpc(`<get-config><source><running/></source></get-config>`); !strings.Contains(reply, "<hostname>bng1</hostname>") {
		t.Fatalf("eom get-config: %s", reply)
	}
	// A malformed message ends a base:1.0 session without a reply
	// (Appendix A: malformed-message is never sent to a base:1.0
	// client), and is answered on a base:1.1 one.
	before := r.sink.count(`"msg":"netconf session ended"`)
	if err := c10.fr.write([]byte(`<rpc message-id="2" xmlns="` + baseNS + `"><get-config>`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c10.fr.read(); err == nil {
		t.Fatal("a base:1.0 session answered a malformed message")
	}
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf session ended"`) > before })
	e := parseReply(t, c.raw(`<rpc message-id="3" xmlns="`+baseNS+`"><get-config>`)).Errors[0]
	if e.Tag != "malformed-message" || e.Type != "rpc" {
		t.Fatalf("malformed on 1.1: %+v", e)
	}
	// Hello refusals: a session-id in the client's hello, no common
	// base, not a hello, not well-formed, empty.
	for _, hello := range []string{
		`<hello xmlns="` + baseNS + `"><capabilities><capability>` + baseCap11 + `</capability></capabilities><session-id>9</session-id></hello>`,
		`<hello xmlns="` + baseNS + `"><capabilities><capability>urn:ietf:params:netconf:base:9.9</capability></capabilities></hello>`,
		`<rpc xmlns="` + baseNS + `"/>`,
		`<hello xmlns="` + baseNS + `"><capabilities>`,
		``,
	} {
		bad, err := r.tryDial("alice", ssh.Password("alice-s3cret"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bad.fr.read(); err != nil {
			t.Fatal(err)
		}
		if err := bad.fr.write([]byte(hello)); err != nil {
			t.Fatal(err)
		}
		if _, err := bad.fr.read(); err == nil {
			t.Fatalf("session continued after client hello %q", hello)
		}
	}
	// Chunked framing refusals end the session: a header without LF
	// HASH, a leading zero, a non-decimal size, an end-of-chunks before
	// any chunk, a size past the limit.
	for _, bad := range []string{"\n#0012\n<rpc/>\n##\n", "\n#x\n", "<rpc", "\n##\n", "\n#99999999999\n", "\n#4294967296\n", "\n#1\n"} {
		cc := r.dial("alice", ssh.Password("alice-s3cret"), true)
		if _, err := io.WriteString(cc.fr.w, bad); err != nil {
			t.Fatal(err)
		}
		if bad == "\n#1\n" {
			// A chunk whose data never arrives ends with the connection.
			cc.conn.Close()
			continue
		}
		if _, err := cc.fr.read(); err == nil {
			t.Fatalf("session survived framing %q", bad)
		}
	}
	// The framer itself, apart from SSH: a chunked message in several
	// chunks, EOM with the sequence split across reads, and the size
	// bound in both framings.
	var buf bytes.Buffer
	f := newFramer(&buf)
	f.chunked = true
	f.w.Write([]byte("\n#4\n<rpc\n#2\n/>\n##\n")) //nolint:errcheck // a buffer never fails
	if msg, err := f.read(); err != nil || string(msg) != "<rpc/>" {
		t.Fatalf("multi-chunk: %q %v", msg, err)
	}
	f.chunked = false
	f.w.Write([]byte("  <a/>  ]]>]]>")) //nolint:errcheck // as above
	if msg, err := f.read(); err != nil || string(msg) != "<a/>" {
		t.Fatalf("eom: %q %v", msg, err)
	}
	big := newFramer(&limitedReader{n: maxMessage + 10})
	if _, err := big.read(); !errors.Is(err, errTooBig) {
		t.Fatalf("oversized eom: %v", err)
	}
	var chunked bytes.Buffer
	fmt.Fprintf(&chunked, "\n#%d\n", maxMessage+1)
	bigc := newFramer(&chunked)
	bigc.chunked = true
	if _, err := bigc.read(); !errors.Is(err, errTooBig) {
		t.Fatalf("oversized chunk: %v", err)
	}
	// parseHello on its own: text outside the hello is not a hello.
	if _, _, err := parseHello([]byte(`<x/>`)); err == nil {
		t.Fatal("a non-hello accepted")
	}
	if caps, hasID, err := parseHello([]byte(`<hello xmlns="` + baseNS + `"><capabilities><capability> ` + baseCap10 + ` </capability></capabilities></hello>`)); err != nil || hasID || len(caps) != 1 || caps[0] != baseCap10 {
		t.Fatalf("hello: %v %v %v", caps, hasID, err)
	}
}

// limitedReader yields '<' forever up to n bytes, never the EOM.
type limitedReader struct{ n int }

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = '<'
	}
	if len(p) > l.n {
		p = p[:l.n]
	}
	l.n -= len(p)
	return len(p), nil
}

func (l *limitedReader) Write(p []byte) (int, error) { return len(p), nil }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

// rfc6242 3 and 6 (NC-4, NC-5, NC-40, NC-41, NC-45): a password user
// and a key user log in, a wrong password, an unknown user, a key not
// in the user's file, a user without a file, a file without a parsable
// key and a username XML cannot carry are refused before any data
// moves; shell, exec, pty-req and another subsystem are refused on the
// channel; a non-session channel is rejected; every outcome is on the
// audit line with the username and never the credential; Setup's
// rules.
func TestSubsystemAndAuth(t *testing.T) {
	r := newRig(t)
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	c.ok(`<close-session/>`)
	k := r.dial("keyuser", ssh.PublicKeys(r.userKey), true)
	k.ok(`<close-session/>`)
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf session ended"`) >= 2 })
	for _, tc := range []struct {
		user string
		auth ssh.AuthMethod
	}{
		{"alice", ssh.Password("wr0ng-s3cret")},
		{"nobody", ssh.Password("alice-s3cret")},
		{"alice", ssh.PublicKeys(r.userKey)},
		{"keyuser", ssh.PublicKeys(newKey(t))},
		{"badkeys", ssh.PublicKeys(r.userKey)},
		{"../keyuser", ssh.PublicKeys(r.userKey)},
		{"bad\x01name", ssh.Password("alice-s3cret")},
		{"bad\x01name", ssh.PublicKeys(r.userKey)},
	} {
		if _, err := r.tryDial(tc.user, tc.auth); err == nil {
			t.Errorf("%q authenticated", tc.user)
		}
	}
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf refused"`) >= 8 })
	log := r.sink.text()
	if strings.Contains(log, "s3cret") {
		t.Fatal("a credential reached the log")
	}
	if !strings.Contains(log, `"username":"nobody"`) || !strings.Contains(log, `"msg":"netconf authenticated","username":"keyuser","method":"publickey"`) {
		t.Fatalf("audit lines: %s", log)
	}
	// A server without a keys directory refuses every key.
	noKeys := New(r.srv.log, r.ds, Options{Users: r.srv.store})
	if _, err := noKeys.publicKeyCallback(fakeConn{"keyuser"}, r.userKey.PublicKey()); err == nil {
		t.Fatal("key accepted without a directory")
	}
	// Channel requests other than the netconf subsystem are refused.
	conn, err := ssh.Dial("tcp", r.addr, &ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.Password("alice-s3cret")}, HostKeyCallback: ssh.FixedHostKey(r.hostKey.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, try := range []func(s *ssh.Session) error{
		func(s *ssh.Session) error { return s.Shell() },
		func(s *ssh.Session) error { return s.Run("ls") },
		func(s *ssh.Session) error { return s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}) },
		func(s *ssh.Session) error { return s.RequestSubsystem("sftp") },
	} {
		s, err := conn.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := try(s); err == nil {
			t.Fatal("a channel request other than the netconf subsystem was accepted")
		}
		s.Close()
	}
	// A second subsystem request on a channel that already runs one;
	// then the channel goes away with no client hello ever sent, which
	// ends the session on its read of ours. The server's hello is read
	// first so that it is its read that fails, not its write (the race
	// made session.go's hello-read branch a coverage flake).
	s, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, _ := s.StdoutPipe()
	if err := s.RequestSubsystem("netconf"); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestSubsystem("netconf"); err == nil {
		t.Fatal("a second netconf subsystem on one channel was accepted")
	}
	if hello, err := newFramer(pipe{out, io.Discard}).read(); err != nil || !strings.Contains(string(hello), "<hello") {
		t.Fatalf("the server's hello on the duplicate's channel: %s %v", hello, err)
	}
	s.Close()
	waitFor(t, func() bool { return strings.Contains(r.sink.text(), `"reason":"hello: EOF"`) })
	if _, _, err := conn.OpenChannel("direct-tcpip", nil); err == nil {
		t.Fatal("a direct-tcpip channel was accepted")
	}
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf channel request refused"`) >= 5 })
	// A connection that never authenticates is logged and dropped.
	raw, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf connection refused"`) >= 1 })
	// subsystemName on short and over-long payloads.
	if subsystemName([]byte{0, 0}) != "" || subsystemName([]byte{0, 0, 0, 9, 'a'}) != "" {
		t.Fatal("subsystemName accepted a bad payload")
	}
	// Setup: off without a host key; a missing or malformed host key
	// refused; a host key with nothing to authenticate refused; a keys
	// directory that is not one refused; a users file that does not
	// load refused; the full set accepted.
	dir := t.TempDir()
	hostKeyFile := dir + "/host"
	if err := writeFile(hostKeyFile, pemKey(t, r.hostKey)); err != nil {
		t.Fatal(err)
	}
	usersFile := dir + "/users"
	if err := writeFile(usersFile, []byte("alice:pw\n")); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Setup("", usersFile, dir); cfg != nil || err != nil {
		t.Fatalf("no host key: %v %v", cfg, err)
	}
	if _, err := Setup(dir+"/missing", usersFile, ""); err == nil {
		t.Fatal("missing host key accepted")
	}
	if _, err := Setup(usersFile, usersFile, ""); err == nil {
		t.Fatal("a users file as the host key accepted")
	}
	if _, err := Setup(hostKeyFile, "", ""); err == nil {
		t.Fatal("a host key with nothing to authenticate accepted")
	}
	if _, err := Setup(hostKeyFile, "", hostKeyFile); err == nil {
		t.Fatal("a file as the keys directory accepted")
	}
	if _, err := Setup(hostKeyFile, dir+"/missing", ""); err == nil {
		t.Fatal("a missing users file accepted")
	}
	cfg, err := Setup(hostKeyFile, usersFile, dir)
	if err != nil || cfg.Users == nil || cfg.AuthorizedKeysDir != dir || cfg.HostKey == nil {
		t.Fatalf("setup: %+v %v", cfg, err)
	}
	if cfg, err := Setup(hostKeyFile, "", dir); err != nil || cfg.Users != nil {
		t.Fatalf("keys only: %+v %v", cfg, err)
	}
	// The listener refuses an address it cannot bind.
	bad := NewListener(r.srv, r.addr, r.hostKey)
	if err := bad.Start(context.Background()); err == nil {
		t.Fatal("a second listener on the same port started")
	}
}

type fakeConn struct{ user string }

func (f fakeConn) User() string             { return f.user }
func (fakeConn) SessionID() []byte          { return nil }
func (fakeConn) ClientVersion() []byte      { return nil }
func (fakeConn) ServerVersion() []byte      { return nil }
func (fakeConn) RemoteAddr() net.Addr       { return &net.TCPAddr{} }
func (fakeConn) LocalAddr() net.Addr        { return &net.TCPAddr{} }
func writeFile(path string, b []byte) error { return os.WriteFile(path, b, 0o600) }
