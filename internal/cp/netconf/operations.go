// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The operations (rfc6241 7, 8.3.4, 8.4.4, 8.6.4; rfc6022 3.1; rfc6243
// 4.5), each one datastore verb or one read, each refusal in Appendix
// A's vocabulary (design/cp-config-and-reconcile.md "The operations"
// table; ledger NC-12 to NC-23, NC-25 to NC-34, NC-49, NC-54).

// datastore names a <source> or <target> parameter: "running",
// "candidate", or "config" with the inline element (7.1 to 7.4, 8.3.5.1,
// 8.6.4.1). :startup and :url are not advertised, so every other
// datastore is invalid-value (NC-35, NC-36 n/a).
func datastore(op *elem, param string) (kind string, cfg *elem, err *rpcError) {
	p := op.child(param)
	if p == nil {
		return "", nil, errMissingElement(param, fmt.Sprintf("%s needs a %s (rfc6241 7)", op.name.Local, param))
	}
	if len(p.children) != 1 {
		return "", nil, errInvalidValue(fmt.Sprintf("%s names one datastore", param))
	}
	c := p.children[0]
	switch c.name.Local {
	case "running", "candidate":
		return c.name.Local, nil, nil
	case "config":
		return "config", c, nil
	}
	return "", nil, errInvalidValue(fmt.Sprintf("%s %s is not a datastore of this server; running and candidate are (rfc6241 8.7 and 8.8 are not advertised)", param, c.name.Local))
}

// candidateTree is the session's private candidate, opened lazily as a
// copy of running by the first operation that names it (ADR 0061 point
// 2; SR OS's "created as a copy of the running configuration when the
// first RPC that requires a candidate is used").
func (sess *session) candidateTree() *config.Tree {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if c, err := sess.srv.ds.Candidate(sess.owner); err == nil {
		sess.candidate = true
		return c.Tree()
	}
	c, err := sess.srv.ds.Enter(sess.owner)
	if err != nil { // covskip: Candidate just said there was none and only this session enters under its own key
		panic(err)
	}
	sess.candidate = true
	return c.Tree()
}

// withDefaults reads the ietf-netconf-with-defaults parameter (rfc6243
// 4.5.1): absent is the basic mode, explicit; report-all is the other
// mode supported; anything else is invalid-value.
func withDefaults(op *elem) (reportAll bool, err *rpcError) {
	wd := op.childIn(ncwdNS, "with-defaults")
	if wd == nil {
		return false, nil
	}
	switch strings.TrimSpace(wd.text) {
	case "explicit":
		return false, nil
	case "report-all":
		return true, nil
	}
	return false, errInvalidValue(fmt.Sprintf("with-defaults %q is not supported; explicit and report-all are (rfc6243 4.5.1)", strings.TrimSpace(wd.text)))
}

// filterOf reads the filter parameter (7.1, 7.7): absent is the whole
// tree, type subtree or no type is a subtree filter (section 6), xpath
// is not advertised (NC-37).
func filterOf(op *elem) (f *config.Filter, err *rpcError) {
	fe := op.child("filter")
	if fe == nil {
		return nil, nil
	}
	if typ, ok := fe.attr("type"); ok && typ != "subtree" {
		return nil, errInvalidValue(fmt.Sprintf("filter type %q is not supported; subtree is (:xpath is not advertised)", typ))
	}
	f, perr := config.ParseFilter(fe.tokens)
	if perr != nil {
		return nil, xmlError(perr)
	}
	return f, nil
}

// render writes a tree through the defaults mode and the filter into a
// <data> element (rfc6243 4.5.1: the defaults are in place before the
// filter runs).
func render(tree *config.Tree, reportAll bool, f *config.Filter) string {
	if reportAll {
		tree = tree.WithDefaults()
	}
	if f != nil {
		tree = tree.Filter(f)
	}
	var b bytes.Buffer
	b.WriteString("<data>")
	tree.EncodeXML(&b, config.Path{}) //nolint:errcheck // the root always exists and a bytes.Buffer never fails
	b.WriteString("</data>")
	return b.String()
}

