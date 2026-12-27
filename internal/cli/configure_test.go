// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openconfig/goyang/pkg/yang"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
)

// ADR 0121 point 6: a leaf-list takes one entry as a bare value, sent
// as a list of one for the CP to add to the collection; a document is
// sent as it is. It was refused ("not a leaf") and an operator could
// add an address to an interface only by a JSON document.
func TestALeafListTakesOneBareEntry(t *testing.T) {
	s := builtinSchema(t)
	e, err := s.Resolve(mustPath(t, "/network-instances/network-instance[name=default]/interfaces/interface[id=ci-lo0]/config/ipv4-address"))
	if err != nil {
		t.Fatal(err)
	}
	if js, err := jsonValue(s, e, "10.0.0.2/32"); err != nil || js != `["10.0.0.2/32"]` {
		t.Fatalf("a bare entry: %q %v", js, err)
	}
	if js, err := jsonValue(s, e, ` ["10.0.0.2/32","10.0.0.3/32"]`); err != nil || js != ` ["10.0.0.2/32","10.0.0.3/32"]` {
		t.Fatalf("a document: %q %v", js, err)
	}
}

// An empty leaf (rfc7951 6.9) is [null]; no built-in module has one
// yet, so the typing is proven on a synthetic entry.
func TestEmptyLeafIsNull(t *testing.T) {
	e := &yang.Entry{Name: "flag", Kind: yang.LeafEntry, Type: &yang.YangType{Kind: yang.Yempty}}
	if js, err := jsonValue(builtinSchema(t), e, ""); err != nil || js != "[null]" {
		t.Fatalf("empty leaf: %q %v", js, err)
	}
}

func (f *fake) Enter(ctx context.Context, _ *miv1.EnterRequest) (*miv1.EnterResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.enters++
	return &miv1.EnterResponse{BaseGeneration: 7}, f.txErr
}

func (f *fake) Edit(ctx context.Context, req *miv1.EditRequest) (*miv1.EditResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.edits = append(f.edits, req)
	return &miv1.EditResponse{}, f.txErr
}

func (f *fake) Delete(ctx context.Context, req *miv1.DeleteRequest) (*miv1.DeleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.deletes = append(f.deletes, req.GetPath())
	return &miv1.DeleteResponse{}, f.txErr
}

func (f *fake) Diff(ctx context.Context, _ *miv1.DiffRequest) (*miv1.DiffResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.diffs++
	return &miv1.DiffResponse{Changes: f.changes}, f.txErr
}

func (f *fake) Commit(ctx context.Context, req *miv1.CommitRequest) (*miv1.CommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	f.commits = append(f.commits, req)
	if f.commitErr != nil {
		return nil, f.commitErr
	}
	return &miv1.CommitResponse{Generation: 8}, f.txErr
}

func (f *fake) Discard(ctx context.Context, _ *miv1.DiscardRequest) (*miv1.DiscardResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen(ctx)
	return &miv1.DiscardResponse{}, f.txErr
}

