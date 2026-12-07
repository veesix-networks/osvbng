// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/subscription"
)

// The subscription operations (ADR 0061 point 12; research/netconf.md
// "Addendum"; design/cp-config-and-reconcile.md "Publication", the
// operations table; ledger NC-70, NC-74 to NC-78): rfc5277's
// create-subscription on the NETCONF stream, rfc8639's
// establish-subscription, modify-subscription, delete-subscription and
// kill-subscription over rfc8640 for a stream or, with rfc8641's
// augments, a datastore, and rfc8641's resync-subscription. A session
// carries one kind, rfc5277 or rfc8639 (rfc8640 3); every record goes
// over the session that established the subscription (rfc8640 5, 6)
// and the subscription ends with it.

// subKind is what a subscription is of.
type subKind int

const (
	kind5277      subKind = iota // rfc5277 create-subscription, the NETCONF stream
	kindStream                   // rfc8639 establish-subscription, the NETCONF stream
	kindDatastore                // rfc8641 establish-subscription, a datastore
)

// subTerms are a subscription's parameters (rfc8639 2.4.2; rfc8641
// 3.1, 4.2), the part a modify-subscription replaces whole.
type subTerms struct {
	// filter is a stream subscription's subtree filter: the children
	// of create-subscription's filter or of stream-subtree-filter.
	filter []*elem
	// The datastore terms.
	datastore   string // operational or running
	selection   *config.Filter
	periodic    bool
	period      time.Duration
	anchor      time.Time
	onChange    bool
	dampening   time.Duration
	syncOnStart bool
	excluded    map[string]bool
	stop        time.Time
}

// sub is one subscription of one session.
type sub struct {
	id   uint32 // 0 for rfc5277
	sess *session
	kind subKind

	mu sync.Mutex
	subTerms
	// The counters of /subscriptions/subscription/receivers (rfc8639
	// 2.8) and the push-change-update counter (rfc8641 3.7).
	sent, excludedN uint64
	patchID         uint32

	// queue carries a stream subscription's records to its goroutine;
	// stream runs a datastore subscription; cancel ends either and done
	// closes when the goroutine has left.
	queue  chan record
	stream *subscription.Stream
	cancel context.CancelFunc
	done   chan struct{}
}

// accepts applies the stream filter to a record (rfc5277 3.6).
func (sb *sub) accepts(rec *node) bool {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return len(sb.filter) == 0 || matches(sb.filter, rec)
}

func (sb *sub) counted(sent bool) {
	sb.mu.Lock()
	if sent {
		sb.sent++
	} else {
		sb.excludedN++
	}
	sb.mu.Unlock()
}

// start runs the subscription: a stream kind drains its queue to the
// session, a datastore kind runs its Stream over the hub. Called after
// the reply that created it has been written (rfc8639 2.6).
func (sb *sub) start() {
	ctx, cancel := context.WithCancel(context.Background())
	sb.cancel = cancel
	sb.done = make(chan struct{})
	switch sb.kind {
	case kindDatastore:
		sb.stream = sb.terms()
		go func() {
			defer close(sb.done)
			err := sb.stream.Run(ctx, sb.sess.srv.hub)
			if err != nil { // covskip: the assembly's failure, which the schema-resolved paths do not produce, or a write failure, which ends the session first
				sb.sess.srv.log.Warn("netconf subscription ended", "session_id", sb.sess.id, "subscription_id", sb.id, "err", err)
			}
			if ctx.Err() == nil {
				// Ended on its own (the stop time, a failure), not by
				// a delete, kill, modify or the session's end, which
				// forget it themselves.
				sb.sess.subEnded(sb)
			}
		}()
	default:
		go func() {
			defer close(sb.done)
			var stop <-chan time.Time
			if !sb.stop.IsZero() {
				t := time.NewTimer(time.Until(sb.stop))
				defer t.Stop()
				stop = t.C
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-stop:
					// rfc8639 2.4.1: the stop-time ends the subscription,
					// with nothing sent (2.7.3's note, 2.7.6 is
					// configured-only).
					sb.sess.subEnded(sb)
					return
				case rec := <-sb.queue:
					if err := sb.sess.notify(sb.id, rec.event, rec.at, rec.body); err != nil { // covskip: a write failure, which the session loop's own write meets first
						sb.sess.end("write: "+err.Error(), endDropped)
						return
					}
					sb.counted(true)
				}
			}
		}()
	}
}

