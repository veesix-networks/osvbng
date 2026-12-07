// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The publication tests (ADR 0061 point 12; research/netconf.md
// "Addendum", Exit; ledger NC-59, NC-62, NC-63, NC-67, NC-70 to NC-79).

// listener is a client's reader goroutine: every message the server
// sends lands on msgs, so a notification arriving while a reply is
// awaited is kept, not mistaken for the reply (rfc5277 6.1, interleave).
type listener struct {
	msgs  chan string
	mu    sync.Mutex
	notes []string
}

// listen starts reading the client's channel in the background; rpc
// and take then work off the queue.
func (c *client) listen() {
	c.t.Helper()
	l := &listener{msgs: make(chan string, 256)}
	c.l = l
	go func() {
		defer close(l.msgs)
		for {
			msg, err := c.fr.read()
			if err != nil {
				return
			}
			l.msgs <- string(msg)
		}
	}()
}

// take returns the next notification within the timeout, or fails.
func (c *client) take(timeout time.Duration) string {
	c.t.Helper()
	n, ok := c.tryTake(timeout)
	if !ok {
		c.t.Fatalf("session %d: no notification within %s", c.id, timeout)
	}
	return n
}

func (c *client) tryTake(timeout time.Duration) (string, bool) {
	c.t.Helper()
	l := c.l
	l.mu.Lock()
	if len(l.notes) > 0 {
		n := l.notes[0]
		l.notes = l.notes[1:]
		l.mu.Unlock()
		return n, true
	}
	l.mu.Unlock()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-l.msgs:
			if !ok {
				return "", false
			}
			if strings.HasPrefix(msg, "<notification") {
				return msg, true
			}
			c.t.Fatalf("a reply nobody asked for: %s", msg)
		case <-deadline:
			return "", false
		}
	}
}

// reply reads the next rpc-reply off the queue, keeping notifications.
func (c *client) reply() string {
	c.t.Helper()
	for {
		select {
		case msg, ok := <-c.l.msgs:
			if !ok {
				c.t.Fatal("the session ended before the reply")
			}
			if strings.HasPrefix(msg, "<notification") {
				c.l.mu.Lock()
				c.l.notes = append(c.l.notes, msg)
				c.l.mu.Unlock()
				continue
			}
			return msg
		case <-time.After(10 * time.Second):
			c.t.Fatal("no reply within 10s")
		}
	}
}

// noNotification asserts silence for the duration.
func (c *client) noNotification(d time.Duration) {
	c.t.Helper()
	if n, ok := c.tryTake(d); ok {
		c.t.Fatalf("session %d: unexpected notification %s", c.id, n)
	}
}

func (r *rig) listening(user, password string) *client {
	r.t.Helper()
	c := r.dial(user, ssh.Password(password), true)
	c.listen()
	return c
}

// gnmiCommit plays another frontend's commit: a transaction with no
// lock owner under a principal, as gNMI's Set and the CLI do.
func (r *rig) gnmiCommit(t *testing.T, host string) {
	t.Helper()
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "op", Frontend: "gnmi"}, func(tree *config.Tree) error {
		return tree.SetLexical(config.MustParsePath("/system/config/hostname"), host)
	}); err != nil {
		t.Fatal(err)
	}
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in\n%s", w, got)
		}
	}
}

func mustNotContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if strings.Contains(got, w) {
			t.Fatalf("unexpected %q in\n%s", w, got)
		}
	}
}

const (
	createSub    = `<create-subscription xmlns="` + notifNS + `"/>`
	establishSub = `<establish-subscription xmlns="` + snNS + `">%s</establish-subscription>`
	modifySub    = `<modify-subscription xmlns="` + snNS + `">%s</modify-subscription>`
	ypPrefix     = ` xmlns:yp="` + ypNS + `" xmlns:ds="` + dsNS + `"`
)

// establish sends an establish-subscription and returns the id.
func (c *client) establish(body string) uint32 {
	c.t.Helper()
	p := parseReply(c.t, c.rpc(fmt.Sprintf(establishSub, body)))
	if len(p.Errors) > 0 {
		c.t.Fatalf("establish-subscription %s refused: %+v", body, p.Errors[0])
	}
	var id uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(innerText(c.last, "id")), "%d", &id); err != nil {
		c.t.Fatalf("establish-subscription reply without an id: %s", c.last)
	}
	return id
}

// innerText is the text of the first element with the local name.
func innerText(doc, name string) string {
	i := strings.Index(doc, "<"+name)
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(doc[i:], '>')
	if j < 0 {
		return ""
	}
	rest := doc[i+j+1:]
	k := strings.Index(rest, "</"+name+">")
	if k < 0 {
		return ""
	}
	return rest[:k]
}

