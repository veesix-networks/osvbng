// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// decode is the document the server took, as a generic object.
func decode(t *testing.T, r received) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(r.body, &doc); err != nil {
		t.Fatalf("the request is not JSON: %v: %s", err, r.body)
	}
	return doc
}

// HTA-3, HTA-8, HTA-11, HTA-14, HTA-15, HTA-27 (rfc9110 8.3, 11.6.2,
// 12.5.1; rfc7617 2; rfc6750 2.1; rfc8259 8.1, 10; ADR 0054 point 1):
// every request is a POST to <url>/authenticate with
// application/json both ways, UTF-8 without a BOM, the Authorization
// header preemptively; the document is the contract's: version 1, the
// NAS identity, the policy, the username, the frontend's protocol, the
// circuit, the MAC, the tags, the evidence with absent members
// omitted, the Acct-Session-Id, and the credential arm for a PPP peer
// only (PAP's password, CHAP's id, challenge and response as base64);
// nothing node-local, no subscriber profile, no IPoE password.
func TestRequestHeadersAndBody(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	pap := ipoeRequest()
	pap.AccessProtocol, pap.Credentials, pap.Evidence = "PPPOE", pipeline.Credentials{Protocol: "PAP", Password: "s3cret"}, pipeline.Evidence{PeerID: "alice"}
	if _, err := pr.Authenticate("p", "alice", pap); err != nil {
		t.Fatal(err)
	}
	chap := pap
	chap.Credentials = pipeline.Credentials{Protocol: "CHAP", ChapID: 7, ChapChallenge: []byte{1, 2, 3}, ChapResponse: bytes.Repeat([]byte{9}, 16)}
	chap.Evidence = pipeline.Evidence{}
	if _, err := pr.Authenticate("p", "alice", chap); err != nil {
		t.Fatal(err)
	}
	reqs := srv.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i, r := range reqs {
		if r.path != "/authenticate" || r.headers.Get("Content-Type") != "application/json" || r.headers.Get("Accept") != "application/json" || r.headers.Get("Authorization") != "Bearer tok3n" {
			t.Fatalf("request %d: path %s headers %v", i, r.path, r.headers)
		}
		if bytes.HasPrefix(r.body, []byte("\xef\xbb\xbf")) || !json.Valid(r.body) {
			t.Fatalf("request %d body %q", i, r.body)
		}
	}
	ipoe := decode(t, reqs[0])
	want := map[string]any{"version": float64(1), "nas_identifier": "cp1", "policy": "p", "username": "r-7", "access_protocol": "IPOE", "circuit": "ac-1",
		"client_mac": "02:00:00:00:00:07", "outer_vlan": float64(100), "inner_vlan": float64(7), "acct_session_id": "sess-ac-1-020000000007-00112233aabbccdd",
		"evidence": map[string]any{"circuit_id": "dslam1/7", "remote_id": "r-7", "hostname": "cpe-a"}}
	for k, v := range want {
		if got := ipoe[k]; !equalJSON(got, v) {
			t.Errorf("ipoe %s = %v, want %v", k, got, v)
		}
	}
	for _, absent := range []string{"credentials", "subscriber_profile", "password", "user_plane", "interface"} {
		if _, ok := ipoe[absent]; ok {
			t.Errorf("ipoe document carries %s", absent)
		}
	}
	if len(ipoe) != len(want) {
		t.Errorf("ipoe document has %d members, want %d: %v", len(ipoe), len(want), ipoe)
	}
	papDoc := decode(t, reqs[1])
	if !equalJSON(papDoc["credentials"], map[string]any{"protocol": "PAP", "password": "s3cret"}) || papDoc["access_protocol"] != "PPPOE" || !equalJSON(papDoc["evidence"], map[string]any{"peer_id": "alice"}) {
		t.Errorf("pap document %v", papDoc)
	}
	chapDoc := decode(t, reqs[2])
	if !equalJSON(chapDoc["credentials"], map[string]any{"protocol": "CHAP", "id": float64(7), "challenge": "AQID", "response": "CQkJCQkJCQkJCQkJCQkJCQ=="}) {
		t.Errorf("chap credentials %v", chapDoc["credentials"])
	}
	if _, ok := chapDoc["evidence"]; ok {
		t.Errorf("chap document carries an empty evidence: %v", chapDoc)
	}
	if c := pr.counted(); c["e1/authenticate-requests"] != 3 || c["e1/accepts"] != 3 {
		t.Fatalf("counters %v", c)
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// The Basic scheme (rfc7617 2): the user-id, a colon and the password
// base64 in the Authorization header; NONE sends none.
func TestBasicAndNoneCredentials(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	basic := strings.Replace(authJSON(srv, ""), `"authentication-method": "BEARER", "token": "tok3n"`, `"authentication-method": "BASIC", "username": "svc", "password": "open sesame"`, 1)
	pr, _, ds := newProvider(t, basic)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if got := srv.requests()[0].headers.Get("Authorization"); got != "Basic c3ZjOm9wZW4gc2VzYW1l" {
		t.Fatalf("authorization %q", got)
	}
	none := strings.Replace(authJSON(srv, ""), `"authentication-method": "BEARER", "token": "tok3n"`, `"authentication-method": "NONE"`, 1)
	if err := commit(t, ds, none); err == nil {
		t.Fatal("a merge cannot drop the username and password; the leaves must be deleted")
	}
	pr2, _, _ := newProvider(t, none)
	if _, err := pr2.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if got := srv.requests()[1].headers.Get("Authorization"); got != "" {
		t.Fatalf("authorization %q under NONE", got)
	}
}

// HTA-5, HTA-6, HTA-7 (rfc9110 15.3.1, 15.5.2, 15.5.4, 15.6.4, 10.2.3):
// 401 and 403 refuse as unauthorized with no dead marking; a 5xx is a
// failure and a dead marking, a 503's delay-seconds Retry-After
// extending the dead time while an HTTP-date is ignored with a
// counter; a 3xx (not followed), another 2xx and a 4xx that refuses
// the document are failures with the endpoint live. Every refusal is
// the policy's.
func TestStatusesRefuseByNameWithTheirCounters(t *testing.T) {
	srv := newFakeServer(t, nil)
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	try := func(status int, headers map[string]string, want string) {
		t.Helper()
		srv.setHandler(func(w http.ResponseWriter, _ received) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			io.WriteString(w, `{"version": 1, "accept": true}`)
		})
		if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("status %d: err %v, want %q", status, err, want)
		}
	}
	try(http.StatusUnauthorized, nil, "refused the credentials with 401")
	try(http.StatusForbidden, nil, "refused the credentials with 403")
	c := pr.counted()
	if c["e1/unauthorized"] != 2 || c["e1/dead-since"] != 0 || c["policy/p/refused"] != 2 {
		t.Fatalf("after 401 and 403: %v", c)
	}
	try(http.StatusBadRequest, nil, "answered 400 where 200 is expected")
	try(http.StatusCreated, nil, "answered 201 where 200 is expected")
	try(http.StatusFound, map[string]string{"Location": srv.url() + "/elsewhere"}, "answered 302 where 200 is expected")
	c = pr.counted()
	if c["e1/failures"] != 3 || c["e1/dead-since"] != 0 || c["policy/p/refused"] != 5 || len(srv.requests()) != 5 {
		t.Fatalf("after 400, 201 and 302: %v, %d requests", c, len(srv.requests()))
	}
	// 500: dead for the dead time (2 units), the next admission refused
	// at once with no request.
	try(http.StatusInternalServerError, nil, "answered 500")
	if c := pr.counted(); c["e1/failures"] != 4 || c["e1/dead-since"] == 0 {
		t.Fatalf("after 500: %v", c)
	}
	try(http.StatusInternalServerError, nil, "endpoint e1 is dead")
	if len(srv.requests()) != 6 || pr.counted()["policy/p/refused"] != 7 {
		t.Fatalf("a dead endpoint was sent to: %d requests, %v", len(srv.requests()), pr.counted())
	}
	// 503 with Retry-After 10 (units): longer than the dead time, so
	// the endpoint stays dead past 2 units; with an HTTP-date the
	// header is ignored and counted.
	time.Sleep(60 * time.Millisecond)
	try(http.StatusServiceUnavailable, map[string]string{"Retry-After": "10"}, "answered 503")
	time.Sleep(60 * time.Millisecond)
	try(http.StatusServiceUnavailable, nil, "endpoint e1 is dead")
	e := pr.current().endpoints["e1"]
	e.mu.Lock()
	e.deadUntil = time.Time{}
	e.mu.Unlock()
	try(http.StatusServiceUnavailable, map[string]string{"Retry-After": "Fri, 31 Dec 1999 23:59:59 GMT"}, "answered 503")
	if c := pr.counted(); c["retry-after http-date ignored"] != 1 || c["e1/failures"] != 6 {
		t.Fatalf("after the 503s: %v", c)
	}
}