// end stops the subscription and, when wait is set, waits for its
// goroutine, so nothing is sent after a delete-subscription's reply
// (rfc8639 2.4.4). A session's end does not wait: a goroutine blocked
// on the dying channel leaves when the channel does.
func (sb *sub) end(wait bool) {
	if sb.cancel != nil {
		sb.cancel()
		if wait {
			<-sb.done
		}
	}
}

// terms builds a datastore subscription's Stream: the subscribed paths
// are the selection filter's top-level nodes that the schema knows
// (the whole datastore without a filter), the assembly is the one get
// uses (running alone for ds:running, the state assembly over running
// for ds:operational) through the filter, so a push-update equals a
// retrieval with the same filter (rfc8641 3.7); a periodic
// subscription samples at its period from its anchor, an on-change one
// reacts to the hub's triggers under its dampening period.
func (sb *sub) terms() *subscription.Stream {
	srv := sb.sess.srv
	sch := srv.ds.Schema()
	paths := []config.Path{{}}
	if sb.selection != nil {
		paths = nil
		for _, name := range sb.selection.Roots() {
			p := config.Path{{Name: name}}
			if _, err := sch.Resolve(p); err == nil {
				paths = append(paths, p)
			}
		}
	}
	assemble := func(ctx context.Context, paths []config.Path) (*config.Tree, error) {
		running, _ := srv.ds.Running()
		tree := running
		if sb.datastore == "operational" && srv.state != nil && len(paths) > 0 {
			assembled, err := srv.state.State(ctx, running, paths)
			if err != nil { // covskip: the paths resolved against the schema when the terms were read
				return nil, err
			}
			tree = assembled
		}
		if sb.selection != nil {
			tree = tree.Filter(sb.selection)
		}
		return tree, nil
	}
	st := &subscription.Stream{Name: fmt.Sprintf("netconf session %d subscription %d", sb.sess.id, sb.id),
		Paths: paths, Assemble: assemble, Sink: &pushSink{sb: sb}, Stop: sb.stop}
	if sb.periodic {
		st.Sample, st.Anchor = sb.period, sb.anchor
	}
	if sb.onChange {
		st.OnChange, st.Dampening = true, sb.dampening
	}
	return st
}

// identityLocal strips a prefix from an identityref's lexical value.
func identityLocal(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.LastIndexByte(text, ':'); i >= 0 {
		return text[i+1:]
	}
	return text
}

// The rfc8640 7 error mapping: error-type application, the error-tag
// of its table, error-app-tag module:identity, the yang-data hints in
// error-info when any are given.
func subError(tag, module, identity, msg string) *rpcError {
	return &rpcError{typ: "application", tag: tag, appTag: module + ":" + identity, message: msg}
}

func noSuchSubscription(id uint32) *rpcError {
	return subError("invalid-value", "ietf-subscribed-notifications", "no-such-subscription",
		fmt.Sprintf("no subscription %d on this session (rfc8639 2.4.6)", id))
}

