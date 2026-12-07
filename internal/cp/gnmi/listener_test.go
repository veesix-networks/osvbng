// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func TestLoadStaticAuth(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "users")
	if err := os.WriteFile(good, []byte("# operators\nalice:s3cret\n\ntoken:abc123:controller\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := LoadStaticAuth(good)
	if err != nil {
		t.Fatal(err)
	}
	if a.Passwords["alice"] != "s3cret" || a.Tokens["abc123"] != "controller" {
		t.Fatalf("parsed %+v", a)
	}
	for _, bad := range []string{"alice\n", "alice:\n", "token:x\n", "token::p\n", "# only comments\n"} {
		p := filepath.Join(dir, "bad")
		os.WriteFile(p, []byte(bad), 0o600)
		if _, err := LoadStaticAuth(p); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSetupRules(t *testing.T) {
	users := filepath.Join(t.TempDir(), "users")
	os.WriteFile(users, []byte("op:pw\n"), 0o600)
	// Plaintext on loopback without users: the local principal.
	_, auth, err := Setup("127.0.0.1:0", "", "", "", "", true)
	if err != nil || auth.(NoAuth).Principal != "local" {
		t.Fatalf("loopback dev listener: %v %v", auth, err)
	}
	// Plaintext on loopback with users: authenticated anyway.
	_, auth, err = Setup("127.0.0.1:0", "", "", "", users, true)
	if _, ok := auth.(*StaticAuth); err != nil || !ok {
		t.Fatalf("loopback with users: %T %v", auth, err)
	}
	// No TLS and no loopback flag: refused.
	if _, _, err := Setup(":9339", "", "", "", users, false); err == nil {
		t.Fatal("plaintext on all interfaces accepted")
	}
	// Half a key pair: refused before any auth decision.
	if _, _, err := Setup(":9339", "cert.pem", "", "", users, false); err == nil {
		t.Fatal("certificate without key accepted")
	}
	// A client CA without the listener's own pair: refused (GL-7).
	if _, _, err := Setup("127.0.0.1:0", "", "", "ca.pem", users, true); err == nil {
		t.Fatal("client CA on a plaintext listener accepted")
	}
}

// The listener as a component: bound and answering after Start, gone
// after Stop.
func TestListenerLifecycle(t *testing.T) {
	s, err := config.Load(append(config.BaseModules(), config.Module{Name: "t", YANG: testModule}))
	if err != nil {
		t.Fatal(err)
	}
	ds, err := config.Open(slog.Default(), s, config.DatastoreOptions{Persistence: config.NewMemory(2)})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(slog.Default(), ds, Options{})
	l := NewListener(srv, "127.0.0.1:0", nil)
	ctx := context.Background()
	if err := l.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-l.Ready()
	conn, err := grpc.NewClient(l.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := gpb.NewGNMIClient(conn).Capabilities(ctx, &gpb.CapabilityRequest{}); err != nil {
		t.Fatalf("capabilities over the listener: %v", err)
	}
	if err := l.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := gpb.NewGNMIClient(conn).Capabilities(ctx, &gpb.CapabilityRequest{}); err == nil {
		t.Fatal("listener still answering after Stop")
	}
}
