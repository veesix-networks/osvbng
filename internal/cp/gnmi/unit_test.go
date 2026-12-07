// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func withMD(kv ...string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
}

func TestStaticAuthRefusalsAndUsernameOnly(t *testing.T) {
	a := &StaticAuth{Passwords: map[string]string{"op": "pw"}, Tokens: map[string]string{"t1": "ctl"}}
	if _, err := a.Authenticate(withMD("authorization", "Bearer nope")); code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("unknown token: %v", err)
	}
	if _, err := a.Authenticate(withMD("username", "ghost", "password", "pw")); code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "unknown user") {
		t.Fatalf("unknown user: %v", err)
	}
	// gNMI 3.1: a known username without a password is authorized,
	// but only on a connection that authenticated the client by its
	// certificate (GL-6); on one with no peer, or a peer with no
	// verified chain, it is the bypass and is refused.
	if _, err := a.Authenticate(withMD("username", "op")); code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "client certificate") {
		t.Fatalf("username only with no peer: %v", err)
	}
	unverified := peer.NewContext(withMD("username", "op"), &peer.Peer{AuthInfo: credentials.TLSInfo{}})
	if _, err := a.Authenticate(unverified); code(err) != codes.Unauthenticated {
		t.Fatalf("username only on a server-only TLS connection: %v", err)
	}
	verified := peer.NewContext(withMD("username", "op"), &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}}})
	if p, err := a.Authenticate(verified); err != nil || p != "op" {
		t.Fatalf("username only behind a verified client certificate: %q %v", p, err)
	}
	// A password is still checked on a mutually authenticated
	// connection (GL-5).
	if _, err := a.Authenticate(peer.NewContext(withMD("username", "op", "password", "wrong"), &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}}})); code(err) != codes.Unauthenticated {
		t.Fatalf("bad password behind a client certificate: %v", err)
	}
}

// selfSigned writes a throwaway certificate and key for the TLS paths.
func selfSigned(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certFile, keyFile
}

func TestListenerCredentialsBuildsTlsAndRefusesABadAddress(t *testing.T) {
	cert, key := selfSigned(t)
	creds, err := ListenerCredentials("0.0.0.0:9339", cert, key, "", false)
	if err != nil || creds == nil || creds.Info().SecurityProtocol != "tls" {
		t.Fatalf("tls creds: %v %v", creds, err)
	}
	if _, err := ListenerCredentials("no-port", "", "", "", true); err == nil || !strings.Contains(err.Error(), "listen address") {
		t.Fatalf("bad address: %v", err)
	}
}

func TestSetupVariants(t *testing.T) {
	cert, key := selfSigned(t)
	users := filepath.Join(t.TempDir(), "users")
	os.WriteFile(users, []byte("op:pw\n"), 0o600)
	creds, auth, err := Setup("0.0.0.0:9339", cert, key, "", users, false)
	if err != nil || creds == nil || auth == nil {
		t.Fatalf("tls with users: %v %v %v", creds, auth, err)
	}
	if _, _, err := Setup("0.0.0.0:9339", cert, key, "", filepath.Join(t.TempDir(), "missing"), false); err == nil {
		t.Fatal("missing users file accepted")
	}
	if _, _, err := Setup("0.0.0.0:9339", cert, key, "", "", false); err == nil || !strings.Contains(err.Error(), "needs a credentials file") {
		t.Fatalf("tls without users: %v", err)
	}
}

func TestLoadStaticAuthFileErrors(t *testing.T) {
	if _, err := LoadStaticAuth(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
	long := filepath.Join(t.TempDir(), "long")
	os.WriteFile(long, append([]byte("op:"), bytes.Repeat([]byte("x"), 70000)...), 0o600)
	if _, err := LoadStaticAuth(long); err == nil {
		t.Fatal("a line the scanner cannot hold was accepted")
	}
}

func TestPathConversionRefusals(t *testing.T) {
	if _, err := toPath(nil, &gpb.Path{Element: []string{"system"}}); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "deprecated element form") {
		t.Fatalf("element form: %v", err)
	}
	if _, err := toPath(&gpb.Path{Elem: []*gpb.PathElem{{Name: ""}}}, nil); code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "without a name") {
		t.Fatalf("empty name: %v", err)
	}
	if _, err := typedValue(math.NaN(), false); err == nil {
		t.Fatal("a value JSON cannot carry was rendered")
	}
}