// createSubscription (rfc5277 2.1.1; NC-70): the NETCONF stream, an
// optional subtree filter over the records, no replay.
func (sess *session) createSubscription(op *elem) (string, *rpcError, func()) {
	sess.mu.Lock()
	kind, five := sess.kind, sess.five
	sess.mu.Unlock()
	if kind == sessRFC8639 {
		// rfc8640 3: one session never carries both.
		return "", errOperationNotSupported("this session holds an rfc8639 subscription; create-subscription is not served on it (rfc8640 3)"), nil
	}
	if five != nil {
		// rfc5277 6.5: a second create-subscription on a session.
		return "", &rpcError{typ: "protocol", tag: "operation-failed", message: "a subscription is already active on this session (rfc5277 6.5)"}, nil
	}
	sb := &sub{sess: sess, kind: kind5277, queue: make(chan record, 64)}
	if st := op.child("stream"); st != nil && strings.TrimSpace(st.text) != "NETCONF" {
		return "", errBadElement("stream", "", fmt.Sprintf("no stream %q; NETCONF is the stream (rfc5277 3.2.3)", strings.TrimSpace(st.text))), nil
	}
	if fe := op.child("filter"); fe != nil {
		if typ, ok := fe.attr("type"); ok && typ != "subtree" {
			return "", errInvalidValue(fmt.Sprintf("filter type %q is not supported; subtree is (:xpath is not advertised)", typ)), nil
		}
		sb.filter = fe.children
	}
	if op.child("startTime") != nil {
		// 2.1.1: replay requested and not supported.
		return "", &rpcError{typ: "protocol", tag: "operation-failed", message: "replay is not supported (rfc5277 2.1.1): no notification log"}, nil
	}
	if op.child("stopTime") != nil {
		return "", errMissingElement("startTime", "stopTime without startTime (rfc5277 2.1.1)"), nil
	}
	sess.mu.Lock()
	sess.kind, sess.five = sessRFC5277, sb
	sess.mu.Unlock()
	sess.srv.log.Info("netconf create-subscription", "session_id", sess.id, "username", sess.user, "kind", sb.kindName(), "filter", len(sb.filter) > 0)
	return "<ok/>", nil, sb.start
}

