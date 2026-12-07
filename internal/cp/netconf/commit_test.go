// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"context"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func contextWithTimeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// rfc6241 8.4 (NC-28 to NC-31; ADR 0061 point 5): a confirmed commit
// reverts on its timeout and stays when confirmed by the issuing
// session; a follow-up resets the timer; a confirming commit may carry
// changes; with persist the confirming commit comes from another
// session with the persist-id and cancel-commit from a third; without
// persist another session's commit is in-use and its cancel refused;
// the issuing session's close reverts; a kill-session reverts; the
// timeout parameter is checked; a bad persist-id is invalid-value;
// cancel with nothing pending is refused.
func TestConfirmedCommit(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	b := r.dial("bob", ssh.Password("bob-s3cret"), true)
	base := hostname(t, r.ds)

	// Timeout reverts (one second, the smallest confirm-timeout).
	a.ok(editCandidate(sysHost("risky")))
	a.ok(`<commit><confirmed/><confirm-timeout>1</confirm-timeout></commit>`)
	if hostname(t, r.ds) != "risky" {
		t.Fatal("confirmed commit not running")
	}
	if e := b.fail(`<commit/>`); e.Tag != "in-use" {
		t.Fatalf("another session's commit while pending: %+v", e)
	}
	if e := b.fail(`<cancel-commit/>`); e.Tag != "operation-failed" {
		t.Fatalf("another session's cancel without persist-id: %+v", e)
	}
	waitFor(t, func() bool { return hostname(t, r.ds) == base })
	// Confirmed by the issuing session, with changes in the confirming
	// commit; a follow-up resets the timer first.
	a.ok(editCandidate(sysHost("kept")))
	a.ok(`<commit><confirmed/></commit>`)
	a.ok(`<commit><confirmed/><confirm-timeout>60</confirm-timeout></commit>`)
	a.ok(editCandidate(sysHost("kept2")))
	a.ok(`<commit><confirmed/></commit>`)
	a.ok(editCandidate(sysHost("kept3")))
	a.ok(`<commit/>`)
	if hostname(t, r.ds) != "kept3" {
		t.Fatalf("confirming commit with changes: %s", hostname(t, r.ds))
	}
	if _, _, pending := r.ds.Pending(); pending {
		t.Fatal("still pending after the confirming commit")
	}
	if e := a.fail(`<cancel-commit/>`); e.Tag != "operation-failed" {
		t.Fatalf("cancel with nothing pending: %+v", e)
	}
	// Confirming without changes.
	a.ok(editCandidate(sysHost("plain")))
	a.ok(`<commit><confirmed/></commit>`)
	a.ok(`<commit/>`)
	if hostname(t, r.ds) != "plain" {
		t.Fatal("confirming commit without changes")
	}
	// cancel-commit by the issuing session.
	a.ok(editCandidate(sysHost("cancelled")))
	a.ok(`<commit><confirmed/></commit>`)
	a.ok(`<cancel-commit/>`)
	if hostname(t, r.ds) != "plain" {
		t.Fatal("cancel-commit did not revert")
	}
	// persist: confirmed from bob with the persist-id, cancelled from a
	// third session; a wrong persist-id is invalid-value.
	a.ok(editCandidate(sysHost("persisted")))
	a.ok(`<commit><confirmed/><persist>tok-1</persist></commit>`)
	if e := b.fail(`<commit><persist-id>wrong</persist-id></commit>`); e.Tag != "invalid-value" {
		t.Fatalf("wrong persist-id: %+v", e)
	}
	b.ok(`<commit><persist-id>tok-1</persist-id><confirmed/></commit>`)
	b.ok(`<commit><persist-id>tok-1</persist-id></commit>`)
	if hostname(t, r.ds) != "persisted" {
		t.Fatal("persist confirm from another session")
	}
	a.ok(editCandidate(sysHost("persisted2")))
	a.ok(`<commit><confirmed/><persist>tok-2</persist></commit>`)
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	if e := c.fail(`<cancel-commit><persist-id>nope</persist-id></cancel-commit>`); e.Tag != "invalid-value" {
		t.Fatalf("cancel with a wrong persist-id: %+v", e)
	}
	c.ok(`<cancel-commit><persist-id>tok-2</persist-id></cancel-commit>`)
	if hostname(t, r.ds) != "persisted" {
		t.Fatal("cancel by persist-id did not revert")
	}
	// A persisted commit survives its session's close; the next
	// session confirms it with changes of its own.
	a.ok(editCandidate(sysHost("survives")))
	a.ok(`<commit><confirmed/><persist>tok-3</persist></commit>`)
	a.ok(`<close-session/>`)
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf session ended"`) >= 1 })
	if hostname(t, r.ds) != "survives" {
		t.Fatal("a persisted commit was reverted by its session's close")
	}
	b.ok(editCandidate(sysHost("survives2")))
	b.ok(`<commit><persist-id>tok-3</persist-id></commit>`)
	if hostname(t, r.ds) != "survives2" {
		t.Fatal("confirming with changes by persist-id")
	}
	// Without persist, the issuing session's close reverts (8.4.1).
	a = r.dial("alice", ssh.Password("alice-s3cret"), true)
	a.ok(editCandidate(sysHost("closes")))
	a.ok(`<commit><confirmed/></commit>`)
	a.ok(`<close-session/>`)
	// The audit line follows the revert by a moment; waiting on the
	// tree alone raced it.
	waitFor(t, func() bool { return r.sink.count("confirmed commit pending, reverted") == 1 })
	if hostname(t, r.ds) != "survives2" {
		t.Fatal("the issuing session's close did not revert")
	}
	// A kill-session of the issuing session reverts (7.9).
	a = r.dial("alice", ssh.Password("alice-s3cret"), true)
	a.ok(editCandidate(sysHost("killed")))
	a.ok(`<commit><confirmed/></commit>`)
	b.ok(`<kill-session><session-id>` + itoa(a.id) + `</session-id></kill-session>`)
	waitFor(t, func() bool { return hostname(t, r.ds) == "survives2" })
	// Parameter checks.
	b.ok(editCandidate(sysHost("params")))
	for _, body := range []string{`<commit><confirmed/><confirm-timeout>0</confirm-timeout></commit>`, `<commit><confirmed/><confirm-timeout>soon</confirm-timeout></commit>`} {
		if e := b.fail(body); e.Tag != "invalid-value" {
			t.Fatalf("%s: %+v", body, e)
		}
	}
	// The lock is refused while another session's confirmed commit is
	// pending, with session-id 0, and granted to the issuing session.
	b.ok(`<commit><confirmed/></commit>`)
	if e := c.fail(`<lock><target><running/></target></lock>`); e.Tag != "lock-denied" || !strings.Contains(e.Info.Inner, "<session-id>0</session-id>") {
		t.Fatalf("lock while pending: %+v", e)
	}
	b.ok(`<lock><target><running/></target></lock>`)
	b.ok(`<commit/>`)
	b.ok(`<unlock><target><running/></target></unlock>`)
	// A follow-up or confirming commit with no candidate and a token
	// that no longer matches.
	if e := b.fail(`<commit><persist-id>stale</persist-id></commit>`); e.Tag != "operation-failed" {
		t.Fatalf("persist-id with nothing pending: %+v", e)
	}
	if e := b.fail(`<commit><persist-id>stale</persist-id><confirmed/></commit>`); e.Tag != "operation-failed" {
		t.Fatalf("follow-up with nothing pending: %+v", e)
	}
}

