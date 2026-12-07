// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// YANG-push's records (rfc8641 3.5, 3.7, 4.3.2; NC-77, NC-79): a
// datastore subscription's Sink over the shared Stream. A periodic
// subscription's every sample is a push-update whose contents equal a
// retrieval with the same filter (3.7), empty when nothing is selected
// (3.9); an on-change subscription starts with a push-update when
// sync-on-start is set (and nothing when it is not, or when nothing is
// selected, 3.9) and then sends push-change-update, a YANG patch
// (rfc8072 2) from the state the previous record reported: create,
// delete and replace from the diff's three operations, the target an
// rfc8040 3.5.3 data resource identifier, the value the node from the
// fresh view. patch-id counts from 0 and resets on every push-update
// (3.7). Nodes under a counters container never ride an on-change
// record (3.10, ADR 0044 point 3: they are sampled), and the
// excluded-change types are dropped.
type pushSink struct{ sb *sub }

func (k *pushSink) Initial(view *config.Tree) error {
	sb := k.sb
	switch {
	case sb.periodic && sb.anchor.IsZero():
		// rfc8641 4.2: without an anchor-time the initial record's
		// time is the anchor, so there is an initial record.
		return k.pushUpdate(view, false)
	case sb.onChange && sb.syncOnStart:
		return k.pushUpdate(view, true)
	}
	return nil
}

// Sampled is a periodic tick, or an on-change resync (rfc8641 4.4.4).
func (k *pushSink) Sampled(fresh *config.Tree) error { return k.pushUpdate(fresh, false) }

func (k *pushSink) Heartbeat(*config.Tree) error { return nil } // covskip: a datastore subscription sets no heartbeat (rfc8641 has none)

func (k *pushSink) pushUpdate(view *config.Tree, skipEmpty bool) error {
	var contents bytes.Buffer
	view.EncodeXML(&contents, config.Path{}) //nolint:errcheck // the root always exists and a bytes.Buffer never fails
	if skipEmpty && contents.Len() == 0 {
		// 3.9: an on-change push-update with nothing selected is not
		// sent.
		return nil
	}
	sb := k.sb
	sb.mu.Lock()
	sb.patchID = 0
	sb.mu.Unlock()
	body := fmt.Sprintf(`<push-update xmlns="%s"><id>%d</id><datastore-contents>%s</datastore-contents></push-update>`, ypNS, sb.id, contents.String())
	if err := sb.sess.notify(sb.id, "push-update", sb.sess.srv.now(), body); err != nil { // covskip: a write failure ends the session, which ends the stream first
		return err
	}
	sb.counted(true)
	return nil
}

func (k *pushSink) Changed(changes []config.Change, fresh *config.Tree) error {
	sb := k.sb
	sch := fresh.Schema()
	var edits bytes.Buffer
	n := 0
	for _, c := range changes {
		if isCounterPath(c.Path) {
			continue
		}
		op := "replace"
		switch c.Op {
		case config.ChangeCreate:
			op = "create"
		case config.ChangeDelete:
			op = "delete"
		}
		if sb.excluded[op] {
			continue
		}
		n++
		fmt.Fprintf(&edits, "<edit><edit-id>%d</edit-id><operation>%s</operation><target>%s</target>", n, op, escapeText(apiPath(sch, c.Path)))
		if op != "delete" {
			edits.WriteString("<value>")
			fresh.EncodeXML(&edits, c.Path) //nolint:errcheck // the path is in fresh: the diff found it there
			edits.WriteString("</value>")
		}
		edits.WriteString("</edit>")
	}
	if n == 0 {
		return nil
	}
	sb.mu.Lock()
	id := sb.patchID
	sb.patchID++ // wraps at the uint32 maximum, as 3.7 asks
	sb.mu.Unlock()
	body := fmt.Sprintf(`<push-change-update xmlns="%s"><id>%d</id><datastore-changes><yang-patch><patch-id>%d</patch-id>%s</yang-patch></datastore-changes></push-change-update>`,
		ypNS, sb.id, id, edits.String())
	if err := sb.sess.notify(sb.id, "push-change-update", sb.sess.srv.now(), body); err != nil { // covskip: as pushUpdate's
		return err
	}
	sb.counted(true)
	return nil
}

// isCounterPath: a node under a counters container, the convention
// every counter block carries (ADR 0044 point 3).
func isCounterPath(p config.Path) bool {
	for _, el := range p {
		if el.Name == "counters" {
			return true
		}
	}
	return false
}

// apiPath renders a path as rfc8040 3.5.3's data resource identifier:
// /module:node/list=key1,key2/leaf, the module named on the first node
// and wherever it changes, key values in key-statement order and
// percent-encoded.
func apiPath(sch *config.Schema, p config.Path) string {
	var b strings.Builder
	prev := ""
	for i := range p {
		e, err := sch.Resolve(p[:i+1])
		mod := ""
		if err == nil && e != nil {
			mod = sch.ModuleOf(e)
		}
		b.WriteString("/")
		if mod != prev {
			b.WriteString(mod + ":")
			prev = mod
		}
		b.WriteString(p[i].Name)
		if len(p[i].Keys) == 0 {
			continue
		}
		if err != nil || e == nil || e.Key == "" { // covskip: a keyed path element resolves to a keyed list
			continue
		}
		keys := strings.Fields(e.Key)
		b.WriteString("=")
		for j, k := range keys {
			if j > 0 { // covskip: no osvbng module has a two-key list yet
				b.WriteString(",")
			}
			b.WriteString(percentEncode(p[i].Keys[k]))
		}
	}
	return b.String()
}

// percentEncode escapes every character outside rfc3986's unreserved
// set, which covers 3.5.3's reserved characters and the comma.
func percentEncode(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
