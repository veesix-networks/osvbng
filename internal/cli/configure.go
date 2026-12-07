// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"

	"github.com/openconfig/goyang/pkg/yang"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The configuration verbs over the mi service's transaction RPCs
// (ADR 0019; design/operational-state.md "configure, set, delete,
// diff, commit and discard"; research/gnmi-listener.md Options 3 to
// 7): each is one process and one RPC, the candidate lives in the CP
// under the principal the connection names, so a sequence of commands
// is one transaction and a second configure by the same principal is
// refused by the CP (GL-15). Nothing is computed here: the typing of a
// bare value is the schema's, the diff and every refusal are the CP's.

// configure opens the candidate (Enter).
func configure(ctx context.Context, c miv1.ManagementServiceClient, w io.Writer) error {
	resp, err := c.Enter(ctx, &miv1.EnterRequest{})
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "candidate opened at generation %d\n", resp.GetBaseGeneration())
	return nil
}

// set edits the candidate at the path (Edit): a leaf takes the bare
// value, typed by the built-in schema into the JSON the CP applies; a
// container or list entry takes a JSON document (Options 6).
func set(ctx context.Context, cl miv1.ManagementServiceClient, s *config.Schema, path, value string, w io.Writer) error {
	p, err := config.ParsePath(path)
	if err != nil {
		return err
	}
	e, err := s.Resolve(p)
	if err != nil {
		return err
	}
	js, err := jsonValue(s, e, value)
	if err != nil {
		return err
	}
	if _, err := cl.Edit(ctx, &miv1.EditRequest{Path: p.String(), Value: js}); err != nil {
		return err
	}
	fmt.Fprintf(w, "set %s\n", p)
	return nil
}

// jsonValue is the bare value as JSON for a leaf (a number for a
// numeric type, true or false for a boolean, else a string, the forms
// the CP's plain JSON decoding types per RFC 7951 section 6 without
// the 64-bit and decimal64 quoting, gNMI 2.3.1), or the document the
// operator gave for anything else, checked to parse before it is sent.
func jsonValue(s *config.Schema, e *yang.Entry, value string) (string, error) {
	if e == nil || !e.IsLeaf() {
		if !json.Valid([]byte(value)) {
			name := "the root"
			if e != nil {
				name = e.Name
			}
			return "", fmt.Errorf("%s is not a leaf: give its value as a JSON document", name)
		}
		return value, nil
	}
	switch kind := leafKind(s, e); kind {
	case yang.Yint8, yang.Yint16, yang.Yint32, yang.Yint64,
		yang.Yuint8, yang.Yuint16, yang.Yuint32, yang.Yuint64, yang.Ydecimal64:
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			return "", fmt.Errorf("%s takes a number (%s), not %q", e.Name, kind, value)
		}
		return value, nil
	case yang.Ybool:
		if value != "true" && value != "false" {
			return "", fmt.Errorf("%s takes true or false, not %q", e.Name, value)
		}
		return value, nil
	case yang.Yempty:
		return "[null]", nil
	}
	b, _ := json.Marshal(value) // a string marshals
	return string(b), nil
}

// leafKind follows a leafref to the kind the value is typed as; a
// union is sent as a string, which every member the CP admits as a
// string accepts (RFC 7951 6.10).
func leafKind(s *config.Schema, e *yang.Entry) yang.TypeKind {
	for e.Type.Kind == yang.Yleafref {
		target := s.LeafrefTarget(e)
		if target == nil { // covskip: Load resolves every leafref or refuses the schema
			return yang.Ystring
		}
		e = target
	}
	return e.Type.Kind
}

// del removes the node from the candidate (Delete).
func del(ctx context.Context, cl miv1.ManagementServiceClient, s *config.Schema, path string, w io.Writer) error {
	p, err := config.ParsePath(path)
	if err != nil {
		return err
	}
	if _, err := s.Resolve(p); err != nil {
		return err
	}
	if _, err := cl.Delete(ctx, &miv1.DeleteRequest{Path: p.String()}); err != nil {
		return err
	}
	fmt.Fprintf(w, "deleted %s\n", p)
	return nil
}

// diff prints the candidate's changes as the CP assesses them (Diff),
// one line per change with its impact class when not hitless.
func diff(ctx context.Context, cl miv1.ManagementServiceClient, w io.Writer) error {
	resp, err := cl.Diff(ctx, &miv1.DiffRequest{})
	if err != nil {
		return err
	}
	if len(resp.GetChanges()) == 0 {
		fmt.Fprintln(w, "no changes")
		return nil
	}
	// A created or deleted subtree (a list entry, a container) is one
	// change with no value; a leaf carries its value.
	for _, c := range resp.GetChanges() {
		var line string
		switch c.GetOp() {
		case "create":
			line = "create " + c.GetPath()
			if c.GetNew() != "" {
				line += " = " + c.GetNew()
			}
		case "delete":
			line = "delete " + c.GetPath()
			if c.GetOld() != "" {
				line += " (was " + c.GetOld() + ")"
			}
		default:
			line = fmt.Sprintf("update %s = %s (was %s)", c.GetPath(), c.GetNew(), c.GetOld())
		}
		if c.GetImpact() != "" && c.GetImpact() != "hitless" {
			line += fmt.Sprintf("  [%s", c.GetImpact())
			if c.GetEntity() != "" {
				line += ": " + c.GetEntity()
			}
			line += "]"
		}
		fmt.Fprintln(w, line)
	}
	return nil
}

// commit makes the candidate running (Commit) with the message and
// the acknowledged impact classes a gNMI Set carries in SetOptions.
func commit(ctx context.Context, cl miv1.ManagementServiceClient, message string, acknowledge []string, w io.Writer) error {
	resp, err := cl.Commit(ctx, &miv1.CommitRequest{Message: message, AcknowledgeImpact: acknowledge})
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "committed generation %d\n", resp.GetGeneration())
	return nil
}

// discard drops the candidate (Discard).
func discard(ctx context.Context, cl miv1.ManagementServiceClient, w io.Writer) error {
	if _, err := cl.Discard(ctx, &miv1.DiscardRequest{}); err != nil {
		return err
	}
	fmt.Fprintln(w, "candidate discarded")
	return nil
}
