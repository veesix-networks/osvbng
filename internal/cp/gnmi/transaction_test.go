// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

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

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The transaction verbs of the mi service (GL-13 to GL-18): a
// candidate per principal, the edits typed as a Set's are, the
// second Enter refused, the conflict at commit with the candidate
// kept, the impact gate, the discard.
func TestTransactionVerbs(t *testing.T) {
	r := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "pw"}, Tokens: map[string]string{"tok": "ctl"}})
	op := metadata.AppendToOutgoingContext(context.Background(), "username", "op", "password", "pw")
	ctl := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer tok")

	// Every verb authenticates (GL-13).
	none := context.Background()
	for name, call := range map[string]func() error{
		"enter": func() error { _, err := r.mi.Enter(none, &miv1.EnterRequest{}); return err },
		"edit": func() error {
			_, err := r.mi.Edit(none, &miv1.EditRequest{Path: "/system/mtu", Value: "1"})
			return err
		},
		"delete":   func() error { _, err := r.mi.Delete(none, &miv1.DeleteRequest{Path: "/system/mtu"}); return err },
		"diff":     func() error { _, err := r.mi.Diff(none, &miv1.DiffRequest{}); return err },
		"validate": func() error { _, err := r.mi.Validate(none, &miv1.ValidateRequest{}); return err },
		"commit":   func() error { _, err := r.mi.Commit(none, &miv1.CommitRequest{}); return err },
		"discard":  func() error { _, err := r.mi.Discard(none, &miv1.DiscardRequest{}); return err },
	} {
		if err := call(); code(err) != codes.Unauthenticated {
			t.Fatalf("%s without credentials: %v", name, err)
		}
	}

	// Nothing to edit, diff, validate, commit or discard before Enter.
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/mtu", Value: "9000"}); code(err) != codes.FailedPrecondition {
		t.Fatalf("edit without a candidate: %v", err)
	}
	if _, err := r.mi.Discard(op, &miv1.DiscardRequest{}); code(err) != codes.FailedPrecondition {
		t.Fatalf("discard without a candidate: %v", err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); code(err) != codes.FailedPrecondition {
		t.Fatalf("commit without a candidate: %v", err)
	}

	// Enter, and a second Enter refused naming the base (GL-15).
	e, err := r.mi.Enter(op, &miv1.EnterRequest{})
	if err != nil || e.GetBaseGeneration() != 0 {
		t.Fatalf("enter: %v %v", e, err)
	}
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "generation 0") {
		t.Fatalf("second enter: %v", err)
	}

	// Edits are typed as a Set's (NotFound for an unknown path,
	// InvalidArgument for a refused value or a bad path string).
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/mtu", Value: "9000"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/nothing", Value: "1"}); code(err) != codes.NotFound {
		t.Fatalf("unknown path: %v", err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/mtu", Value: "99999"}); code(err) != codes.InvalidArgument {
		t.Fatalf("value out of range: %v", err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "system[", Value: "1"}); code(err) != codes.InvalidArgument {
		t.Fatalf("bad path string: %v", err)
	}
	// A refused edit changes nothing (Candidate.Edit): the value of a
	// leaf in a list entry that does not exist yet is refused, and the
	// entry the path named is not left behind in the candidate.
	before, err := r.mi.Diff(op, &miv1.DiffRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/ports/port[name=p9]/vlan", Value: "99999"}); code(err) != codes.InvalidArgument {
		t.Fatalf("vlan out of range in a new entry: %v", err)
	}
	after, err := r.mi.Diff(op, &miv1.DiffRequest{})
	if err != nil || len(after.GetChanges()) != len(before.GetChanges()) {
		t.Fatalf("a refused edit changed the candidate: %v, was %v (%v)", after.GetChanges(), before.GetChanges(), err)
	}
	// Validate names the mandatory hostname the candidate lacks.
	if _, err := r.mi.Validate(op, &miv1.ValidateRequest{}); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "hostname") {
		t.Fatalf("validate without the mandatory leaf: %v", err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); code(err) != codes.InvalidArgument {
		t.Fatalf("commit of an invalid candidate: %v", err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system", Value: `{"hostname": "h1"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Validate(op, &miv1.ValidateRequest{}); err != nil {
		t.Fatalf("validate: %v", err)
	}
	d, err := r.mi.Diff(op, &miv1.DiffRequest{})
	if err != nil || len(d.GetChanges()) != 2 {
		t.Fatalf("diff: %v %v", d, err)
	}
	for _, c := range d.GetChanges() {
		if c.GetOp() != "create" || c.GetImpact() != "hitless" {
			t.Fatalf("change %v", c)
		}
	}
	c, err := r.mi.Commit(op, &miv1.CommitRequest{Message: "first"})
	if err != nil || c.GetGeneration() != 1 {
		t.Fatalf("commit: %v %v", c, err)
	}
	if h := r.ds.History(); h[0].Principal != "op" || h[0].Frontend != "mi" || h[0].Message != "first" {
		t.Fatalf("generation recorded as %+v", h[0])
	}
	if _, err := r.mi.Diff(op, &miv1.DiffRequest{}); code(err) != codes.FailedPrecondition {
		t.Fatalf("the candidate survived the commit: %v", err)
	}

	// Two principals: the second's candidate is refused at commit once
	// running moved, and kept (GL-16).
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Enter(ctl, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/mtu", Value: "1600"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(ctl, &miv1.EditRequest{Path: "/system/hostname", Value: `"h2"`}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Commit(ctl, &miv1.CommitRequest{}); code(err) != codes.Aborted {
		t.Fatalf("stale candidate: %v", err)
	}
	if d, err := r.mi.Diff(ctl, &miv1.DiffRequest{}); err != nil || len(d.GetChanges()) != 1 {
		t.Fatalf("the stale candidate was dropped: %v %v", d, err)
	}
	if _, err := r.mi.Discard(ctl, &miv1.DiscardRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Discard(ctl, &miv1.DiscardRequest{}); code(err) != codes.FailedPrecondition {
		t.Fatalf("second discard: %v", err)
	}
	if h := r.ds.History(); len(h) != 2 || h[1].Principal != "op" {
		t.Fatalf("history %+v", h)
	}

	// The impact gate (GL-18): a disruptive change needs its class
	// acknowledged; an unknown class is refused by name.
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/ports/port[name=p1]", Value: `{"vlan": 10}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/ports/port[name=p1]/vlan", Value: "11"}); err != nil {
		t.Fatal(err)
	}
	d, err = r.mi.Diff(op, &miv1.DiffRequest{})
	if err != nil || len(d.GetChanges()) != 1 || d.Changes[0].GetImpact() != "entity-disruptive" || d.Changes[0].GetEntity() != "circuits on p1" || d.Changes[0].GetOp() != "update" || d.Changes[0].GetOld() != "10" || d.Changes[0].GetNew() != "11" {
		t.Fatalf("diff with impact: %v %v", d, err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "circuits on p1") {
		t.Fatalf("unacknowledged impact: %v", err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{AcknowledgeImpact: []string{"catastrophic"}}); code(err) != codes.InvalidArgument {
		t.Fatalf("unknown impact class: %v", err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{AcknowledgeImpact: []string{"entity-disruptive"}, Message: "vlan"}); err != nil {
		t.Fatalf("acknowledged commit: %v", err)
	}

	// Delete in the candidate, then discard leaves running untouched
	// (GL-17).
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Delete(op, &miv1.DeleteRequest{Path: "/ports/port[name=p1]"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Delete(op, &miv1.DeleteRequest{Path: "/ports/nothing"}); code(err) != codes.InvalidArgument {
		t.Fatalf("delete of an unknown path: %v", err)
	}
	if _, err := r.mi.Delete(op, &miv1.DeleteRequest{Path: "ports["}); code(err) != codes.InvalidArgument {
		t.Fatalf("delete with a bad path string: %v", err)
	}
	if d, err := r.mi.Diff(op, &miv1.DiffRequest{}); err != nil || len(d.GetChanges()) != 1 || d.Changes[0].GetOp() != "delete" {
		t.Fatalf("diff of a delete: %v %v", d, err)
	}
	if _, err := r.mi.Discard(op, &miv1.DiscardRequest{}); err != nil {
		t.Fatal(err)
	}
	running, gen := r.ds.Running()
	if gen != 4 {
		t.Fatalf("running at %d after the discard", gen)
	}
	if v, err := running.JSONBytes(config.MustParsePath("/ports/port[name=p1]/vlan"), false, false); err != nil || string(v) != "11" {
		t.Fatalf("the discarded delete reached running: %s %v", v, err)
	}
	if _, err := r.mi.Enter(ctl, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Delete(ctl, &miv1.DeleteRequest{Path: "/ports/port[name=p1]"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Commit(ctl, &miv1.CommitRequest{AcknowledgeImpact: []string{"entity-disruptive"}}); err != nil {
		t.Fatalf("delete committed: %v", err)
	}
	if h := r.ds.History(); h[len(h)-1].Principal != "ctl" {
		t.Fatalf("history %+v", h[len(h)-1])
	}
}

// A listener with a client CA (GL-3, GL-7): a connection without a
// certificate or with another CA's is refused at the handshake, the
// bundle's certificate is accepted and then authorizes a username
// alone (GL-6, GL-8); the principal is the metadata's, never the CN.
func TestClientCertificate(t *testing.T) {
	r := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "pw"}})
	ca := newTestCA(t, "lab-ca")
	other := newTestCA(t, "other-ca")
	serverCert, serverKey := ca.issue(t, "localhost", false)
	clientCert, clientKey := ca.issue(t, "operator-laptop", true)
	foreignCert, foreignKey := other.issue(t, "operator-laptop", true)

	creds, err := ListenerCredentials("127.0.0.1:0", serverCert, serverKey, ca.file, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ListenerCredentials("127.0.0.1:0", serverCert, serverKey, clientKey, false); err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Fatalf("a key file as the client CA: %v", err)
	}
	if _, err := ListenerCredentials("127.0.0.1:0", serverCert, serverKey, filepath.Join(t.TempDir(), "missing"), false); err == nil {
		t.Fatal("a missing client CA accepted")
	}
	if _, err := ListenerCredentials("127.0.0.1:0", clientKey, serverKey, ca.file, false); err == nil {
		t.Fatal("a mismatched pair accepted")
	}
	l := NewListener(r.srv, "127.0.0.1:0", creds)
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Stop(context.Background()) })

	dial := func(cert, key string) gpb.GNMIClient {
		cfg := &tls.Config{RootCAs: ca.pool, ServerName: "localhost"}
		if cert != "" {
			pair, err := tls.LoadX509KeyPair(cert, key)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		conn, err := grpc.NewClient(l.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return gpb.NewGNMIClient(conn)
	}
	userOnly := metadata.AppendToOutgoingContext(context.Background(), "username", "op")
	withPassword := metadata.AppendToOutgoingContext(context.Background(), "username", "op", "password", "pw")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := dial("", "").Capabilities(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "op", "password", "pw")), &gpb.CapabilityRequest{}); code(err) != codes.Unavailable {
		t.Fatalf("no client certificate: %v", err)
	}
	if _, err := dial(foreignCert, foreignKey).Capabilities(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "op", "password", "pw")), &gpb.CapabilityRequest{}); code(err) != codes.Unavailable {
		t.Fatalf("another CA's certificate: %v", err)
	}
	good := dial(clientCert, clientKey)
	if _, err := good.Capabilities(withPassword, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("the bundle's certificate with a password: %v", err)
	}
	if _, err := good.Set(userOnly, &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate("/system", `{"hostname":"h"}`)}}); err != nil {
		t.Fatalf("username alone behind the certificate: %v", err)
	}
	if h := r.ds.History(); h[0].Principal != "op" {
		t.Fatalf("principal recorded as %q, want the metadata's", h[0].Principal)
	}
	if _, err := good.Capabilities(ctx, &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("a certificate with no metadata names no principal: %v", err)
	}
	if _, err := good.Capabilities(metadata.NewOutgoingContext(ctx, metadata.Pairs("username", "op", "password", "wrong")), &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("a wrong password behind the certificate: %v", err)
	}

	// The server-only listener refuses the username-alone form.
	plain, err := ListenerCredentials("127.0.0.1:0", serverCert, serverKey, "", false)
	if err != nil {
		t.Fatal(err)
	}
	l2 := NewListener(r.srv, "127.0.0.1:0", plain)
	if err := l2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l2.Stop(context.Background()) })
	conn, err := grpc.NewClient(l2.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: ca.pool, ServerName: "localhost"})))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := gpb.NewGNMIClient(conn).Capabilities(userOnly, &gpb.CapabilityRequest{}); code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "client certificate") {
		t.Fatalf("username alone on a server-only listener: %v", err)
	}
	if _, err := gpb.NewGNMIClient(conn).Capabilities(withPassword, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("password on a server-only listener: %v", err)
	}
}

// testCA is a throwaway CA for the client certificate tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
	pool *x509.CertPool
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), name+".pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	os.WriteFile(file, pemBytes, 0o600)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	return &testCA{cert: cert, key: key, file: file, pool: pool}
}

// issue signs a leaf for a server (localhost) or a client, returning
// the PEM files.
func (ca *testCA) issue(t *testing.T, name string, client bool) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	if client {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	} else {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{name}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+"-key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certFile, keyFile
}