// getConfig (7.1; NC-12): running or the session's candidate, through
// the filter.
func (sess *session) getConfig(op *elem) (string, *rpcError) {
	kind, _, err := datastore(op, "source")
	if err != nil {
		return "", err
	}
	if kind == "config" {
		return "", errInvalidValue("get-config reads a datastore, not inline config")
	}
	reportAll, err := withDefaults(op)
	if err != nil {
		return "", err
	}
	f, err := filterOf(op)
	if err != nil {
		return "", err
	}
	var tree *config.Tree
	if kind == "running" {
		tree, _ = sess.srv.ds.Running()
	} else {
		tree = sess.candidateTree()
	}
	return render(tree, reportAll, f), nil
}

// get (7.7; NC-12, NC-57): running with the operational state the
// components provide, assembled over a clone of running (gNMI's ALL),
// through the filter.
func (sess *session) get(op *elem) (string, *rpcError) {
	reportAll, err := withDefaults(op)
	if err != nil {
		return "", err
	}
	f, err := filterOf(op)
	if err != nil {
		return "", err
	}
	running, _ := sess.srv.ds.Running()
	tree := running
	if sess.srv.state != nil {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		assembled, aerr := sess.srv.state.State(ctx, running, []config.Path{{}})
		if aerr != nil { // covskip: the root prefix always resolves
			return "", errOperationFailed("", aerr.Error())
		}
		tree = assembled
	}
	return render(tree, reportAll, f), nil
}

// readTimeout bounds one get's assembly and one action's handler.
const readTimeout = 30 * time.Second

// lock (7.5; NC-20): running takes the datastore's global lock,
// refused lock-denied with the holder's session-id when another
// session holds it, with session-id 0 when a non-NETCONF entity does
// or while another session's confirmed commit is pending; the private
// candidate's lock is granted unless the candidate holds uncommitted
// changes (7.5's second condition).
func (sess *session) lock(op *elem) (string, *rpcError) {
	kind, _, err := datastore(op, "target")
	if err != nil {
		return "", err
	}
	switch kind {
	case "running":
		if lerr := sess.srv.ds.Lock(sess.owner); lerr != nil {
			var locked *config.ErrLocked
			switch {
			case errors.As(lerr, &locked):
				return "", errLockDenied(sess.srv.sessionIDOf(locked.Holder), "lock failed, lock is already held by "+locked.Holder)
			case errors.Is(lerr, config.ErrPendingConfirm):
				return "", errLockDenied(0, "lock failed, a confirmed commit by another session is pending (rfc6241 7.5)")
			}
			return "", errOperationFailed("", lerr.Error()) // covskip: Lock returns the two errors above
		}
		sess.mu.Lock()
		sess.runningLocked = true
		sess.mu.Unlock()
		sess.srv.log.Info("netconf lock", "session_id", sess.id, "username", sess.user, "target", "running")
		return "<ok/>", nil
	case "candidate":
		sess.candidateTree()
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.candLocked {
			return "", errLockDenied(sess.id, "lock failed, this session already holds the candidate lock")
		}
		if changes, derr := sess.srv.ds.Diff(sess.owner); derr == nil && len(changes) > 0 {
			return "", errLockDenied(sess.id, "lock failed, the candidate holds uncommitted changes (rfc6241 7.5)")
		}
		sess.candLocked = true
		sess.srv.log.Info("netconf lock", "session_id", sess.id, "username", sess.user, "target", "candidate")
		return "<ok/>", nil
	}
	return "", errInvalidValue("lock takes a datastore as its target")
}

// unlock (7.6, 8.3.5.2; NC-21, NC-27): the holder releases; releasing
// the candidate lock discards the candidate's outstanding changes.
func (sess *session) unlock(op *elem) (string, *rpcError) {
	kind, _, err := datastore(op, "target")
	if err != nil {
		return "", err
	}
	switch kind {
	case "running":
		if uerr := sess.srv.ds.Unlock(sess.owner); uerr != nil {
			return "", errOperationFailed("", "unlock failed, the lock is not held by this session (rfc6241 7.6)")
		}
		sess.mu.Lock()
		sess.runningLocked = false
		sess.mu.Unlock()
		sess.srv.log.Info("netconf unlock", "session_id", sess.id, "username", sess.user, "target", "running")
		return "<ok/>", nil
	case "candidate":
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if !sess.candLocked {
			return "", errOperationFailed("", "unlock failed, the candidate is not locked by this session (rfc6241 7.6)")
		}
		sess.candLocked = false
		sess.srv.ds.Discard(sess.owner)
		sess.candidate = false
		sess.srv.log.Info("netconf unlock", "session_id", sess.id, "username", sess.user, "target", "candidate")
		return "<ok/>", nil
	}
	return "", errInvalidValue("unlock takes a datastore as its target")
}