func TestScalarLexicalForms(t *testing.T) {
	cases := []struct {
		val  *gpb.TypedValue
		want string
	}{
		{&gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "s"}}, "s"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_IntVal{IntVal: -7}}, "-7"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_UintVal{UintVal: 7}}, "7"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: true}}, "true"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_BoolVal{BoolVal: false}}, "false"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_DoubleVal{DoubleVal: 1.5}}, "1.5"},
		{&gpb.TypedValue{Value: &gpb.TypedValue_AsciiVal{AsciiVal: "a"}}, "a"},
	}
	for _, c := range cases {
		if got, err := scalarLexical(c.val); err != nil || got != c.want {
			t.Errorf("%v: %q %v, want %q", c.val, got, err, c.want)
		}
	}
	if _, err := scalarLexical(&gpb.TypedValue{Value: &gpb.TypedValue_DoubleVal{DoubleVal: math.Inf(1)}}); err == nil {
		t.Error("infinity accepted")
	}
	if _, err := scalarLexical(&gpb.TypedValue{Value: &gpb.TypedValue_BytesVal{BytesVal: []byte{1}}}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("bytes: %v", err)
	}
}

func testTree(t *testing.T) *config.Tree {
	t.Helper()
	s, err := config.Load(append(config.BaseModules(), config.Module{Name: "t", YANG: testModule}))
	if err != nil {
		t.Fatal(err)
	}
	return config.NewTree(s)
}

func TestApplyUpdateValueForms(t *testing.T) {
	tree := testTree(t)
	host := config.MustParsePath("/system/hostname")
	dns := config.MustParsePath("/system/dns")
	if err := applyUpdate(tree, host, nil, false); err == nil || !strings.Contains(err.Error(), "without a value") {
		t.Fatalf("nil value: %v", err)
	}
	if err := applyUpdate(tree, host, &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(`"h"`)}}, false); err != nil {
		t.Fatalf("json: %v", err)
	}
	if err := applyUpdate(tree, host, &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(`{bad`)}}, false); err == nil {
		t.Fatal("malformed json accepted")
	}
	if err := applyUpdate(tree, host, &gpb.TypedValue{Value: &gpb.TypedValue_BytesVal{BytesVal: []byte{1}}}, false); err == nil {
		t.Fatal("unsupported scalar accepted")
	}
	list := func(vals ...*gpb.TypedValue) *gpb.TypedValue {
		return &gpb.TypedValue{Value: &gpb.TypedValue_LeaflistVal{LeaflistVal: &gpb.ScalarArray{Element: vals}}}
	}
	str := func(s string) *gpb.TypedValue { return &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: s}} }
	if err := applyUpdate(tree, dns, list(str("a"), str("b")), false); err != nil {
		t.Fatalf("leaf-list merge: %v", err)
	}
	if err := applyUpdate(tree, dns, list(str("c")), true); err != nil {
		t.Fatalf("leaf-list replace: %v", err)
	}
	if v, err := tree.EncodeJSON(dns, false, false); err != nil || len(v.([]any)) != 1 {
		t.Fatalf("after replace: %v %v", v, err)
	}
	if err := applyUpdate(tree, dns, list(&gpb.TypedValue{Value: &gpb.TypedValue_BytesVal{BytesVal: []byte{1}}}), false); err == nil {
		t.Fatal("leaf-list with an unsupported element accepted")
	}
}