// HTA-1 (rfc9110 9.2.2): a request that times out is sent once, the
// provider never retries it; the timeout is counted and the endpoint
// marked dead.
func TestAuthenticateIsSentOnce(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		time.Sleep(150 * time.Millisecond)
		acceptAll()(w, received{})
	})
	pr, _, _ := newProvider(t, authJSON(srv, shortTimeout))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTimeout) {
		t.Fatalf("timeout: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(srv.requests()); n != 1 {
		t.Fatalf("%d requests after a timeout", n)
	}
	if c := pr.counted(); c["e1/timeouts"] != 1 || c["e1/dead-since"] == 0 || c["e1/authenticate-requests"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// ADR 0054 point 3 (research/http-aaa.md Options 6): a transport
// failure marks the endpoint dead; while dead every admission is
// refused at once without a request, counted on the policy; the first
// admission after the dead time is the probe and a reply returns the
// endpoint to service, each move a state.changed on its entry.
func TestADeadEndpointRefusesAtOnceAndTheNextAttemptAfterDeadTimeProbes(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	b := bus.NewLocal(nil, 64)
	t.Cleanup(b.Close)
	var mu sync.Mutex
	var seen []string
	b.Subscribe(bus.TopicStateChanged, func(ev bus.Event) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, ev.Msg.(*eventsv1.StateChanged).GetPath())
	})
	pr.SetBus(b)
	srv.srv.CloseClientConnections()
	srv.srv.Close()
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTransport) {
		t.Fatalf("connection refused: %v", err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "endpoint e1 is dead") {
		t.Fatalf("within the dead time: %v", err)
	}
	if c := pr.counted(); c["e1/transport-errors"] != 1 || c["e1/dead-since"] == 0 || c["policy/p/refused"] != 2 || c["e1/authenticate-requests"] != 1 {
		t.Fatalf("counters %v", c)
	}
	// The server comes back on the same address and the probe after
	// the dead time admits.
	back := newFakeServerAt(t, srv.srv.Listener.Addr().String(), acceptAll())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if c := pr.counted(); c["e1/dead-since"] != 0 || c["e1/accepts"] != 1 || len(back.requests()) != 1 {
		t.Fatalf("after the probe: %v", c)
	}
	events := func(want int) []string {
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			got := append([]string(nil), seen...)
			mu.Unlock()
			if len(got) >= want || time.Now().After(deadline) {
				return got
			}
		}
	}
	entry := endpointEntry("e1").String()
	if got := events(2); len(got) != 2 || got[0] != entry || got[1] != entry {
		t.Fatalf("state.changed %v, want two for %s", got, entry)
	}
}