// sessionIDOf maps a lock owner back to a session-id for lock-denied's
// error-info: 0 for a holder that is not a NETCONF session (a future
// CLI configure exclusive).
func (s *Server) sessionIDOf(owner string) uint32 {
	if n, err := strconv.ParseUint(strings.TrimPrefix(owner, "netconf/"), 10, 32); err == nil && strings.HasPrefix(owner, "netconf/") {
		return uint32(n)
	}
	return 0
}

// commitOptions reads the osvbng commit-options augmentation (ADR 0061
// point 6): acknowledge-impact and message, on commit and on
// edit-config and copy-config to running.
func commitOptions(op *elem) (ack []config.Impact, message string, err *rpcError) {
	for _, c := range op.children {
		if c.name.Space != osvbngNS {
			continue
		}
		switch c.name.Local {
		case "acknowledge-impact":
			imp, ok := config.ParseImpact(strings.TrimSpace(c.text))
			if !ok {
				return nil, "", errInvalidValue(fmt.Sprintf("acknowledge-impact %q is not an impact class", strings.TrimSpace(c.text)))
			}
			ack = append(ack, imp)
		case "message":
			message = c.text
		}
	}
	return ack, message, nil
}

// commitErrors maps a refused commit, transaction or rollback onto its
// rpc-errors: in-use for another session's lock (8.3.4.1), the impact
// gate's refusal with the entities (ADR 0022), the stale candidate kept
// (GL-16), one error per validation failure (8.6).
func (sess *session) commitErrors(err error) []*rpcError {
	var impact *config.ErrImpact
	var locked *config.ErrLocked
	switch {
	case errors.As(err, &locked):
		return []*rpcError{errInUse("running is locked by " + locked.Holder + " (rfc6241 8.3.4.1)")}
	case errors.As(err, &impact):
		e := errOperationFailed("impact-unacknowledged", impact.Error())
		for _, a := range impact.Unacknowledged {
			e.info = append(e.info, infoElem{"entity", fmt.Sprintf("%s %s: %s", a.Impact, a.Change.Path, a.Entity)})
		}
		return []*rpcError{e}
	case errors.Is(err, config.ErrConflict):
		return []*rpcError{errOperationFailed("candidate-stale", err.Error()+"; discard-changes and edit again")}
	case errors.Is(err, config.ErrInvalid):
		var errs []*rpcError
		for _, line := range strings.Split(strings.TrimPrefix(err.Error(), config.ErrInvalid.Error()+": "), "\n") {
			errs = append(errs, errOperationFailed("", line))
		}
		return errs
	case errors.Is(err, config.ErrNoPending):
		return []*rpcError{errOperationFailed("", "no confirmed commit is pending")}
	case errors.Is(err, config.ErrBadToken):
		return []*rpcError{errInvalidValue("persist-id does not match the pending confirmed commit (rfc6241 8.4.4.1)")}
	}
	return []*rpcError{errOperationFailed("", err.Error())}
}