// rfc5277 2.1.1, 6.5, rfc6470 2.2 (NC-62, NC-67, NC-70 to NC-73): the
// hello's two capabilities, the stream list, create-subscription with
// its refusals, netconf-config-change for a NETCONF and for another
// frontend's commit with the edits and the frontend, session-start and
// -end, the confirmed-commit events, a filter, and a get on the
// subscribed session.
func TestCreateSubscriptionAndBaseEvents(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")
	for _, want := range []string{notificationCap, interleaveCap, snNS + "?module=ietf-subscribed-notifications&revision=2019-09-09&features=encode-xml,subtree&deviations=osvbng-netconf",
		ypNS + "?module=ietf-yang-push&revision=2019-09-09&features=on-change&deviations=osvbng-netconf", ncnNS + "?module=ietf-netconf-notifications&revision=2012-02-06"} {
		found := false
		for _, c := range a.caps {
			if c == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("hello lacks %s: %v", want, a.caps)
		}
	}
	mustContain(t, a.data(`<get><filter type="subtree"><streams xmlns="`+snNS+`"/></filter></get>`), `<stream><name>NETCONF</name><description>`)
	// rfc5277 3.2.5.1: the same stream in the older tree.
	mustContain(t, a.data(`<get><filter type="subtree"><netconf xmlns="urn:ietf:params:xml:ns:netmod:notification"><streams/></netconf></filter></get>`),
		`<netconf xmlns="urn:ietf:params:xml:ns:netmod:notification"><streams><stream><name>NETCONF</name><description>`, `<replaySupport>false</replaySupport></stream>`)

	// Refusals (2.1.1, 6.5).
	if e := a.fail(`<create-subscription xmlns="` + notifNS + `"><stream>SNMP</stream></create-subscription>`); e.Tag != "bad-element" {
		t.Fatalf("unknown stream: %+v", e)
	}
	if e := a.fail(`<create-subscription xmlns="` + notifNS + `"><startTime>2026-01-01T00:00:00Z</startTime></create-subscription>`); e.Tag != "operation-failed" {
		t.Fatalf("replay: %+v", e)
	}
	if e := a.fail(`<create-subscription xmlns="` + notifNS + `"><stopTime>2026-01-01T00:00:00Z</stopTime></create-subscription>`); e.Tag != "missing-element" || !strings.Contains(e.Info.Inner, "startTime") {
		t.Fatalf("stopTime alone: %+v", e)
	}
	if e := a.fail(`<create-subscription xmlns="` + notifNS + `"><filter type="xpath" select="/x"/></create-subscription>`); e.Tag != "invalid-value" {
		t.Fatalf("xpath filter: %+v", e)
	}
	a.ok(createSub)
	if e := a.fail(createSub); e.Tag != "operation-failed" {
		t.Fatalf("second create-subscription: %+v", e)
	}

	// A NETCONF commit: changed-by names bob's session, the edit is the
	// leaf replaced, the frontend rides the augment.
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("fromb") + `</config></edit-config>`)
	n := a.take(5 * time.Second)
	mustContain(t, n, `<eventTime>`, `<netconf-config-change xmlns="`+ncnNS+`">`, `<changed-by><username>bob</username><session-id>`+itoa(b.id)+`</session-id><source-host>127.0.0.1</source-host><frontend xmlns="`+osvbngNS+`">netconf</frontend></changed-by>`,
		`<datastore>running</datastore>`, `<edit><target xmlns:nt="`+ntNS+`">/nt:system/nt:config/nt:hostname</target><operation>replace</operation></edit>`)
	// Another frontend's commit: session-id 0, the principal, its name.
	r.gnmiCommit(t, "fromgnmi")
	n = a.take(5 * time.Second)
	mustContain(t, n, `<changed-by><username>op</username><session-id>0</session-id><frontend xmlns="`+osvbngNS+`">gnmi</frontend></changed-by>`)
	// A list entry deleted is one edit at the entry with its key.
	b.ok(`<edit-config><target><running/></target><config><ports xmlns="` + ntNS + `"><port xmlns:nc="` + baseNS + `" nc:operation="delete"><name>p2</name></port></ports></config></edit-config>`)
	mustContain(t, a.take(5*time.Second), `<target xmlns:nt="`+ntNS+`">/nt:ports/nt:port[nt:name='p2']</target><operation>delete</operation>`)
	// The subscribed session still serves operations (:interleave).
	mustContain(t, a.data(`<get-config><source><running/></source><filter type="subtree">`+sysFilter+`</filter></get-config>`), "fromgnmi")

	// Sessions: start, a close, a kill.
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	mustContain(t, a.take(5*time.Second), `<netconf-session-start xmlns="`+ncnNS+`"><username>alice</username><session-id>`+itoa(c.id)+`</session-id><source-host>127.0.0.1</source-host></netconf-session-start>`)
	c.ok(`<close-session/>`)
	mustContain(t, a.take(5*time.Second), `<netconf-session-end xmlns="`+ncnNS+`"><username>alice</username><session-id>`+itoa(c.id)+`</session-id><source-host>127.0.0.1</source-host><termination-reason>closed</termination-reason></netconf-session-end>`)
	d := r.dial("bob", ssh.Password("bob-s3cret"), true)
	a.take(5 * time.Second) // d's start
	b.ok(fmt.Sprintf(`<kill-session><session-id>%d</session-id></kill-session>`, d.id))
	mustContain(t, a.take(5*time.Second), `<session-id>`+itoa(d.id)+`</session-id><source-host>127.0.0.1</source-host><killed-by>`+itoa(b.id)+`</killed-by><termination-reason>killed</termination-reason>`)
	e := r.dial("bob", ssh.Password("bob-s3cret"), true)
	a.take(5 * time.Second) // e's start
	e.close()
	mustContain(t, a.take(5*time.Second), `<session-id>`+itoa(e.id)+`</session-id><source-host>127.0.0.1</source-host><termination-reason>dropped</termination-reason>`)

	// The confirmed commit: start with its timeout, extend, complete;
	// then start and cancel; the config-change of each commit rides
	// beside them.
	b.ok(editCandidate(sysHost("risky")))
	b.ok(`<commit><confirmed/><confirm-timeout>30</confirm-timeout></commit>`)
	got := a.take(5*time.Second) + a.take(5*time.Second)
	mustContain(t, got, `<netconf-confirmed-commit xmlns="`+ncnNS+`"><username>bob</username><session-id>`+itoa(b.id)+`</session-id><source-host>127.0.0.1</source-host><confirm-event>start</confirm-event><timeout>30</timeout></netconf-confirmed-commit>`, `netconf-config-change`)
	// A follow-up and a confirming commit with no candidate open are
	// the datastore's SetTimeout and Confirm: one event each, no
	// generation.
	b.ok(`<commit><confirmed/><confirm-timeout>40</confirm-timeout></commit>`)
	mustContain(t, a.take(5*time.Second), `<confirm-event>extend</confirm-event><timeout>40</timeout>`)
	b.ok(`<commit/>`)
	mustContain(t, a.take(5*time.Second), `<confirm-event>complete</confirm-event></netconf-confirmed-commit>`)
	b.ok(editCandidate(sysHost("risky2")))
	b.ok(`<commit><confirmed/></commit>`)
	a.take(5 * time.Second)
	a.take(5 * time.Second)
	b.ok(`<cancel-commit/>`)
	got = a.take(5*time.Second) + a.take(5*time.Second)
	mustContain(t, got, `<confirm-event>cancel</confirm-event>`, `<frontend xmlns="`+osvbngNS+`">datastore</frontend>`, `<changed-by><server/>`)

	// A filter: only the session events reach f, and a config-change is
	// excluded.
	f := r.listening("alice", "alice-s3cret")
	a.take(5 * time.Second)
	f.ok(`<create-subscription xmlns="` + notifNS + `"><filter type="subtree"><netconf-session-start xmlns="` + ncnNS + `"/><netconf-session-end xmlns="` + ncnNS + `"><termination-reason>closed</termination-reason></netconf-session-end></filter></create-subscription>`)
	r.gnmiCommit(t, "filtered")
	a.take(5 * time.Second)
	f.noNotification(300 * time.Millisecond)
	g := r.dial("alice", ssh.Password("alice-s3cret"), true)
	mustContain(t, f.take(5*time.Second), "netconf-session-start")
	g.close()
	f.noNotification(300 * time.Millisecond)
	a.take(5 * time.Second)
	a.take(5 * time.Second)
	if n := r.sink.count(`"msg":"netconf notification"`); n < 10 {
		t.Fatalf("audit lines for the notifications: %d", n)
	}
}