func TestErrorMappersPassThroughAndMapConflicts(t *testing.T) {
	already := status.Error(codes.NotFound, "already a status")
	if err := opError(already, true); err != already {
		t.Fatalf("status error rewritten: %v", err)
	}
	r := newRig(t, nil)
	_, err := r.srv.setFailure(&gpb.SetResponse{}, -1, config.ErrConflict)
	if code(err) != codes.Aborted {
		t.Fatalf("conflict: %v", err)
	}
	// Rollback duration must be positive (gnmi-commit-confirmed 3.2.4).
	_, err = r.srv.commitAction(&gnmi_ext.Commit{Id: "c1"}, &gnmi_ext.Commit_SetRollbackDuration{
		SetRollbackDuration: &gnmi_ext.CommitSetRollbackDuration{RollbackDuration: durationpb.New(0)}})
	if code(err) != codes.InvalidArgument {
		t.Fatalf("zero rollback: %v", err)
	}
	if New(slog.Default(), r.ds, Options{}).target() != "" {
		t.Fatal("default target")
	}
	// The transaction verbs' mapping (transaction.go): ErrCandidateExists
	// is the race of two Enters of one principal, refused by the
	// datastore after the frontend's own check.
	for want, in := range map[codes.Code]error{
		codes.FailedPrecondition: config.ErrCandidateExists,
		codes.Aborted:            config.ErrConflict,
		codes.InvalidArgument:    config.ErrInvalid,
	} {
		if got := code(candidateError(in)); got != want {
			t.Errorf("candidateError(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestModuleQualifierAndCounterPaths(t *testing.T) {
	if moduleOf("t:ports") != "t:" || moduleOf("ports") != "" {
		t.Fatal("moduleOf")
	}
	if !isCounter(config.MustParsePath("/system/st/counters/pkts")) || isCounter(config.MustParsePath("/system/st/up")) {
		t.Fatal("isCounter")
	}
}

func TestLeafAndDefaultUpdatesOnBadPaths(t *testing.T) {
	tree := testTree(t)
	if _, err := leafUpdates(tree, config.MustParsePath("/nope"), false); err == nil {
		t.Fatal("unknown path walked")
	}
	// A leaf whose parent does not exist has no default to report.
	if _, ok := defaultUpdate(tree, config.MustParsePath("/ports/port[name=a]/vlan"), false); ok {
		t.Fatal("default reported under an absent parent")
	}
	last := map[string]string{}
	upd := []*gpb.Update{{Path: gp("/system/mtu"), Val: &gpb.TypedValue{Value: &gpb.TypedValue_IntVal{IntVal: 1}}}}
	if got := suppress(upd, last); len(got) != 1 {
		t.Fatal("first value suppressed")
	}
	if got := suppress(upd, last); len(got) != 0 {
		t.Fatal("repeated value not suppressed")
	}
}

func TestGetRefusalsAndStateSubtrees(t *testing.T) {
	r := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "pw"}})
	if _, err := r.client.Get(context.Background(), &gpb.GetRequest{Path: []*gpb.Path{gp("/system")}}); code(err) != codes.Unauthenticated {
		t.Fatalf("get without credentials: %v", err)
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "username", "op", "password", "pw")
	// A state subtree nothing provides is absent (OS-19), as an absent
	// configuration node is (CFG-13).
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/st")}}); code(err) != codes.NotFound {
		t.Fatalf("state subtree nothing provides: %v", err)
	}
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{gp("/system/st")}, Type: gpb.GetRequest_STATE}); code(err) != codes.NotFound {
		t.Fatalf("state subtree nothing provides, type STATE: %v", err)
	}
	if _, err := r.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{{Element: []string{"system"}}}}); code(err) != codes.InvalidArgument {
		t.Fatalf("element path: %v", err)
	}
	if _, err := r.client.Set(context.Background(), &gpb.SetRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("set without credentials: %v", err)
	}
	stream, _ := r.client.Subscribe(context.Background())
	stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{}}})
	if _, err := stream.Recv(); code(err) != codes.Unauthenticated {
		t.Fatalf("subscribe without credentials: %v", err)
	}
}

