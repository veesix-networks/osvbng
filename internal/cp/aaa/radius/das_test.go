// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc3576"
	"layeh.com/radius/rfc6911"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The DAS's tests drive radclient-shaped packets (research/
// coa-disconnect.md, Oracles: the Request Authenticator over zeroed
// octets, no Message-Authenticator unless asked, the same Identifier
// and authenticator on a retransmission) over loopback sockets, with
// the core faked so every reply code is reachable.

const dacSecret = "dacsecret"

// authorizeOnly is Service-Type 17 (rfc5176 3.2), which the rfc2865
// dictionary does not name.
const authorizeOnly = rfc2865.ServiceType(17)

// fakeCore records every Disconnect and answers with err, or with
// the result; block, when set, holds every call until it is closed.
type fakeCore struct {
	mu     sync.Mutex
	calls  []fakeCall
	err    error
	block  chan struct{}
	called chan struct{}
}

type fakeCall struct {
	m      pipeline.Match
	class  [][]byte
	change *pipeline.Change
}

func newFakeCore() *fakeCore { return &fakeCore{called: make(chan struct{}, 64)} }

func (f *fakeCore) Disconnect(m pipeline.Match, class [][]byte) (pipeline.Disconnected, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{m: m, class: class})
	block, err := f.block, f.err
	f.mu.Unlock()
	f.called <- struct{}{}
	if block != nil {
		<-block
	}
	return pipeline.Disconnected{Ended: 1}, err
}

func (f *fakeCore) Change(m pipeline.Match, c pipeline.Change) (pipeline.Changed, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{m: m, change: &c})
	err := f.err
	f.mu.Unlock()
	f.called <- struct{}{}
	return pipeline.Changed{Changed: 1}, err
}

func (f *fakeCore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// counted reads one counter under the lock: a client's by leaf, or a
// discard with no client when client is empty.
func (d *DAS) counted(client, leaf string) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if client == "" {
		return d.drops[leaf]
	}
	return d.counts[client][leaf]
}

func (f *fakeCore) set(err error, block chan struct{}) {
	f.mu.Lock()
	f.err, f.block = err, block
	f.mu.Unlock()
}

func freePort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// dasJSON: the server on 127.0.0.1:port with das extra in its config;
// client 127.0.0.1 scoped to g1 (client extra in its config) and
// client 127.0.0.2 scoped to g2; policy p names g1 for both
// authentication and accounting, nothing names g2.
func dasJSON(port int, dasExtra, clientExtra string) string {
	return dasJSONListening(`"listen-address": "127.0.0.1", `, port, dasExtra, clientExtra)
}

// dasJSONListening is dasJSON with the listen-address clause given:
// empty for the unspecified address (ADR 0056).
func dasJSONListening(listen string, port int, dasExtra, clientExtra string) string {
	return fmt.Sprintf(`{"subscriber-management": {"aaa": {"radius": {
	  "dynamic-authorization": {"config": {"enabled": true, %s"port": %d%s},
	    "clients": {"client": [
	      {"config": {"address": "127.0.0.1", "secret-key": %q, "server-group": "g1"%s}},
	      {"config": {"address": "127.0.0.2", "secret-key": "othersecret", "server-group": "g2"}}]}},
	  "server-groups": {"server-group": [
	    {"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123", "source-address": "192.0.2.1"}}]}},
	    {"config": {"name": "g2", "nas-identifier": "cp2"}, "servers": {"server": [{"config": {"address": "10.0.0.20", "secret-key": "testing123"}}]}}]}},
	  "policies": {"policy": [{"config": {"name": "p", "authentication-provider": "RADIUS", "username-format": "$remote-id$"},
	    "radius": {"config": {"authentication-group": "g1", "accounting-group": "g1", "password": "secret"}}}]}}}}`, listen, port, dasExtra, dacSecret, clientExtra)
}

type dasRig struct {
	d    *DAS
	core *fakeCore
	comp *config.Component
	addr *net.UDPAddr
}

// startDAS runs a DAS over the configuration and waits for its socket.
// prepare, when given, runs before Run (a test's clock or queue).
func startDAS(t *testing.T, dasExtra, clientExtra string, prepare ...func(*DAS)) *dasRig {
	t.Helper()
	return startDASListening(t, `"listen-address": "127.0.0.1", `, dasExtra, clientExtra, prepare...)
}

// startDASListening is startDAS with the listen-address clause given.
func startDASListening(t *testing.T, listen, dasExtra, clientExtra string, prepare ...func(*DAS)) *dasRig {
	t.Helper()
	port := freePort(t)
	comp := startComponent(t)
	if err := commit(t, comp.Datastore(), dasJSONListening(listen, port, dasExtra, clientExtra)); err != nil {
		t.Fatal(err)
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	core := newFakeCore()
	d := NewDAS(slog.Default(), pr, core)
	for _, f := range prepare {
		f(d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.Run(ctx)
	waitBound(t, d, true)
	return &dasRig{d: d, core: core, comp: comp, addr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}}
}

func waitBound(t *testing.T, d *DAS, bound bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		ok := (d.conn != nil) == bound
		d.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the DAS socket bound=%v never came", bound)
		}
	}
}

// dac is a client socket on a loopback source address.
type dac struct {
	conn *net.UDPConn
	to   *net.UDPAddr
}

func newDAC(t *testing.T, from string, to *net.UDPAddr) *dac {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(from)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &dac{conn: c, to: to}
}

// exchange sends b and returns the reply and where it came from, or
// nil after a second (a silent discard). The wait is long enough that
// a loaded runner's reply is never read by the next exchange.
func (c *dac) exchange(t *testing.T, b []byte) ([]byte, *net.UDPAddr) {
	t.Helper()
	if _, err := c.conn.WriteToUDP(b, c.to); err != nil {
		t.Fatal(err)
	}
	return c.read(t, time.Second)
}

func (c *dac) read(t *testing.T, wait time.Duration) ([]byte, *net.UDPAddr) {
	t.Helper()
	buf := make([]byte, 4096)
	c.conn.SetReadDeadline(time.Now().Add(wait))
	n, from, err := c.conn.ReadFromUDP(buf)
	if err != nil {
		return nil, nil
	}
	return append([]byte(nil), buf[:n]...), from
}

// dm is a Disconnect-Request under the secret, filled in order.
func dm(secret string, fill ...func(*radius.Packet)) *radius.Packet {
	p := radius.New(radius.CodeDisconnectRequest, []byte(secret))
	for _, f := range fill {
		f(p)
	}
	return p
}