// subscriptionTerms reads the parameters of establish-subscription and
// modify-subscription (rfc8639 2.4.2, 2.4.3; rfc8641 4.4.1, 4.4.2) into
// sb; modify leaves what the request does not name. The nodes of a
// feature this server does not enable are not in the schema and are
// unknown-element (rfc7950 7.20.1; rfc6241 Appendix A).
func (sess *session) subscriptionTerms(op *elem, sb *subTerms, kind *subKind, modify bool) *rpcError {
	hasStream, hasDatastore := false, false
	var trigger string
	for _, c := range op.children {
		switch {
		case c.name.Space == snNS:
			switch c.name.Local {
			case "id":
				if !modify {
					return errUnknownElement("id", "", "establish-subscription takes no id")
				}
			case "stream":
				hasStream = true
				if strings.TrimSpace(c.text) != "NETCONF" {
					return errInvalidValue(fmt.Sprintf("no stream %q; NETCONF is the stream (rfc8639 2.1)", strings.TrimSpace(c.text)))
				}
			case "stream-subtree-filter":
				hasStream = true
				sb.filter = c.children
			case "stream-filter-name":
				// /filters is empty operational state (osvbng-netconf's
				// deviation): no name has an instance.
				return subError("invalid-value", "ietf-subscribed-notifications", "filter-unsupported",
					"referenced filters are not supported: /filters holds none, give the filter in the subscription")
			case "stop-time":
				t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(c.text))
				if err != nil {
					return errBadElement("stop-time", "", "stop-time is not a date-and-time")
				}
				if !t.After(sess.srv.now()) {
					return errInvalidValue("stop-time must be a future time (rfc8639 4, stop-time)")
				}
				sb.stop = t
			case "encoding":
				if modify {
					return errUnknownElement("encoding", "", "encoding is not modifiable (rfc8639 2.4.3)")
				}
				if identityLocal(c.text) != "encode-xml" {
					return subError("invalid-value", "ietf-subscribed-notifications", "encoding-unsupported",
						fmt.Sprintf("encoding %q is not supported; encode-xml is (rfc8640 4)", strings.TrimSpace(c.text)))
				}
			default:
				return errUnknownElement(c.name.Local, "", fmt.Sprintf("%s is not a parameter this server enables (rfc8639 2.9: the features are encode-xml and subtree)", c.name.Local))
			}
		case c.name.Space == ypNS:
			switch c.name.Local {
			case "datastore":
				hasDatastore = true
				ds, err := datastoreIdentity(c)
				if err != nil {
					return err
				}
				sb.datastore = ds
			case "datastore-subtree-filter":
				hasDatastore = true
				f, err := config.ParseFilter(c.tokens)
				if err != nil {
					e := subError("invalid-value", "ietf-subscribed-notifications", "filter-unsupported", "datastore-subtree-filter: "+err.Error())
					e.infoXML = datastoreErrorInfo(modify, "<filter-failure-hint>"+escapeText(err.Error())+"</filter-failure-hint>")
					return e
				}
				sb.selection = f
			case "selection-filter-ref":
				return subError("invalid-value", "ietf-subscribed-notifications", "filter-unsupported",
					"referenced filters are not supported: /filters holds none, give the filter in the subscription")
			case "periodic":
				hasDatastore = true
				trigger = "periodic"
				pe := c.child("period")
				if pe == nil {
					return errMissingElement("period", "periodic needs a period (rfc8641 4.2)")
				}
				centis, err := strconv.ParseUint(strings.TrimSpace(pe.text), 10, 32)
				if err != nil {
					return errBadElement("period", "", "period is centiseconds")
				}
				period := time.Duration(centis) * 10 * time.Millisecond
				if period < sess.srv.floor {
					e := subError("invalid-value", "ietf-yang-push", "period-unsupported",
						fmt.Sprintf("period %s is below the supported floor %s (rfc8641 3.8)", period, sess.srv.floor))
					e.infoXML = datastoreErrorInfo(modify, fmt.Sprintf("<period-hint>%d</period-hint>", sess.srv.floor/(10*time.Millisecond)))
					return e
				}
				sb.periodic, sb.onChange, sb.period, sb.anchor = true, false, period, time.Time{}
				if a := c.child("anchor-time"); a != nil {
					t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(a.text))
					if err != nil {
						return errBadElement("anchor-time", "", "anchor-time is not a date-and-time")
					}
					sb.anchor = t
				}
			case "on-change":
				hasDatastore = true
				trigger = "on-change"
				sb.onChange, sb.periodic = true, false
				if !modify {
					sb.syncOnStart = true
				}
				for _, k := range c.children {
					switch k.name.Local {
					case "dampening-period":
						centis, err := strconv.ParseUint(strings.TrimSpace(k.text), 10, 32)
						if err != nil {
							return errBadElement("dampening-period", "", "dampening-period is centiseconds")
						}
						sb.dampening = time.Duration(centis) * 10 * time.Millisecond
					case "sync-on-start":
						if modify {
							return errUnknownElement("sync-on-start", "", "sync-on-start is not modifiable (rfc8641 4.4.2)")
						}
						sb.syncOnStart = strings.TrimSpace(k.text) == "true"
					case "excluded-change":
						if modify {
							return errUnknownElement("excluded-change", "", "excluded-change is not modifiable (rfc8641 4.4.2)")
						}
						v := strings.TrimSpace(k.text)
						switch v {
						case "create", "delete", "insert", "move", "replace":
						default:
							return errBadElement("excluded-change", "", fmt.Sprintf("%q is not a change-type (rfc8641 5)", v))
						}
						if sb.excluded == nil {
							sb.excluded = map[string]bool{}
						}
						sb.excluded[v] = true
					default:
						return errUnknownElement(k.name.Local, "", k.name.Local+" is not a parameter of on-change")
					}
				}
			default:
				return errUnknownElement(c.name.Local, "", fmt.Sprintf("%s is not a parameter this server enables (xpath filters and referenced filters are not supported)", c.name.Local))
			}
		default:
			return errUnknownNamespace(c.name.Local, c.name.Space, "", "not a subscription parameter")
		}
	}
	if hasStream && hasDatastore {
		return errBadElement("stream", "", "a subscription targets a stream or a datastore, not both (rfc8639 4, choice target)")
	}
	if !modify {
		switch {
		case hasStream:
			*kind = kindStream
		case hasDatastore:
			*kind = kindDatastore
			if sb.datastore == "" {
				return errMissingElement("datastore", "a datastore subscription names its datastore (rfc8641 5, datastore-criteria)")
			}
			if trigger == "" {
				return errMissingElement("periodic", "a datastore subscription needs periodic or on-change (rfc8641 4.2)")
			}
		default:
			return errMissingElement("stream", "a subscription targets a stream or a datastore (rfc8639 4, choice target)")
		}
	} else if hasDatastore && *kind != kindDatastore || hasStream && *kind == kindDatastore {
		return errBadElement("target", "", "a modify-subscription keeps the subscription's target kind")
	}
	return nil
}