const sysFilter = `<system xmlns="` + ntNS + `"/>`

// rfc8639 2.4.2 to 2.4.6, 2.7.3, rfc8640 7, rfc8641 Appendix A (NC-74
// to NC-76, NC-78): establish for a stream and a datastore, the ids,
// the refusals with their app-tags and hints, modify, delete, kill from
// another session with subscription-terminated, resync's refusals.
func TestEstablishModifyDeleteKill(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")

	refusals := []struct {
		body, tag, appTag, info string
	}{
		{``, "missing-element", "", ""},
		{`<stream>SNMP</stream>`, "invalid-value", "", ""},
		{`<stream>NETCONF</stream><encoding>encode-json</encoding>`, "invalid-value", "ietf-subscribed-notifications:encoding-unsupported", ""},
		{`<stream>NETCONF</stream><dscp>10</dscp>`, "unknown-element", "", "dscp"},
		{`<stream>NETCONF</stream><stream-filter-name>f1</stream-filter-name>`, "invalid-value", "ietf-subscribed-notifications:filter-unsupported", "referenced"},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:selection-filter-ref` + ypPrefix + `>f1</yp:selection-filter-ref><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "invalid-value", "ietf-subscribed-notifications:filter-unsupported", "referenced"},
		{`<stream>NETCONF</stream><replay-start-time>2026-01-01T00:00:00Z</replay-start-time>`, "unknown-element", "", "replay-start-time"},
		{`<stream>NETCONF</stream><stop-time>2020-01-01T00:00:00Z</stop-time>`, "invalid-value", "", ""},
		{`<stream>NETCONF</stream><yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "bad-element", "", ""},
		{`<yp:datastore` + ypPrefix + `>ds:candidate</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "invalid-value", "ietf-yang-push:datastore-not-subscribable", ""},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore>`, "missing-element", "", "periodic"},
		{`<yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "missing-element", "", "datastore"},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>1</yp:period></yp:periodic>`, "invalid-value", "ietf-yang-push:period-unsupported", `<establish-subscription-datastore-error-info xmlns="` + ypNS + `"><period-hint>5</period-hint>`},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-xpath-filter` + ypPrefix + `>/x</yp:datastore-xpath-filter><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "unknown-element", "", "datastore-xpath-filter"},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `><system xmlns="` + ntNS + `">text<config/></system></yp:datastore-subtree-filter><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`, "invalid-value", "ietf-subscribed-notifications:filter-unsupported", "filter-failure-hint"},
		{`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:on-change` + ypPrefix + `><yp:excluded-change>rename</yp:excluded-change></yp:on-change>`, "bad-element", "", ""},
	}
	for _, c := range refusals {
		e := a.fail(fmt.Sprintf(establishSub, c.body))
		if c.appTag != "" && e.Type != "application" {
			// rfc8640 7: an rfc8639 or rfc8641 error is application.
			t.Fatalf("%s: error-type %s", c.body, e.Type)
		}
		if e.Tag != c.tag || e.AppTag != c.appTag || !strings.Contains(e.Info.Inner+e.Message, c.info) {
			t.Fatalf("%s: %+v, want %s %s %s", c.body, e, c.tag, c.appTag, c.info)
		}
	}

	// Two stream subscriptions on a, one on b: distinct ids, each
	// session's own.
	id1 := a.establish(`<stream>NETCONF</stream>`)
	id2 := a.establish(`<stream>NETCONF</stream><stream-subtree-filter><netconf-session-start xmlns="` + ncnNS + `"/></stream-subtree-filter>`)
	id3 := b.establish(`<stream>NETCONF</stream>`)
	if id1 == 0 || id2 != id1+1 || id3 != id2+1 {
		t.Fatalf("ids %d %d %d", id1, id2, id3)
	}
	r.gnmiCommit(t, "one")
	mustContain(t, a.take(5*time.Second), "netconf-config-change")
	a.noNotification(200 * time.Millisecond) // id2 filters it out
	mustContain(t, b.take(5*time.Second), "netconf-config-change")
	// modify: id2 takes every record; another session's id and an
	// unknown id are no-such-subscription; the kind is kept.
	if e := b.fail(fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><stream>NETCONF</stream>`, id2))); e.Tag != "invalid-value" || e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("modify of another session's subscription: %+v", e)
	}
	if e := a.fail(fmt.Sprintf(modifySub, `<id>999</id><stream>NETCONF</stream>`)); e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("modify of an unknown id: %+v", e)
	}
	if e := a.fail(fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><yp:datastore`+ypPrefix+`>ds:running</yp:datastore><yp:periodic`+ypPrefix+`><yp:period>10</yp:period></yp:periodic>`, id2))); e.Tag != "bad-element" {
		t.Fatalf("modify changing the target kind: %+v", e)
	}
	a.ok(fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><stream-subtree-filter><netconf-config-change xmlns="%s"/></stream-subtree-filter>`, id2, ncnNS)))
	r.gnmiCommit(t, "two")
	got := a.take(5*time.Second) + a.take(5*time.Second)
	if strings.Count(got, "<netconf-config-change ") != 2 {
		t.Fatalf("after modify both subscriptions deliver: %s", got)
	}
	b.take(5 * time.Second)
	// delete: id1 is gone, b cannot delete a's, an unknown id fails.
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id1))
	if e := b.fail(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id2)); e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("delete of another session's subscription: %+v", e)
	}
	if e := a.fail(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id1)); e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("delete twice: %+v", e)
	}
	r.gnmiCommit(t, "three")
	mustContain(t, a.take(5*time.Second), "netconf-config-change")
	a.noNotification(200 * time.Millisecond)
	b.take(5 * time.Second)
	// kill from b: a hears subscription-terminated and nothing more.
	b.ok(fmt.Sprintf(`<kill-subscription xmlns="%s"><id>%d</id></kill-subscription>`, snNS, id2))
	mustContain(t, a.take(5*time.Second), `<subscription-terminated xmlns="`+snNS+`"><id>`+itoa(id2)+`</id><reason>no-such-subscription</reason></subscription-terminated>`)
	if e := b.fail(fmt.Sprintf(`<kill-subscription xmlns="%s"><id>%d</id></kill-subscription>`, snNS, id2)); e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("kill twice: %+v", e)
	}
	r.gnmiCommit(t, "four")
	a.noNotification(200 * time.Millisecond)
	b.take(5 * time.Second)
	// resync: a stream subscription and an unknown id are not resynced;
	// a periodic one is on-change-sync-unsupported.
	if e := b.fail(fmt.Sprintf(`<resync-subscription xmlns="%s"><id>%d</id></resync-subscription>`, ypNS, id3)); e.AppTag != "ietf-yang-push:no-such-subscription-resync" {
		t.Fatalf("resync of a stream subscription: %+v", e)
	}
	id4 := b.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>100</yp:period></yp:periodic>`)
	b.take(5 * time.Second) // the initial push-update
	if e := b.fail(fmt.Sprintf(`<resync-subscription xmlns="%s"><id>%d</id></resync-subscription>`, ypNS, id4)); e.Tag != "operation-not-supported" || e.AppTag != "ietf-yang-push:on-change-sync-unsupported" {
		t.Fatalf("resync of a periodic subscription: %+v", e)
	}
	// A stop-time ends a subscription on its own.
	id5 := a.establish(`<stream>NETCONF</stream><stop-time>` + time.Now().Add(300*time.Millisecond).UTC().Format(time.RFC3339Nano) + `</stop-time>`)
	waitFor(t, func() bool { return r.srv.subByID(id5) == nil })
	a.noNotification(100 * time.Millisecond)
}

// rfc8639 2.4.3 (NC-78): a modify's terms are in force when its ok is
// returned, before the post-reply hook restarts the goroutine, so a
// record published while the ok is in flight is matched on the new
// filter; and nothing is sent on the old terms in between. The hook is
// held back here to stand in the window the session loop opens between
// the reply's write and after(), which a loaded runner widened enough
// to lose a netconf-config-change (vbng #454).
func TestModifyTermsPrecedeReply(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	id := a.establish(`<stream>NETCONF</stream><stream-subtree-filter><netconf-session-start xmlns="` + ncnNS + `"/></stream-subtree-filter>`)
	// The establish's hook runs on the session loop after its reply; a
	// further round trip orders this goroutine after it, as the loop
	// itself is when it serves the modify.
	if e := a.fail(fmt.Sprintf(modifySub, `<id>999</id><stream>NETCONF</stream>`)); e.AppTag != "ietf-subscribed-notifications:no-such-subscription" {
		t.Fatalf("modify of an unknown id: %+v", e)
	}
	sess := r.srv.session(a.id)
	sb := sess.own(id)
	change := elt(ncnNS, "netconf-config-change")
	if sb.accepts(change) {
		t.Fatal("the session-start filter accepts a config change")
	}
	req, perr := parseRPC([]byte(`<rpc message-id="7" xmlns="` + baseNS + `">` + fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><stream-subtree-filter><netconf-config-change xmlns="%s"/></stream-subtree-filter>`, id, ncnNS)) + `</rpc>`))
	if perr != nil {
		t.Fatal(perr)
	}
	body, e, after := sess.modifySubscription(req.op)
	if e != nil || body != "<ok/>" || after == nil {
		t.Fatalf("modify: %s %+v", body, e)
	}
	if !sb.accepts(change) {
		t.Fatal("the new filter is not in force when the ok is returned (rfc8639 2.4.3)")
	}
	r.srv.publish(record{event: "netconf-config-change", at: r.srv.now(), body: change.String(), rec: change})
	a.noNotification(100 * time.Millisecond)
	after()
	mustContain(t, a.take(5*time.Second), "netconf-config-change")
}