func encodeReq(t *testing.T, p *radius.Packet) []byte {
	t.Helper()
	b, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signed encodes a request with Message-Authenticator the way
// FreeRADIUS does (radius.c rad_sign; rfc5176 3.4): the HMAC over the
// packet with the Request Authenticator and the attribute zeroed, then
// the Request Authenticator over the packet holding it.
func signed(t *testing.T, p *radius.Packet) []byte {
	t.Helper()
	p.Add(rfc2869.MessageAuthenticator_Type, make(radius.Attribute, messageAuthenticatorLen))
	p.Authenticator = [16]byte{}
	b, err := p.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	_, at := messageAuthenticator(b)
	mac := hmac.New(md5.New, p.Secret)
	mac.Write(b)
	copy(b[at:], mac.Sum(nil))
	h := md5.New()
	h.Write(b)
	h.Write(p.Secret)
	copy(b[4:20], h.Sum(nil))
	return b
}

func acctID(id string) func(*radius.Packet) {
	return func(p *radius.Packet) { rfc2866.AcctSessionID_SetString(p, id) }
}

// checkReply verifies a reply as radclient does (the Response
// Authenticator, Message-Authenticator first and valid) and parses it.
func checkReply(t *testing.T, reply, request []byte, secret string) *radius.Packet {
	t.Helper()
	if reply == nil {
		t.Fatal("no reply")
	}
	if reply[20] != byte(rfc2869.MessageAuthenticator_Type) {
		t.Fatalf("Message-Authenticator is not the first attribute: %x", reply[20:24])
	}
	p, err := verify(reply, request, []byte(secret), true)
	if err != nil {
		t.Fatalf("reply does not verify: %v", err)
	}
	return p
}

func errorCause(p *radius.Packet) rfc3576.ErrorCause {
	return rfc3576.ErrorCause_Get(p)
}

func TestDasAnswersOnItsPortWithThePortsReversed(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	reply, from := c.exchange(t, req)
	p := checkReply(t, reply, req, dacSecret)
	if p.Code != radius.CodeDisconnectACK || from.Port != rig.addr.Port || !from.IP.Equal(rig.addr.IP) {
		t.Fatalf("reply %v from %v, want Disconnect-ACK from %v", p.Code, from, rig.addr)
	}
	// Disabled, the socket closes; the configuration back, it binds.
	if err := commit(t, rig.comp.Datastore(), `{"subscriber-management": {"aaa": {"radius": {"dynamic-authorization": {"config": {"enabled": false}}}}}}`); err != nil {
		t.Fatal(err)
	}
	waitBound(t, rig.d, false)
	if reply, _ := c.exchange(t, req); reply != nil {
		t.Fatal("a disabled server answered")
	}
	if err := commit(t, rig.comp.Datastore(), `{"subscriber-management": {"aaa": {"radius": {"dynamic-authorization": {"config": {"enabled": true}}}}}}`); err != nil {
		t.Fatal(err)
	}
	waitBound(t, rig.d, true)
}

func TestDasDiscardsAnInvalidCode(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	p := radius.New(radius.CodeAccountingRequest, []byte(dacSecret))
	acctID("s1")(p)
	if reply, _ := c.exchange(t, encodeReq(t, p)); reply != nil {
		t.Fatal("an Accounting-Request was answered")
	}
	if n := rig.d.counted("", "invalid-code"); n != 1 {
		t.Fatalf("invalid-code %d", n)
	}
}

func TestDasLengthRules(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	// Shorter than a header, and shorter than its Length: discarded.
	for _, b := range [][]byte{req[:19], req[:len(req)-1]} {
		if reply, _ := c.exchange(t, b); reply != nil {
			t.Fatalf("%d octets answered", len(b))
		}
	}
	long := append([]byte(nil), req...)
	binary.BigEndian.PutUint16(long[2:4], maxPacket+1)
	if reply, _ := c.exchange(t, long); reply != nil {
		t.Fatal("a Length over 4096 was answered")
	}
	// An attribute whose length runs past the packet, under a valid
	// Request Authenticator: malformed.
	bad := append(append([]byte(nil), req[:20]...), byte(rfc2866.AcctSessionID_Type), 9, 's')
	binary.BigEndian.PutUint16(bad[2:4], uint16(len(bad)))
	clear(bad[4:20])
	h := md5.New()
	h.Write(bad)
	h.Write([]byte(dacSecret))
	copy(bad[4:20], h.Sum(nil))
	if reply, _ := c.exchange(t, bad); reply != nil {
		t.Fatal("a malformed attribute was answered")
	}
	// Octets beyond Length are padding (rfc5176 2.3).
	padded := append(append([]byte(nil), req...), 0, 0, 0, 0)
	reply, _ := c.exchange(t, padded)
	checkReply(t, reply, req, dacSecret)
	if n := rig.d.counted("", "malformed"); n != 4 {
		t.Fatalf("malformed %d", n)
	}
}

func TestDasVerifiesTheRequestAuthenticator(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	if reply, _ := c.exchange(t, encodeReq(t, dm("wrongsecret", acctID("s1")))); reply != nil {
		t.Fatal("a request under the wrong secret was answered")
	}
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	req[4] ^= 0xff
	if reply, _ := c.exchange(t, req); reply != nil {
		t.Fatal("an altered Request Authenticator was answered")
	}
	if n := rig.d.counted("127.0.0.1", "invalid-authenticator"); n != 2 || rig.core.count() != 0 {
		t.Fatalf("invalid-authenticator %d, core calls %d", n, rig.core.count())
	}
}

func TestDasReplyIsSignedFirstAndAuthentic(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	reply, _ := c.exchange(t, req)
	p := checkReply(t, reply, req, dacSecret)
	if got := rfc2866.AcctTerminateCause_Get(p); got != rfc2866.AcctTerminateCause_Value_AdminReset {
		t.Fatalf("Acct-Terminate-Cause %v", got)
	}
	// A reply altered after signing fails the DAC's check.
	reply[len(reply)-1] ^= 1
	if _, err := verify(reply, req, []byte(dacSecret), true); err == nil {
		t.Fatal("an altered reply verified")
	}
}

func TestDasChoosesTheSecretBySourceAndDiscardsUnknownSources(t *testing.T) {
	rig := startDAS(t, "", "")
	two := newDAC(t, "127.0.0.2", rig.addr)
	req := encodeReq(t, dm("othersecret", acctID("s1")))
	reply, _ := two.exchange(t, req)
	if p := checkReply(t, reply, req, "othersecret"); p.Code != radius.CodeDisconnectNAK && p.Code != radius.CodeDisconnectACK {
		t.Fatalf("code %v", p.Code)
	}
	if reply, _ := two.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1")))); reply != nil {
		t.Fatal("client 127.0.0.2 was answered under another client's secret")
	}
	three := newDAC(t, "127.0.0.3", rig.addr)
	if reply, _ := three.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1")))); reply != nil {
		t.Fatal("an unknown source was answered")
	}
	if n := rig.d.counted("", "unknown-source"); n != 1 {
		t.Fatalf("unknown-source %d", n)
	}
}

