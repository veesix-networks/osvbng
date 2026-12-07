// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package netconf is the NETCONF frontend of the configuration
// datastore and the operational state (ADR 0061; context/design/
// cp-config-and-reconcile.md "The NETCONF frontend"; ledger NC-1 to
// NC-58 in context/research/netconf.md): rfc6241 over the rfc6242 SSH
// subsystem, every operation mapped onto the datastore's verbs, the
// state assembly and the actions the gNMI frontend uses, each behavior
// cited to the section it implements. A NETCONF session edits a
// private candidate of its own (8.3.1 allows it; ADR 0061 point 2), a
// lock on running is the datastore's global lock every frontend's
// commit honours (7.5; point 3), an edit-config on running is one
// transaction (point 4), the confirmed commit is the token datastore's
// (8.4; point 5), the impact acknowledgement and the message ride the
// osvbng commit-options capability (point 6). The package imports
// config, component and users and nothing from gnmi; internal/arch
// enforces it.
//
// Resilience contract (rule 10): a session's candidate, locks and
// unconfirmed token are this instance's memory and die with it, which
// is rfc6241 2.1's connection termination and 8.4.1's reboot revert;
// generations persist as every frontend's do, and the client reconnects
// to whichever replica serves and sees a new session-id.
package netconf

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/openconfig/goyang/pkg/yang"
	"golang.org/x/crypto/ssh"

	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/component"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/subscription"
	"github.com/veesix-networks/osvbng/internal/cp/users"
)

// StateSource is the config component's assembly: the state under
// every prefix, re-exports and providers, into base (a clone of
// running for get).
type StateSource interface {
	State(ctx context.Context, base *config.Tree, prefixes []config.Path) (*config.Tree, error)
}

// ActionSource is the config component's side of an action: the action
// a keyed path names and the handler that serves it.
type ActionSource interface {
	Action(p config.Path) (node config.Path, action *yang.Entry, h config.ActionHandler, err error)
}

// Options for New.
type Options struct {
	// Users holds the password users (the gNMI credentials file); nil
	// is no password user.
	Users *users.Store
	// AuthorizedKeysDir holds one OpenSSH authorized_keys file per
	// user, named by the user; empty is no key user.
	AuthorizedKeysDir string
	// State assembles the operational state for get; nil serves
	// running alone.
	State StateSource
	// Actions resolves <action>; nil refuses every action.
	Actions ActionSource
	// Bus delivers config.committed and config.confirm for the NETCONF
	// stream's records and the state changes a datastore subscription
	// follows (ADR 0061 point 12); nil publishes nothing.
	Bus bus.Bus
	// SampleFloor is the lowest YANG-push period (rfc8641 3.8:
	// period-unsupported below it), the one rate limit the CP has,
	// shared with gNMI's sample floor (CFG-30). Default one second.
	SampleFloor time.Duration
	// Now is the clock, for the tests.
	Now func() time.Time
}

// Server holds the sessions of one CP instance over one datastore.
type Server struct {
	log     *slog.Logger
	ds      *config.Datastore
	state   StateSource
	actions ActionSource
	store   *users.Store
	keysDir string
	now     func() time.Time
	started time.Time
	floor   time.Duration
	hub     *subscription.Hub
	busSubs []bus.Subscription

	mu       sync.Mutex
	sessions map[uint32]*session
	nextID   uint32
	subs     map[uint32]*sub
	nextSub  uint32
	stats    statistics
	caps     []string
}

// statistics are rfc6022's /netconf-state/statistics.
type statistics struct {
	inBadHellos, inSessions, droppedSessions, inRPCs, inBadRPCs, outRPCErrors, outNotifications uint32
}