// commit (8.3.4.1, 8.4.5.1; NC-25, NC-26, NC-28 to NC-30): the session's
// candidate under the username with frontend netconf, the osvbng options,
// and the confirmed-commit parameters mapped onto the token datastore
// (ADR 0061 point 5).
func (sess *session) commit(op *elem) (string, []*rpcError) {
	ack, message, perr := commitOptions(op)
	if perr != nil {
		return "", []*rpcError{perr}
	}
	confirmed := op.child("confirmed") != nil
	persist := op.child("persist")
	persistID := op.child("persist-id")
	req := config.CommitRequest{Principal: sess.user, Frontend: "netconf", Message: message, Acknowledge: ack,
		Candidate: sess.owner, LockOwner: sess.owner, Confirmed: confirmed}
	if t := op.child("confirm-timeout"); t != nil {
		secs, err := strconv.ParseUint(strings.TrimSpace(t.text), 10, 32)
		if err != nil || secs == 0 {
			return "", []*rpcError{errInvalidValue("confirm-timeout is seconds, 1 or more")}
		}
		req.Timeout = time.Duration(secs) * time.Second
	}
	pendingToken, _, pending := sess.srv.ds.Pending()
	sess.mu.Lock()
	own := sess.confirmToken
	sess.mu.Unlock()
	switch {
	case persistID != nil:
		// 8.4.5.1: the follow-up or the confirming commit from any
		// session, with the persist value.
		req.Token = strings.TrimSpace(persistID.text)
	case pending && own != "" && own == pendingToken:
		// This session's own confirmed commit without persist: the
		// confirming commit (8.4.1) or a follow-up.
		req.Token = own
	case pending:
		return "", []*rpcError{errInUse("a confirmed commit by another session is pending (rfc6241 8.3.4.1)")}
	}
	if confirmed && persist != nil {
		req.ConfirmToken = strings.TrimSpace(persist.text)
	}
	_, hasCandidate := sess.srv.ds.Candidate(sess.owner)
	if hasCandidate != nil {
		// Nothing to commit: a confirming commit of a pending confirmed
		// commit is Confirm (8.4.1's "commit without confirmed"), a
		// follow-up alone resets the timer; otherwise nothing is open.
		switch {
		case req.Token != "" && !confirmed:
			if err := sess.srv.ds.Confirm(req.Token); err != nil {
				return "", sess.commitErrors(err)
			}
			sess.clearToken(req.Token)
			sess.srv.log.Info("netconf confirmed commit confirmed", "session_id", sess.id, "username", sess.user)
			return "<ok/>", nil
		case req.Token != "" && confirmed:
			timeout := req.Timeout
			if timeout == 0 {
				timeout = config.DefaultConfirmTimeout
			}
			if err := sess.srv.ds.SetTimeout(req.Token, timeout); err != nil {
				return "", sess.commitErrors(err)
			}
			return "<ok/>", nil
		}
		return "", []*rpcError{errOperationFailed("", "no candidate is open; edit-config the candidate first")}
	}
	g, err := sess.srv.ds.Commit(req)
	if err != nil {
		sess.srv.log.Warn("commit refused", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "outcome", err.Error())
		return "", sess.commitErrors(err)
	}
	sess.mu.Lock()
	sess.candidate = false
	sess.candLocked = false
	if confirmed && persist == nil {
		token, _, _ := sess.srv.ds.Pending()
		sess.confirmToken = token
	} else if !confirmed {
		sess.confirmToken = ""
	}
	sess.mu.Unlock()
	sess.srv.log.Info("committed", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "generation", g.Number,
		"message", message, "confirmed", confirmed)
	return "<ok/>", nil
}

// clearToken forgets the session's own confirmed commit once it is
// confirmed or cancelled.
func (sess *session) clearToken(token string) {
	sess.mu.Lock()
	if sess.confirmToken == token {
		sess.confirmToken = ""
	}
	sess.mu.Unlock()
}

// cancelCommit (8.4.4.1; NC-31): the session's own without persist-id,
// the persist value with.
func (sess *session) cancelCommit(op *elem) (string, *rpcError) {
	token := ""
	if p := op.child("persist-id"); p != nil {
		token = strings.TrimSpace(p.text)
	} else {
		sess.mu.Lock()
		token = sess.confirmToken
		sess.mu.Unlock()
		if token == "" {
			return "", errOperationFailed("", "no confirmed commit was issued on this session; cancel-commit without persist-id must be issued on the issuing session (rfc6241 8.4.4.1)")
		}
	}
	if _, err := sess.srv.ds.CancelCommit(token); err != nil {
		return "", sess.commitErrors(err)[0]
	}
	sess.clearToken(token)
	sess.srv.log.Info("netconf cancel-commit", "session_id", sess.id, "username", sess.user)
	return "<ok/>", nil
}

// discardChanges (8.3.4.2): the candidate is reset to running, which
// for a private copy is dropping it; nothing open is still ok.
func (sess *session) discardChanges() (string, *rpcError) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.srv.ds.Discard(sess.owner)
	sess.candidate = false
	return "<ok/>", nil
}