func TestDasDuplicateCache(t *testing.T) {
	var clock time.Time
	var cmu sync.Mutex
	now := func() time.Time { cmu.Lock(); defer cmu.Unlock(); return clock }
	clock = time.Unix(1_800_000_000, 0)
	rig := startDAS(t, `, "replay-window": 30`, "", func(d *DAS) { d.now = now })
	block := make(chan struct{})
	rig.core.set(nil, block)
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, acctID("s1")))
	if _, err := c.conn.WriteToUDP(req, rig.addr); err != nil {
		t.Fatal(err)
	}
	<-rig.core.called
	// In progress: the duplicate is discarded and not processed.
	if reply, _ := c.exchange(t, req); reply != nil {
		t.Fatal("a duplicate in progress was answered")
	}
	rig.core.set(nil, nil)
	close(block)
	first, _ := c.read(t, time.Second)
	checkReply(t, first, req, dacSecret)
	// Answered: the cached bytes again, without reprocessing.
	again, _ := c.exchange(t, req)
	if !bytes.Equal(again, first) || rig.core.count() != 1 {
		t.Fatalf("resend %x vs %x, core calls %d", again, first, rig.core.count())
	}
	// A new Request Authenticator on the same Identifier replaces the
	// entry and is processed.
	parsed, _ := radius.Parse(req, []byte(dacSecret))
	fresh := encodeReq(t, dm(dacSecret, acctID("s1"), func(q *radius.Packet) { q.Identifier = parsed.Identifier; rfc2865.Class_Add(q, []byte("x")) }))
	reply, _ := c.exchange(t, fresh)
	checkReply(t, reply, fresh, dacSecret)
	if rig.core.count() != 2 {
		t.Fatalf("core calls %d after a new authenticator", rig.core.count())
	}
	// Past the window the same packet is new again, and the sweep
	// forgets the entry.
	cmu.Lock()
	clock = clock.Add(31 * time.Second)
	cmu.Unlock()
	reply, _ = c.exchange(t, fresh)
	checkReply(t, reply, fresh, dacSecret)
	if rig.core.count() != 3 {
		t.Fatalf("core calls %d past the window", rig.core.count())
	}
	cmu.Lock()
	clock = clock.Add(31 * time.Second)
	cmu.Unlock()
	rig.d.sweep()
	rig.d.mu.Lock()
	left := len(rig.d.cache)
	dups := rig.d.counts["127.0.0.1"]["duplicates"]
	rig.d.mu.Unlock()
	if left != 0 || dups != 2 {
		t.Fatalf("cache %d entries, duplicates %d", left, dups)
	}
}

func TestDasEventTimestampWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	rig := startDAS(t, "", "", func(d *DAS) { d.now = func() time.Time { return now } })
	c := newDAC(t, "127.0.0.1", rig.addr)
	stamp := func(at time.Time) func(*radius.Packet) {
		return func(p *radius.Packet) { rfc2869.EventTimestamp_Set(p, at) }
	}
	for _, at := range []time.Time{now.Add(-299 * time.Second), now.Add(299 * time.Second)} {
		req := encodeReq(t, dm(dacSecret, acctID("s1"), stamp(at)))
		reply, _ := c.exchange(t, req)
		checkReply(t, reply, req, dacSecret)
	}
	for _, at := range []time.Time{now.Add(-301 * time.Second), now.Add(301 * time.Second)} {
		if reply, _ := c.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1"), stamp(at)))); reply != nil {
			t.Fatalf("a timestamp %v from now was answered", at.Sub(now))
		}
	}
	if reply, _ := c.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1"), func(p *radius.Packet) {
		p.Add(rfc2869.EventTimestamp_Type, radius.Attribute{1, 2, 3})
	}))); reply != nil {
		t.Fatal("a three octet timestamp was answered")
	}
	if n := rig.d.counted("127.0.0.1", "stale-timestamps"); n != 3 {
		t.Fatalf("stale-timestamps %d", n)
	}
	// Required: a request without one is discarded.
	strict := startDAS(t, `, "require-event-timestamp": true`, "", func(d *DAS) { d.now = func() time.Time { return now } })
	c2 := newDAC(t, "127.0.0.1", strict.addr)
	if reply, _ := c2.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1")))); reply != nil {
		t.Fatal("a request without Event-Timestamp was answered under require-event-timestamp")
	}
	req := encodeReq(t, dm(dacSecret, acctID("s1"), stamp(now)))
	reply, _ := c2.exchange(t, req)
	checkReply(t, reply, req, dacSecret)
}

func TestDasVerifiesTheRequestMessageAuthenticator(t *testing.T) {
	rig := startDAS(t, "", `, "require-message-authenticator": true`)
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := signed(t, dm(dacSecret, acctID("s1")))
	reply, _ := c.exchange(t, req)
	checkReply(t, reply, req, dacSecret)
	if reply, _ := c.exchange(t, encodeReq(t, dm(dacSecret, acctID("s2")))); reply != nil {
		t.Fatal("a request without Message-Authenticator was answered under require-message-authenticator")
	}
	// A Message-Authenticator that does not verify, under a valid
	// Request Authenticator: discarded, and the cache never sees it.
	bad := dm(dacSecret, acctID("s3"))
	bad.Add(rfc2869.MessageAuthenticator_Type, bytes.Repeat([]byte{7}, messageAuthenticatorLen))
	if reply, _ := c.exchange(t, encodeReq(t, bad)); reply != nil {
		t.Fatal("a forged Message-Authenticator was answered")
	}
	// One of the wrong length cannot verify either.
	short := dm(dacSecret, acctID("s5"))
	short.Add(rfc2869.MessageAuthenticator_Type, radius.Attribute{1})
	if reply, _ := c.exchange(t, encodeReq(t, short)); reply != nil {
		t.Fatal("a one octet Message-Authenticator was answered")
	}
	twice := dm(dacSecret, acctID("s4"))
	twice.Add(rfc2869.MessageAuthenticator_Type, make(radius.Attribute, 16))
	twice.Add(rfc2869.MessageAuthenticator_Type, make(radius.Attribute, 16))
	if reply, _ := c.exchange(t, encodeReq(t, twice)); reply != nil {
		t.Fatal("two Message-Authenticators were answered")
	}
	rig.d.mu.Lock()
	defer rig.d.mu.Unlock()
	if rig.d.counts["127.0.0.1"]["invalid-authenticator"] != 3 || len(rig.d.cache) != 1 || rig.d.drops["malformed"] != 1 {
		t.Fatalf("counts %v, drops %v, cache %d", rig.d.counts, rig.d.drops, len(rig.d.cache))
	}
}