// datastoreIdentity reads yp:datastore: ds:operational or ds:running
// through the element's prefixes; the others are not subscribable
// (rfc8641 Appendix A.1; research/netconf.md "Addendum": a private
// candidate is one session's, intended and startup do not exist).
func datastoreIdentity(c *elem) (string, *rpcError) {
	v := strings.TrimSpace(c.text)
	prefix, local, hasPrefix := strings.Cut(v, ":")
	if !hasPrefix {
		prefix, local = "", v
	}
	if c.scope[prefix] != dsNS {
		return "", errInvalidValue(fmt.Sprintf("datastore %q is not an ietf-datastores identity", v))
	}
	switch local {
	case "operational", "running":
		return local, nil
	}
	return "", subError("invalid-value", "ietf-yang-push", "datastore-not-subscribable",
		fmt.Sprintf("datastore %s is not subscribable; operational and running are (rfc8641 Appendix A.1)", local))
}

// datastoreErrorInfo wraps hints in rfc8641's yang-data for the RPC.
func datastoreErrorInfo(modify bool, hints string) string {
	name := "establish-subscription-datastore-error-info"
	if modify {
		name = "modify-subscription-datastore-error-info"
	}
	return `<` + name + ` xmlns="` + ypNS + `">` + hints + `</` + name + `>`
}

// establishSubscription (rfc8639 2.4.2; rfc8641 4.4.1; NC-74): the
// terms read, the id allocated, the subscription started after the
// reply (2.6).
func (sess *session) establishSubscription(op *elem) (string, *rpcError, func()) {
	sess.mu.Lock()
	kind := sess.kind
	sess.mu.Unlock()
	if kind == sessRFC5277 {
		// rfc8640 3: one session never carries both.
		return "", errOperationNotSupported("this session holds an rfc5277 subscription; establish-subscription is not served on it (rfc8640 3)"), nil
	}
	sb := &sub{sess: sess, queue: make(chan record, 64)}
	if err := sess.subscriptionTerms(op, &sb.subTerms, &sb.kind, false); err != nil {
		return "", err, nil
	}
	sess.srv.addSub(sb)
	sess.mu.Lock()
	sess.kind = sessRFC8639
	sess.subs[sb.id] = sb
	sess.mu.Unlock()
	sess.srv.log.Info("netconf establish-subscription", "session_id", sess.id, "username", sess.user, "subscription_id", sb.id,
		"kind", sb.kindName(), "datastore", sb.datastore, "periodic", sb.periodic, "on_change", sb.onChange)
	return fmt.Sprintf(`<id xmlns="%s">%d</id>`, snNS, sb.id), nil, sb.start
}

func (sb *sub) kindName() string {
	switch sb.kind {
	case kind5277:
		return "rfc5277"
	case kindStream:
		return "stream"
	}
	return "datastore"
}