// rfc8641 3.7, 3.9, 4.2 (NC-59, NC-77, NC-79): a periodic subscription
// pushes the filtered datastore at its period, running against
// operational, an initial record without an anchor and none with one,
// an empty push-update when nothing is selected.
func TestPeriodicPush(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	id := a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `>` + sysFilter + `</yp:datastore-subtree-filter><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`)
	first := a.take(5 * time.Second)
	mustContain(t, first, `<push-update xmlns="`+ypNS+`"><id>`+itoa(id)+`</id><datastore-contents><system xmlns="`+ntNS+`"><config><hostname>bng1</hostname>`)
	mustNotContain(t, first, "<ports", "<state>")
	second := a.take(5 * time.Second)
	mustContain(t, second, "<push-update")
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))
	a.noNotification(250 * time.Millisecond)

	// Operational carries the state leaves; an anchor-time means no
	// initial record, the first tick comes at the anchor's multiple.
	anchor := time.Now().Add(-300 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	id = a.establish(`<yp:datastore` + ypPrefix + `>ds:operational</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `><ports xmlns="` + ntNS + `"><port><name>p1</name></port></ports></yp:datastore-subtree-filter><yp:periodic` + ypPrefix + `><yp:period>100</yp:period><yp:anchor-time>` + anchor + `</yp:anchor-time></yp:periodic>`)
	a.noNotification(300 * time.Millisecond) // the next multiple of the period is 700 ms away
	got := a.take(5 * time.Second)
	mustContain(t, got, `<ports xmlns="`+ntNS+`"><port><name>p1</name><config><name>p1</name>`, `<state>`, `<up>true</up>`)
	mustNotContain(t, got, "<name>p2</name>")
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))

	// Nothing selected: the push-update is sent empty (3.9).
	id = a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `><ports xmlns="` + ntNS + `"><port><name>zz</name></port></ports></yp:datastore-subtree-filter><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`)
	mustContain(t, a.take(5*time.Second), `<id>`+itoa(id)+`</id><datastore-contents></datastore-contents>`)
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))

	// modify changes the period and the filter; the stream restarts on
	// the new terms with an initial record.
	id = a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `>` + sysFilter + `</yp:datastore-subtree-filter><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`)
	a.take(5 * time.Second)
	a.ok(fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><yp:datastore-subtree-filter`+ypPrefix+`><ports xmlns="%s"/></yp:datastore-subtree-filter><yp:periodic`+ypPrefix+`><yp:period>500</yp:period></yp:periodic>`, id, ntNS)))
	var sawPorts bool
	for i := 0; i < 3 && !sawPorts; i++ {
		sawPorts = strings.Contains(a.take(5*time.Second), "<ports")
	}
	if !sawPorts {
		t.Fatal("the modified subscription never pushed the new filter's selection")
	}
	a.noNotification(300 * time.Millisecond)
	mustContain(t, a.data(`<get><filter type="subtree"><subscriptions xmlns="`+snNS+`"/></filter></get>`),
		`<subscription><id>`+itoa(id)+`</id>`, `<periodic xmlns="`+ypNS+`"><period>500</period></periodic>`, `<receiver><name>session-`+itoa(a.id)+`</name>`, `<state>active</state>`)
}

