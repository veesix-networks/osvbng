// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"fmt"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/veesix-networks/osvbng/internal/cp/component"
	"github.com/veesix-networks/osvbng/internal/cp/users"
)

// Listener is the gNMI frontend as a CP component (rule 7): it owns
// the gRPC listener's lifetime so the orchestrator starts it after the
// config component it serves and stops it before. Ready fires once
// the socket is bound, which is what the lab waits for.
type Listener struct {
	*component.Base
	srv   *Server
	addr  string
	creds credentials.TransportCredentials
	g     *grpc.Server
}

// NewListener binds srv to addr with the given transport credentials
// (nil means the loopback-only plaintext listener; see
// ListenerCredentials, which is the only place that decision is made).
func NewListener(srv *Server, addr string, creds credentials.TransportCredentials) *Listener {
	return &Listener{Base: component.NewBase("gnmi", component.StateNotReady), srv: srv, addr: addr, creds: creds}
}

func (l *Listener) Start(ctx context.Context) error {
	lis, err := net.Listen("tcp", l.addr)
	if err != nil {
		return fmt.Errorf("gnmi listen %s: %w", l.addr, err)
	}
	var opts []grpc.ServerOption
	if l.creds != nil {
		opts = append(opts, grpc.Creds(l.creds))
	}
	l.g = grpc.NewServer(opts...)
	l.addr = lis.Addr().String()
	l.srv.Register(l.g)
	go func() {
		if err := l.g.Serve(lis); err != nil { // covskip: Serve fails only if the listener breaks under it; Stop and GracefulStop return nil
			l.srv.log.Error("gnmi serve", "err", err)
		}
	}()
	l.SetState(component.StateReady)
	l.SignalReady()
	l.srv.log.Info("gnmi serving", "listen", l.addr, "tls", l.creds != nil)
	return nil
}

// Addr is the bound address once started (a ":0" request resolves
// here), for logs and tests.
func (l *Listener) Addr() string { return l.addr }

func (l *Listener) Stop(ctx context.Context) error {
	l.SetState(component.StateDraining)
	l.srv.Close()
	if l.g != nil {
		done := make(chan struct{})
		go func() {
			l.g.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			l.g.Stop()
		}
	}
	return nil
}

// Setup turns the CP's gNMI flags into transport credentials and an
// authenticator, with the one rule main must not be trusted to apply:
// a TLS listener always authenticates, and the unauthenticated
// principal "local" exists only behind the loopback-only plaintext
// listener (gNMI 3.1, CFG-6, CFG-7).
func Setup(addr, certFile, keyFile, clientCAFile, usersFile string, insecureLoopback bool) (credentials.TransportCredentials, Authenticator, error) {
	creds, err := ListenerCredentials(addr, certFile, keyFile, clientCAFile, insecureLoopback)
	if err != nil {
		return nil, nil, err
	}
	if usersFile != "" {
		auth, err := LoadStaticAuth(usersFile)
		if err != nil {
			return nil, nil, err
		}
		return creds, auth, nil
	}
	if creds != nil {
		return nil, nil, errors.New("gnmi: a TLS listener needs a credentials file (-gnmi-users)")
	}
	return nil, NoAuth{Principal: "local"}, nil
}

// LoadStaticAuth reads the phase 1 credentials file (internal/cp/users,
// shared with the NETCONF listener) into a StaticAuth.
func LoadStaticAuth(path string) (*StaticAuth, error) {
	s, err := users.Load(path)
	if err != nil {
		return nil, fmt.Errorf("gnmi: %w", err)
	}
	return &StaticAuth{Passwords: s.Passwords, Tokens: s.Tokens}, nil
}