// subscriptionID reads the id parameter of modify, delete, kill and
// resync.
func subscriptionID(op *elem) (uint32, *rpcError) {
	idElem := op.child("id")
	if idElem == nil {
		return 0, errMissingElement("id", op.name.Local+" needs an id")
	}
	id, err := strconv.ParseUint(strings.TrimSpace(idElem.text), 10, 32)
	if err != nil {
		return 0, errBadElement("id", "", "id is a subscription-id")
	}
	return uint32(id), nil
}

// own finds this session's subscription by id (rfc8640 5: modify,
// delete and resync come on the establishing session; another
// session's id is no-such-subscription, rfc8640 Figure 10).
func (sess *session) own(id uint32) *sub {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.subs[id]
}

// modifySubscription (rfc8639 2.4.3; rfc8641 4.4.2; NC-78): the new
// terms on a copy, the subscription unchanged on a refusal; accepted,
// the old terms stop and the new ones are in force before the reply,
// and the goroutine restarts on them after it.
//
// rfc8639 2.4.3: the publisher "acknowledges success to the
// subscriber, then immediately starts sending event records based on
// the new terms". The terms are therefore swapped here, before the ok
// is written, not in the post-reply hook: publish matches a stream
// record against sb.filter at publish time, so a record published
// while the ok is in flight was matched on the old filter when the
// swap waited for the hook (a loaded CI runner lost a
// netconf-config-change this way, vbng #454). The goroutine is ended
// first so no record on the old terms follows the ok, a stream
// record queued in the gap waits in sb.queue for the restart, and
// the restart itself (the stop timer re-armed, a datastore Stream
// rebuilt and its initial push-update) stays after the reply (2.6).
func (sess *session) modifySubscription(op *elem) (string, *rpcError, func()) {
	id, err := subscriptionID(op)
	if err != nil {
		return "", err, nil
	}
	sb := sess.own(id)
	if sb == nil {
		return "", noSuchSubscription(id), nil
	}
	sb.mu.Lock()
	next, kind := sb.subTerms, sb.kind
	sb.mu.Unlock()
	if err := sess.subscriptionTerms(op, &next, &kind, true); err != nil {
		return "", err, nil
	}
	sb.end(true)
	sb.mu.Lock()
	sb.subTerms = next
	sb.mu.Unlock()
	sess.srv.log.Info("netconf modify-subscription", "session_id", sess.id, "username", sess.user, "subscription_id", sb.id)
	return "<ok/>", nil, sb.start
}

// deleteSubscription (rfc8639 2.4.4): this session's subscription ends
// before the reply, so nothing follows it.
func (sess *session) deleteSubscription(op *elem) (string, *rpcError) {
	id, err := subscriptionID(op)
	if err != nil {
		return "", err
	}
	sb := sess.own(id)
	if sb == nil {
		return "", noSuchSubscription(id)
	}
	sb.end(true)
	sess.subEnded(sb)
	sess.srv.log.Info("netconf delete-subscription", "session_id", sess.id, "username", sess.user, "subscription_id", id)
	return "<ok/>", nil
}

// killSubscription (rfc8639 2.4.5): any session's dynamic subscription,
// its receiver told by subscription-terminated with no-such-subscription
// (2.7.3 item 1) before the end.
func (sess *session) killSubscription(op *elem) (string, *rpcError) {
	id, err := subscriptionID(op)
	if err != nil {
		return "", err
	}
	sb := sess.srv.subByID(id)
	if sb == nil {
		return "", noSuchSubscription(id)
	}
	sb.end(true)
	rec := elt(snNS, "subscription-terminated", leaf(snNS, "id", itoa(id)), leaf(snNS, "reason", "no-such-subscription"))
	_ = sb.sess.notify(id, "subscription-terminated", sess.srv.now(), rec.String())
	sb.sess.subEnded(sb)
	sess.srv.log.Warn("netconf kill-subscription", "session_id", sess.id, "username", sess.user, "subscription_id", id, "owner_session_id", sb.sess.id)
	return "<ok/>", nil
}