func TestSetRefusalsPerExtension(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	commit := func(c *gnmi_ext.Commit) *gnmi_ext.Extension {
		return &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: c}}
	}
	registered := func(id gnmi_ext.ExtensionID, msg []byte) *gnmi_ext.Extension {
		return &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_RegisteredExt{RegisteredExt: &gnmi_ext.RegisteredExtension{Id: id, Msg: msg}}}
	}
	badOpts, _ := proto.Marshal(&miv1.SetOptions{AcknowledgeImpact: []string{"catastrophic"}})
	cases := []struct {
		name string
		req  *gpb.SetRequest
		want codes.Code
		msg  string
	}{
		{"two commits", &gpb.SetRequest{Extension: []*gnmi_ext.Extension{commit(&gnmi_ext.Commit{Id: "a"}), commit(&gnmi_ext.Commit{Id: "b"})}}, codes.InvalidArgument, "more than one commit"},
		{"garbage options", &gpb.SetRequest{Extension: []*gnmi_ext.Extension{registered(gnmi_ext.ExtensionID_EID_EXPERIMENTAL, []byte{0xff, 0xff})}}, codes.InvalidArgument, "SetOptions extension"},
		{"unknown impact", &gpb.SetRequest{Extension: []*gnmi_ext.Extension{registered(gnmi_ext.ExtensionID_EID_EXPERIMENTAL, badOpts)}}, codes.InvalidArgument, "unknown impact class"},
		{"foreign target", &gpb.SetRequest{Prefix: &gpb.Path{Target: "other"}}, codes.InvalidArgument, "not this instance"},
		{"union replace", &gpb.SetRequest{UnionReplace: []*gpb.Update{jsonUpdate("/system", `{}`)}}, codes.Unimplemented, "union_replace"},
		{"confirm with ops", &gpb.SetRequest{Extension: []*gnmi_ext.Extension{commit(&gnmi_ext.Commit{Id: "a", Action: &gnmi_ext.Commit_Confirm{}})}, Update: []*gpb.Update{jsonUpdate("/system", `{}`)}}, codes.InvalidArgument, "take no operations"},
		{"commit without action", &gpb.SetRequest{Extension: []*gnmi_ext.Extension{commit(&gnmi_ext.Commit{Id: "a"})}}, codes.InvalidArgument, "without an action"},
		{"replace with a bad value", &gpb.SetRequest{Replace: []*gpb.Update{jsonUpdate("/system/mtu", `"abc"`)}}, codes.Aborted, "operation 0 failed"},
	}
	for _, c := range cases {
		_, err := r.client.Set(ctx, c.req)
		if code(err) != c.want || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: %v, want %s %q", c.name, err, c.want, c.msg)
		}
	}
	// A registered extension that is not ours is ignored.
	if _, err := r.client.Set(ctx, &gpb.SetRequest{Extension: []*gnmi_ext.Extension{registered(gnmi_ext.ExtensionID(42), []byte{1})}}); err != nil {
		t.Fatalf("foreign extension: %v", err)
	}
}

// The listener with TLS, and a stop that cannot drain because a stream
// is open: the context ending forces it.
func TestListenerTlsAndForcedStop(t *testing.T) {
	r := newRig(t, nil)
	cert, key := selfSigned(t)
	creds, err := ListenerCredentials("127.0.0.1:0", cert, key, "", false)
	if err != nil {
		t.Fatal(err)
	}
	l := NewListener(r.srv, "127.0.0.1:0", creds)
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(l.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stream, err := gpb.NewGNMIClient(conn).Subscribe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: &gpb.SubscriptionList{
		Mode: gpb.SubscriptionList_STREAM, Subscription: []*gpb.Subscription{{Path: gp("/system")}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("over tls: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Stop(cancelled); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("stream survived a forced stop")
	}
	if err := NewListener(r.srv, "bad:addr:x", nil).Start(context.Background()); err == nil || !errors.Is(err, err) || !strings.Contains(err.Error(), "gnmi listen") {
		t.Fatalf("bad address: %v", err)
	}
}
