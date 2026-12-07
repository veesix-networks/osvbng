// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"errors"
	"fmt"
	"strings"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// edit-config (rfc6241 7.2, 8.2.5.1, 8.5.5.1, 8.6.5.1; rfc6243 4.5.2;
// ledger NC-13 to NC-17, NC-32, NC-34, NC-55): the operation attribute
// at the element that carries it, inherited by its subtree until
// another, default-operation where none is carried (merge, replace,
// none); the five operations as the design doc's walker maps them onto
// the tree's verbs; test-option and error-option; on the candidate the
// walker edits the session's copy, on running it runs inside one
// transaction (ADR 0061 point 4), validated and committed whole or
// nothing.

// editConfig answers one edit-config.
func (sess *session) editConfig(op *elem) (string, []*rpcError) {
	target, _, perr := datastore(op, "target")
	if perr != nil {
		return "", []*rpcError{perr}
	}
	if target == "config" {
		return "", []*rpcError{errInvalidValue("edit-config writes a datastore, not inline config")}
	}
	cfg := op.childIn(baseNS, "config")
	if cfg == nil {
		return "", []*rpcError{errMissingElement("config", "edit-config needs a config element (rfc6241 7.2; :url is not advertised)")}
	}
	defaultOp := "merge"
	if d := op.child("default-operation"); d != nil {
		defaultOp = strings.TrimSpace(d.text)
		switch defaultOp {
		case "merge", "replace", "none":
		default:
			return "", []*rpcError{errInvalidValue(fmt.Sprintf("default-operation %q is not merge, replace or none (rfc6241 7.2)", defaultOp))}
		}
	}
	testOpt := "test-then-set"
	if t := op.child("test-option"); t != nil {
		testOpt = strings.TrimSpace(t.text)
		switch testOpt {
		case "test-then-set", "set", "test-only":
		default:
			return "", []*rpcError{errInvalidValue(fmt.Sprintf("test-option %q is not test-then-set, set or test-only (rfc6241 7.2)", testOpt))}
		}
	}
	errOpt := "stop-on-error"
	if e := op.child("error-option"); e != nil {
		errOpt = strings.TrimSpace(e.text)
		switch errOpt {
		case "stop-on-error", "continue-on-error", "rollback-on-error":
		default:
			return "", []*rpcError{errInvalidValue(fmt.Sprintf("error-option %q is not stop-on-error, continue-on-error or rollback-on-error (rfc6241 7.2)", errOpt))}
		}
	}
	root, err := sess.srv.ds.Schema().DecodeXML(cfg.tokens, cfg.scope)
	if err != nil {
		return "", []*rpcError{xmlError(err)}
	}
	if target == "candidate" {
		tree := sess.candidateTree()
		if testOpt == "test-only" {
			// 7.2: the validation test alone, which for an edit of the
			// candidate is the typing the decoder already did and the
			// walker's existence checks, on a copy that is dropped.
			return okOrErrors(applyEdit(tree.Clone(), root, defaultOp, errOpt))
		}
		return okOrErrors(applyEdit(tree, root, defaultOp, errOpt))
	}
	// Running: one transaction, every error-option leaving running
	// unchanged because the transaction fails whole (7.2 permits it;
	// SR OS's rule).
	ack, message, perr := commitOptions(op)
	if perr != nil {
		return "", []*rpcError{perr}
	}
	if testOpt == "test-only" {
		running, _ := sess.srv.ds.Running()
		if errs := applyEdit(running, root, defaultOp, errOpt); len(errs) > 0 {
			return "", errs
		}
		if verr := sess.srv.ds.ValidateTree(running); verr != nil {
			return "", sess.commitErrors(verr)
		}
		return "<ok/>", nil
	}
	req := config.CommitRequest{Principal: sess.user, Frontend: "netconf", Message: message, Acknowledge: ack, LockOwner: sess.owner}
	var editErrs []*rpcError
	g, terr := sess.srv.ds.Transaction(req, func(tree *config.Tree) error {
		if editErrs = applyEdit(tree, root, defaultOp, errOpt); len(editErrs) > 0 {
			return errEdit
		}
		return nil
	})
	if terr != nil {
		if errors.Is(terr, errEdit) {
			return "", editErrs
		}
		sess.srv.log.Warn("commit refused", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "outcome", terr.Error())
		return "", sess.commitErrors(terr)
	}
	sess.srv.log.Info("committed", "principal", sess.user, "frontend", "netconf", "session_id", sess.id, "generation", g.Number, "message", message, "operation", "edit-config")
	return "<ok/>", nil
}

// errEdit marks a transaction aborted by the walker's own errors.
var errEdit = errors.New("edit-config refused")

func okOrErrors(errs []*rpcError) (string, []*rpcError) {
	if len(errs) > 0 {
		return "", errs
	}
	return "<ok/>", nil
}