// validate (8.6.4.1; NC-33): the candidate through Validate, inline
// config through ValidateTree over a tree built from the XML, running
// is always valid (CFG-37); every error is one rpc-error.
func (sess *session) validate(op *elem) (string, []*rpcError) {
	kind, cfg, perr := datastore(op, "source")
	if perr != nil {
		return "", []*rpcError{perr}
	}
	switch kind {
	case "running":
		return "<ok/>", nil
	case "candidate":
		sess.candidateTree()
		if err := sess.srv.ds.Validate(sess.owner); err != nil {
			return "", sess.commitErrors(err)
		}
		return "<ok/>", nil
	}
	tree, errs := sess.treeFromConfig(cfg)
	if len(errs) > 0 {
		return "", errs
	}
	if err := sess.srv.ds.ValidateTree(tree); err != nil {
		return "", sess.commitErrors(err)
	}
	return "<ok/>", nil
}

// treeFromConfig builds a tree from an inline <config> element.
func (sess *session) treeFromConfig(cfg *elem) (*config.Tree, []*rpcError) {
	root, err := sess.srv.ds.Schema().DecodeXML(cfg.tokens, cfg.scope)
	if err != nil {
		return nil, []*rpcError{xmlError(err)}
	}
	tree := config.NewTree(sess.srv.ds.Schema())
	if err := tree.MergeJSON(config.Path{}, root.JSON(), true); err != nil {
		return nil, []*rpcError{errBadElement("config", "", err.Error())}
	}
	return tree, nil
}

// copyConfig (7.3; NC-18): running to candidate is the candidate
// re-opened as a copy; candidate to running is this session's commit;
// inline config to the candidate replaces its tree whole; inline to
// running is one transaction replacing the root; the same source and
// target is invalid-value.
func (sess *session) copyConfig(op *elem) (string, []*rpcError) {
	target, _, perr := datastore(op, "target")
	if perr != nil {
		return "", []*rpcError{perr}
	}
	source, cfg, perr := datastore(op, "source")
	if perr != nil {
		return "", []*rpcError{perr}
	}
	if target == "config" {
		return "", []*rpcError{errInvalidValue("copy-config writes a datastore, not inline config")}
	}
	if source == target {
		return "", []*rpcError{errInvalidValue("copy-config with the same source and target (rfc6241 7.3)")}
	}
	switch {
	case target == "candidate" && source == "running":
		sess.mu.Lock()
		sess.srv.ds.Discard(sess.owner)
		sess.mu.Unlock()
		sess.candidateTree()
		return "<ok/>", nil
	case target == "running" && source == "candidate":
		return sess.commit(op)
	case target == "candidate":
		root, err := sess.srv.ds.Schema().DecodeXML(cfg.tokens, cfg.scope)
		if err != nil {
			return "", []*rpcError{xmlError(err)}
		}
		tree := sess.candidateTree()
		if err := tree.ReplaceJSON(config.Path{}, root.JSON(), true); err != nil {
			return "", []*rpcError{errBadElement("config", "", err.Error())}
		}
		return "<ok/>", nil
	}
	// Inline config to running: one transaction (ADR 0061 point 4).
	root, err := sess.srv.ds.Schema().DecodeXML(cfg.tokens, cfg.scope)
	if err != nil {
		return "", []*rpcError{xmlError(err)}
	}
	ack, message, perr := commitOptions(op)
	if perr != nil {
		return "", []*rpcError{perr}
	}
	req := config.CommitRequest{Principal: sess.user, Frontend: "netconf", Message: message, Acknowledge: ack, LockOwner: sess.owner}
	var editErr error
	g, terr := sess.srv.ds.Transaction(req, func(tree *config.Tree) error {
		editErr = tree.ReplaceJSON(config.Path{}, root.JSON(), true)
		return editErr
	})
	if editErr != nil {
		return "", []*rpcError{errBadElement("config", "", editErr.Error())}
	}
	if terr != nil {
		sess.srv.log.Warn("commit refused", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "outcome", terr.Error())
		return "", sess.commitErrors(terr)
	}
	sess.srv.log.Info("committed", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "generation", g.Number, "message", message, "operation", "copy-config")
	return "<ok/>", nil
}

// deleteConfig (7.4; NC-19): never running; the candidate is re-opened
// empty.
func (sess *session) deleteConfig(op *elem) (string, *rpcError) {
	kind, _, err := datastore(op, "target")
	if err != nil {
		return "", err
	}
	switch kind {
	case "running":
		return "", errInvalidValue("the running configuration cannot be deleted (rfc6241 7.4)")
	case "candidate":
		tree := sess.candidateTree()
		tree.Delete(config.Path{}) //nolint:errcheck // the root always deletes
		return "<ok/>", nil
	}
	return "", errInvalidValue("delete-config takes a datastore as its target")
}