// rfc8641 3.3, 3.5, 3.7, 4.4.4 (NC-77, NC-78): on-change pushes, the
// patch with create, replace and delete, patch-id counting and the
// reset on a resync and on a push-update, sync-on-start, the excluded
// changes, dampening.
func TestOnChangePush(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")
	id := a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:on-change` + ypPrefix + `/>`)
	mustContain(t, a.take(5*time.Second), `<push-update xmlns="`+ypNS+`"><id>`+itoa(id)+`</id><datastore-contents><ports`)
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("changed") + `</config></edit-config>`)
	mustContain(t, a.take(5*time.Second), `<push-change-update xmlns="`+ypNS+`"><id>`+itoa(id)+`</id><datastore-changes><yang-patch><patch-id>0</patch-id>`,
		`<edit><edit-id>1</edit-id><operation>replace</operation><target>/nt:system/config/hostname</target><value><hostname xmlns="`+ntNS+`">changed</hostname></value></edit>`)
	b.ok(`<edit-config><target><running/></target><config><ports xmlns="` + ntNS + `"><port xmlns:nc="` + baseNS + `" nc:operation="delete"><name>p2</name></port><port><name>p3</name><config><name>p3</name><vlan>300</vlan></config></port></ports></config></edit-config>`)
	got := a.take(5 * time.Second)
	mustContain(t, got, `<patch-id>1</patch-id>`, `<operation>delete</operation><target>/nt:ports/port=p2</target></edit>`,
		`<operation>create</operation><target>/nt:ports/port=p3</target><value><port xmlns="`+ntNS+`"><name>p3</name><config><name>p3</name><vlan>300</vlan></config></port></value></edit>`)
	// resync: a push-update and the counter back to 0.
	a.ok(fmt.Sprintf(`<resync-subscription xmlns="%s"><id>%d</id></resync-subscription>`, ypNS, id))
	mustContain(t, a.take(5*time.Second), `<push-update xmlns="`+ypNS+`"><id>`+itoa(id)+`</id>`, "<name>p3</name>")
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("again") + `</config></edit-config>`)
	mustContain(t, a.take(5*time.Second), `<patch-id>0</patch-id>`)
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))

	// sync-on-start false: no push-update; excluded-change replace:
	// a value change is nothing, a create still comes.
	id = a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:on-change` + ypPrefix + `><yp:sync-on-start>false</yp:sync-on-start><yp:excluded-change>replace</yp:excluded-change></yp:on-change>`)
	a.noNotification(200 * time.Millisecond)
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("quiet") + `</config></edit-config>`)
	a.noNotification(300 * time.Millisecond)
	b.ok(`<edit-config><target><running/></target><config><system xmlns="` + ntNS + `"><config><dns>a.b</dns></config></system></config></edit-config>`)
	mustContain(t, a.take(5*time.Second), `<operation>create</operation><target>/nt:system/config/dns</target><value><dns xmlns="`+ntNS+`">a.b</dns></value>`)
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))

	// Dampening: two commits inside the period are one record with the
	// last value; the first after the view is immediate.
	id = a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `>` + sysFilter + `</yp:datastore-subtree-filter><yp:on-change` + ypPrefix + `><yp:dampening-period>50</yp:dampening-period><yp:sync-on-start>false</yp:sync-on-start></yp:on-change>`)
	a.noNotification(100 * time.Millisecond)
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("d1") + `</config></edit-config>`)
	mustContain(t, a.take(5*time.Second), `>d1</hostname>`)
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("d2") + `</config></edit-config>`)
	b.ok(`<edit-config><target><running/></target><config>` + sysHost("d3") + `</config></edit-config>`)
	got = a.take(5 * time.Second)
	mustContain(t, got, `>d3</hostname>`)
	mustNotContain(t, got, `>d2</hostname>`)
	a.noNotification(600 * time.Millisecond)
	mustContain(t, a.data(`<get><filter type="subtree"><subscriptions xmlns="`+snNS+`"/></filter></get>`),
		`<on-change xmlns="`+ypNS+`"><dampening-period>50</dampening-period><sync-on-start>false</sync-on-start></on-change>`, `<sent-event-records>2</sent-event-records>`)
	if isCounterPath(config.MustParsePath("/ports/port[name=a]/counters/pkts")) != true || isCounterPath(config.MustParsePath("/ports/port[name=a]/config/vlan")) {
		t.Fatal("the counters convention")
	}
	if got := apiPath(r.ds.Schema(), config.MustParsePath("/ports/port[name=a,b]/config/vlan")); got != "/nt:ports/port=a%2Cb/config/vlan" {
		t.Fatalf("api path: %s", got)
	}
}

// rfc8640 3 (NC-63): one session never carries both kinds; the other
// kind's RPC is operation-not-supported while a subscription of the
// first lives, and either is taken again when none is left.
func TestOneKindPerSession(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")
	a.ok(createSub)
	if e := a.fail(fmt.Sprintf(establishSub, `<stream>NETCONF</stream>`)); e.Tag != "operation-not-supported" {
		t.Fatalf("establish on an rfc5277 session: %+v", e)
	}
	id := b.establish(`<stream>NETCONF</stream>`)
	if e := b.fail(createSub); e.Tag != "operation-not-supported" {
		t.Fatalf("create-subscription on an rfc8639 session: %+v", e)
	}
	b.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))
	b.ok(createSub)
}