// ADR 0061 point 6 (ADR 0022, CFG-45): the osvbng commit-options
// capability's acknowledge-impact and message on commit and on
// edit-config to running; a disruptive commit refused with
// impact-unacknowledged and the entities in error-info; an unknown
// class invalid-value; the message on the generation.
func TestCommitOptions(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	a.ok(editCandidate(port("p1", `<config><vlan>105</vlan></config>`)))
	e := a.fail(`<commit/>`)
	if e.Tag != "operation-failed" || e.AppTag != "impact-unacknowledged" || !strings.Contains(e.Info.Inner, "<entity>entity-disruptive /ports/port[name=p1]/config/vlan: circuits on p1</entity>") {
		t.Fatalf("unacknowledged: %+v", e)
	}
	if e := a.fail(`<commit><acknowledge-impact xmlns="` + osvbngNS + `">hitless-ish</acknowledge-impact></commit>`); e.Tag != "invalid-value" {
		t.Fatalf("unknown class: %+v", e)
	}
	a.ok(`<commit><acknowledge-impact xmlns="` + osvbngNS + `">entity-disruptive</acknowledge-impact><message xmlns="` + osvbngNS + `">move p1</message></commit>`)
	hist := r.ds.History()
	last := hist[len(hist)-1]
	if last.Message != "move p1" || last.Principal != "alice" || last.Frontend != "netconf" {
		t.Fatalf("generation: %+v", last)
	}
	if e := a.fail(editRunning(port("p1", `<config><vlan>106</vlan></config>`))); e.AppTag != "impact-unacknowledged" {
		t.Fatalf("running edit unacknowledged: %+v", e)
	}
	a.ok(editRunning(port("p1", `<config><vlan>106</vlan></config>`), `<acknowledge-impact xmlns="`+osvbngNS+`">entity-disruptive</acknowledge-impact><message xmlns="`+osvbngNS+`">direct</message>`))
	hist = r.ds.History()
	if hist[len(hist)-1].Message != "direct" {
		t.Fatalf("running edit message: %+v", hist[len(hist)-1])
	}
	if e := a.fail(editRunning(sysHost("x"), `<acknowledge-impact xmlns="`+osvbngNS+`">nope</acknowledge-impact>`)); e.Tag != "invalid-value" {
		t.Fatalf("running edit unknown class: %+v", e)
	}
}
