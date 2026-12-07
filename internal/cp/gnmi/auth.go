// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// Authenticator turns an RPC's metadata into a principal (gNMI 3.1,
// ledger CFG-7): username and password metadata MUST be authenticated
// and authorized; a username alone MUST be authorized. A principal is
// what the datastore records on each generation.
type Authenticator interface {
	Authenticate(ctx context.Context) (principal string, err error)
}

// StaticAuth authenticates against a fixed table: username to
// password (gNMI's username and password metadata keys) and bearer
// tokens (the authorization metadata key) to a principal. Phase 1
// needs an operator and a controller; a directory comes with AAA.
type StaticAuth struct {
	Passwords map[string]string
	Tokens    map[string]string
}

func (a *StaticAuth) Authenticate(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if tok := first(md, "authorization"); tok != "" {
		tok = strings.TrimPrefix(tok, "Bearer ")
		for known, principal := range a.Tokens {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(known)) == 1 {
				return principal, nil
			}
		}
		return "", status.Error(codes.Unauthenticated, "unknown token")
	}
	user := first(md, "username")
	if user == "" {
		return "", status.Error(codes.Unauthenticated, "no credentials in metadata")
	}
	pass := first(md, "password")
	want, ok := a.Passwords[user]
	if !ok {
		return "", status.Error(codes.Unauthenticated, "unknown user")
	}
	if pass == "" {
		// Username alone is authorized, not authenticated (gNMI 3.1),
		// which presumes the connection authenticated the client: 3.1's
		// mutual authentication, the client certificate the listener
		// verified (research/gnmi-listener.md GL-6, Options 1). On a
		// connection that presented none the form is a bypass and is
		// refused.
		if !peerVerified(ctx) {
			return "", status.Error(codes.Unauthenticated, "a username without a password needs a verified client certificate")
		}
		return user, nil
	}
	if subtle.ConstantTimeCompare([]byte(pass), []byte(want)) != 1 {
		return "", status.Error(codes.Unauthenticated, "bad password")
	}
	return user, nil
}

// peerVerified reports whether the connection's TLS handshake verified
// a client certificate against the listener's client CA (GL-3).
func peerVerified(ctx context.Context) bool {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return false
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	return ok && len(info.State.VerifiedChains) > 0
}

func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

// NoAuth maps every RPC to one principal. Allowed only with the
// loopback-only insecure listener (ListenerCredentials), never
// elsewhere.
type NoAuth struct{ Principal string }

func (n NoAuth) Authenticate(context.Context) (string, error) { return n.Principal, nil }

// ListenerCredentials builds the transport for the gNMI listener. gNMI
// 3.1 makes TLS mandatory with no fallback (CFG-6, GL-1); the floor is
// grpc-go's 1.2 (GL-2). clientCAFile, when given, is the bundle the
// listener verifies every client certificate against and a connection
// without one is refused at the handshake (GL-3, GL-7); without it
// the client is authenticated by its metadata alone. The one
// exception is the dev rig: insecureLoopback allows plaintext only
// when addr is a loopback address, so the flag can never expose a
// plaintext gNMI on a real interface by mistake (research note,
// options).
func ListenerCredentials(addr, certFile, keyFile, clientCAFile string, insecureLoopback bool) (credentials.TransportCredentials, error) {
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, errors.New("gnmi: both certificate and key are required")
		}
		if clientCAFile == "" {
			return credentials.NewServerTLSFromFile(certFile, keyFile)
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("gnmi: %w", err)
		}
		pool, err := loadPool(clientCAFile)
		if err != nil {
			return nil, err
		}
		return credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{cert},
			ClientCAs:    pool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		}), nil
	}
	if clientCAFile != "" {
		return nil, errors.New("gnmi: a client CA needs the listener's own certificate and key")
	}
	if !insecureLoopback {
		return nil, errors.New("gnmi: TLS is mandatory (gNMI 3.1); give a certificate and key")
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("gnmi: listen address %q: %w", addr, err)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("gnmi: insecure listener allowed on loopback only, not %q", host)
		}
	}
	return nil, nil
}

// loadPool reads a PEM bundle into a pool; a file with no certificate
// is refused rather than trusted empty.
func loadPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gnmi: client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("gnmi: client CA %s holds no PEM certificate", path)
	}
	return pool, nil
}