// Every discard and every reply is counted and readable from the tree
// (rfc5176 1.3), with the NAKs by Error-Cause.
func TestDasCountsEveryDiscard(t *testing.T) {
	rig := startDAS(t, "", "")
	if err := rig.comp.AddProviders(rig.d.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, rig.comp)
	c := newDAC(t, "127.0.0.1", rig.addr)
	newDAC(t, "127.0.0.3", rig.addr).exchange(t, encodeReq(t, dm(dacSecret, acctID("s1"))))
	c.exchange(t, encodeReq(t, dm("wrong", acctID("s1"))))
	rig.core.set(pipeline.ErrNoSession, nil)
	c.exchange(t, encodeReq(t, dm(dacSecret, acctID("s1"))))
	c.exchange(t, encodeReq(t, dm(dacSecret, func(p *radius.Packet) { rfc2865.State_SetString(p, "x") }, acctID("s1"))))
	tree, err := rig.comp.State(context.Background(), nil, []config.Path{dasRoot})
	if err != nil {
		t.Fatal(err)
	}
	client := "/subscriber-management/aaa/radius/dynamic-authorization/clients/client[address=127.0.0.1]/state/"
	for p, want := range map[string]string{
		"/subscriber-management/aaa/radius/dynamic-authorization/state/counters/unknown-source":                               "1",
		"/subscriber-management/aaa/radius/dynamic-authorization/state/counters/malformed":                                    "0",
		client + "counters/invalid-authenticator":                                                                             "1",
		client + "counters/disconnect-requests":                                                                               "2",
		client + "counters/disconnect-naks":                                                                                   "2",
		client + "counters/disconnect-acks":                                                                                   "0",
		client + "error-causes/error-cause[code=503]/state/count":                                                             "1",
		client + "error-causes/error-cause[code=401]/state/count":                                                             "1",
		"/subscriber-management/aaa/radius/dynamic-authorization/clients/client[address=127.0.0.2]/state/counters/duplicates": "0",
		"/subscriber-management/aaa/radius/dynamic-authorization/clients/client[address=127.0.0.2]/state/server-group":        "g2",
	} {
		n, err := tree.Get(config.MustParsePath(p))
		got := "<absent>"
		if err == nil {
			got = n.Lexical()
		}
		if got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

func TestDasEchoesProxyStateAndState(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	req := encodeReq(t, dm(dacSecret, func(p *radius.Packet) {
		rfc2865.ProxyState_Add(p, []byte("first"))
		acctID("s1")(p)
		rfc2865.ProxyState_Add(p, []byte("second"))
	}))
	reply, _ := c.exchange(t, req)
	p := checkReply(t, reply, req, dacSecret)
	if got := all(p, rfc2865.ProxyState_Type); len(got) != 2 || string(got[0]) != "first" || string(got[1]) != "second" {
		t.Fatalf("Proxy-State %q", got)
	}
	// A CoA-ACK echoes State and Proxy-State unmodified (rfc5176 3.1,
	// 3.3), and State is never a change.
	creq := encodeReq(t, coa(dacSecret, acctID("s1"), func(p *radius.Packet) {
		rfc2865.State_Add(p, []byte{0, 1, 2})
		rfc2865.ProxyState_Add(p, []byte("ps"))
		rfc2865.SessionTimeout_Set(p, 60)
	}))
	reply, _ = c.exchange(t, creq)
	p = checkReply(t, reply, creq, dacSecret)
	if p.Code != radius.CodeCoAACK || len(all(p, rfc3576.ErrorCause_Type)) != 0 ||
		!bytes.Equal(rfc2865.State_Get(p), []byte{0, 1, 2}) || string(rfc2865.ProxyState_Get(p)) != "ps" || rig.core.count() != 2 {
		t.Fatalf("CoA reply %v cause %v state %x", p.Code, errorCause(p), rfc2865.State_Get(p))
	}
	if rig.d.counted("127.0.0.1", "coa-requests") != 1 || rig.d.counted("127.0.0.1", "coa-acks") != 1 {
		t.Fatal("the CoA-Request or its ACK is not counted")
	}
}

// coa is a CoA-Request under the secret, filled in order.
func coa(secret string, fill ...func(*radius.Packet)) *radius.Packet {
	p := radius.New(radius.CodeCoARequest, []byte(secret))
	for _, f := range fill {
		f(p)
	}
	return p
}

// The core's outcomes as CoA replies (ADR 0045 points 6 and 8; rfc5176
// 3.5): changed or unchanged is an ACK without Error-Cause, no session
// 503, a profile the configuration lacks 407, any other refusal 506;
// a refusal read from the request never reaches the core. A request
// whose interim is floored or whose Filter-Id is shadowed counts the
// Accept's drops.
func TestCoAReplies(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	var seq byte
	exchange := func(fill ...func(*radius.Packet)) *radius.Packet {
		// A distinct Identifier each: the Request Authenticator is a
		// hash of the content, so two equal requests under one
		// Identifier are a duplicate the cache answers (rfc5176 2.3).
		p := coa(dacSecret, fill...)
		seq++
		p.Identifier = seq
		req := encodeReq(t, p)
		reply, _ := c.exchange(t, req)
		return checkReply(t, reply, req, dacSecret)
	}
	profile := vsa(veesixVendorID, veesixServiceProfile, "gold")
	if p := exchange(acctID("s1"), profile); p.Code != radius.CodeCoAACK || len(all(p, rfc3576.ErrorCause_Type)) != 0 {
		t.Fatalf("ack %v", p.Code)
	}
	// An L2GW line takes no policy (L2GW-8): rfc5176 3.5's 405.
	for err, want := range map[error]rfc3576.ErrorCause{pipeline.ErrNoSession: 503, fmt.Errorf("x: %w", pipeline.ErrUnknownProfile): 407,
		fmt.Errorf("%w: L2GW sessions", pipeline.ErrUnchangeable): 405, errors.New("journal refused"): 506} {
		rig.core.set(err, nil)
		if p := exchange(acctID("s1"), profile); p.Code != radius.CodeCoANAK || errorCause(p) != want {
			t.Fatalf("%v: %v %d", err, p.Code, errorCause(p))
		}
	}
	rig.core.set(nil, nil)
	calls := rig.core.count()
	if p := exchange(acctID("s1"), func(p *radius.Packet) { rfc2865.ServiceType_Set(p, authorizeOnly) }); p.Code != radius.CodeCoANAK || errorCause(p) != 405 || rig.core.count() != calls {
		t.Fatalf("service-type: %v %d", p.Code, errorCause(p))
	}
	exchange(acctID("s1"), profile, func(p *radius.Packet) {
		rfc2865.FilterID_SetString(p, "silver")
		rfc2869.AcctInterimInterval_Set(p, 10)
	})
	rig.d.pr.mu.Lock()
	shadowed, floored := rig.d.pr.drops["filter-id shadowed by veesix-service-profile"], rig.d.pr.drops["acct-interim-interval floored at 60"]
	rig.d.pr.mu.Unlock()
	if shadowed != 1 || floored != 1 {
		t.Fatalf("drops %d %d", shadowed, floored)
	}
	if rig.d.counted("127.0.0.1", "coa-naks") != 5 {
		t.Fatalf("coa-naks %d", rig.d.counted("127.0.0.1", "coa-naks"))
	}
}

// The CoA attribute table (ADR 0045 point 8; research/coa-disconnect.md
// the CoA-mutable set; rfc5176 2.2, 3.2, 3.5, 3.6; DA-25, DA-26,
// DA-37).
func TestCoAAttributeTable(t *testing.T) {
	v, one, _ := tableView(t)
	u := func(n uint32) *uint32 { return &n }
	integer := func(typ radius.Type, n uint32) func(*radius.Packet) {
		return func(p *radius.Packet) { p.Add(typ, radius.NewInteger(n)) }
	}
	for _, tc := range []struct {
		name  string
		fill  []func(*radius.Packet)
		cause rfc3576.ErrorCause
		want  pipeline.Change
	}{
		{name: "the profile vsa", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixServiceProfile, "gold")}, want: pipeline.Change{ServiceProfile: "gold"}},
		{name: "filter-id without the vsa", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.FilterID_SetString(p, "silver") }}, want: pipeline.Change{ServiceProfile: "silver"}},
		{name: "the vsa over filter-id", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixServiceProfile, "gold"), func(p *radius.Packet) { rfc2865.FilterID_SetString(p, "silver") }},
			want: pipeline.Change{ServiceProfile: "gold"}},
		{name: "the timers, 0 lifting", fill: []func(*radius.Packet){integer(rfc2865.SessionTimeout_Type, 0), integer(rfc2865.IdleTimeout_Type, 300), integer(rfc2869.AcctInterimInterval_Type, 600)},
			want: pipeline.Change{SessionTimeout: u(0), IdleTimeout: u(300), AcctInterimInterval: u(600)}},
		{name: "interim floored at 60", fill: []func(*radius.Packet){integer(rfc2869.AcctInterimInterval_Type, 0)}, want: pipeline.Change{AcctInterimInterval: u(60)}},
		{name: "class replaces, state echoed only", fill: []func(*radius.Packet){func(p *radius.Packet) {
			rfc2865.Class_Add(p, []byte("a"))
			rfc2865.Class_Add(p, []byte("b"))
			rfc2865.State_SetString(p, "s")
		}}, want: pipeline.Change{Class: [][]byte{[]byte("a"), []byte("b")}}},
		// 405 ahead of everything (rfc5176 3.2: Authorize Only never ACKed).
		{name: "service-type", fill: []func(*radius.Packet){func(p *radius.Packet) {
			rfc2865.ServiceType_Set(p, authorizeOnly)
			rfc2865.FramedRoute_AddString(p, "x")
		}}, cause: 405},
		// 401: outside the set.
		{name: "framed-route", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.FramedRoute_AddString(p, "10.9.0.0/24 0.0.0.0 1") }}, cause: 401},
		{name: "framed-pool", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2869.FramedPool_SetString(p, "p") }}, cause: 401},
		{name: "framed-mtu", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.FramedMTU_Set(p, 1400) }}, cause: 401},
		{name: "reply-message", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.ReplyMessage_SetString(p, "hi") }}, cause: 401},
		{name: "another veesix sub-type", fill: []func(*radius.Packet){vsa(veesixVendorID, 99, "x")}, cause: 401},
		// The rates (ADR 0060 point 7): kbps on the wire, bits per
		// second in the change, 0 lifting (QOS-37, QOS-38).
		{name: "the rates", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixUpstreamRate, "\x00\x00\x27\x10"), vsa(veesixVendorID, veesixDownstreamRate, "\x00\x00\x00\x00")},
			want: pipeline.Change{UpstreamBps: u64(10000 * 1000), DownstreamBps: u64(0)}},
		{name: "a rate that is not four octets", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixUpstreamRate, "x")}, cause: 407},
		{name: "a rate twice", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixDownstreamRate, "\x00\x00\x00\x01"), vsa(veesixVendorID, veesixDownstreamRate, "\x00\x00\x00\x02")}, cause: 407},
		// The pool (ADR 0062 point 10, ADR 0045 point 8 amended): a
		// name in the mutable set; empty or repeated is 407.
		{name: "the nat pool", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixNatPool, "cgn-1")}, want: pipeline.Change{NatPool: "cgn-1"}},
		{name: "an empty nat pool", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixNatPool, "")}, cause: 407},
		{name: "the nat pool twice", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixNatPool, "a"), vsa(veesixVendorID, veesixNatPool, "b")}, cause: 407},
		// Veesix-BFD (ADR 0109 point 5): 1 turns the session's BFD on
		// and 0 off; another value, another length or a second
		// instance is 407.
		{name: "bfd on", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x01")}, want: pipeline.Change{Bfd: flag(true)}},
		{name: "bfd off", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x00")}, want: pipeline.Change{Bfd: flag(false)}},
		{name: "bfd neither 0 nor 1", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x02")}, cause: 407},
		{name: "bfd that is not four octets", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixBfd, "\x01")}, cause: 407},
		{name: "bfd twice", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x01"), vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x00")}, cause: 407},
		{name: "another vendor", fill: []func(*radius.Packet){vsa(9, 1, "x")}, cause: 401},
		// 404 and 407.
		{name: "empty profile vsa", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixServiceProfile, "")}, cause: 404},
		{name: "bad veesix length", fill: []func(*radius.Packet){func(p *radius.Packet) {
			a, _ := radius.NewVendorSpecific(veesixVendorID, []byte{1, 9, 'x'})
			p.Add(rfc2865.VendorSpecific_Type, a)
		}}, cause: 404},
		{name: "empty filter-id", fill: []func(*radius.Packet){add(rfc2865.FilterID_Type, radius.Attribute{})}, cause: 404},
		{name: "filter-id twice", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.FilterID_AddString(p, "a"); rfc2865.FilterID_AddString(p, "b") }}, cause: 407},
		{name: "the vsa twice", fill: []func(*radius.Packet){vsa(veesixVendorID, veesixServiceProfile, "a"), vsa(veesixVendorID, veesixServiceProfile, "b")}, cause: 407},
		{name: "a short integer", fill: []func(*radius.Packet){add(rfc2865.SessionTimeout_Type, radius.Attribute{0, 1})}, cause: 407},
		{name: "a timer twice", fill: []func(*radius.Packet){integer(rfc2865.IdleTimeout_Type, 1), integer(rfc2865.IdleTimeout_Type, 2)}, cause: 407},
		// 402: identification only.
		{name: "no change", cause: 402},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, cause := readRequest(v, one, coa(dacSecret, append([]func(*radius.Packet){acctID("s1")}, tc.fill...)...))
			if cause != tc.cause {
				t.Fatalf("cause %d, want %d", cause, tc.cause)
			}
			if cause != 0 {
				return
			}
			if !reflect.DeepEqual(r.change, tc.want) || r.m.AcctSessionID != "s1" {
				t.Fatalf("change %+v, want %+v", r.change, tc.want)
			}
		})
	}
	if _, cause := readRequest(v, one, coa(dacSecret, vsa(veesixVendorID, veesixServiceProfile, "gold"))); cause != 402 {
		t.Fatalf("a change without identification: %d", cause)
	}
	if _, cause := readRequest(v, one, dm(dacSecret, acctID("s1"), func(p *radius.Packet) { rfc2865.SessionTimeout_Set(p, 1) })); cause != 401 {
		t.Fatalf("a timer in a Disconnect: %d", cause)
	}
	if _, cause := readRequest(v, one, dm(dacSecret, acctID("s1"), func(p *radius.Packet) { rfc2865.FilterID_SetString(p, "x") })); cause != 401 {
		t.Fatalf("filter-id in a Disconnect: %d", cause)
	}
	// QOS-39 (rfc5176 3.6 Note 7): a rate is an authorization change,
	// so a Disconnect carrying one is 401 like the profile.
	if _, cause := readRequest(v, one, dm(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixUpstreamRate, "\x00\x00\x00\x01"))); cause != 401 {
		t.Fatalf("a rate in a Disconnect: %d", cause)
	}
	// DA-21: the pool is an authorization change too, 401 in a Disconnect.
	if _, cause := readRequest(v, one, dm(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixNatPool, "cgn-1"))); cause != 401 {
		t.Fatalf("a nat pool in a Disconnect: %d", cause)
	}
	// And Veesix-BFD (ADR 0109 point 5), for the same reason.
	if _, cause := readRequest(v, one, dm(dacSecret, acctID("s1"), vsa(veesixVendorID, veesixBfd, "\x00\x00\x00\x01"))); cause != 401 {
		t.Fatalf("bfd in a Disconnect: %d", cause)
	}
}