// rfc5277 2.3, 3.5, rfc8640 5 (NC-63, NC-70): a subscription ends with
// its session, by close-session, kill-session, the connection's loss
// and the server's stop; nothing of it survives in the server's table
// or in /subscriptions.
func TestSubscriptionDiesWithSession(t *testing.T) {
	r := newRig(t)
	periodic := `<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`
	live := func() int { return len(r.srv.subList()) }
	a := r.listening("alice", "alice-s3cret")
	id := a.establish(periodic)
	a.take(5 * time.Second)
	a.ok(`<close-session/>`)
	waitFor(t, func() bool { return live() == 0 })

	b := r.listening("bob", "bob-s3cret")
	c := r.listening("alice", "alice-s3cret")
	b.establish(periodic)
	b.take(5 * time.Second)
	c.ok(fmt.Sprintf(`<kill-session><session-id>%d</session-id></kill-session>`, b.id))
	waitFor(t, func() bool { return live() == 0 })

	c.establish(periodic)
	c.take(5 * time.Second)
	c.close()
	waitFor(t, func() bool { return live() == 0 })

	d := r.listening("bob", "bob-s3cret")
	d.establish(periodic)
	d.take(5 * time.Second)
	e := r.listening("alice", "alice-s3cret")
	mustContain(t, e.data(`<get><filter type="subtree"><subscriptions xmlns="`+snNS+`"/></filter></get>`), `<receiver><name>session-`+itoa(d.id)+`</name>`)
	r.srv.closeAll("test")
	waitFor(t, func() bool { return live() == 0 })
	if id == 0 {
		t.Fatal("no id")
	}
	// The events of an ended session reached nobody and nothing hangs:
	// the sessions table is empty too.
	waitFor(t, func() bool { return len(r.srv.sessionList()) == 0 })
}

