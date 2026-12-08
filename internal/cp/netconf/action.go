// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// <action> (rfc7950 7.15.2; rfc8342 6.2; ADR 0044 point 8; NC-52): the
// data nodes from the top with their keys, ending in the action's
// element with its input leaves; one action per rpc, else bad-element;
// the node must exist in the operational state; the output leaves are
// the rpc-reply's children, <ok/> when there are none. The frontend
// owns the steps every action shares (resolve, existence, typing, the
// audit line) and the handler owns the act, as the mi service's Action
// does.
func (sess *session) action(op *elem) (string, *rpcError) {
	body, err := sess.runAction(op)
	attrs := []any{"principal", sess.user, "frontend", "netconf", "session_id", sess.id}
	if err != nil {
		sess.srv.log.Warn("action refused", append(attrs, "outcome", err.Error())...)
		return "", err
	}
	sess.srv.log.Info("action", append(attrs, "outcome", body)...)
	return body, nil
}

func (sess *session) runAction(op *elem) (string, *rpcError) {
	if sess.srv.actions == nil {
		return "", errOperationNotSupported("actions are not served by this instance")
	}
	s := sess.srv.ds.Schema()
	root, derr := s.DecodeAction(op.tokens, op.scope)
	if derr != nil {
		return "", xmlError(derr)
	}
	actions := root.Actions()
	if len(actions) != 1 {
		return "", errBadElement("action", "", fmt.Sprintf("an action rpc invokes one action, this one %d (rfc7950 7.15.2)", len(actions)))
	}
	act := actions[0]
	node, action, h, aerr := sess.srv.actions.Action(act.Path)
	switch {
	case errors.Is(aerr, config.ErrNoHandler):
		return "", errOperationNotSupported(aerr.Error())
	case aerr != nil: // covskip: the decoder resolved the action's path against the same schema the source resolves it against
		return "", errUnknownElement(act.Entry.Name, act.Path.String(), aerr.Error())
	}
	// rfc8342 6.2: the node MUST exist in the operational state, which
	// is the assembly over running.
	running, _ := sess.srv.ds.Running()
	tree := running
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()
	if sess.srv.state != nil {
		assembled, serr := sess.srv.state.State(ctx, running, []config.Path{node})
		if serr != nil { // covskip: the node path resolved when the action did
			return "", errOperationFailed("", serr.Error())
		}
		tree = assembled
	}
	if _, gerr := tree.Get(node); gerr != nil {
		return "", errDataMissing(node.String(), node.String()+" does not exist in the operational state (rfc8342 6.2)")
	}
	in := map[string][]string{}
	for _, c := range act.Children {
		in[c.Entry.Name] = append(in[c.Entry.Name], c.Lexical)
	}
	input, ierr := s.ActionInputLexical(action, in)
	if ierr != nil { // covskip: the decoder typed every input leaf against the action's input a moment ago
		return "", errBadElement(action.Name, act.Path.String(), ierr.Error())
	}
	out, herr := h.Invoke(ctx, config.ActionCall{Path: act.Path, Input: input, Principal: sess.user})
	if herr != nil {
		// A handler answers in gRPC status for the mi service; its
		// Error() would put "rpc error: code = ... desc = " in front
		// of the message an operator reads in <error-message>.
		msg := herr.Error()
		if st, ok := status.FromError(herr); ok {
			msg = st.Message()
		}
		return "", errOperationFailed("", msg)
	}
	checked, oerr := s.ActionOutput(action, out)
	if oerr != nil { // covskip: a handler's output is fixed by its code and proven by its test against the schema
		return "", errOperationFailed("", "handler output: "+oerr.Error())
	}
	if len(checked) == 0 {
		return "<ok/>", nil
	}
	ns := s.Namespace(moduleOfAction(act.Path, s))
	names := make([]string, 0, len(checked))
	for name := range checked {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		switch v := checked[name].(type) {
		case []any:
			for _, lex := range v {
				b.WriteString(`<` + name + ` xmlns="` + ns + `">` + escapeText(lex.(string)) + `</` + name + `>`)
			}
		default:
			b.WriteString(`<` + name + ` xmlns="` + ns + `">` + escapeText(v.(string)) + `</` + name + `>`)
		}
	}
	return b.String(), nil
}

// moduleOfAction is the module of the node that holds the action, whose
// namespace the output leaves are in (rfc7950 7.15.2).
func moduleOfAction(p config.Path, s *config.Schema) string {
	e, err := s.Resolve(p[:len(p)-1])
	if err != nil { // covskip: the action resolved on this path a moment ago
		return ""
	}
	m, _ := s.ModuleByNamespace(e.Namespace().Name)
	return m
}
