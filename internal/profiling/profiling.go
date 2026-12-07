// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package profiling serves the Go runtime's profiles for the CP and the
// UP agent (design/cp-performance-and-logging.md, Measurement). v0's
// session-setup profiling found the storm bottleneck only in the block
// and mutex profiles (goroutines about 95 percent blocked while the CPU
// profile looked idle), so both are switched on with the listener, at
// the rates v0 measured as free: one blocking event sampled per 1000 ns
// blocked and one mutex contention event in 10.
package profiling

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"
)

const (
	blockProfileRate     = 1000
	mutexProfileFraction = 10
)

// Server is the profile listener. Plain HTTP and unauthenticated, so
// the operator binds it to loopback or a management address only.
type Server struct {
	srv *http.Server
	// addr is the bound address (a :0 test listener's port).
	addr string
}

// Serve enables block and mutex profiling and serves net/http/pprof's
// handlers under /debug/pprof/ on addr. A bind failure is the error and
// leaves the rates untouched.
func Serve(addr string) (*Server, error) {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("profile listen %s: %w", addr, err)
	}
	runtime.SetBlockProfileRate(blockProfileRate)
	runtime.SetMutexProfileFraction(mutexProfileFraction)
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	s := &Server{srv: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}, addr: lis.Addr().String()}
	// Serve returns ErrServerClosed after Shutdown and otherwise only
	// if the listener breaks under it, which nothing here can repair.
	go func() { _ = s.srv.Serve(lis) }()
	return s, nil
}

// Close stops the listener; a profile in flight is cut.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return s.srv.Shutdown(ctx)
}
