// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

const (
	running   = `<source><running/></source>`
	candidate = `<source><candidate/></source>`
	ntOpen    = `<config>`
	ncOp      = ` xmlns:nc="` + baseNS + `"`
)

func sysHost(host string) string {
	return `<system xmlns="` + ntNS + `"><config><hostname>` + host + `</hostname></config></system>`
}

func port(name string, inner string) string {
	return `<ports xmlns="` + ntNS + `"><port><name>` + name + `</name>` + inner + `</port></ports>`
}

func editCandidate(cfg string, params ...string) string {
	return `<edit-config><target><candidate/></target>` + strings.Join(params, "") + `<config` + ncOp + `>` + cfg + `</config></edit-config>`
}

func editRunning(cfg string, params ...string) string {
	return `<edit-config><target><running/></target>` + strings.Join(params, "") + `<config` + ncOp + `>` + cfg + `</config></edit-config>`
}

// rfc6241 7.1 to 7.9, 8.3 (NC-1, NC-3, NC-11 to NC-23, NC-25 to NC-27,
// NC-32 to NC-34, NC-44, NC-54, NC-55): get-config and get with and
// without a filter and with-defaults; edit-config's five operations
// and three default-operations on the candidate and on running with
// data-exists and data-missing; test-option and error-option; the
// private candidate opened by the first use, shared by nothing,
// committed under the user, stale and kept; copy-config and
// delete-config on the two datastores; lock, unlock and lock-denied
// with the holder's session-id, the candidate lock's release
// discarding; close-session and kill-session releasing locks and the
// candidate; pipelined requests answered in order; a dropped connection
// releasing its lock.
func TestOperations(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	b := r.dial("bob", ssh.Password("bob-s3cret"), true)

	// get-config of running, whole and filtered; the candidate equals
	// running until edited; with-defaults.
	whole := a.data(`<get-config>` + running + `</get-config>`)
	if !strings.Contains(whole, "<hostname>bng1</hostname>") || !strings.Contains(whole, "<vlan>200</vlan>") || strings.Contains(whole, "<mtu>") {
		t.Fatalf("running: %s", whole)
	}
	if got := a.data(`<get-config>` + candidate + `</get-config>`); got != whole {
		t.Fatalf("candidate differs from running before any edit:\n%s\n%s", got, whole)
	}
	filtered := a.data(`<get-config>` + running + `<filter type="subtree"><ports xmlns="` + ntNS + `"><port><name>p2</name><config><vlan/></config></port></ports></filter></get-config>`)
	// The entry's key and its config mirror (the OpenConfig pattern)
	// come with the selected leaf (rfc6241 6.3).
	if filtered != `<ports xmlns="`+ntNS+`"><port><name>p2</name><config><name>p2</name><vlan>200</vlan></config></port></ports>` {
		t.Fatalf("filtered: %s", filtered)
	}
	if got := a.data(`<get-config>` + running + `<filter></filter></get-config>`); got != "" {
		t.Fatalf("empty filter: %s", got)
	}
	defaults := a.data(`<get-config>` + running + `<with-defaults xmlns="` + ncwdNS + `">report-all</with-defaults><filter><system xmlns="` + ntNS + `"/></filter></get-config>`)
	if !strings.Contains(defaults, "<mtu>1500</mtu>") {
		t.Fatalf("report-all: %s", defaults)
	}
	if got := a.data(`<get-config>` + running + `<with-defaults xmlns="` + ncwdNS + `">explicit</with-defaults><filter><system xmlns="` + ntNS + `"/></filter></get-config>`); strings.Contains(got, "<mtu>") {
		t.Fatalf("explicit: %s", got)
	}
	if e := a.fail(`<get-config>` + running + `<with-defaults xmlns="` + ncwdNS + `">trim</with-defaults></get-config>`); e.Tag != "invalid-value" {
		t.Fatalf("trim: %+v", e)
	}
	if e := a.fail(`<get-config>` + running + `<filter type="xpath" select="/x"/></get-config>`); e.Tag != "invalid-value" {
		t.Fatalf("xpath: %+v", e)
	}
	if e := a.fail(`<get-config>` + running + `<filter><a>text<b/></a></filter></get-config>`); e.Tag != "bad-element" {
		t.Fatalf("bad filter: %+v", e)
	}
	// get: running plus the state the provider fills and the re-exports.
	got := a.data(`<get><filter><ports xmlns="` + ntNS + `"><port><name>p1</name><state/></port></ports></filter></get>`)
	if !strings.Contains(got, "<up>true</up>") || !strings.Contains(got, "<state><enabled>true</enabled>") && !strings.Contains(got, "<vlan>100</vlan>") {
		t.Fatalf("get state: %s", got)
	}
	if got := a.data(`<get/>`); !strings.Contains(got, "<netconf-state") || !strings.Contains(got, "<yang-library") || !strings.Contains(got, "<hostname>bng1</hostname>") {
		t.Fatalf("get whole: %s", got)
	}
	if got := a.data(`<get><with-defaults xmlns="` + ncwdNS + `">report-all</with-defaults><filter><system xmlns="` + ntNS + `"><config/></system></filter></get>`); !strings.Contains(got, "<mtu>1500</mtu>") {
		t.Fatalf("get report-all: %s", got)
	}
	if e := a.fail(`<get><with-defaults xmlns="` + ncwdNS + `">report-all-tagged</with-defaults></get>`); e.Tag != "invalid-value" {
		t.Fatalf("get tagged: %+v", e)
	}
	if e := a.fail(`<get><filter type="xpath"/></get>`); e.Tag != "invalid-value" {
		t.Fatalf("get xpath: %+v", e)
	}

	// edit-config on the candidate: merge, create, replace, delete,
	// remove; the candidate is alice's alone; bob's own is a copy of
	// running.
	a.ok(editCandidate(sysHost("cand")))
	if got := a.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); !strings.Contains(got, "<hostname>cand</hostname>") {
		t.Fatalf("candidate edit: %s", got)
	}
	if got := b.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); !strings.Contains(got, "<hostname>bng1</hostname>") {
		t.Fatalf("bob sees alice's candidate: %s", got)
	}
	if hostname(t, r.ds) != "bng1" {
		t.Fatal("running changed by a candidate edit")
	}
	a.ok(editCandidate(port("p3", `<config nc:operation="create"><name>p3</name><vlan>300</vlan></config>`)))
	if e := a.fail(editCandidate(port("p3", `<config nc:operation="create"><name>p3</name></config>`))); e.Tag != "data-exists" || e.Type != "application" {
		t.Fatalf("create existing: %+v", e)
	}
	a.ok(editCandidate(port("p3", `<config><tags nc:operation="create">t1</tags></config>`)))
	if e := a.fail(editCandidate(port("p3", `<config><tags nc:operation="create">t1</tags></config>`))); e.Tag != "data-exists" {
		t.Fatalf("create an existing leaf-list value: %+v", e)
	}
	a.ok(editCandidate(port("p3", `<config><tags nc:operation="delete">t1</tags></config>`)))
	if e := a.fail(editCandidate(port("p3", `<config><tags nc:operation="delete">t1</tags></config>`))); e.Tag != "data-missing" {
		t.Fatalf("delete an absent leaf-list value: %+v", e)
	}
	a.ok(editCandidate(port("p3", `<config><tags nc:operation="remove">t1</tags><tags nc:operation="replace">t2</tags></config>`)))
	a.ok(editCandidate(port("p3", `<config nc:operation="replace"><name>p3</name><vlan>301</vlan></config>`)))
	got = a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p3</name></port></ports></filter></get-config>`)
	if !strings.Contains(got, "<vlan>301</vlan>") || strings.Contains(got, "<tags>") {
		t.Fatalf("replace: %s", got)
	}
	if e := a.fail(editCandidate(port("p9", `<config nc:operation="delete"><name>p9</name></config>`))); e.Tag != "data-missing" {
		t.Fatalf("delete under an absent entry under merge: %+v", e)
	}
	a.ok(editCandidate(`<ports xmlns="` + ntNS + `"><port nc:operation="remove"><name>p9</name></port></ports>`))
	a.ok(editCandidate(`<ports xmlns="` + ntNS + `"><port nc:operation="delete"><name>p3</name></port></ports>`))
	// default-operation none: a level the target lacks is data-missing
	// and nothing is created; replace as the default replaces.
	if e := a.fail(editCandidate(port("p9", `<config><vlan>9</vlan></config>`), `<default-operation>none</default-operation>`)); e.Tag != "data-missing" {
		t.Fatalf("none on an absent level: %+v", e)
	}
	a.ok(editCandidate(port("p1", `<config><vlan nc:operation="merge">101</vlan></config>`), `<default-operation>none</default-operation>`))
	a.ok(editCandidate(sysHost("rep"), `<default-operation>replace</default-operation>`))
	got = a.data(`<get-config>` + candidate + `</get-config>`)
	if !strings.Contains(got, "<hostname>rep</hostname>") || !strings.Contains(got, "<vlan>101</vlan>") {
		t.Fatalf("none and replace defaults: %s", got)
	}
	// Decode refusals carry Appendix A's tags and the path.
	for _, c := range []struct {
		cfg string
		tag string
	}{
		{`<nothing xmlns="` + ntNS + `"/>`, "unknown-element"},
		{`<system/>`, "unknown-namespace"},
		{sysHost("x") + sysHost("y"), ""},
		{`<system xmlns="` + ntNS + `"><config><mtu>huge</mtu></config></system>`, "bad-element"},
		{`<system xmlns="` + ntNS + `" foo="bar"/>`, "unknown-attribute"},
		{`<system xmlns="` + ntNS + `" nc:operation="smash"/>`, "bad-attribute"},
		{`<ports xmlns="` + ntNS + `"><port><config><vlan>1</vlan></config></port></ports>`, "missing-element"},
		{`<!DOCTYPE x>` + sysHost("x"), "malformed-message"},
	} {
		e := parseReply(t, a.rpc(editCandidate(c.cfg)))
		if c.tag == "" {
			if len(e.Errors) != 0 {
				t.Errorf("%s refused: %+v", c.cfg, e.Errors)
			}
			continue
		}
		if len(e.Errors) == 0 || e.Errors[0].Tag != c.tag {
			t.Errorf("%s: %+v, want %s", c.cfg, e.Errors, c.tag)
		}
	}
	// Parameter refusals.
	for _, c := range []struct{ body, tag string }{
		{`<edit-config><target><candidate/></target></edit-config>`, "missing-element"},
		{`<edit-config><config/></edit-config>`, "missing-element"},
		{`<edit-config><target><startup/></target><config/></edit-config>`, "invalid-value"},
		{`<edit-config><target><running/><candidate/></target><config/></edit-config>`, "invalid-value"},
		{`<edit-config><target><config/></target><config/></edit-config>`, "invalid-value"},
		{editCandidate("", `<default-operation>smash</default-operation>`), "invalid-value"},
		{editCandidate("", `<test-option>maybe</test-option>`), "invalid-value"},
		{editCandidate("", `<error-option>panic</error-option>`), "invalid-value"},
		{`<get-config><source><config/></source></get-config>`, "invalid-value"},
		{`<nope/>`, "operation-not-supported"},
		{`<get-schema xmlns="` + ncmNS + `"/>`, "missing-element"},
	} {
		if e := a.fail(c.body); e.Tag != c.tag {
			t.Errorf("%s: %+v, want %s", c.body, e, c.tag)
		}
	}
	// test-option: test-only changes nothing, set and test-then-set
	// change the candidate.
	a.ok(editCandidate(sysHost("testonly"), `<test-option>test-only</test-option>`))
	if got := a.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); strings.Contains(got, "testonly") {
		t.Fatalf("test-only changed the candidate: %s", got)
	}
	a.ok(editCandidate(sysHost("set"), `<test-option>set</test-option>`))
	a.ok(editCandidate(sysHost("tts"), `<test-option>test-then-set</test-option>`))
	// error-option: stop-on-error leaves the earlier operation applied,
	// rollback-on-error none, continue-on-error reports every error.
	// A value the type refuses is refused at decode, before any
	// operation applies (test-then-set's typing); the walker's own
	// errors are data-missing and data-exists.
	twoOps := `<ports xmlns="` + ntNS + `"><port><name>p1</name><config><vlan>111</vlan></config></port><port nc:operation="delete"><name>p9</name></port><port><name>p2</name><config nc:operation="create"><name>p2</name></config></port></ports>`
	if e := a.fail(editCandidate(twoOps)); e.Tag != "data-missing" {
		t.Fatalf("stop-on-error: %+v", e)
	}
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></filter></get-config>`); !strings.Contains(got, "<vlan>111</vlan>") {
		t.Fatalf("stop-on-error dropped the earlier operation: %s", got)
	}
	rb := `<ports xmlns="` + ntNS + `"><port><name>p1</name><config><vlan>112</vlan></config></port><port nc:operation="delete"><name>p9</name></port></ports>`
	if e := a.fail(editCandidate(rb, `<error-option>rollback-on-error</error-option>`)); e.Tag != "data-missing" {
		t.Fatalf("rollback-on-error: %+v", e)
	}
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></filter></get-config>`); strings.Contains(got, "<vlan>112</vlan>") {
		t.Fatalf("rollback-on-error applied the earlier operation: %s", got)
	}
	errs := parseReply(t, a.rpc(editCandidate(`<ports xmlns="`+ntNS+`"><port nc:operation="delete"><name>p8</name></port><port nc:operation="delete"><name>p9</name></port><port><name>p1</name><config><vlan>113</vlan></config></port></ports>`, `<error-option>continue-on-error</error-option>`))).Errors
	if len(errs) != 2 {
		t.Fatalf("continue-on-error: %+v", errs)
	}
	if got := a.data(`<get-config>` + candidate + `<filter><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></filter></get-config>`); !strings.Contains(got, "<vlan>113</vlan>") {
		t.Fatalf("continue-on-error skipped the valid operation: %s", got)
	}

	// commit: alice's candidate becomes running under her name through
	// frontend netconf; the vlan change is disruptive and needs its
	// acknowledgement (TestCommitOptions has the detail).
	a.ok(`<discard-changes/>`)
	a.ok(editCandidate(sysHost("committed")))
	a.ok(`<commit/>`)
	if hostname(t, r.ds) != "committed" {
		t.Fatal("commit did not reach running")
	}
	if r.sink.count(`"msg":"committed","principal":"alice","frontend":"netconf"`) != 1 {
		t.Fatalf("audit line: %s", r.sink.text())
	}
	if e := a.fail(`<commit/>`); e.Tag != "operation-failed" {
		t.Fatalf("commit with nothing open: %+v", e)
	}
	// A stale candidate: bob's candidate was opened before alice's
	// commit; his commit is refused and his candidate kept.
	b.ok(editCandidate(sysHost("bob")))
	a.ok(editCandidate(sysHost("alice2")))
	a.ok(`<commit/>`)
	if e := b.fail(`<commit/>`); e.Tag != "operation-failed" || e.AppTag != "candidate-stale" {
		t.Fatalf("stale: %+v", e)
	}
	if got := b.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); !strings.Contains(got, "<hostname>bob</hostname>") {
		t.Fatalf("stale candidate discarded: %s", got)
	}
	b.ok(`<discard-changes/>`)
	if got := b.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); !strings.Contains(got, "<hostname>alice2</hostname>") {
		t.Fatalf("discard did not reset: %s", got)
	}

	// edit-config on running: one generation per rpc (ADR 0061 point
	// 4), every error-option leaving running unchanged, test-only too.
	gen := r.ds.RunningGeneration()
	a.ok(editRunning(sysHost("direct")))
	if hostname(t, r.ds) != "direct" || r.ds.RunningGeneration() != gen+1 {
		t.Fatal("edit-config on running")
	}
	a.ok(editRunning(sysHost("tested"), `<test-option>test-only</test-option>`))
	if hostname(t, r.ds) != "direct" {
		t.Fatal("test-only changed running")
	}
	if e := a.fail(editRunning(`<system xmlns="`+ntNS+`"><config><mtu>1</mtu></config></system>`, `<test-option>test-only</test-option>`)); e.Tag != "bad-element" {
		t.Fatalf("test-only with a bad value: %+v", e)
	}
	for _, opt := range []string{"stop-on-error", "continue-on-error", "rollback-on-error"} {
		if e := a.fail(editRunning(twoOps, `<error-option>`+opt+`</error-option>`)); e.Tag != "data-missing" && e.Tag != "bad-element" {
			t.Fatalf("%s on running: %+v", opt, e)
		}
		if r.ds.RunningGeneration() != gen+1 {
			t.Fatalf("%s changed running", opt)
		}
	}
	// A running edit that fails validation (the port's config name
	// must equal its key is the tree's rule; a mandatory-less schema
	// has little to refuse, so an impact refusal stands in).
	if e := a.fail(editRunning(port("p1", `<config><vlan>102</vlan></config>`))); e.Tag != "operation-failed" || e.AppTag != "impact-unacknowledged" {
		t.Fatalf("disruptive running edit: %+v", e)
	}

	// copy-config and delete-config.
	a.ok(editCandidate(sysHost("dirty")))
	a.ok(`<copy-config><target><candidate/></target><source><running/></source></copy-config>`)
	if got := a.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); strings.Contains(got, "dirty") {
		t.Fatalf("copy running to candidate kept the edit: %s", got)
	}
	a.ok(`<copy-config><target><candidate/></target><source><config>` + sysHost("inline") + `</config></source></copy-config>`)
	if got := a.data(`<get-config>` + candidate + `</get-config>`); !strings.Contains(got, "<hostname>inline</hostname>") || strings.Contains(got, "<ports") {
		t.Fatalf("inline copy to candidate did not replace: %s", got)
	}
	a.ok(`<copy-config><target><running/></target><source><candidate/></source></copy-config>`)
	if hostname(t, r.ds) != "inline" {
		t.Fatal("copy candidate to running")
	}
	a.ok(`<copy-config><target><running/></target><source><config>` + sysHost("inline2") + port("p1", `<config><name>p1</name><vlan>100</vlan></config>`) + `</config></source></copy-config>`)
	if hostname(t, r.ds) != "inline2" {
		t.Fatal("inline copy to running")
	}
	for _, c := range []struct{ body, tag string }{
		{`<copy-config><target><running/></target><source><running/></source></copy-config>`, "invalid-value"},
		{`<copy-config><target><config/></target><source><running/></source></copy-config>`, "invalid-value"},
		{`<copy-config><target><candidate/></target><source><config><nope xmlns="` + ntNS + `"/></config></source></copy-config>`, "unknown-element"},
		{`<copy-config><target><running/></target><source><config><nope xmlns="` + ntNS + `"/></config></source></copy-config>`, "unknown-element"},
		{`<copy-config><target><running/></target><source><config>` + port("p1", `<config><name>p1</name><vlan>107</vlan></config>`) + `</config></source></copy-config>`, "operation-failed"},
		{`<copy-config><target><running/></target><source><config/></source><acknowledge-impact xmlns="` + osvbngNS + `">nope</acknowledge-impact></copy-config>`, "invalid-value"},
		{`<copy-config><source><running/></source></copy-config>`, "missing-element"},
		{`<copy-config><target><candidate/></target></copy-config>`, "missing-element"},
		{`<delete-config><target><running/></target></delete-config>`, "invalid-value"},
		{`<delete-config><target><config/></target></delete-config>`, "invalid-value"},
		{`<lock><target><config/></target></lock>`, "invalid-value"},
		{`<unlock><target><config/></target></unlock>`, "invalid-value"},
	} {
		if e := a.fail(c.body); e.Tag != c.tag {
			t.Errorf("%s: %+v, want %s", c.body, e, c.tag)
		}
	}
	a.ok(`<delete-config><target><candidate/></target></delete-config>`)
	if got := a.data(`<get-config>` + candidate + `</get-config>`); got != "" {
		t.Fatalf("delete-config left: %s", got)
	}
	a.ok(`<discard-changes/>`)

	// Locks (7.5, 7.6): alice holds running, bob is refused with her
	// session-id, bob's commit is in-use, unlock by bob is refused, the
	// holder's edit-config on running passes, unlock releases.
	a.ok(`<lock><target><running/></target></lock>`)
	e := b.fail(`<lock><target><running/></target></lock>`)
	if e.Tag != "lock-denied" || !strings.Contains(e.Info.Inner, "<session-id>"+itoa(a.id)+"</session-id>") {
		t.Fatalf("lock-denied: %+v", e)
	}
	if e := a.fail(`<lock><target><running/></target></lock>`); e.Tag != "lock-denied" {
		t.Fatalf("second lock by the holder: %+v", e)
	}
	b.ok(`<discard-changes/>`)
	b.ok(editCandidate(sysHost("bob-locked")))
	if e := b.fail(`<commit/>`); e.Tag != "in-use" {
		t.Fatalf("commit under another's lock: %+v", e)
	}
	if e := b.fail(editRunning(sysHost("bob-direct"))); e.Tag != "in-use" {
		t.Fatalf("running edit under another's lock: %+v", e)
	}
	if e := b.fail(`<unlock><target><running/></target></unlock>`); e.Tag != "operation-failed" {
		t.Fatalf("unlock by another: %+v", e)
	}
	a.ok(editRunning(sysHost("holder")))
	if hostname(t, r.ds) != "holder" {
		t.Fatal("the holder's edit was refused")
	}
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "gnmi"}, func(*config.Tree) error { return nil }); err == nil {
		t.Fatal("a lockless frontend committed under the lock")
	}
	a.ok(`<unlock><target><running/></target></unlock>`)
	if e := a.fail(`<unlock><target><running/></target></unlock>`); e.Tag != "operation-failed" {
		t.Fatalf("unlock of a free lock: %+v", e)
	}
	b.ok(`<discard-changes/>`)
	// The candidate lock: refused with uncommitted changes, granted
	// clean, refused twice, its release discards.
	a.ok(editCandidate(sysHost("uncommitted")))
	if e := a.fail(`<lock><target><candidate/></target></lock>`); e.Tag != "lock-denied" {
		t.Fatalf("candidate lock with changes: %+v", e)
	}
	a.ok(`<discard-changes/>`)
	if e := a.fail(`<unlock><target><candidate/></target></unlock>`); e.Tag != "operation-failed" {
		t.Fatalf("unlock of an unlocked candidate: %+v", e)
	}
	a.ok(`<lock><target><candidate/></target></lock>`)
	if e := a.fail(`<lock><target><candidate/></target></lock>`); e.Tag != "lock-denied" {
		t.Fatalf("second candidate lock: %+v", e)
	}
	a.ok(editCandidate(sysHost("locked-edit")))
	a.ok(`<unlock><target><candidate/></target></unlock>`)
	if got := a.data(`<get-config>` + candidate + `<filter><system xmlns="` + ntNS + `"/></filter></get-config>`); strings.Contains(got, "locked-edit") {
		t.Fatalf("candidate unlock kept the changes: %s", got)
	}

	// Pipelining (4.5): three requests at once, three replies in order.
	for i := 1; i <= 3; i++ {
		if err := a.fr.write([]byte(`<rpc message-id="p` + itoa(uint32(i)) + `" xmlns="` + baseNS + `"><get-config>` + running + `<filter><system xmlns="` + ntNS + `"/></filter></get-config></rpc>`)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 3; i++ {
		reply, err := a.fr.read()
		if err != nil || !strings.Contains(string(reply), `message-id="p`+itoa(uint32(i))+`"`) {
			t.Fatalf("pipelined reply %d: %s %v", i, reply, err)
		}
	}

	// kill-session (7.9): bob kills alice while she holds the lock and
	// a candidate; both are gone; the own id and an unknown id are
	// invalid-value.
	a.ok(`<lock><target><running/></target></lock>`)
	a.ok(editCandidate(sysHost("doomed")))
	for _, body := range []string{`<kill-session><session-id>` + itoa(b.id) + `</session-id></kill-session>`, `<kill-session><session-id>999</session-id></kill-session>`, `<kill-session><session-id>x</session-id></kill-session>`} {
		if e := b.fail(body); e.Tag != "invalid-value" {
			t.Fatalf("%s: %+v", body, e)
		}
	}
	if e := b.fail(`<kill-session/>`); e.Tag != "missing-element" {
		t.Fatalf("kill-session without an id: %+v", e)
	}
	b.ok(`<kill-session><session-id>` + itoa(a.id) + `</session-id></kill-session>`)
	if holder, _ := r.ds.LockHolder(); holder != "" {
		t.Fatalf("lock survived the kill: %s", holder)
	}
	if _, err := r.ds.Candidate("netconf/" + itoa(a.id)); err == nil {
		t.Fatal("candidate survived the kill")
	}
	if _, err := a.fr.read(); err == nil {
		t.Fatal("the killed session still answers")
	}
	// close-session (7.8, rfc6242 5): ok, then the channel is closed and
	// the lock released; a dropped connection does the same.
	b.ok(`<lock><target><running/></target></lock>`)
	b.ok(`<close-session/>`)
	if _, err := b.fr.read(); err == nil {
		t.Fatal("the closed session still answers")
	}
	waitFor(t, func() bool { h, _ := r.ds.LockHolder(); return h == "" })
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	c.ok(`<lock><target><running/></target></lock>`)
	c.ok(editCandidate(sysHost("dropped")))
	c.close()
	waitFor(t, func() bool { h, _ := r.ds.LockHolder(); return h == "" })
	waitFor(t, func() bool { _, err := r.ds.Candidate("netconf/" + itoa(c.id)); return err != nil })
	// The end line is logged after the lock and the candidate are
	// released, so it is waited for, not read once.
	waitFor(t, func() bool { return r.sink.count(`"msg":"netconf session ended"`) >= 3 })
	// The listener's stop ends every session.
	d := r.dial("alice", ssh.Password("alice-s3cret"), true)
	d.ok(`<lock><target><running/></target></lock>`)
	if err := r.lis.Stop(contextWithTimeout(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if h, _ := r.ds.LockHolder(); h != "" {
		t.Fatal("lock survived the stop")
	}
	if _, err := d.fr.read(); err == nil {
		t.Fatal("a session survived the stop")
	}
}