// New builds the server over the datastore. The hello's capability set
// is fixed at construction from the schema (ADR 0061 point 10).
func New(log *slog.Logger, ds *config.Datastore, opts Options) *Server {
	s := &Server{log: log, ds: ds, state: opts.State, actions: opts.Actions, store: opts.Users,
		keysDir: opts.AuthorizedKeysDir, now: opts.Now, floor: opts.SampleFloor, sessions: map[uint32]*session{}, subs: map[uint32]*sub{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.floor <= 0 {
		s.floor = time.Second
	}
	s.started = s.now()
	s.caps = capabilities(ds.Schema())
	s.hub = subscription.NewHub(log, opts.Bus)
	s.watchBus(opts.Bus)
	return s
}

// Setup turns the CP's NETCONF flags into what the listener needs,
// with the rules main must not be trusted to apply (ADR 0061 point 9):
// the listener exists only with a host key, and a host key with no
// way to authenticate anyone is refused at start. nil, nil is a CP
// without NETCONF.
func Setup(hostKeyFile, usersFile, keysDir string) (*ListenerConfig, error) {
	if hostKeyFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(hostKeyFile)
	if err != nil {
		return nil, fmt.Errorf("netconf: host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, fmt.Errorf("netconf: host key %s: %w", hostKeyFile, err)
	}
	cfg := &ListenerConfig{HostKey: signer, AuthorizedKeysDir: keysDir}
	if usersFile != "" {
		if cfg.Users, err = users.Load(usersFile); err != nil {
			return nil, fmt.Errorf("netconf: %w", err)
		}
	}
	if keysDir != "" {
		if st, err := os.Stat(keysDir); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("netconf: authorized keys directory %s: not a directory", keysDir)
		}
	}
	if cfg.Users == nil && keysDir == "" {
		return nil, errors.New("netconf: a host key with neither a credentials file (-netconf-users) nor an authorized keys directory could authenticate nobody")
	}
	return cfg, nil
}

// ListenerConfig is what Setup resolved from the flags.
type ListenerConfig struct {
	HostKey           ssh.Signer
	Users             *users.Store
	AuthorizedKeysDir string
}

// Listener is the NETCONF frontend as a CP component (rule 7): it owns
// the SSH listener's lifetime so the orchestrator starts it after the
// config component it serves and stops it before, ending every session
// (which releases every lock and candidate, rfc6241 2.1).
type Listener struct {
	*component.Base
	srv     *Server
	addr    string
	hostKey ssh.Signer
	lis     net.Listener
	wg      sync.WaitGroup
}

// NewListener binds srv to addr with the host key.
func NewListener(srv *Server, addr string, hostKey ssh.Signer) *Listener {
	return &Listener{Base: component.NewBase("netconf", component.StateNotReady), srv: srv, addr: addr, hostKey: hostKey}
}

func (l *Listener) Start(ctx context.Context) error {
	lis, err := net.Listen("tcp", l.addr)
	if err != nil {
		return fmt.Errorf("netconf listen %s: %w", l.addr, err)
	}
	l.lis = lis
	l.addr = lis.Addr().String()
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			l.wg.Add(1)
			go func() {
				defer l.wg.Done()
				l.srv.serveConn(conn, l.hostKey)
			}()
		}
	}()
	l.SetState(component.StateReady)
	l.SignalReady()
	l.srv.log.Info("netconf serving", "listen", l.addr)
	return nil
}

// Addr is the bound address once started (a ":0" request resolves
// here), for the tests.
func (l *Listener) Addr() string { return l.addr }

func (l *Listener) Stop(ctx context.Context) error {
	l.SetState(component.StateDraining)
	if l.lis != nil {
		l.lis.Close()
	}
	l.srv.closeAll("server stopping")
	l.srv.closeBus()
	done := make(chan struct{})
	go func() {
		l.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return nil
}

// closeAll ends every session, as the listener's stop does.
func (s *Server) closeAll(reason string) {
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		sess.end(reason, endOther)
	}
}

// addSession registers a session under the next id (rfc6241 8.1: the
// server's hello carries it; a counter from 1 per process life).
func (s *Server) addSession(sess *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	sess.id = s.nextID
	s.sessions[sess.id] = sess
	s.stats.inSessions++
}

func (s *Server) removeSession(sess *session, dropped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sess.id)
	if dropped {
		s.stats.droppedSessions++
	}
}

// session looks a session up by id, for kill-session and the lock
// holder's name.
func (s *Server) session(id uint32) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// sessionList is every session, by id.
func (s *Server) sessionList() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

// count bumps one global counter under the lock.
func (s *Server) count(f func(*statistics)) {
	s.mu.Lock()
	f(&s.stats)
	s.mu.Unlock()
}