// The configuration verbs over the mi service (GL-13 to GL-18,
// GL-21): each one RPC; a leaf's bare value typed by the schema, a
// node's JSON document passed through, a path the schema lacks or a
// value the type refuses stopped before the call; the diff printed as
// the CP assesses it; commit's message and acknowledgements carried;
// every refusal the exit code; help the usage on stdout.
func TestConfigureVerbs(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	ctx := context.Background()
	run := func(args ...string) (string, string, int) {
		return run(t, ctx, append([]string{"-addr", addr}, args...)...)
	}

	if out, errw, code := run("configure"); code != 0 || out != "candidate opened at generation 7\n" {
		t.Fatalf("configure: %d %q %s", code, out, errw)
	}
	for _, c := range []struct {
		path, value, want string
	}{
		{"/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config/description", "lab pool", `"lab pool"`},
		{"/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config/description", "", `""`},
		{"/subscriber-management/service-profiles/service-profile[name=basic]/config/stats-interval", "30", "30"},
		{"/subscriber-management/ipoe/profiles/profile[name=dual]/ipv4/config/enabled", "false", "false"},
		{"/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config", `{"prefix": "100.64.0.0/24"}`, `{"prefix": "100.64.0.0/24"}`},
		{"/subscriber-management/ipv4-pools/ipv4-pool", `[{"config": {"name": "p5"}}]`, `[{"config": {"name": "p5"}}]`},
		{"/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config/resilience-group", "srg-1", `"srg-1"`},
		{"/", `{"system": {"config": {"name": "bng-1"}}}`, `{"system": {"config": {"name": "bng-1"}}}`},
	} {
		if out, errw, code := run("set", c.path, c.value); code != 0 || out != "set "+c.path+"\n" {
			t.Fatalf("set %s: %d %q %s", c.path, code, out, errw)
		}
		last := f.edits[len(f.edits)-1]
		if last.GetPath() != c.path || last.GetValue() != c.want {
			t.Fatalf("set %s %q sent %q at %q", c.path, c.value, last.GetValue(), last.GetPath())
		}
	}
	// Refused before the call: an unknown path, a number that is not
	// one, a boolean that is not one, a document that is not JSON, a
	// path that does not parse.
	before := len(f.edits)
	for _, args := range [][]string{
		{"set", "/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config/colour", "red"},
		{"set", "/subscriber-management/service-profiles/service-profile[name=basic]/config/stats-interval", "soon"},
		{"set", "/subscriber-management/ipoe/profiles/profile[name=dual]/ipv4/config/enabled", "maybe"},
		{"set", "/subscriber-management/ipv4-pools/ipv4-pool[name=p4]/config", "{prefix"},
		{"set", "/", "{system"},
		{"set", "/user-planes/user-plane[name", "x"},
		{"delete", "/user-planes/user-plane[name=up-1]/config/colour"},
		{"delete", "/user-planes/user-plane[name"},
	} {
		if _, errw, code := run(args...); code != 1 || errw == "" {
			t.Errorf("%v: exit %d %q", args, code, errw)
		}
	}
	if len(f.edits) != before || len(f.deletes) != 0 {
		t.Fatalf("a refused set or delete reached the CP: %d edits, %v", len(f.edits)-before, f.deletes)
	}
	if out, _, code := run("delete", "/user-planes/user-plane[name=up-1]/config/description"); code != 0 || out != "deleted /user-planes/user-plane[name=up-1]/config/description\n" || f.deletes[0] != "/user-planes/user-plane[name=up-1]/config/description" {
		t.Fatalf("delete: %d %q %v", code, out, f.deletes)
	}

	if out, _, code := run("diff"); code != 0 || out != "no changes\n" {
		t.Fatalf("empty diff: %d %q", code, out)
	}
	f.changes = []*miv1.Change{
		{Path: "/a/b", Op: "create", New: "1", Impact: "hitless"},
		{Path: "/a/c", Op: "update", Old: "1", New: "2", Impact: "entity-disruptive", Entity: "circuits on x"},
		{Path: "/a/d", Op: "delete", Old: "3", Impact: "dataplane-restart"},
		{Path: "/a/e[name=x]", Op: "create", Impact: "hitless"},
		{Path: "/a/f[name=y]", Op: "delete", Impact: "entity-disruptive", Entity: "circuit y"},
	}
	out, _, code := run("diff")
	want := "create /a/b = 1\nupdate /a/c = 2 (was 1)  [entity-disruptive: circuits on x]\ndelete /a/d (was 3)  [dataplane-restart]\ncreate /a/e[name=x]\ndelete /a/f[name=y]  [entity-disruptive: circuit y]\n"
	if code != 0 || out != want {
		t.Fatalf("diff: %d\n%s", code, out)
	}

	if out, _, code := run("commit", "-m", "lab", "-acknowledge", "entity-disruptive", "-acknowledge", "dataplane-restart"); code != 0 || out != "committed generation 8\n" {
		t.Fatalf("commit: %d %q", code, out)
	}
	if c := f.commits[0]; c.GetMessage() != "lab" || strings.Join(c.GetAcknowledgeImpact(), ",") != "entity-disruptive,dataplane-restart" {
		t.Fatalf("commit carried %v", c)
	}
	if _, _, code := run("commit"); code != 0 || f.commits[1].GetMessage() != "" || len(f.commits[1].GetAcknowledgeImpact()) != 0 {
		t.Fatalf("bare commit: %d %v", code, f.commits[1])
	}
	if out, _, code := run("discard"); code != 0 || out != "candidate discarded\n" {
		t.Fatalf("discard: %d %q", code, out)
	}

	// The CP's refusals are the exit code with the status printed.
	f.txErr = status.Error(codes.FailedPrecondition, "op already holds a candidate opened at generation 7")
	for _, args := range [][]string{
		{"configure"},
		{"set", "/user-planes/user-plane[name=up-1]/config/description", "x"},
		{"delete", "/user-planes/user-plane[name=up-1]/config/description"},
		{"diff"},
		{"commit"},
		{"discard"},
	} {
		if _, errw, code := run(args...); code != 1 || !strings.Contains(errw, "FailedPrecondition: op already holds") {
			t.Errorf("%v refused: exit %d %q", args, code, errw)
		}
	}

	out, _, code = run("help")
	if code != 0 || !strings.Contains(out, "configure") || !strings.Contains(out, "commit [-m text]") || !strings.Contains(out, "a view: components, pools") {
		t.Fatalf("help: %d\n%s", code, out)
	}
	for _, args := range [][]string{
		{"configure", "now"},
		{"set", "/a"},
		{"set"},
		{"delete"},
		{"delete", "/a", "/b"},
		{"diff", "x"},
		{"discard", "x"},
		{"commit", "extra"},
		{"commit", "-x"},
		{"help", "me"},
	} {
		if _, _, code := run(args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// Under a client CA the CLI presents its certificate and names its
// principal with -user alone (GL-19, GL-6); the pair and the username
// need TLS, as the token does, and -user and -token-file are one or
// the other.
func TestDialWithAClientCertificate(t *testing.T) {
	dir := t.TempDir()
	ca, caFile := newCA(t, dir)
	serverCert := ca.issue(t, dir, "server", false)
	clientCert, clientKey := ca.issueFiles(t, dir, "client")
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	f := &fake{}
	addr := serve(t, f, credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
	}))
	ctx := context.Background()
	if out, errw, code := run(t, ctx, "-addr", addr, "-ca", caFile, "-cert", clientCert, "-key", clientKey, "-user", "op", "configure"); code != 0 || out != "candidate opened at generation 7\n" {
		t.Fatalf("mutual tls with -user: %d %q %s", code, out, errw)
	}
	if f.users[0] != "op" || f.auth[0] != "" {
		t.Fatalf("metadata sent: user %q authorization %q", f.users[0], f.auth[0])
	}
	// Without the certificate the handshake is refused; with another
	// key the pair does not load.
	if _, _, code := run(t, ctx, "-addr", addr, "-ca", caFile, "-user", "op", "configure"); code != 1 {
		t.Errorf("no client certificate: exit %d", code)
	}
	plain := serve(t, &fake{}, nil)
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("t\n"), 0o600)
	for _, args := range [][]string{
		{"-addr", addr, "-ca", caFile, "-cert", clientCert, "configure"},
		{"-addr", addr, "-ca", caFile, "-cert", clientCert, "-key", caFile, "configure"},
		{"-addr", addr, "-ca", caFile, "-cert", clientCert, "-key", clientKey, "-user", "op", "-token-file", tok, "configure"},
		{"-addr", plain, "-user", "op", "configure"},
		{"-addr", plain, "-cert", clientCert, "-key", clientKey, "configure"},
	} {
		if _, errw, code := run(t, ctx, args...); code != 1 || errw == "" {
			t.Errorf("%v: exit %d %q", args, code, errw)
		}
	}
}

