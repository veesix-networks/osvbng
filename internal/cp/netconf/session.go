// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// A session (rfc6241 1.2, 2.1, 4.5, 8.1; rfc6242 4, 5): the server's
// hello goes out as soon as the subsystem starts and never waits for
// the client's (8.1; NC-24); the client's hello is read under
// end-of-message framing, one carrying a session-id or no common base
// version ends the session, and both at base:1.1 switch to chunked
// framing for the rest (rfc6242 4.1; NC-42). Requests are read,
// dispatched and answered one at a time, so a pipelining client's
// replies come back in its order (4.5; NC-11). The session's end, by
// close-session, kill-session, the server's stop or the connection's
// loss, releases the running lock it holds, discards its candidate and
// cancels a confirmed commit it issued without persist (2.1, 7.8, 7.9,
// 8.4.1; NC-3, NC-22, NC-23, NC-30), once, from whichever goroutine
// gets there first.

type session struct {
	srv       *Server
	id        uint32
	user      string
	peer      string
	loginTime time.Time
	ch        io.ReadWriteCloser
	fr        *framer

	// The datastore's view of this session: the candidate key (ADR
	// 0061 point 2) and the lock owner (point 3) are the same string.
	owner string

	mu            sync.Mutex
	candidate     bool   // the private candidate is open
	candLocked    bool   // the session holds its candidate's lock (8.3.5.2)
	runningLocked bool   // the session holds the running lock (7.5)
	confirmToken  string // the token of a confirmed commit it issued without persist
	inRPCs        uint32
	inBadRPCs     uint32
	outRPCErrors  uint32
	closing       bool
	// The subscriptions (subscribe.go): the kind the session carries
	// (rfc8640 3), its rfc5277 subscription and its rfc8639 ones by
	// id; killedBy names the session whose kill-session ended it
	// (rfc6470's killed-by).
	kind             sessionKind
	five             *sub
	subs             map[uint32]*sub
	outNotifications uint32
	killedBy         uint32

	endOnce sync.Once
}

// sessionKind is the one subscription kind a session carries (rfc8640
// 3: never both), none until the first is accepted and none again when
// the last ends.
type sessionKind int

const (
	sessNone sessionKind = iota
	sessRFC5277
	sessRFC8639
)

// runSession is one channel's whole life, from the hello to the end.
func (s *Server) runSession(ch io.ReadWriteCloser, user, peer string) {
	sess := &session{srv: s, user: user, peer: peer, loginTime: s.now(), ch: ch, fr: newFramer(ch), subs: map[uint32]*sub{}}
	s.addSession(sess)
	sess.owner = fmt.Sprintf("netconf/%d", sess.id)
	s.log.Info("netconf session started", "session_id", sess.id, "username", user, "peer", peer)
	s.sessionStarted(sess)
	if err := sess.hello(); err != nil {
		s.count(func(st *statistics) { st.inBadHellos++ })
		sess.end("hello: "+err.Error(), endBadHello)
		return
	}
	for {
		msg, err := sess.fr.read()
		if err != nil {
			reason := "connection closed"
			if !errors.Is(err, io.EOF) {
				reason = err.Error()
			}
			sess.end(reason, endDropped)
			return
		}
		reply, closeAfter, after := sess.handle(msg)
		if reply != nil {
			if err := sess.fr.write(reply); err != nil {
				sess.end("write: "+err.Error(), endDropped)
				return
			}
		}
		if after != nil {
			// What follows its reply: a subscription's start (rfc8639
			// 2.6: no record before the rpc-reply).
			after()
		}
		if closeAfter {
			sess.end("close-session", endClosed)
			return
		}
	}
}

// hello sends the server's hello and reads the client's (rfc6241 8.1;
// rfc6242 3.1, 4.1).
func (sess *session) hello() error {
	var b bytes.Buffer
	b.WriteString(`<hello xmlns="` + baseNS + `"><capabilities>`)
	for _, c := range sess.srv.caps {
		b.WriteString("<capability>" + escapeText(c) + "</capability>")
	}
	fmt.Fprintf(&b, "</capabilities><session-id>%d</session-id></hello>", sess.id)
	if err := sess.fr.write(b.Bytes()); err != nil { // covskip: a channel that fails its first write
		return err
	}
	msg, err := sess.fr.read()
	if err != nil {
		return err
	}
	caps, sessionID, err := parseHello(msg)
	if err != nil {
		return err
	}
	if sessionID {
		return errors.New("the client's hello carries a session-id (rfc6241 8.1)")
	}
	has11, has10 := false, false
	for _, c := range caps {
		// 8.1: only the base part is compared, parameters ignored.
		base, _, _ := strings.Cut(c, "?")
		switch base {
		case baseCap11:
			has11 = true
		case baseCap10:
			has10 = true
		}
	}
	switch {
	case has11:
		sess.fr.chunked = true
	case has10:
	default:
		return errors.New("no common base protocol version (rfc6241 8.1)")
	}
	return nil
}