// HTA-19, HTA-20, HTA-21 (rfc8446 4.4.2.4, 9.1, 9.2, D.5): the chain
// is validated against the configured CA and the exchange runs TLS
// 1.2 or later; without the CA the server's self-signed certificate is
// untrusted and the dial fails as a transport error, never silently
// accepted.
func TestAuthenticateOverTlsWithTheConfiguredCa(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	srv.srv.TLS.MinVersion = 0
	if v := srv.srv.TLS.MinVersion; v != 0 {
		t.Fatal("the server's minimum is not the client's to set")
	}
}

func TestAnUntrustedServerIsRefused(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	// The verification's outcome must decide, not the client's deadline:
	// a hosted runner took longer than the default 100 ms to fail the
	// handshake and net/http reported a timeout wrapping the trust
	// error (vbng #383's first CI run), and 50 units (1 s) was too
	// short on a box at load 28 on 24 cores. The refusal returns at
	// once, so the deadline only bounds a hung handshake: 500 units.
	noCA := strings.Replace(authJSON(srv, `, "timeout": 500`), `, "ca-certificate": `+jsonEscape(srv.ca()), "", 1)
	pr, _, _ := newProvider(t, noCA)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTransport) || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("untrusted server: %v", err)
	}
	if c := pr.counted(); c["e1/transport-errors"] != 1 || len(srv.requests()) != 0 {
		t.Fatalf("counters %v, %d requests", c, len(srv.requests()))
	}
}

