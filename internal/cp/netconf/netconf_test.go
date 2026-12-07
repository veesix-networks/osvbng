// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/users"
)

// The test module in the ADR 0030 shape: a system container, a ports
// list whose vlan change is entity-disruptive, a state leaf a provider
// fills, and an action on the entry.
const testModule = `module nt {
  yang-version 1.1;
  namespace "urn:v6n:osvbng:nt";
  prefix nt;
  import osvbng-extensions { prefix osvbng; }
  import osvbng-types { prefix vt; }
  organization "test";
  contact "test";
  description "test";
  osvbng:version "0.1.0";
  revision 2026-11-19 { description "test"; reference "test"; }
  grouping system-config {
    description "g";
    leaf hostname { type vt:name; osvbng:validate "hostname"; description "h"; }
    leaf mtu { type uint16 { range "68..9216"; } default 1500; description "m"; }
    leaf-list dns { type string; description "d"; }
    leaf secret { type string; osvbng:sensitive; description "s"; }
  }
  container system {
    description "s";
    container config { description "c"; uses system-config; }
    container state { config false; description "s"; uses system-config; }
  }
  grouping port-config {
    description "g";
    leaf name { type vt:name; description "n"; }
    leaf vlan { type vt:vlan-id; description "v"; }
    leaf-list tags { type string; description "t"; }
    leaf enabled { type boolean; default true; description "e"; }
  }
  container ports {
    description "ps";
    action audit { description "no component serves this one"; }
    list port {
      key "name";
      description "p";
      leaf name { type leafref { path "../config/name"; } description "n"; }
      container config { description "c"; uses port-config; }
      container state {
        config false;
        description "s";
        uses port-config;
        leaf up { type boolean; description "u"; }
      }
      action bounce {
        description "b";
        input { leaf message { type string; description "m"; } leaf times { type uint8; description "t"; } }
        output { leaf bounced { type uint32; description "b"; } leaf-list members { type string; description "m"; } }
      }
    }
  }
}`

// upProvider fills every port's state/up.
type upProvider struct{}

func (upProvider) Prefix() config.Path { return config.MustParsePath("/ports") }
func (upProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	for _, p := range v.Entries(config.MustParsePath("/ports/port")) {
		if err := v.Set(append(append(config.Path(nil), p...), config.Elem{Name: "state"}, config.Elem{Name: "up"}), "true"); err != nil {
			return err
		}
	}
	return nil
}

type recordingHandler struct {
	mu  sync.Mutex
	got []config.ActionCall
	out map[string]any
	err error
}

func (h *recordingHandler) Action() config.Path { return config.MustParsePath("/ports/port/bounce") }
func (h *recordingHandler) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, call)
	return h.out, h.err
}

// logSink is a logger whose lines the test reads back (the audit
// lines).
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logSink) count(sub string) int { return strings.Count(l.text(), sub) }