// killSession (7.9; NC-23): another session's operations are aborted
// by its channel's close, its locks and candidate released and its
// unconfirmed commit reverted by its end; the own session-id is
// invalid-value.
func (sess *session) killSession(op *elem) (string, *rpcError) {
	idElem := op.child("session-id")
	if idElem == nil {
		return "", errMissingElement("session-id", "kill-session needs a session-id (rfc6241 7.9)")
	}
	id, err := strconv.ParseUint(strings.TrimSpace(idElem.text), 10, 32)
	if err != nil {
		return "", errInvalidValue("session-id is not a session identifier")
	}
	if uint32(id) == sess.id {
		return "", errInvalidValue("a session cannot kill itself (rfc6241 7.9)")
	}
	target := sess.srv.session(uint32(id))
	if target == nil {
		return "", errInvalidValue(fmt.Sprintf("no session %d", id))
	}
	target.mu.Lock()
	target.killedBy = sess.id
	target.mu.Unlock()
	target.end(fmt.Sprintf("killed by session %d", sess.id), endKilled)
	sess.srv.log.Warn("netconf kill-session", "session_id", sess.id, "username", sess.user, "killed", id)
	return "<ok/>", nil
}

// getSchema (rfc6022 3.1; NC-49): the module text by identifier and
// optional version, format yang.
func (sess *session) getSchema(op *elem) (string, *rpcError) {
	idElem := op.child("identifier")
	if idElem == nil {
		return "", errMissingElement("identifier", "get-schema needs an identifier (rfc6022 3.1)")
	}
	name := strings.TrimSpace(idElem.text)
	if f := op.child("format"); f != nil {
		format := strings.TrimSpace(f.text)
		if i := strings.IndexByte(format, ':'); i >= 0 {
			format = format[i+1:]
		}
		if format != "yang" {
			return "", errInvalidValue(fmt.Sprintf("format %q is not available; yang is", format))
		}
	}
	s := sess.srv.ds.Schema()
	text, ok := s.ModuleText(name)
	if !ok {
		return "", errInvalidValue(fmt.Sprintf("no schema %s", name))
	}
	if v := op.child("version"); v != nil {
		want := strings.TrimSpace(v.text)
		rev := ""
		for _, m := range s.Modules() {
			if m.Name == name {
				rev = m.Revision
			}
		}
		if want != rev {
			return "", errInvalidValue(fmt.Sprintf("no schema %s at version %q; %q is served", name, want, rev))
		}
	}
	return `<data xmlns="` + ncmNS + `">` + escapeText(text) + "</data>", nil
}

// xmlError maps a decode refusal onto Appendix A (NC-7, NC-10, NC-17).
func xmlError(err error) *rpcError {
	var xe *config.XMLError
	if !errors.As(err, &xe) { // covskip: the config decoders return XMLError alone
		return errOperationFailed("", err.Error())
	}
	element := xe.At[strings.LastIndexByte(xe.At, '/')+1:]
	switch xe.Kind {
	case config.XMLMalformed:
		return errMalformed(xe.Msg)
	case config.XMLUnknownElement:
		return errUnknownElement(element, xe.At, xe.Msg)
	case config.XMLUnknownNamespace:
		ns := ""
		if i := strings.Index(xe.Msg, "namespace "); i >= 0 {
			ns = strings.Fields(xe.Msg[i+len("namespace "):])[0]
		}
		return errUnknownNamespace(element, ns, xe.At, xe.Msg)
	case config.XMLBadAttribute:
		return errBadAttribute("operation", element, xe.Msg)
	case config.XMLUnknownAttribute:
		attr := strings.TrimPrefix(xe.Msg, "attribute ")
		attr = attr[:strings.IndexByte(attr, ' ')]
		return errUnknownAttribute(attr, element, xe.Msg)
	case config.XMLMissingElement:
		return &rpcError{typ: "application", tag: "missing-element", path: xe.At, message: xe.Msg,
			info: []infoElem{{"bad-element", strings.Fields(strings.TrimPrefix(xe.Msg, "list entry without its key "))[0]}}}
	}
	return errBadElement(element, xe.At, xe.Msg)
}