func u64(n uint64) *uint64 { return &n }

func flag(b bool) *bool { return &b }

// vsa is a Vendor-Specific of one vendor holding one sub-attribute.
func vsa(vendor uint32, typ byte, value string) func(*radius.Packet) {
	return func(p *radius.Packet) {
		a, err := radius.NewVendorSpecific(vendor, append([]byte{typ, byte(2 + len(value))}, value...))
		if err != nil {
			panic(err)
		}
		p.Add(rfc2865.VendorSpecific_Type, a)
	}
}

func add(t radius.Type, v radius.Attribute) func(*radius.Packet) {
	return func(p *radius.Packet) { p.Add(t, v) }
}

// tableView is a provider's view of dasJSON and its two clients.
func tableView(t *testing.T) (*view, dasClientConfig, dasClientConfig) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, dasJSON(3799, "", "")); err != nil {
		t.Fatal(err)
	}
	v := NewProvider(slog.Default(), ds, newAcks()).current()
	return v, v.das.Clients.Client[0], v.das.Clients.Client[1]
}

func TestDisconnectAttributeTable(t *testing.T) {
	v, one, _ := tableView(t)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 7}
	for _, tc := range []struct {
		name  string
		fill  []func(*radius.Packet)
		cause rfc3576.ErrorCause
		want  pipeline.Match
		class [][]byte
	}{
		{name: "acct-session-id", fill: []func(*radius.Packet){acctID("s1")}, want: pipeline.Match{AcctSessionID: "s1"}},
		{name: "user-name and framed-ip-address identify, never assign", fill: []func(*radius.Packet){
			func(p *radius.Packet) { rfc2865.UserName_SetString(p, "DEV-3") },
			func(p *radius.Packet) { rfc2865.FramedIPAddress_Set(p, net.IPv4(10, 1, 2, 12)) }},
			want: pipeline.Match{UserName: "DEV-3", IPv4: netip.MustParseAddr("10.1.2.12")}},
		{name: "the ipv6 attributes", fill: []func(*radius.Packet){
			func(p *radius.Packet) {
				rfc3162.FramedIPv6Prefix_Add(p, &net.IPNet{IP: net.ParseIP("2001:db8:100:aa00::"), Mask: net.CIDRMask(56, 128)})
			},
			func(p *radius.Packet) { rfc6911.FramedIPv6Address_Add(p, net.ParseIP("2001:db8:2::100")) }},
			want: pipeline.Match{IPv6Prefix: netip.MustParsePrefix("2001:db8:100:aa00::/56"), IPv6Address: netip.MustParseAddr("2001:db8:2::100")}},
		{name: "calling-station-id hyphens", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.CallingStationID_SetString(p, "02-00-00-00-00-07") }}, want: pipeline.Match{MAC: mac}},
		{name: "calling-station-id bare hex", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.CallingStationID_SetString(p, "020000000007") }}, want: pipeline.Match{MAC: mac}},
		{name: "calling-station-id dots", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.CallingStationID_SetString(p, "0200.0000.0007") }}, want: pipeline.Match{MAC: mac}},
		{name: "nas-port-id", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2869.NASPortID_SetString(p, "ac-1:100.7") }}, want: pipeline.Match{NASPortID: "ac-1:100.7"}},
		{name: "the dsl forum pair", fill: []func(*radius.Packet){vsa(dslForumVendorID, agentCircuitID, "dslam1/7"), vsa(dslForumVendorID, agentRemoteID, "r-7")},
			want: pipeline.Match{CircuitID: "dslam1/7", RemoteID: "r-7"}},
		{name: "class carried, nas identity ours", fill: []func(*radius.Packet){acctID("s1"),
			func(p *radius.Packet) { rfc2865.Class_Add(p, []byte("c1")); rfc2865.Class_Add(p, []byte("c2")) },
			func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp1") },
			func(p *radius.Packet) { rfc2865.NASIPAddress_Set(p, net.IPv4(192, 0, 2, 1)) }},
			want: pipeline.Match{AcctSessionID: "s1"}, class: [][]byte{[]byte("c1"), []byte("c2")}},
		// 401: the 3.6 table's 0 rows, attributes we never send, any
		// other vendor (rfc5176 3, 3.6; DA-21, DA-22, DA-29).
		{name: "state", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.State_SetString(p, "x") }}, cause: 401},
		{name: "service-type is 401, never 405", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.ServiceType_Set(p, authorizeOnly) }}, cause: 401},
		{name: "nas-port-type", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.NASPortType_Set(p, 15) }}, cause: 401},
		{name: "framed-interface-id", fill: []func(*radius.Packet){acctID("s1"), add(96, radius.Attribute{0, 0, 0, 0, 0, 0, 0, 1})}, cause: 401},
		{name: "error-cause", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc3576.ErrorCause_Set(p, 503) }}, cause: 401},
		{name: "reply-message", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.ReplyMessage_SetString(p, "bye") }}, cause: 401},
		{name: "nas-port", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.NASPort_Set(p, 1) }}, cause: 401},
		{name: "called-station-id", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.CalledStationID_SetString(p, "x") }}, cause: 401},
		{name: "our authorization vsa", fill: []func(*radius.Packet){acctID("s1"), vsa(veesixVendorID, 1, "gold")}, cause: 401},
		{name: "another dsl forum sub-attribute", fill: []func(*radius.Packet){acctID("s1"), vsa(dslForumVendorID, 3, "x")}, cause: 401},
		// 404: malformed or repeated identification.
		{name: "user-name twice", fill: []func(*radius.Packet){
			func(p *radius.Packet) { rfc2865.UserName_AddString(p, "a"); rfc2865.UserName_AddString(p, "b") }}, cause: 404},
		{name: "empty acct-session-id", fill: []func(*radius.Packet){add(rfc2866.AcctSessionID_Type, radius.Attribute{})}, cause: 404},
		{name: "short framed-ip-address", fill: []func(*radius.Packet){add(rfc2865.FramedIPAddress_Type, radius.Attribute{10, 1, 2})}, cause: 404},
		{name: "calling-station-id not a mac", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.CallingStationID_SetString(p, "nonsense") }}, cause: 404},
		{name: "bad dsl forum length", fill: []func(*radius.Packet){func(p *radius.Packet) {
			a, _ := radius.NewVendorSpecific(dslForumVendorID, []byte{1, 9, 'x'})
			p.Add(rfc2865.VendorSpecific_Type, a)
		}}, cause: 404},
		{name: "empty class", fill: []func(*radius.Packet){acctID("s1"), add(rfc2865.Class_Type, radius.Attribute{})}, cause: 404},
		{name: "short nas-ip-address", fill: []func(*radius.Packet){acctID("s1"), add(rfc2865.NASIPAddress_Type, radius.Attribute{192, 0, 2})}, cause: 404},
		{name: "short framed-ipv6-address", fill: []func(*radius.Packet){add(rfc6911.FramedIPv6Address_Type, radius.Attribute{0x20, 1})}, cause: 404},
		{name: "bad framed-ipv6-prefix", fill: []func(*radius.Packet){add(rfc3162.FramedIPv6Prefix_Type, radius.Attribute{0})}, cause: 404},
		{name: "empty calling-station-id", fill: []func(*radius.Packet){add(rfc2865.CallingStationID_Type, radius.Attribute{})}, cause: 404},
		{name: "short vendor-specific", fill: []func(*radius.Packet){acctID("s1"), add(rfc2865.VendorSpecific_Type, radius.Attribute{0, 0, 13})}, cause: 404},
		{name: "empty agent-circuit-id", fill: []func(*radius.Packet){acctID("s1"), vsa(dslForumVendorID, agentCircuitID, "")}, cause: 404},
		// 402 and 403.
		{name: "nas identification only", fill: []func(*radius.Packet){func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp1") }}, cause: 402},
		{name: "another nas-identifier", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "other") }}, cause: 403},
		{name: "another nas-ip-address", fill: []func(*radius.Packet){acctID("s1"), func(p *radius.Packet) { rfc2865.NASIPAddress_Set(p, net.IPv4(192, 0, 2, 9)) }}, cause: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, cause := readRequest(v, one, dm(dacSecret, tc.fill...))
			m, class := r.m, r.class
			if cause != tc.cause {
				t.Fatalf("cause %d, want %d", cause, tc.cause)
			}
			if cause != 0 {
				return
			}
			tc.want.Policies = []string{"p"}
			if !reflect.DeepEqual(m, tc.want) || !reflect.DeepEqual(class, tc.class) {
				t.Fatalf("match %+v class %q, want %+v %q", m, class, tc.want, tc.class)
			}
		})
	}
}