// rig is one CP's worth of NETCONF: the config component with the
// test module and the frontend's modules, the server over its
// datastore, the listener on a loopback port, a password user and a
// key user.
type rig struct {
	t       *testing.T
	comp    *config.Component
	ds      *config.Datastore
	srv     *Server
	lis     *Listener
	addr    string
	hostKey ssh.Signer
	userKey ssh.Signer
	sink    *logSink
	handler *recordingHandler
	keysDir string
	now     time.Time
	clock   sync.Mutex
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, sink: &logSink{}, handler: &recordingHandler{out: map[string]any{"bounced": uint32(2), "members": []string{"a", "b"}}}}
	log := slog.New(slog.NewJSONHandler(r.sink, nil))
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(r.sink.text())
		}
	})
	b := bus.NewLocal(log, 16)
	t.Cleanup(b.Close)
	classify := func(c config.Change) (config.Impact, string) {
		if strings.HasSuffix(c.Path.String(), "/config/vlan") && c.Op == config.ChangeUpdate {
			return config.EntityDisruptive, "circuits on " + c.Path[1].Keys["name"]
		}
		if strings.HasSuffix(c.Path.String(), "/config/mtu") {
			// A startup knob: staged, so a generation has Staged changes
			// for netconf-config-change to report.
			return config.DataplaneRestart, "the dataplane"
		}
		return config.Hitless, ""
	}
	// The verifier refuses the hostname "invalid", so a validation
	// failure exists to test with.
	verify := func(tree *config.Tree) error {
		if n, err := tree.Get(config.MustParsePath("/system/config/hostname")); err == nil && n.Lexical() == "invalid" {
			return errors.New("hostname invalid is refused")
		}
		return nil
	}
	comp, err := config.New(log, b, config.ComponentOptions{Persistence: config.NewMemory(10)},
		config.Registration{Component: "nt", Modules: []config.Module{{Name: "nt", YANG: testModule}},
			Classifiers: []config.Classifier{classify}, Verifiers: map[string]config.Verifier{"hostname": verify},
			State: []config.StateProvider{upProvider{}}, Actions: []config.ActionHandler{r.handler}},
		Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	t.Cleanup(func() { _ = comp.Stop(context.Background()) })
	r.comp, r.ds = comp, comp.Datastore()
	// Running: a host and two ports.
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "seed", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, mustJSON(t, `{"nt:system":{"config":{"hostname":"bng1"}},
		  "nt:ports":{"port":[{"name":"p1","config":{"name":"p1","vlan":100,"tags":["a","b"]}},{"name":"p2","config":{"name":"p2","vlan":200}}]}}`), true)
	}); err != nil {
		t.Fatal(err)
	}
	r.hostKey = newKey(t)
	r.userKey = newKey(t)
	r.keysDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(r.keysDir, "keyuser"), append(ssh.MarshalAuthorizedKey(r.userKey.PublicKey()), []byte("# a comment line\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.keysDir, "badkeys"), []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.now = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	r.srv = New(log, r.ds, Options{Users: &users.Store{Passwords: map[string]string{"alice": "alice-s3cret", "bob": "bob-s3cret"}}, AuthorizedKeysDir: r.keysDir,
		State: comp, Actions: comp, Bus: b, SampleFloor: 50 * time.Millisecond, Now: func() time.Time { r.clock.Lock(); defer r.clock.Unlock(); return r.now }})
	if err := comp.AddProviders(r.srv.StateProviders()...); err != nil {
		t.Fatal(err)
	}
	r.lis = NewListener(r.srv, "127.0.0.1:0", r.hostKey)
	if err := r.lis.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.lis.Stop(context.Background()) })
	r.addr = r.lis.Addr()
	return r
}

func newKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := config.DecodeJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// client is one NETCONF session over SSH, as a client sees it.
type client struct {
	t     *testing.T
	conn  *ssh.Client
	sess  *ssh.Session
	fr    *framer
	id    uint32
	caps  []string
	msgID int
	// l reads the channel in the background once listen is called
	// (publication_test.go), so notifications and replies come apart;
	// last is the last reply read.
	l    *listener
	last string
}

// pipe joins the session's stdout and stdin as one ReadWriter.
type pipe struct {
	io.Reader
	io.Writer
}

// dial opens a session with the auth method, exchanges hellos and
// settles the framing (base11 false holds the client at base:1.0).
func (r *rig) dial(user string, auth ssh.AuthMethod, base11 bool) *client {
	r.t.Helper()
	c, err := r.tryDial(user, auth)
	if err != nil {
		r.t.Fatal(err)
	}
	c.hello(base11)
	return c
}