// resyncSubscription (rfc8641 4.4.4): this session's on-change
// subscription sends a push-update; a periodic one cannot be resynced.
func (sess *session) resyncSubscription(op *elem) (string, *rpcError) {
	id, err := subscriptionID(op)
	if err != nil {
		return "", err
	}
	sb := sess.own(id)
	if sb == nil || sb.kind != kindDatastore {
		return "", subError("invalid-value", "ietf-yang-push", "no-such-subscription-resync",
			fmt.Sprintf("no datastore subscription %d on this session", id))
	}
	if !sb.onChange {
		return "", subError("operation-not-supported", "ietf-yang-push", "on-change-sync-unsupported",
			"a periodic subscription is not resynced (rfc8641 5, on-change-sync-unsupported)")
	}
	sb.stream.Resync()
	sess.srv.log.Info("netconf resync-subscription", "session_id", sess.id, "username", sess.user, "subscription_id", id)
	return "<ok/>", nil
}

// addSub registers a dynamic subscription under the next id (a counter
// from 1 per process life, rfc8639 2.4.2).
func (s *Server) addSub(sb *sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSub++
	sb.id = s.nextSub
	s.subs[sb.id] = sb
}

func (s *Server) removeSub(sb *sub) {
	s.mu.Lock()
	delete(s.subs, sb.id)
	s.mu.Unlock()
}

func (s *Server) subByID(id uint32) *sub {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subs[id]
}

// subList is every live dynamic subscription, by id.
func (s *Server) subList() []*sub {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*sub, 0, len(s.subs))
	for _, sb := range s.subs {
		out = append(out, sb)
	}
	return out
}

// streamSubs are the session's subscriptions that take the NETCONF
// stream's records.
func (sess *session) streamSubs() []*sub {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var out []*sub
	if sess.five != nil {
		out = append(out, sess.five)
	}
	for _, sb := range sess.subs {
		if sb.kind == kindStream {
			out = append(out, sb)
		}
	}
	return out
}

// subEnded forgets a subscription that ended (a delete, a kill, its
// stop time, a failure); the session takes either kind again once none
// is left.
func (sess *session) subEnded(sb *sub) {
	sess.mu.Lock()
	if sess.five == sb {
		sess.five = nil
	}
	delete(sess.subs, sb.id)
	if sess.five == nil && len(sess.subs) == 0 {
		sess.kind = sessNone
	}
	sess.mu.Unlock()
	if sb.kind != kind5277 {
		sess.srv.removeSub(sb)
	}
}

// endSubscriptions ends every subscription of the session with it
// (rfc5277 2.3, rfc8640 5), without waiting.
func (sess *session) endSubscriptions() {
	sess.mu.Lock()
	subs := make([]*sub, 0, len(sess.subs)+1)
	if sess.five != nil {
		subs = append(subs, sess.five)
	}
	for _, sb := range sess.subs {
		subs = append(subs, sb)
	}
	sess.mu.Unlock()
	for _, sb := range subs {
		sb.end(false)
		sess.subEnded(sb)
	}
}

// notify writes one notification to the session (rfc5277 4; rfc8640
// 6) under the framer's lock, counts it and writes the audit line.
func (sess *session) notify(subID uint32, event string, at time.Time, body string) error {
	if err := sess.fr.write(notification(at, body)); err != nil { // covskip: a write failure on a channel the session loop is about to find closed
		return err
	}
	sess.mu.Lock()
	sess.outNotifications++
	sess.mu.Unlock()
	sess.srv.count(func(st *statistics) { st.outNotifications++ })
	sess.srv.log.Info("netconf notification", "session_id", sess.id, "subscription_id", subID, "event", event)
	return nil
}
