// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The NETCONF event stream (rfc5277 3.2.3, rfc8639 2.1; NC-62, NC-67,
// NC-73; design/cp-config-and-reconcile.md "Publication"): the records
// rfc6470 defines, built from what the server knows (its sessions, the
// generations it reads from the datastore, the confirmed-commit steps
// the datastore publishes) and fanned to the stream subscriptions of
// every session through each one's filter. netconf-capability-change
// is defined by the module and never emitted: the capability set is
// fixed at construction for the process life (ADR 0061 point 10), so
// no trigger exists.

// record is one event ready to send: its name for the audit line, its
// time, its rendered element and the element itself for the filters.
type record struct {
	event string
	at    time.Time
	body  string
	rec   *node
}

// watchBus takes the two datastore events the stream renders
// (config.committed for netconf-config-change, config.confirm for
// netconf-confirmed-commit).
func (s *Server) watchBus(b bus.Bus) {
	if b == nil {
		return
	}
	s.busSubs = append(s.busSubs,
		b.Subscribe(bus.TopicConfigCommitted, s.onCommitted),
		b.Subscribe(bus.TopicConfigConfirm, s.onConfirm))
}

func (s *Server) closeBus() {
	for _, sub := range s.busSubs {
		sub.Unsubscribe()
	}
	s.hub.Close()
}

// publish fans one record to every stream subscription (rfc5277's and
// rfc8639's stream kind) of every session: matched against the
// subscription's filter (rfc5277 3.6; excluded-event-records counts the
// misses, rfc8639 2.8), queued for its goroutine (one per subscription,
// so order is kept, rfc8639 2.1), dropped with a warning when the queue
// is full (OS-35: telemetry never blocks the publisher).
func (s *Server) publish(rec record) {
	for _, sess := range s.sessionList() {
		for _, sb := range sess.streamSubs() {
			if !sb.accepts(rec.rec) {
				sb.counted(false)
				continue
			}
			select {
			case sb.queue <- rec:
			default:
				s.log.Warn("netconf subscriber slow, event dropped", "session_id", sess.id, "subscription_id", sb.id, "event", rec.event)
			}
		}
	}
}

// onCommitted renders netconf-config-change (rfc6470 2.2) from the
// generation the event names: changed-by from the recorded lock owner
// (a session of ours by name; a non-NETCONF frontend as rfc6470 2.1's
// session-id zero; the datastore's own commit as server), the osvbng
// frontend leaf, datastore running, one edit per change with the
// path as an instance-identifier (rfc7950 9.13.2) and the operation
// performed.
func (s *Server) onCommitted(ev bus.Event) {
	msg, ok := ev.Msg.(*eventsv1.ConfigCommitted)
	if !ok { // covskip: the topic carries one message type
		return
	}
	g, err := s.ds.Generation(msg.GetGeneration())
	if err != nil {
		s.log.Warn("netconf-config-change for a generation the history no longer holds", "generation", msg.GetGeneration())
		return
	}
	rec := elt(ncnNS, "netconf-config-change", s.changedBy(g.Principal, g.Frontend, g.LockOwner), leaf(ncnNS, "datastore", "running"))
	for _, a := range g.Changes {
		rec.add(s.edit(a.Change))
	}
	for _, a := range g.Staged {
		rec.add(s.edit(a.Change))
	}
	s.publish(record{event: "netconf-config-change", at: g.At, body: rec.String(), rec: rec})
}

// changedBy is rfc6470's changed-by container: by-user with the
// session's parameters when the lock owner names one of our sessions,
// by-user with session-id 0 for another frontend's principal (2.1),
// server for the datastore's own commits; plus the frontend
// (osvbng-netconf's augment).
func (s *Server) changedBy(principal, frontend, owner string) *node {
	n := elt(ncnNS, "changed-by")
	switch {
	case frontend == "datastore":
		n.add(elt(ncnNS, "server"))
	default:
		n.add(s.sessionParms(principal, owner)...)
	}
	return n.add(leaf(osvbngNS, "frontend", frontend))
}

// sessionParms is rfc6470's common-session-parms: the session the lock
// owner names (username, session-id, source-host), or the principal
// with session-id 0 for a non-NETCONF management session (2.1).
func (s *Server) sessionParms(principal, owner string) []*node {
	if id := s.sessionIDOf(owner); id != 0 {
		if sess := s.session(id); sess != nil {
			return []*node{leaf(ncnNS, "username", sess.user), leaf(ncnNS, "session-id", itoa(sess.id)), leaf(ncnNS, "source-host", sess.sourceHost())}
		}
		return []*node{leaf(ncnNS, "username", principal), leaf(ncnNS, "session-id", itoa(id))}
	}
	return []*node{leaf(ncnNS, "username", principal), leaf(ncnNS, "session-id", "0")}
}

// edit is one rfc6470 edit: the change's path as an
// instance-identifier with every node name prefixed by its module's
// prefix and the prefixes declared on the element (rfc7950 9.13.2),
// and the edit operation performed (nc:edit-operation-type: the diff's
// create, update and delete are create, replace and delete).
func (s *Server) edit(c config.Change) *node {
	target := &node{name: "target", ns: ncnNS}
	target.text, target.attrs = s.instanceIdentifier(c.Path)
	op := "replace"
	switch c.Op {
	case config.ChangeCreate:
		op = "create"
	case config.ChangeDelete:
		op = "delete"
	}
	return elt(ncnNS, "edit", target, leaf(ncnNS, "operation", op))
}