func TestDasNasIdentification(t *testing.T) {
	v, one, two := tableView(t)
	for _, tc := range []struct {
		cl    dasClientConfig
		fill  func(*radius.Packet)
		cause rfc3576.ErrorCause
	}{
		{one, func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp1") }, 0},
		{one, func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp2") }, 403},
		{two, func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp2") }, 0},
		{one, func(p *radius.Packet) { rfc2865.NASIPAddress_Set(p, net.IPv4(192, 0, 2, 1)) }, 0},
		// g2's server has no source-address: no NAS-IP-Address is ours.
		{two, func(p *radius.Packet) { rfc2865.NASIPAddress_Set(p, net.IPv4(192, 0, 2, 1)) }, 403},
	} {
		if _, cause := readRequest(v, tc.cl, dm(dacSecret, acctID("s1"), tc.fill)); cause != tc.cause {
			t.Errorf("client %s: cause %d, want %d", tc.cl.Config.Address, cause, tc.cause)
		}
	}
}

// A client sees the sessions of the policies that name its group, and
// a client whose group no policy names sees none (ADR 0045 point 3).
func TestDasScopesClientsByServerGroup(t *testing.T) {
	v, one, two := tableView(t)
	r, _ := readRequest(v, one, dm(dacSecret, acctID("s1")))
	m := r.m
	if !reflect.DeepEqual(m.Policies, []string{"p"}) {
		t.Fatalf("g1's scope %v", m.Policies)
	}
	r, _ = readRequest(v, two, dm("othersecret", acctID("s1")))
	m = r.m
	if len(m.Policies) != 0 {
		t.Fatalf("g2's scope %v", m.Policies)
	}
}

// Error-Cause classes (rfc5176 3.5, DA-28): an ACK carries none and
// Acct-Terminate-Cause Admin-Reset, every NAK a 4xx or 5xx; the core's
// no-session is 503, its refusal and a full queue 506.
func TestErrorCauseClasses(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	var seq byte
	exchange := func(fill ...func(*radius.Packet)) *radius.Packet {
		// A distinct Identifier each: the Request Authenticator is a
		// hash of the content, so two equal requests that drew the same
		// random Identifier were a duplicate the cache answered with
		// the previous reply (rfc5176 2.3), one run in a hundred.
		p := dm(dacSecret, fill...)
		seq++
		p.Identifier = seq
		req := encodeReq(t, p)
		reply, _ := c.exchange(t, req)
		return checkReply(t, reply, req, dacSecret)
	}
	p := exchange(acctID("s1"))
	if p.Code != radius.CodeDisconnectACK || len(all(p, rfc3576.ErrorCause_Type)) != 0 {
		t.Fatalf("ack %v with Error-Cause %v", p.Code, all(p, rfc3576.ErrorCause_Type))
	}
	for err, want := range map[error]rfc3576.ErrorCause{pipeline.ErrNoSession: 503, errors.New("journal refused"): 506} {
		rig.core.set(err, nil)
		if p := exchange(acctID("s1")); p.Code != radius.CodeDisconnectNAK || errorCause(p) != want {
			t.Fatalf("%v: %v %d", err, p.Code, errorCause(p))
		}
	}
	for _, fill := range [][]func(*radius.Packet){
		{func(p *radius.Packet) { rfc2865.ServiceType_Set(p, authorizeOnly) }, acctID("s1")},
		{func(p *radius.Packet) { rfc2865.NASIdentifier_SetString(p, "cp1") }},
	} {
		p := exchange(fill...)
		cause := errorCause(p)
		if p.Code != radius.CodeDisconnectNAK || cause < 400 || cause >= 600 || cause == 405 || cause == 502 || cause == 504 {
			t.Fatalf("NAK %v with Error-Cause %d", p.Code, cause)
		}
	}
	// A queue that holds nothing, its worker busy in the core: the
	// next request is NAKed 506 at once, not dropped. Its own rig, so
	// no earlier exchange meets the worker between two receives.
	full := startDAS(t, "", "", func(d *DAS) { d.work = make(chan job) })
	block := make(chan struct{})
	full.core.set(nil, block)
	defer close(block)
	fc := newDAC(t, "127.0.0.1", full.addr)
	if _, err := fc.conn.WriteToUDP(encodeReq(t, dm(dacSecret, acctID("s1"))), full.addr); err != nil {
		t.Fatal(err)
	}
	<-full.core.called
	req := encodeReq(t, dm(dacSecret, acctID("s2")))
	reply, _ := fc.exchange(t, req)
	if p := checkReply(t, reply, req, dacSecret); p.Code != radius.CodeDisconnectNAK || errorCause(p) != 506 {
		t.Fatalf("a full queue answered %v %d", p.Code, errorCause(p))
	}
}

// An address this host does not hold: the bind fails, is logged once,
// and is retried until the configuration names one it holds. A reply
// the kernel refuses is logged, not fatal.
func TestDasRetriesABindThatFails(t *testing.T) {
	rig := startDAS(t, "", "")
	if err := commit(t, rig.comp.Datastore(), `{"subscriber-management": {"aaa": {"radius": {"dynamic-authorization": {"config": {"listen-address": "192.0.2.77"}}}}}}`); err != nil {
		t.Fatal(err)
	}
	waitBound(t, rig.d, false)
	rig.d.sync()
	rig.d.mu.Lock()
	failed := rig.d.failed
	rig.d.mu.Unlock()
	if failed != fmt.Sprintf("192.0.2.77:%d", rig.addr.Port) {
		t.Fatalf("failed endpoint %q", failed)
	}
	if err := commit(t, rig.comp.Datastore(), `{"subscriber-management": {"aaa": {"radius": {"dynamic-authorization": {"config": {"listen-address": "127.0.0.1"}}}}}}`); err != nil {
		t.Fatal(err)
	}
	waitBound(t, rig.d, true)
	closed, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	rig.d.send(ipv4.NewPacketConn(closed), nil, netip.MustParseAddrPort("127.0.0.1:9"), []byte{1})
}

// With no listen-address the server binds the unspecified address and
// replies from the address each request was sent to (ADR 0056): sent
// to 127.0.0.2 the reply comes from 127.0.0.2, sent to 127.0.0.1 from
// 127.0.0.1, both from the server's port (rfc5176 2.3).
func TestDasRepliesFromTheAddressTheRequestWasSentTo(t *testing.T) {
	rig := startDASListening(t, "", "", "")
	rig.d.mu.Lock()
	bound := rig.d.bound
	rig.d.mu.Unlock()
	if bound != fmt.Sprintf("0.0.0.0:%d", rig.addr.Port) {
		t.Fatalf("bound %q", bound)
	}
	for _, to := range []string{"127.0.0.2", "127.0.0.1"} {
		c := newDAC(t, "127.0.0.1", &net.UDPAddr{IP: net.ParseIP(to), Port: rig.addr.Port})
		req := encodeReq(t, dm(dacSecret, acctID("s1")))
		reply, from := c.exchange(t, req)
		p := checkReply(t, reply, req, dacSecret)
		if p.Code != radius.CodeDisconnectACK || from.Port != rig.addr.Port || !from.IP.Equal(net.ParseIP(to)) {
			t.Fatalf("reply %v from %v, want Disconnect-ACK from %s:%d", p.Code, from, to, rig.addr.Port)
		}
	}
}

// A request whose Proxy-States leave no room for our own attributes
// under 4096 octets has no reply that echoes them all (rfc5176 3.1,
// 2.3 Length): none is sent.
func TestDasSendsNoReplyThatCannotFit(t *testing.T) {
	rig := startDAS(t, "", "")
	c := newDAC(t, "127.0.0.1", rig.addr)
	p := dm(dacSecret, acctID("s1"))
	for range 15 {
		rfc2865.ProxyState_Add(p, bytes.Repeat([]byte{'p'}, 253))
	}
	rfc2865.ProxyState_Add(p, bytes.Repeat([]byte{'p'}, 238))
	req := encodeReq(t, p)
	if len(req) > maxPacket {
		t.Fatalf("the request itself is %d octets", len(req))
	}
	if reply, _ := c.exchange(t, req); reply != nil {
		t.Fatalf("a %d octet reply was sent", len(reply))
	}
	if rig.core.count() != 1 {
		t.Fatalf("core calls %d", rig.core.count())
	}
}

func TestDynamicAuthorizationIsVerified(t *testing.T) {
	ds := start(t)
	group := `"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "s"}}]}}]}`
	das := func(cfg, clients string) string {
		return `{"subscriber-management": {"aaa": {"radius": {` + group + `, "dynamic-authorization": {"config": {` + cfg + `}, "clients": {"client": [` + clients + `]}}}}}}`
	}
	for _, tc := range []struct {
		js string
		ok bool
	}{
		// Enabled without an address binds the unspecified one (ADR 0056).
		{das(`"enabled": true`, ""), true},
		{das(`"enabled": false`, `{"config": {"address": "10.0.0.5", "secret-key": "k", "server-group": "g1"}}`), true},
		{das(`"enabled": true, "listen-address": "10.0.0.1"`, `{"config": {"address": "10.0.0.6", "secret-key": "k"}}`), false},
		{das(`"enabled": true, "listen-address": "10.0.0.1"`, `{"config": {"address": "10.0.0.6", "secret-key": "k", "server-group": "nope"}}`), false},
		{das(`"enabled": true, "listen-address": "10.0.0.1", "replay-window": 0`, ""), false},
		{das(`"enabled": true, "listen-address": "10.0.0.1"`, `{"config": {"address": "10.0.0.6", "secret-key": "k", "server-group": "g1"}}`), true},
	} {
		if err := commit(t, ds, tc.js); (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok %v", tc.js, err, tc.ok)
		}
	}
}