// parseHello reads a client hello: its capabilities and whether it
// carried a session-id.
func parseHello(msg []byte) (caps []string, sessionID bool, err error) {
	dec := xml.NewDecoder(bytes.NewReader(msg))
	dec.Strict = true
	var path []string
	var text strings.Builder
	rootSeen := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, fmt.Errorf("hello is not well-formed: %w", err)
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			if len(path) == 0 {
				if tk.Name.Space != baseNS || tk.Name.Local != "hello" {
					return nil, false, errors.New("the first message is not a hello in " + baseNS)
				}
				rootSeen = true
			}
			path = append(path, tk.Name.Local)
			text.Reset()
		case xml.CharData:
			text.Write(tk)
		case xml.EndElement:
			switch strings.Join(path, "/") {
			case "hello/capabilities/capability":
				caps = append(caps, strings.TrimSpace(text.String()))
			case "hello/session-id":
				sessionID = true
			}
			path = path[:len(path)-1]
		}
	}
	if !rootSeen {
		return nil, false, errors.New("empty hello")
	}
	return caps, sessionID, nil
}

// handle answers one message: the reply bytes (nil when the base:1.0
// session ends on a malformed message instead), whether the session
// closes after the reply, and what runs once the reply is written.
func (sess *session) handle(msg []byte) (reply []byte, closeAfter bool, after func()) {
	req, perr := parseRPC(msg)
	if perr != nil {
		sess.mu.Lock()
		sess.inBadRPCs++
		sess.mu.Unlock()
		sess.srv.count(func(st *statistics) { st.inBadRPCs++ })
		if perr.tag == "malformed-message" && !sess.fr.chunked {
			// Appendix A: malformed-message MUST NOT be sent to a
			// base:1.0 client; rfc6241 3: when no reply can be sent the
			// session ends.
			sess.end("malformed message from a base:1.0 client: "+perr.message, endDropped)
			return nil, false, nil
		}
		return sess.errorReply(req, perr), false, nil
	}
	sess.mu.Lock()
	sess.inRPCs++
	sess.mu.Unlock()
	sess.srv.count(func(st *statistics) { st.inRPCs++ })
	body, errs, closeAfter, after := sess.dispatch(req)
	if len(errs) > 0 {
		return sess.errorReply(req, errs...), false, nil
	}
	return req.reply(body, nil), closeAfter, after
}

func (sess *session) errorReply(req *request, errs ...*rpcError) []byte {
	sess.mu.Lock()
	sess.outRPCErrors++
	sess.mu.Unlock()
	sess.srv.count(func(st *statistics) { st.outRPCErrors++ })
	return req.reply("", errs)
}

// dispatch routes an rpc to its operation (rfc6241 7, 8.3.4, 8.4.4,
// 8.6.4; rfc6022 3.1; rfc7950 7.15.2; rfc5277 2.1.1; rfc8639 2.4;
// rfc8641 4.4.4). Every operation is served on a subscribed session
// (:interleave, rfc5277 6.1).
func (sess *session) dispatch(req *request) (body string, errs []*rpcError, closeAfter bool, after func()) {
	op := req.op
	one := func(b string, e *rpcError) (string, []*rpcError, bool, func()) {
		if e != nil {
			return "", []*rpcError{e}, false, nil
		}
		return b, nil, false, nil
	}
	withAfter := func(b string, e *rpcError, f func()) (string, []*rpcError, bool, func()) {
		if e != nil {
			return "", []*rpcError{e}, false, nil
		}
		return b, nil, false, f
	}
	switch {
	case op.name.Space == baseNS:
		switch op.name.Local {
		case "get-config":
			return one(sess.getConfig(op))
		case "get":
			return one(sess.get(op))
		case "edit-config":
			b, es := sess.editConfig(op)
			return b, es, false, nil
		case "copy-config":
			b, es := sess.copyConfig(op)
			return b, es, false, nil
		case "delete-config":
			return one(sess.deleteConfig(op))
		case "lock":
			return one(sess.lock(op))
		case "unlock":
			return one(sess.unlock(op))
		case "commit":
			b, es := sess.commit(op)
			return b, es, false, nil
		case "discard-changes":
			return one(sess.discardChanges())
		case "validate":
			b, es := sess.validate(op)
			return b, es, false, nil
		case "cancel-commit":
			return one(sess.cancelCommit(op))
		case "close-session":
			return "<ok/>", nil, true, nil
		case "kill-session":
			return one(sess.killSession(op))
		}
	case op.name.Space == ncmNS && op.name.Local == "get-schema":
		return one(sess.getSchema(op))
	case op.name.Space == yangNS && op.name.Local == "action":
		return one(sess.action(op))
	case op.name.Space == notifNS && op.name.Local == "create-subscription":
		return withAfter(sess.createSubscription(op))
	case op.name.Space == snNS:
		switch op.name.Local {
		case "establish-subscription":
			return withAfter(sess.establishSubscription(op))
		case "modify-subscription":
			return withAfter(sess.modifySubscription(op))
		case "delete-subscription":
			return one(sess.deleteSubscription(op))
		case "kill-subscription":
			return one(sess.killSubscription(op))
		}
	case op.name.Space == ypNS && op.name.Local == "resync-subscription":
		return one(sess.resyncSubscription(op))
	}
	return "", []*rpcError{errOperationNotSupported(fmt.Sprintf("operation %s in %s is not supported", op.name.Local, op.name.Space))}, false, nil
}