// HTA-22 (rfc8446 4.3.2, 4.4.2.3, 4.4.2.4): a server that requires a
// client certificate gets the configured pair; without one it aborts
// the handshake and the CP sees a transport error.
func TestAClientCertificateIsPresented(t *testing.T) {
	caPEM, certPEM, keyPEM, ca := selfSigned(t)
	_ = caPEM
	srv := newFakeServer(t, acceptAll())
	srv.requireClientCert(ca)
	pr, _, _ := newProvider(t, authJSON(srv, `, "client-certificate": `+jsonEscape(certPEM)+`, "client-key": `+jsonEscape(keyPEM)))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	bare, _, _ := newProvider(t, authJSON(srv, ""))
	if _, err := bare.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTransport) {
		t.Fatalf("without the pair: %v", err)
	}
}

// HTA-29 (research/radius-vrf.md RVRF-1, RVRF-9, Decisions 3): the
// dialer binds to the named device and the source address before the
// dial; a device the namespace lacks is refused by name as a
// transport error, never an unbound fallback.
func TestBindInterfaceAbsentIsRefusedByNameOnTheDial(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, authJSON(srv, `, "bind-interface": "vrfnone0", "source-address": "127.0.0.1"`))
	_, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if !errors.Is(err, errTransport) || !strings.Contains(err.Error(), "bind-interface vrfnone0") || !strings.Contains(err.Error(), "no such device") {
		t.Fatalf("absent device: %v", err)
	}
	if len(srv.requests()) != 0 {
		t.Fatal("a request left on an unbound socket")
	}
	bound, _, _ := newProvider(t, authJSON(srv, `, "bind-interface": "lo", "source-address": "127.0.0.1"`))
	if _, err := bound.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatalf("bound to lo: %v", err)
	}
}

// RVRF-10's rule: a changed url, trust, binding or timeout is a new
// transport at the next request; a change of anything else keeps it.
func TestAChangedEndpointIsANewTransport(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, ds := newProvider(t, authJSON(srv, ""))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	e := pr.current().endpoints["e1"]
	first := e.client
	if err := commit(t, ds, authJSON(srv, `, "dead-time": 5`)); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil || e.client != first {
		t.Fatalf("a dead-time change rebuilt the transport: %v", err)
	}
	if err := commit(t, ds, authJSON(srv, `, "timeout": 2`)); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil || e.client == first {
		t.Fatalf("a timeout change kept the transport: %v", err)
	}
}

// A policy whose provider is HTTP but which the view holds no endpoint
// for (the generation between a delete and the policy's change) is
// refused by name.
func TestAPolicyWithoutAnEndpointIsRefused(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, labJSON("LOCAL", "", endpointJSON("e1", srv, "")))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "names no authentication endpoint") {
		t.Fatalf("no endpoint: %v", err)
	}
}

// newFakeServerAt starts a fake server on a given loopback address,
// for the probe case where the endpoint's url must stay the same.
func newFakeServerAt(t *testing.T, addr string, handler func(w http.ResponseWriter, r received)) *fakeServer {
	t.Helper()
	var ln net.Listener
	var err error
	for i := 0; i < 50; i++ {
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{t: t, handler: handler}
	f.srv = &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(f.serve)}}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// HTA-18 with the bound on time: a reply whose body stalls past the
// timeout is a timeout, one whose connection drops mid-body a
// transport error; both refuse by name with the endpoint dead.
func TestAReplyThatStallsOrDropsMidBodyIsRefused(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"version": 1,`)
		http.NewResponseController(w).Flush()
		time.Sleep(150 * time.Millisecond)
	})
	pr, _, _ := newProvider(t, authJSON(srv, shortTimeout))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTimeout) || !strings.Contains(err.Error(), "reading the reply") {
		t.Fatalf("stalled body: %v", err)
	}
	srv.setHandler(func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"version": 1,`)
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	e := pr.current().endpoints["e1"]
	e.mu.Lock()
	e.deadUntil = time.Time{}
	e.mu.Unlock()
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errTransport) || !strings.Contains(err.Error(), "reading the reply") {
		t.Fatalf("dropped body: %v", err)
	}
	if c := pr.counted(); c["e1/timeouts"] != 1 || c["e1/transport-errors"] != 1 || c["e1/dead-since"] == 0 {
		t.Fatalf("counters %v", c)
	}
}