// instanceIdentifier renders a path as rfc7950 9.13.2's XML
// instance-identifier: /p:a/p:b[p:key='v'], with the xmlns:p
// declarations it needs as attributes.
func (s *Server) instanceIdentifier(p config.Path) (text, attrs string) {
	sch := s.ds.Schema()
	var b strings.Builder
	decl := map[string]string{}
	for i := range p {
		e, err := sch.Resolve(p[:i+1])
		prefix := "?"
		if err == nil && e != nil {
			mod := sch.ModuleOf(e)
			prefix = sch.Prefix(mod)
			decl[prefix] = sch.Namespace(mod)
		}
		b.WriteString("/" + prefix + ":" + p[i].Name)
		keys := make([]string, 0, len(p[i].Keys))
		for k := range p[i].Keys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if err == nil && e != nil && e.Key != "" {
			keys = strings.Fields(e.Key)
		}
		for _, k := range keys {
			v, ok := p[i].Keys[k]
			if !ok { // covskip: a diff's path carries every key of its entries
				continue
			}
			b.WriteString("[" + prefix + ":" + k + "=" + xpathLiteral(v) + "]")
		}
	}
	prefixes := make([]string, 0, len(decl))
	for pre := range decl {
		prefixes = append(prefixes, pre)
	}
	sort.Strings(prefixes)
	var a strings.Builder
	for _, pre := range prefixes {
		a.WriteString(` xmlns:` + pre + `="` + escapeAttr(decl[pre]) + `"`)
	}
	return b.String(), a.String()
}

// xpathLiteral quotes a key value for a predicate: single quotes, or
// double when the value holds a single quote (XPath 1.0 has no escape).
func xpathLiteral(v string) string {
	if strings.Contains(v, "'") {
		return `"` + v + `"`
	}
	return "'" + v + "'"
}

// onConfirm renders netconf-confirmed-commit (rfc6470 2.2) from a
// confirmed-commit step: confirm-event, the session parameters except
// on timeout (the module's when), timeout in seconds on start and
// extend.
func (s *Server) onConfirm(ev bus.Event) {
	msg, ok := ev.Msg.(*eventsv1.ConfirmedCommit)
	if !ok { // covskip: the topic carries one message type
		return
	}
	events := map[eventsv1.ConfirmedCommit_Event]string{
		eventsv1.ConfirmedCommit_EVENT_START: "start", eventsv1.ConfirmedCommit_EVENT_EXTEND: "extend", eventsv1.ConfirmedCommit_EVENT_COMPLETE: "complete",
		eventsv1.ConfirmedCommit_EVENT_CANCEL: "cancel", eventsv1.ConfirmedCommit_EVENT_TIMEOUT: "timeout",
	}
	kind, ok := events[msg.GetEvent()]
	if !ok {
		return
	}
	rec := elt(ncnNS, "netconf-confirmed-commit")
	if kind != "timeout" {
		rec.add(s.sessionParms(msg.GetPrincipal(), msg.GetLockOwner())...)
	}
	rec.add(leaf(ncnNS, "confirm-event", kind))
	if kind == "start" || kind == "extend" {
		rec.add(leaf(ncnNS, "timeout", fmt.Sprint(msg.GetTimeoutSeconds())))
	}
	s.publish(record{event: "netconf-confirmed-commit", at: s.now(), body: rec.String(), rec: rec})
}

// sessionStarted and sessionEnded are rfc6470's netconf-session-start
// and netconf-session-end: the session's parameters, and for the end
// the termination-reason (closed, killed with killed-by, dropped,
// bad-hello, other) from the way the session ended.
func (s *Server) sessionStarted(sess *session) {
	rec := elt(ncnNS, "netconf-session-start", leaf(ncnNS, "username", sess.user), leaf(ncnNS, "session-id", itoa(sess.id)), leaf(ncnNS, "source-host", sess.sourceHost()))
	s.publish(record{event: "netconf-session-start", at: s.now(), body: rec.String(), rec: rec})
}

func (s *Server) sessionEnded(sess *session, how endReason, killedBy uint32) {
	rec := elt(ncnNS, "netconf-session-end", leaf(ncnNS, "username", sess.user), leaf(ncnNS, "session-id", itoa(sess.id)), leaf(ncnNS, "source-host", sess.sourceHost()))
	if how == endKilled && killedBy != 0 {
		rec.add(leaf(ncnNS, "killed-by", itoa(killedBy)))
	}
	rec.add(leaf(ncnNS, "termination-reason", string(how)))
	s.publish(record{event: "netconf-session-end", at: s.now(), body: rec.String(), rec: rec})
}

// endReason is rfc6470's termination-reason.
type endReason string

const (
	endClosed   endReason = "closed"
	endKilled   endReason = "killed"
	endDropped  endReason = "dropped"
	endBadHello endReason = "bad-hello"
	endOther    endReason = "other"
)

// notification wraps a record's body in rfc5277 4's element with the
// event's time.
func notification(at time.Time, body string) []byte {
	var b bytes.Buffer
	b.WriteString(`<notification xmlns="` + notifNS + `"><eventTime>` + timestamp(at) + `</eventTime>`)
	b.WriteString(body)
	b.WriteString("</notification>")
	return b.Bytes()
}
