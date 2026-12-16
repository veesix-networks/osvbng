// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2869"

	"github.com/veesix-networks/osvbng/internal/logging"
)

// silentThenAccept answers nothing to the first n requests, then
// accepts (a dead server coming back, or a lossy path).
func silentThenAccept(n int, fill ...func(*radius.Packet)) func(req *radius.Packet, raw []byte) *radius.Packet {
	var seen atomic.Int32
	return func(req *radius.Packet, raw []byte) *radius.Packet {
		if int(seen.Add(1)) <= n {
			return nil
		}
		return accept(fill...)(req, raw)
	}
}

func authJSON(radiusCfg string, servers ...*fakeServer) string {
	entries := make([]string, 0, len(servers))
	for _, s := range servers {
		entries = append(entries, serverJSON("127.0.0.1", s.port, ""))
	}
	return labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`+radiusCfg, entries...)
}

func serverCounter(pr *Provider, port int, name string) uint64 {
	return pr.counted()[fmt.Sprintf("g1/127.0.0.1/%s", name)]
}

// Two servers of one group cannot share an address under the list's
// key, so the second is reached through loopback's other address.
func authJSONTwo(first, second *fakeServer) string {
	return labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", first.port, ""), serverJSON("127.0.0.2", second.port, ""))
}

// rfc2865 2.5: a retransmission to the same server is the same bytes,
// Identifier and Request Authenticator included; the reply to the
// retransmission is the accept.
func TestRetransmitResendsTheSameBytes(t *testing.T) {
	srv := newFakeServer(t, "testing123", silentThenAccept(1))
	pr, _, _ := newProvider(t, authJSON("", srv))
	res, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if err != nil {
		t.Fatal(err)
	}
	if res.Username != "" || res.ServiceProfile != "" {
		t.Fatalf("result %+v", res)
	}
	raw := srv.rawReceived()
	if len(raw) != 2 || !bytes.Equal(raw[0], raw[1]) {
		t.Fatalf("%d requests, equal %v", len(raw), len(raw) == 2 && bytes.Equal(raw[0], raw[1]))
	}
	if serverCounter(pr, srv.port, "access-requests") != 1 || serverCounter(pr, srv.port, "retried-access-requests") != 1 || serverCounter(pr, srv.port, "access-accepts") != 1 {
		t.Fatalf("counters %v", pr.counted())
	}
}

// rfc2865 2.5, 2.6: after the schedule the next server is tried with a
// new request (a new Identifier and Authenticator, the password hidden
// under its secret); the silent server is dead for the group's dead
// time and skipped, then the next real request probes it.
func TestFailoverIsANewRequestToTheNextServer(t *testing.T) {
	dead := newFakeServer(t, "testing123", func(*radius.Packet, []byte) *radius.Packet { return nil })
	live := newFakeServer(t, "testing123", accept())
	pr, _, _ := newProvider(t, authJSONTwo(dead, live))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	deadRaw, liveRaw := dead.rawReceived(), live.rawReceived()
	if len(deadRaw) != 2 || len(liveRaw) != 1 {
		t.Fatalf("dead got %d, live got %d", len(deadRaw), len(liveRaw))
	}
	if bytes.Equal(deadRaw[0][4:20], liveRaw[0][4:20]) {
		t.Fatal("the failover reused the request authenticator")
	}
	if c := pr.counted(); c["g1/127.0.0.1/timeout-access-requests"] != 1 || c["g1/127.0.0.1/dead-since"] == 0 || c["g1/127.0.0.2/access-accepts"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// Dead: skipped outright.
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if len(dead.rawReceived()) != 2 || len(live.rawReceived()) != 2 {
		t.Fatal("a dead server was tried within its dead time")
	}
	// Dead time passed and the server is back: the request is the probe
	// and the server returns to rotation.
	dead.setHandler(accept())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if len(dead.rawReceived()) != 3 || len(live.rawReceived()) != 2 || pr.counted()["g1/127.0.0.1/dead-since"] != 0 {
		t.Fatalf("probe by request: dead %d live %d counters %v", len(dead.rawReceived()), len(live.rawReceived()), pr.counted())
	}
}

// rfc5997 3, 4.1: with status-server set, a dead server past its dead
// time is probed by a Status-Server (Message-Authenticator, the NAS
// identity, nothing else, never retransmitted) instead of a request,
// and returns to rotation on a validly signed Access-Accept; a probe
// that goes unanswered extends the dead time.
func TestDeadTimeWithAndWithoutStatusServer(t *testing.T) {
	var probes atomic.Int32
	dead := newFakeServer(t, "testing123", func(*radius.Packet, []byte) *radius.Packet { return nil })
	live := newFakeServer(t, "testing123", accept())
	js := labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", dead.port, `, "status-server": true`), serverJSON("127.0.0.2", live.port, ""))
	pr, _, _ := newProvider(t, js)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	// Past the dead time: a request still skips the server, the probe
	// stands in; an unanswered probe keeps it dead.
	pr.Pass(time.Now())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if n := len(dead.rawReceived()); n != 3 || pr.counted()["g1/127.0.0.1/status-server-probes"] != 1 {
		t.Fatalf("dead got %d packets, counters %v", n, pr.counted())
	}
	probe, _ := radius.Parse(dead.rawReceived()[2], []byte("testing123"))
	if probe.Code != radius.CodeStatusServer || len(probe.Attributes) != 2 || rfc2865.NASIdentifier_GetString(probe) != "cp1" {
		t.Fatalf("probe %v", probe.Attributes)
	}
	if _, at := messageAuthenticator(dead.rawReceived()[2]); at < 0 {
		t.Fatal("probe without message-authenticator")
	}
	dead.setHandler(func(req *radius.Packet, raw []byte) *radius.Packet {
		if req.Code == radius.CodeStatusServer {
			probes.Add(1)
		}
		return accept()(req, raw)
	})
	time.Sleep(60 * time.Millisecond)
	pr.Pass(time.Now())
	deadline := time.Now().Add(2 * time.Second)
	for pr.counted()["g1/127.0.0.1/dead-since"] != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if probes.Load() != 1 || pr.counted()["g1/127.0.0.1/dead-since"] != 0 {
		t.Fatalf("probes %d, counters %v", probes.Load(), pr.counted())
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil || len(dead.rawReceived()) != 5 {
		t.Fatalf("back in rotation: %v, %d packets", err, len(dead.rawReceived()))
	}
	// Run drives the same pass on its ticker and stops with its context.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pr.Run(ctx); close(done) }()
	cancel()
	<-done
}

// Rule 8a (research/radius.md): every server dead refuses the
// subscriber with the group's counter and never accepts; a server
// answering again after its dead time admits the next one.
func TestEveryServerDeadRefusesWithTheCounter(t *testing.T) {
	srv := newFakeServer(t, "testing123", func(*radius.Packet, []byte) *radius.Packet { return nil })
	pr, _, _ := newProvider(t, authJSON("", srv))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !errors.Is(err, errAllDead) || !strings.Contains(err.Error(), "g1") {
		t.Fatalf("every server dead: %v", err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errAllDead) || len(srv.rawReceived()) != 2 {
		t.Fatalf("within dead time: %v, %d packets", err, len(srv.rawReceived()))
	}
	if pr.counted()["g1/refused"] != 2 {
		t.Fatalf("counters %v", pr.counted())
	}
	srv.setHandler(accept())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
}

// RAS-4 (research/radius-at-scale.md M6; Brandon, 2026-12-10): dead is
// the server's state, judged over a request's whole schedule. A
// request the server never answers, while it answers another sent
// meanwhile, fails by itself with its counter: the server is not
// marked dead and the next request reaches it. The same server gone
// silent is marked dead by the first request that sees no reply to
// anything from its first send to its last timeout, however recently
// it answered before that.
func TestAServerIsDeadOnlyWhenItAnswersNothing(t *testing.T) {
	seen := make(chan struct{}, 8)
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if rfc2865.UserName_GetString(req) == "lost" {
			seen <- struct{}{}
			return nil
		}
		return accept()(req, raw)
	})
	pr, _, _ := newProvider(t, authJSON("", srv))
	lost := make(chan error, 1)
	go func() {
		_, err := pr.Authenticate("p", "lost", ipoeRequest())
		lost <- err
	}()
	// The lost request is on the wire; another is answered inside its
	// schedule.
	<-seen
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if err := <-lost; err == nil || !errors.Is(err, errTimeout) || errors.Is(err, errAllDead) {
		t.Fatalf("the unanswered request: %v", err)
	}
	c := pr.counted()
	if c["g1/127.0.0.1/dead-since"] != 0 || c["g1/127.0.0.1/timeouts-while-answering"] != 1 || c["g1/refused"] != 1 {
		t.Fatalf("after a request lost by a server that answers: %v", c)
	}
	sent := len(srv.rawReceived())
	if _, err := pr.Authenticate("p", "r-8", ipoeRequest()); err != nil || len(srv.rawReceived()) != sent+1 {
		t.Fatalf("the next request did not reach the server: %v", err)
	}
	// Silent from here: the reply a moment ago does not keep it live.
	srv.setHandler(func(*radius.Packet, []byte) *radius.Packet { return nil })
	if _, err := pr.Authenticate("p", "r-9", ipoeRequest()); !errors.Is(err, errAllDead) {
		t.Fatalf("a silent server: %v", err)
	}
	if c := pr.counted(); c["g1/127.0.0.1/dead-since"] == 0 || c["g1/127.0.0.1/timeouts-while-answering"] != 1 {
		t.Fatalf("after silence: %v", c)
	}
}

// rfc2865 2.5: the socket's 256 Identifiers are the outstanding space;
// a request holds one until its reply or its final timeout, the 257th
// waits the server's timeout and is refused with the queue counter.
func TestIdentifierWindowAndQueue(t *testing.T) {
	s := newServer("g1", "127.0.0.1")
	s.timeout = 20 * time.Millisecond
	held := map[byte]bool{}
	for range 256 {
		id, _, err := s.acquire()
		if err != nil {
			t.Fatal(err)
		}
		if held[id] {
			t.Fatalf("identifier %d handed out twice", id)
		}
		held[id] = true
	}
	if _, _, err := s.acquire(); !errors.Is(err, errQueueFull) || s.counters["queue-overflow"] != 1 {
		t.Fatalf("257th: %v %v", err, s.counters)
	}
	s.release(7)
	if id, _, err := s.acquire(); err != nil || id != 7 {
		t.Fatalf("released identifier not reused: %d %v", id, err)
	}
	// The real thing: one exchange holds one identifier, a silent
	// server keeps it for the whole schedule.
	srv := newFakeServer(t, "testing123", func(*radius.Packet, []byte) *radius.Packet { return nil })
	pr, _, _ := newProvider(t, authJSON("", srv))
	live := pr.current().groups["g1"].servers[0]
	done := make(chan struct{})
	go func() { pr.Authenticate("p", "r-7", ipoeRequest()); close(done) }()
	// Waited for, not slept on: a loaded CI runner reached the check
	// before the exchange took its identifier.
	waitFree := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); len(live.ids) != want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d identifiers free, want %d", len(live.ids), want)
			}
		}
	}
	waitFree(255)
	<-done
	waitFree(256)
}

// rfc2865 sec 2, 3 (RAD-3): the socket binds to the server's
// source-address, which is the address the server keys the secret on
// and the NAS-IP-Address sent; a source this host does not hold is
// counted and the next server is tried.
func TestSocketBindsToTheSourceAddress(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, `, "source-address": "127.0.0.2"`)))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	from := srv.from[0]
	srv.mu.Unlock()
	if !from.IP.Equal(net.IPv4(127, 0, 0, 2)) || !rfc2865.NASIPAddress_Get(srv.received()[0]).Equal(net.IPv4(127, 0, 0, 2)) {
		t.Fatalf("from %v nas-ip %v", from, rfc2865.NASIPAddress_Get(srv.received()[0]))
	}
	pr2, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, `, "source-address": "192.0.2.1"`), serverJSON("127.0.0.2", srv.port, "")))
	if _, err := pr2.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatalf("second server not tried after the bind failure: %v", err)
	}
	if pr2.counted()["g1/127.0.0.1/socket-errors"] != 1 {
		t.Fatalf("counters %v", pr2.counted())
	}
}

// rfc2865 sec 3, 1.2: a reply whose Response Authenticator fails, one
// with a code the request does not admit, and one nobody waits for are
// each discarded with their counter and the wait goes on; the
// retransmission's good reply is the accept.
func TestMalformedAndUnverifiedRepliesAreDiscardedAndCounted(t *testing.T) {
	var n atomic.Int32
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		switch n.Add(1) {
		case 1:
			bad := req.Response(radius.CodeAccessAccept)
			bad.Secret = []byte("other")
			return bad
		case 2:
			return req.Response(radius.CodeAccountingResponse)
		}
		return accept()(req, raw)
	})
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.1", srv.port, strings.Replace(`, "retransmit-attempts": 3`, "retransmit-attempts", "timeout", 0))))
	// Three attempts: the first two replies are discarded.
	pr.current().groups["g1"].servers[0].attempts = 3
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if c := pr.counted(); c["g1/127.0.0.1/invalid-authenticator"] != 1 || c["g1/127.0.0.1/malformed"] != 1 || c["g1/127.0.0.1/access-accepts"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// A stray reply for no outstanding request, and one too short to
	// carry an identifier.
	conn := pr.current().groups["g1"].servers[0].conn
	stray := radius.New(radius.CodeAccessAccept, []byte("testing123"))
	b, _ := stray.Encode()
	srv.conn.WriteToUDP(b, conn.LocalAddr().(*net.UDPAddr))
	srv.conn.WriteToUDP([]byte{2, 0}, conn.LocalAddr().(*net.UDPAddr))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c := pr.counted(); c["g1/127.0.0.1/unmatched-replies"] == 1 && c["g1/127.0.0.1/malformed"] == 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("stray replies not counted: %v", pr.counted())
}

// The RADIUS identity end to end: the Accept's attributes reach the
// AuthResult; a Reject is refused with its Reply-Message logged; a
// Challenge is treated as a Reject with its counter (rfc2865 sec 2);
// an Accept naming an unsupported service or an unknown pool is
// refused with the policy's counter; a policy with no authentication
// group and an IPoE policy without a password template are refused
// before any packet leaves.
func TestAuthenticateReadsTheAcceptAndRefusesRejectAndChallenge(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept(func(p *radius.Packet) {
		rfc2869.FramedPool_AddString(p, "homes")
		rfc2865.SessionTimeout_Add(p, 86400)
		rfc2865.ReplyMessage_AddString(p, "hello")
	}))
	pr, _, ds := newProvider(t, authJSON("", srv))
	res, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if err != nil || res.IPv4Pool != "homes" || res.SessionTimeout != 86400 {
		t.Fatalf("%+v %v", res, err)
	}
	srv.setHandler(answer(radius.CodeAccessReject, func(p *radius.Packet) { rfc2865.ReplyMessage_AddString(p, "no") }))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "access-reject") {
		t.Fatalf("reject: %v", err)
	}
	srv.setHandler(answer(radius.CodeAccessChallenge, func(p *radius.Packet) { rfc2865.State_Add(p, []byte("st")) }))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "access-challenge") {
		t.Fatalf("challenge: %v", err)
	}
	srv.setHandler(accept(func(p *radius.Packet) { rfc2869.FramedPool_AddString(p, "vip") }))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), `Framed-Pool "vip"`) {
		t.Fatalf("unknown pool: %v", err)
	}
	if c := pr.counted(); c["g1/127.0.0.1/access-rejects"] != 1 || c["g1/127.0.0.1/access-challenges"] != 1 || c["policy/p/refused"] != 1 {
		t.Fatalf("counters %v", c)
	}
	if _, err := pr.Authenticate("nope", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "no authentication group") {
		t.Fatalf("no group: %v", err)
	}
	// A request the builder refuses never reaches the socket.
	seen := len(srv.rawReceived())
	eap := ipoeRequest()
	eap.Credentials.Protocol = "EAP"
	if _, err := pr.Authenticate("p", "r-7", eap); err == nil || !strings.Contains(err.Error(), "unsupported credential protocol") || len(srv.rawReceived()) != seen {
		t.Fatalf("eap: %v", err)
	}
	// A policy without the password template: refused before the
	// socket (a commit merges, so this is a second provider over a
	// tree that never had the leaf).
	_ = ds
	bare, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1"`, serverJSON("127.0.0.1", srv.port, "")))
	received := len(srv.rawReceived())
	if _, err := bare.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errNoPassword) || len(srv.rawReceived()) != received || bare.counted()["policy/p/refused"] != 1 {
		t.Fatalf("no password: %v, counters %v", err, bare.counted())
	}
}