// testCA signs the throwaway server and client certificates.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T, dir string) (*testCA, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "lab-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	file := filepath.Join(dir, "lab-ca.pem")
	os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	return &testCA{cert: cert, key: key}, file
}

func (ca *testCA) issue(t *testing.T, dir, name string, client bool) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	if client {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		tmpl.IPAddresses = nil
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (ca *testCA) issueFiles(t *testing.T, dir, name string) (certFile, keyFile string) {
	t.Helper()
	c := ca.issue(t, dir, name, true)
	keyDER, _ := x509.MarshalECPrivateKey(c.PrivateKey.(*ecdsa.PrivateKey))
	certFile, keyFile = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+"-key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certFile, keyFile
}

// A union's value is sent as the JSON of the member that takes it: sent
// as a string, `workers 2` was refused by the CP as not AUTO.
func TestAUnionIsSentAsTheMemberThatTakesIt(t *testing.T) {
	s := builtinSchema(t)
	for _, tc := range []struct{ path, value, want string }{
		{"/user-planes/user-plane[name=up1]/dataplane/config/workers", "2", "2"},
		{"/user-planes/user-plane[name=up1]/dataplane/config/workers", "AUTO", `"AUTO"`},
		{"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/local-address", "192.0.2.1", `"192.0.2.1"`},
		{"/access/vxlan-terminators/vxlan-terminator[name=vx1]/config/local-address", "2001:db8::1", `"2001:db8::1"`},
	} {
		e, err := s.Resolve(mustPath(t, tc.path))
		if err != nil {
			t.Fatal(err)
		}
		if js, err := jsonValue(s, e, tc.value); err != nil || js != tc.want {
			t.Errorf("%s as %s = %s, %v, want %s", tc.value, tc.path, js, err, tc.want)
		}
	}
	e, _ := s.Resolve(mustPath(t, "/user-planes/user-plane[name=up1]/dataplane/config/workers"))
	if _, err := jsonValue(s, e, "many"); err == nil || !strings.Contains(err.Error(), "many is none of") {
		t.Errorf("a value no member takes: %v", err)
	}
}

// GL-17: a commit of a candidate that changes nothing says so with the
// generation that stands, and a commit the CP refuses after its diff
// was read is the command's error.
func TestACommitOfNothingAndARefusedCommit(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	out, errw, code := run(t, context.Background(), "-addr", addr, "commit")
	if code != 0 || out != "nothing to commit: generation 8 is unchanged\n" {
		t.Fatalf("a commit of nothing: %d %q %s", code, out, errw)
	}
	f.mu.Lock()
	f.commitErr = status.Error(codes.FailedPrecondition, "the candidate is another session's")
	f.mu.Unlock()
	if _, errw, code := run(t, context.Background(), "-addr", addr, "commit"); code != 1 || !strings.Contains(errw, "the candidate is another session's") {
		t.Fatalf("a refused commit: %d %q", code, errw)
	}
}