// rfc6241 6, rfc5277 3.6 (NC-70): the subtree matcher over event
// records.
func TestStreamFilterMatch(t *testing.T) {
	filter := func(body string) []*elem {
		req, perr := parseRPC([]byte(`<rpc message-id="1" xmlns="` + baseNS + `"><create-subscription xmlns="` + notifNS + `"><filter type="subtree">` + body + `</filter></create-subscription></rpc>`))
		if perr != nil {
			t.Fatal(perr)
		}
		return req.op.child("filter").children
	}
	start := elt(ncnNS, "netconf-session-start", leaf(ncnNS, "username", "alice"), leaf(ncnNS, "session-id", "3"))
	end := elt(ncnNS, "netconf-session-end", leaf(ncnNS, "username", "bob"), leaf(ncnNS, "session-id", "4"), leaf(ncnNS, "termination-reason", "killed"))
	change := elt(ncnNS, "netconf-config-change", elt(ncnNS, "changed-by", leaf(ncnNS, "username", "op"), leaf(ncnNS, "session-id", "0")),
		elt(ncnNS, "edit", leaf(ncnNS, "target", "/a"), leaf(ncnNS, "operation", "create")), elt(ncnNS, "edit", leaf(ncnNS, "target", "/b"), leaf(ncnNS, "operation", "delete")))
	cases := []struct {
		name   string
		filter string
		rec    *node
		want   bool
	}{
		{"selection node", `<netconf-session-start xmlns="` + ncnNS + `"/>`, start, true},
		{"selection node, other event", `<netconf-session-start xmlns="` + ncnNS + `"/>`, end, false},
		{"namespace wildcard (xmlns=\"\", 6.2.1)", `<netconf-session-end xmlns=""/>`, end, true},
		{"the enclosing namespace is not the wildcard", `<netconf-session-end/>`, end, false},
		{"wrong namespace", `<netconf-session-end xmlns="urn:other"/>`, end, false},
		{"content match", `<netconf-session-end xmlns="` + ncnNS + `"><termination-reason>killed</termination-reason></netconf-session-end>`, end, true},
		{"content mismatch", `<netconf-session-end xmlns="` + ncnNS + `"><termination-reason>closed</termination-reason></netconf-session-end>`, end, false},
		{"content on an absent leaf", `<netconf-session-start xmlns="` + ncnNS + `"><termination-reason>closed</termination-reason></netconf-session-start>`, start, false},
		{"two content nodes both required", `<netconf-session-end xmlns="` + ncnNS + `"><username>bob</username><termination-reason>closed</termination-reason></netconf-session-end>`, end, false},
		{"siblings are alternatives", `<netconf-session-start xmlns="` + ncnNS + `"/><netconf-session-end xmlns="` + ncnNS + `"/>`, end, true},
		{"containment into a list entry", `<netconf-config-change xmlns="` + ncnNS + `"><edit><operation>delete</operation></edit></netconf-config-change>`, change, true},
		{"containment with no match", `<netconf-config-change xmlns="` + ncnNS + `"><edit><operation>merge</operation></edit></netconf-config-change>`, change, false},
		{"containment selection", `<netconf-config-change xmlns="` + ncnNS + `"><changed-by><server/></changed-by></netconf-config-change>`, change, false},
		{"containment selection present", `<netconf-config-change xmlns="` + ncnNS + `"><changed-by><username/></changed-by></netconf-config-change>`, change, true},
		{"attribute match selects nothing", `<netconf-session-start xmlns="` + ncnNS + `" foo="bar"/>`, start, false},
	}
	for _, c := range cases {
		if got := matches(filter(c.filter), c.rec); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if (&node{name: "x", ns: "urn:x"}).String() != `<x xmlns="urn:x"/>` {
		t.Fatal("an empty element renders self-closed")
	}
	if got := leaf("urn:x", "l", "a<b").String(); got != `<l xmlns="urn:x">a&lt;b</l>` {
		t.Fatalf("text escaped: %s", got)
	}
}

// rfc8639 2.8, 3.1, 3.3, rfc6022 2.1.4 (NC-76): /streams, /subscriptions
// with the counters, out-notifications per session and in the
// statistics.
func TestSubscriptionsProvider(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")
	stop := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	id1 := a.establish(`<stream>NETCONF</stream><stream-subtree-filter><netconf-session-start xmlns="` + ncnNS + `"/></stream-subtree-filter><stop-time>` + stop.Format(time.RFC3339) + `</stop-time>`)
	id2 := a.establish(`<yp:datastore` + ypPrefix + `>ds:operational</yp:datastore><yp:periodic` + ypPrefix + `><yp:period>6000</yp:period></yp:periodic>`)
	a.take(5 * time.Second) // id2's initial record
	b.ok(createSub)
	r.gnmiCommit(t, "x") // excluded by id1's filter; b's rfc5277 subscription takes it
	b.take(5 * time.Second)
	c := r.dial("alice", ssh.Password("alice-s3cret"), true)
	mustContain(t, a.take(5*time.Second), "netconf-session-start")
	b.take(5 * time.Second)
	c.close()
	b.take(5 * time.Second)
	// A notification in the client's hands is not yet a counted one:
	// notify counts the session, then the statistics, after its write,
	// and the subscription's goroutine counts sent-event-records after
	// that, so a take does not order the counters before the reads
	// below. The statistics are the last of notify's two, and each
	// subscription of a sent one record.
	waitFor(t, func() bool {
		got := a.data(`<get><filter type="subtree"><subscriptions xmlns="` + snNS + `"/></filter></get>`)
		state := a.data(`<get><filter type="subtree"><netconf-state xmlns="` + ncmNS + `"><statistics/></netconf-state></filter></get>`)
		return strings.Contains(got, `<excluded-event-records>2</excluded-event-records>`) &&
			strings.Count(got, `<sent-event-records>1</sent-event-records>`) == 2 &&
			strings.Contains(state, `<out-notifications>5</out-notifications>`)
	})
	got := a.data(`<get><filter type="subtree"><subscriptions xmlns="` + snNS + `"/><streams xmlns="` + snNS + `"/></filter></get>`)
	mustContain(t, got, `<streams xmlns="`+snNS+`"><stream><name>NETCONF</name><description>the NETCONF stream`,
		`<subscription><id>`+itoa(id1)+`</id><encoding>encode-xml</encoding><receivers><receiver><name>session-`+itoa(a.id)+`</name><excluded-event-records>2</excluded-event-records><sent-event-records>1</sent-event-records><state>active</state></receiver></receivers><stop-time>`+stop.Format(time.RFC3339)+`</stop-time><stream>NETCONF</stream></subscription>`,
		`<subscription><id>`+itoa(id2)+`</id><datastore xmlns="`+ypNS+`" xmlns:ds="`+dsNS+`">ds:operational</datastore><encoding>encode-xml</encoding><periodic xmlns="`+ypNS+`"><period>6000</period></periodic><receivers><receiver><name>session-`+itoa(a.id)+`</name><excluded-event-records>0</excluded-event-records><sent-event-records>1</sent-event-records><state>active</state></receiver></receivers></subscription>`)
	mustNotContain(t, got, "<subscription><id>0</id>")
	state := a.data(`<get><filter type="subtree"><netconf-state xmlns="` + ncmNS + `"><sessions/><statistics/></netconf-state></filter></get>`)
	mustContain(t, state, `<session-id>`+itoa(a.id)+`</session-id>`, `<out-notifications>2</out-notifications>`, `<session-id>`+itoa(b.id)+`</session-id>`, `<out-notifications>3</out-notifications>`)
	mustContain(t, innerText(state, "statistics"), `<out-notifications>5</out-notifications>`)
}

// The edges of the publication operations the main cases do not reach:
// every refusal of subscriptionTerms and of the id parameter, a
// datastore subscription's own end at its stop-time, an on-change
// sync-on-start with nothing selected, the listed anchor-time and
// excluded changes, the staged edits of a generation, the slow
// stream subscription's drop, a config.committed event the history no
// longer holds and an unknown confirmed-commit step, and the renderers'
// corners.
func TestPublicationEdges(t *testing.T) {
	r := newRig(t)
	a := r.listening("alice", "alice-s3cret")
	b := r.listening("bob", "bob-s3cret")
	ds := `<yp:datastore` + ypPrefix + `>ds:running</yp:datastore>`
	periodic := `<yp:periodic` + ypPrefix + `><yp:period>10</yp:period></yp:periodic>`
	refusals := []struct{ body, tag string }{
		{`<id>5</id><stream>NETCONF</stream>`, "unknown-element"},
		{`<stream>NETCONF</stream><stop-time>soon</stop-time>`, "bad-element"},
		{ds + `<yp:periodic` + ypPrefix + `/>`, "missing-element"},
		{ds + `<yp:periodic` + ypPrefix + `><yp:period>fast</yp:period></yp:periodic>`, "bad-element"},
		{ds + `<yp:periodic` + ypPrefix + `><yp:period>10</yp:period><yp:anchor-time>noon</yp:anchor-time></yp:periodic>`, "bad-element"},
		{ds + `<yp:on-change` + ypPrefix + `><yp:dampening-period>slow</yp:dampening-period></yp:on-change>`, "bad-element"},
		{ds + `<yp:on-change` + ypPrefix + `><yp:colour>red</yp:colour></yp:on-change>`, "unknown-element"},
		{`<stream>NETCONF</stream><x:thing xmlns:x="urn:x">1</x:thing>`, "unknown-namespace"},
		{`<yp:datastore` + ypPrefix + `>running</yp:datastore>` + periodic, "invalid-value"},
		{`<yp:datastore` + ypPrefix + ` xmlns:foo="urn:foo">foo:running</yp:datastore>` + periodic, "invalid-value"},
	}
	for _, c := range refusals {
		if e := a.fail(fmt.Sprintf(establishSub, c.body)); e.Tag != c.tag {
			t.Fatalf("%s: %+v, want %s", c.body, e, c.tag)
		}
	}
	// A prefixed encoding identity is read by its local name.
	id := a.establish(`<stream>NETCONF</stream><encoding xmlns:sn="` + snNS + `">sn:encode-xml</encoding>`)
	// modify's refusals: the id missing or not a number, the parameters
	// establish alone takes, and a period under the floor with the
	// modify yang-data.
	for _, c := range []struct{ body, tag, info string }{
		{`<stream>NETCONF</stream>`, "missing-element", "id"},
		{`<id>x</id><stream>NETCONF</stream>`, "bad-element", "id"},
		{fmt.Sprintf(`<id>%d</id><encoding>encode-xml</encoding>`, id), "unknown-element", "encoding"},
		{fmt.Sprintf(`<id>%d</id><yp:on-change`+ypPrefix+`><yp:sync-on-start>false</yp:sync-on-start></yp:on-change>`, id), "unknown-element", "sync-on-start"},
		{fmt.Sprintf(`<id>%d</id><yp:on-change`+ypPrefix+`><yp:excluded-change>create</yp:excluded-change></yp:on-change>`, id), "unknown-element", "excluded-change"},
	} {
		if e := a.fail(fmt.Sprintf(modifySub, c.body)); e.Tag != c.tag || !strings.Contains(e.Info.Inner+e.Message, c.info) {
			t.Fatalf("modify %s: %+v, want %s %s", c.body, e, c.tag, c.info)
		}
	}
	for _, op := range []string{`<delete-subscription xmlns="` + snNS + `"/>`, `<kill-subscription xmlns="` + snNS + `"/>`, `<resync-subscription xmlns="` + ypNS + `"/>`} {
		if e := a.fail(op); e.Tag != "missing-element" {
			t.Fatalf("%s without an id: %+v", op, e)
		}
	}
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, id))
	pid := a.establish(ds + periodic)
	a.take(5 * time.Second)
	if e := a.fail(fmt.Sprintf(modifySub, fmt.Sprintf(`<id>%d</id><yp:periodic`+ypPrefix+`><yp:period>1</yp:period></yp:periodic>`, pid))); e.AppTag != "ietf-yang-push:period-unsupported" || !strings.Contains(e.Info.Inner, "<modify-subscription-datastore-error-info") {
		t.Fatalf("modify under the floor: %+v", e)
	}
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, pid))

	// A datastore subscription ends at its stop-time on its own.
	stopped := a.establish(ds + periodic + `<stop-time>` + time.Now().Add(300*time.Millisecond).UTC().Format(time.RFC3339Nano) + `</stop-time>`)
	a.take(5 * time.Second)
	waitFor(t, func() bool { return r.srv.subByID(stopped) == nil })
	for {
		// Its last ticks before the stop.
		if _, ok := a.tryTake(100 * time.Millisecond); !ok {
			break
		}
	}
	// sync-on-start with nothing selected sends no push-update (3.9).
	empty := a.establish(`<yp:datastore` + ypPrefix + `>ds:running</yp:datastore><yp:datastore-subtree-filter` + ypPrefix + `><ports xmlns="` + ntNS + `"><port><name>zz</name></port></ports></yp:datastore-subtree-filter><yp:on-change` + ypPrefix + `/>`)
	a.noNotification(200 * time.Millisecond)
	a.ok(fmt.Sprintf(`<delete-subscription xmlns="%s"><id>%d</id></delete-subscription>`, snNS, empty))
	// The anchor-time and the excluded changes are listed.
	anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.establish(ds + `<yp:periodic` + ypPrefix + `><yp:period>6000</yp:period><yp:anchor-time>` + anchor.Format(time.RFC3339) + `</yp:anchor-time></yp:periodic>`)
	a.establish(ds + `<yp:on-change` + ypPrefix + `><yp:excluded-change>replace</yp:excluded-change><yp:excluded-change>delete</yp:excluded-change></yp:on-change>`)
	a.take(5 * time.Second)
	mustContain(t, a.data(`<get><filter type="subtree"><subscriptions xmlns="`+snNS+`"/></filter></get>`),
		`<anchor-time>2026-01-01T00:00:00Z</anchor-time>`, `<excluded-change>delete</excluded-change><excluded-change>replace</excluded-change>`)

	// A staged change (a startup knob acknowledged) is an edit of the
	// generation too.
	b.ok(createSub)
	a.ok(`<edit-config><target><running/></target><acknowledge-impact xmlns="` + osvbngNS + `">dataplane-restart</acknowledge-impact><config><system xmlns="` + ntNS + `"><config><mtu>9000</mtu></config></system></config></edit-config>`)
	mustContain(t, b.take(5*time.Second), `/nt:system/nt:config/nt:mtu</target><operation>`)

	// A slow stream subscription loses the record and the publisher
	// does not wait: a subscription nobody drains (no goroutine, no
	// room) is given a record.
	sess := r.srv.session(a.id)
	slow := &sub{sess: sess, kind: kindStream, queue: make(chan record)}
	sess.mu.Lock()
	sess.subs[9999] = slow
	sess.mu.Unlock()
	r.srv.publish(record{event: "test", rec: elt(ncnNS, "netconf-session-start")})
	if r.sink.count("netconf subscriber slow, event dropped") != 1 {
		t.Fatalf("drop not logged: %s", r.sink.text())
	}
	sess.mu.Lock()
	delete(sess.subs, 9999)
	sess.mu.Unlock()
	// A committed event for a generation the history no longer holds,
	// and a confirmed-commit step the server does not know, render
	// nothing.
	changes, confirms := r.sink.count(`"event":"netconf-config-change"`), r.sink.count(`"event":"netconf-confirmed-commit"`)
	r.srv.onCommitted(bus.Event{Msg: &eventsv1.ConfigCommitted{Generation: 999999}})
	r.srv.onConfirm(bus.Event{Msg: &eventsv1.ConfirmedCommit{Event: eventsv1.ConfirmedCommit_EVENT_UNSPECIFIED}})
	if r.sink.count("history no longer holds") != 1 || r.sink.count(`"event":"netconf-config-change"`) != changes || r.sink.count(`"event":"netconf-confirmed-commit"`) != confirms {
		t.Fatalf("unknown generation or step rendered: %s", r.sink.text())
	}
	if xpathLiteral("it's") != `"it's"` || xpathLiteral("plain") != "'plain'" {
		t.Fatal("xpath literals")
	}
	// A change under a counters container alone is no record.
	running, _ := r.ds.Running()
	if err := (&pushSink{sb: &sub{sess: sess}}).Changed([]config.Change{{Path: config.MustParsePath("/ports/port[name=p1]/state/counters/pkts"), Op: config.ChangeUpdate}}, running); err != nil {
		t.Fatal(err)
	}
}