// end releases what the session holds and closes its channel, once:
// the running lock (7.5), the candidate (8.3.5.2, and the private
// candidate dies with its session), a confirmed commit issued without
// persist (8.4.1; a kill-session's "MUST restore", 7.9), its
// subscriptions (rfc5277 2.3, rfc8640 5), then the channel (rfc6242
// 5); the other sessions' subscribers hear netconf-session-end with
// how it ended (rfc6470). A dropped or bad-hello end counts as dropped
// in the statistics.
func (sess *session) end(reason string, how endReason) {
	sess.endOnce.Do(func() {
		sess.mu.Lock()
		sess.closing = true
		token := sess.confirmToken
		locked := sess.runningLocked
		killedBy := sess.killedBy
		sess.mu.Unlock()
		dropped := how == endDropped || how == endBadHello
		sess.endSubscriptions()
		if locked {
			if err := sess.srv.ds.Unlock(sess.owner); err == nil {
				sess.srv.log.Info("netconf unlock", "session_id", sess.id, "username", sess.user, "target", "running", "reason", reason)
			}
		}
		sess.srv.ds.Discard(sess.owner)
		if token != "" {
			if pending, _, ok := sess.srv.ds.Pending(); ok && pending == token {
				if _, err := sess.srv.ds.CancelCommit(token); err != nil { // covskip: the pending token was read a moment ago under the session's own ownership
					sess.srv.log.Warn("netconf revert at session end failed", "session_id", sess.id, "err", err)
				} else {
					sess.srv.log.Warn("netconf session ended with a confirmed commit pending, reverted (rfc6241 8.4.1)", "session_id", sess.id, "username", sess.user)
				}
			}
		}
		sess.srv.removeSession(sess, dropped)
		sess.ch.Close()
		sess.srv.log.Info("netconf session ended", "session_id", sess.id, "username", sess.user, "peer", sess.peer, "reason", reason, "termination", string(how))
		sess.srv.sessionEnded(sess, how, killedBy)
	})
}

// sourceHost is the peer's address without its port, for
// netconf-state's source-host (inet:host).
func (sess *session) sourceHost() string {
	if host, _, err := net.SplitHostPort(sess.peer); err == nil {
		return host
	}
	return sess.peer
}

// capabilities builds the hello's set (ADR 0061 point 10; rfc6241 8;
// rfc6243 4.3; rfc7950 5.6.4; rfc6020 5.6.4's module URIs with
// features and deviations; NC-2, NC-24, NC-46).
func capabilities(s *config.Schema) []string {
	caps := []string{
		baseCap10,
		baseCap11,
		"urn:ietf:params:netconf:capability:writable-running:1.0",
		"urn:ietf:params:netconf:capability:candidate:1.0",
		"urn:ietf:params:netconf:capability:confirmed-commit:1.1",
		"urn:ietf:params:netconf:capability:rollback-on-error:1.0",
		"urn:ietf:params:netconf:capability:validate:1.1",
		"urn:ietf:params:netconf:capability:with-defaults:1.0?basic-mode=explicit&also-supported=report-all",
		"urn:ietf:params:netconf:capability:yang-library:1.0?revision=2019-01-04&module-set-id=" + contentID(s),
		// rfc5277 3.1.1 and 6.3 (ADR 0061 point 12; NC-62, NC-72):
		// create-subscription on the NETCONF stream, every operation
		// served on a subscribed session; rfc8640 3 allows
		// notification:1.0 because rfc5277 is implemented.
		notificationCap,
		interleaveCap,
		commitOpts,
	}
	mods := s.Modules()
	sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	for _, m := range mods {
		if m.Name == "ietf-yang-library" {
			// Announced by the yang-library capability above.
			continue
		}
		uri := m.Namespace + "?module=" + m.Name
		if m.Revision != "" {
			uri += "&revision=" + m.Revision
		}
		if fs := moduleFeatures[m.Name]; len(fs) > 0 {
			uri += "&features=" + strings.Join(fs, ",")
		}
		if devs := deviations[m.Name]; len(devs) > 0 {
			uri += "&deviations=" + strings.Join(devs, ",")
		}
		caps = append(caps, uri)
	}
	return caps
}