// applyEdit applies a decoded config document to a tree under the
// error-option: stop-on-error applies in document order and stops at
// the first error with the earlier operations applied; rollback-on-error
// applies to a clone and swaps it in on success, so the tree is
// untouched on failure; continue-on-error applies what it can and
// answers with every error (7.2, 8.5).
func applyEdit(tree *config.Tree, root *config.XMLNode, defaultOp, errOpt string) []*rpcError {
	w := &editWalker{tree: tree, stopOnError: errOpt == "stop-on-error"}
	if errOpt == "rollback-on-error" {
		w.tree = tree.Clone()
	}
	for _, c := range root.Children {
		if !w.apply(c, defaultOp) {
			break
		}
	}
	if len(w.errs) == 0 && errOpt == "rollback-on-error" {
		tree.Graft(config.Path{}, w.tree) //nolint:errcheck // the root always grafts
	}
	return w.errs
}

type editWalker struct {
	tree        *config.Tree
	stopOnError bool
	errs        []*rpcError
}

// fail records an error; it reports whether the walk goes on.
func (w *editWalker) fail(e *rpcError) bool {
	w.errs = append(w.errs, e)
	return !w.stopOnError
}

// apply applies one node under the operation it carries or inherits;
// it reports whether the walk goes on.
func (w *editWalker) apply(n *config.XMLNode, inherited string) bool {
	op := n.Operation
	if op == "" {
		op = inherited
	}
	e := n.Entry
	path := n.Path.String()
	isLeaf := e.IsLeaf() || e.IsLeafList()
	switch op {
	case "merge":
		if isLeaf {
			return w.check(path, w.tree.MergeJSON(n.Path, n.JSON(), true))
		}
		// A container or a list entry is merged through its children,
		// each with its own operation. The node itself is never created
		// first: a create on an entry's config container would then
		// find the key mirror the entry is born with (the OpenConfig
		// pattern, YM-11). An entry whose document carries nothing but
		// its keys is created as such.
		if !w.children(n, op) {
			return false
		}
		if e.IsList() && onlyKeys(n) {
			return w.check(path, w.tree.MergeJSON(n.Path, map[string]any{}, true))
		}
		return true
	case "replace":
		if e.IsLeafList() {
			// One leaf-list element is one value: replacing it is the
			// value's presence, not the whole list's.
			return w.check(path, w.tree.MergeJSON(n.Path, n.JSON(), true))
		}
		return w.check(path, w.tree.ReplaceJSON(n.Path, n.JSON(), true))
	case "create":
		if w.exists(n) {
			return w.fail(errDataExists(path))
		}
		return w.check(path, w.tree.MergeJSON(n.Path, n.JSON(), true))
	case "delete":
		if !w.exists(n) {
			return w.fail(errDataMissing(path, "the data to delete does not exist (rfc6241 7.2 delete)"))
		}
		return w.check(path, w.remove(n))
	case "remove":
		if !w.exists(n) {
			return true
		}
		return w.check(path, w.remove(n))
	}
	// default-operation none (7.2): the target is unaffected except
	// where an operation attribute says so; a level the target lacks is
	// data-missing, so a delete never creates its parents.
	if isLeaf {
		return true
	}
	if _, err := w.tree.Get(n.Path); err != nil {
		return w.fail(errDataMissing(path, "no such level in the target datastore (rfc6241 7.2 default-operation none)"))
	}
	return w.children(n, "none")
}

// children applies a node's children under the inherited operation. A
// list entry's key leaves are its identity, carried by every child's
// path, and are not applied as leaves of their own.
func (w *editWalker) children(n *config.XMLNode, op string) bool {
	for _, c := range n.Children {
		if isKeyLeaf(n, c) {
			continue
		}
		if !w.apply(c, op) {
			return false
		}
	}
	return true
}

// isKeyLeaf reports whether c is a key leaf of the list entry n.
func isKeyLeaf(n, c *config.XMLNode) bool {
	if n.Entry == nil || !n.Entry.IsList() || !c.Entry.IsLeaf() {
		return false
	}
	for _, k := range strings.Fields(n.Entry.Key) {
		if k == c.Entry.Name {
			return true
		}
	}
	return false // covskip: under the ADR 0030 conventions a list entry's direct leaves are its keys (YM-11)
}

// onlyKeys reports a list entry whose document holds its keys and
// nothing else.
func onlyKeys(n *config.XMLNode) bool {
	for _, c := range n.Children {
		if !isKeyLeaf(n, c) {
			return false
		}
	}
	return true
}

// exists reports whether the node's data is in the tree: a leaf-list
// element is its one value.
func (w *editWalker) exists(n *config.XMLNode) bool {
	node, err := w.tree.Get(n.Path)
	if err != nil {
		return false
	}
	if n.Entry.IsLeafList() {
		for _, v := range node.Values() {
			if v == n.Lexical {
				return true
			}
		}
		return false
	}
	return true
}

// remove deletes the node's data: a leaf-list element is its one value.
func (w *editWalker) remove(n *config.XMLNode) error {
	if n.Entry.IsLeafList() {
		return w.tree.DeleteValue(n.Path, n.Lexical)
	}
	return w.tree.Delete(n.Path)
}

// check records a tree verb's refusal as bad-element with the path.
func (w *editWalker) check(path string, err error) bool {
	if err == nil {
		return true
	}
	return w.fail(errBadElement(path[strings.LastIndexByte(path, '/')+1:], path, err.Error()))
}