// A secret, schedule or source change is hitless: the next request
// uses it on the same server object, and a new source address opens a
// new socket; a server removed from the group is left behind.
func TestServerChangesAreHitless(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, ds := newProvider(t, authJSON("", srv))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	before := pr.current().groups["g1"].servers[0]
	if err := commit(t, ds, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", srv.port, `, "source-address": "127.0.0.3"`))); err != nil {
		t.Fatal(err)
	}
	after := pr.current().groups["g1"].servers[0]
	if after != before || after.conn != nil {
		t.Fatal("a new source address did not reset the socket on the same server")
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	from := srv.from[len(srv.from)-1]
	srv.mu.Unlock()
	if !from.IP.Equal(net.IPv4(127, 0, 0, 3)) {
		t.Fatalf("request from %v after the source change", from)
	}
	// The same source again keeps the socket.
	if err := commit(t, ds, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`, serverJSON("127.0.0.1", srv.port, `, "source-address": "127.0.0.3", "timeout": 2`))); err != nil {
		t.Fatal(err)
	}
	if s := pr.current().groups["g1"].servers[0]; s.conn == nil || s.timeout != 40*time.Millisecond {
		t.Fatal("a schedule change reset the socket")
	}
}

// The socket's edges: a datagram too short for an Identifier and a
// fifth reply to one request beyond the waiter's buffer are counted
// and dropped; a probe already in flight is not doubled; a server
// with every Identifier outstanding refuses the request outright; a
// send the kernel refuses (the broadcast address without the socket
// option) is a socket error, counted, and the next server is tried.
func TestSocketEdgesAreCounted(t *testing.T) {
	pr := &Provider{log: slogDiscard(), sample: logging.NewSampler(slogDiscard()), counts: map[string]uint64{}}
	s := newServer("g1", "127.0.0.1")
	s.timeout = 20 * time.Millisecond
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go s.read(pr, conn)
	id, ch, _ := s.acquire()
	to := conn.LocalAddr().(*net.UDPAddr)
	sender, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer sender.Close()
	sender.WriteToUDP([]byte{2, id}, to)
	reply := append([]byte{2, id, 0, 20}, make([]byte, 16)...)
	for range 6 {
		sender.WriteToUDP(reply, to)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		ok := s.counters["malformed"] == 1 && s.counters["unmatched-replies"] >= 1 && len(ch) == 4
		s.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counters["malformed"] != 1 || s.counters["unmatched-replies"] < 1 || len(ch) != 4 {
		t.Fatalf("counters %v, buffered %d", s.counters, len(ch))
	}
	s.probing = true
	s.mu.Unlock()
	pr.probe(&group{name: "g1", servers: []*server{s}}, s)
	s.mu.Lock()
	if s.counters["status-server-probes"] != 0 {
		t.Fatal("a second probe ran beside the first")
	}
}

func TestExhaustedIdentifiersAndRefusedSendsAreErrors(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	pr, _, _ := newProvider(t, authJSON("", srv))
	s := pr.current().groups["g1"].servers[0]
	for range 256 {
		if _, _, err := s.acquire(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errQueueFull) {
		t.Fatalf("exhausted identifiers: %v", err)
	}
	// An address the IPv4 socket cannot send to (the schema refuses an
	// IPv6 server until step 6; the socket refuses it here): the send
	// is refused.
	bcast := newServer("g1", "2001:db8::1")
	bcast.secret, bcast.timeout, bcast.attempts, bcast.authPort = []byte("testing123"), 20*time.Millisecond, 1, uint16(srv.port)
	live := pr.current().groups["g1"].servers[0]
	live.ids = make(chan byte, 256)
	for i := range 256 {
		live.ids <- byte(i)
	}
	g := &group{name: "g1", nasIdentifier: "cp1", requireMA: true, servers: []*server{bcast, live}}
	pol := pr.current().policies["p"]
	reply, used, err := pr.exchange(g, kindAuth, false, func(s *server, _ int) (*radius.Packet, error) {
		b, err := pr.accessRequest(g, s, pol, "r-7", ipoeRequest())
		if err != nil {
			return nil, err
		}
		p, _ := radius.Parse(b, s.secret)
		copy(p.Authenticator[:], b[4:20])
		return p, nil
	})
	if err != nil || used != live || reply.Code != radius.CodeAccessAccept {
		t.Fatalf("after the refused send: %v %v", used, err)
	}
	bcast.mu.Lock()
	defer bcast.mu.Unlock()
	if bcast.counters["socket-errors"] != 1 || bcast.deadSince.IsZero() {
		t.Fatalf("unreachable server counters %v, dead since %v", bcast.counters, bcast.deadSince)
	}
}

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// rfc2865 sec 2: the group's servers are tried in the operator's
// order, which the module keeps (ordered-by user), not the addresses'
// sort order.
func TestServersAreTriedInTheConfiguredOrder(t *testing.T) {
	first := newFakeServer(t, "testing123", accept())
	second := newFakeServer(t, "testing123", accept())
	// The higher address configured first.
	pr, _, _ := newProvider(t, labJSON("RADIUS", `"authentication-group": "g1", "password": "secret"`,
		serverJSON("127.0.0.2", first.port, ""), serverJSON("127.0.0.1", second.port, "")))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if len(first.rawReceived()) != 1 || len(second.rawReceived()) != 0 {
		t.Fatalf("first got %d, second got %d", len(first.rawReceived()), len(second.rawReceived()))
	}
}