func (r *rig) tryDial(user string, auth ssh.AuthMethod) (*client, error) {
	conn, err := ssh.Dial("tcp", r.addr, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{auth},
		HostKeyCallback: ssh.FixedHostKey(r.hostKey.PublicKey()), Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	sess, err := conn.NewSession()
	if err != nil {
		conn.Close()
		return nil, err
	}
	in, _ := sess.StdinPipe()
	out, _ := sess.StdoutPipe()
	if err := sess.RequestSubsystem("netconf"); err != nil {
		conn.Close()
		return nil, err
	}
	c := &client{t: r.t, conn: conn, sess: sess, fr: newFramer(pipe{out, in})}
	r.t.Cleanup(func() { conn.Close() })
	return c, nil
}

// hello reads the server's hello and answers with the client's.
func (c *client) hello(base11 bool) {
	c.t.Helper()
	msg, err := c.fr.read()
	if err != nil {
		c.t.Fatal(err)
	}
	caps, hasID, err := parseHello(msg)
	if err != nil || !hasID {
		c.t.Fatalf("server hello: %v %v", err, hasID)
	}
	c.caps = caps
	var id struct {
		ID uint32 `xml:"session-id"`
	}
	if err := xml.Unmarshal(msg, &id); err != nil {
		c.t.Fatal(err)
	}
	c.id = id.ID
	cap := baseCap11
	if !base11 {
		cap = baseCap10
	}
	if err := c.fr.write([]byte(`<hello xmlns="` + baseNS + `"><capabilities><capability>` + cap + `</capability></capabilities></hello>`)); err != nil {
		c.t.Fatal(err)
	}
	c.fr.chunked = base11
}

// rpc sends one operation and returns the reply.
func (c *client) rpc(body string) string {
	c.t.Helper()
	c.msgID++
	if err := c.fr.write([]byte(fmt.Sprintf(`<rpc message-id="%d" xmlns="%s">%s</rpc>`, c.msgID, baseNS, body))); err != nil {
		c.t.Fatal(err)
	}
	if c.l != nil {
		c.last = c.reply()
		return c.last
	}
	reply, err := c.fr.read()
	if err != nil {
		c.t.Fatalf("reading the reply to %s: %v", body, err)
	}
	c.last = string(reply)
	return c.last
}

// raw sends bytes as one message and returns the reply.
func (c *client) raw(msg string) string {
	c.t.Helper()
	if err := c.fr.write([]byte(msg)); err != nil {
		c.t.Fatal(err)
	}
	reply, err := c.fr.read()
	if err != nil {
		c.t.Fatalf("reading the reply to %q: %v", msg, err)
	}
	return string(reply)
}

// ok asserts a reply of <ok/>.
func (c *client) ok(body string) {
	c.t.Helper()
	reply := c.rpc(body)
	if !strings.Contains(reply, "<ok/>") {
		c.t.Fatalf("%s\n got %s\nwant ok", body, reply)
	}
}

// parsedError is an rpc-error as the client reads it.
type parsedError struct {
	Type    string   `xml:"error-type"`
	Tag     string   `xml:"error-tag"`
	AppTag  string   `xml:"error-app-tag"`
	Path    string   `xml:"error-path"`
	Message string   `xml:"error-message"`
	Info    infoNode `xml:"error-info"`
}

type infoNode struct {
	Inner string `xml:",innerxml"`
}

type parsedReply struct {
	MessageID string        `xml:"message-id,attr"`
	Errors    []parsedError `xml:"rpc-error"`
	Data      struct {
		Inner string `xml:",innerxml"`
	} `xml:"data"`
	OK *struct{} `xml:"ok"`
}

func parseReply(t *testing.T, reply string) parsedReply {
	t.Helper()
	var p parsedReply
	if err := xml.Unmarshal([]byte(reply), &p); err != nil {
		t.Fatalf("reply %s: %v", reply, err)
	}
	return p
}

// fail asserts a refusal and returns its first error.
func (c *client) fail(body string) parsedError {
	c.t.Helper()
	p := parseReply(c.t, c.rpc(body))
	if len(p.Errors) == 0 {
		c.t.Fatalf("%s was accepted", body)
	}
	return p.Errors[0]
}

// data asserts a data reply and returns the inner XML.
func (c *client) data(body string) string {
	c.t.Helper()
	p := parseReply(c.t, c.rpc(body))
	if len(p.Errors) > 0 {
		c.t.Fatalf("%s refused: %+v", body, p.Errors[0])
	}
	return p.Data.Inner
}

func (c *client) close() { c.conn.Close() }

const ntNS = "urn:v6n:osvbng:nt"

func hostname(t *testing.T, ds *config.Datastore) string {
	t.Helper()
	tree, _ := ds.Running()
	n, err := tree.Get(config.MustParsePath("/system/config/hostname"))
	if err != nil {
		return ""
	}
	return n.Lexical()
}

func pemKey(t *testing.T, key ssh.Signer) []byte {
	t.Helper()
	_ = key
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}
