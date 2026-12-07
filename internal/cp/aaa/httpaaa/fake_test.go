// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/radius"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

func start(t *testing.T) *config.Datastore { return startComponent(t).Datastore() }

func startComponent(t *testing.T) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), radius.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp
}

func commit(t *testing.T, ds *config.Datastore, js string) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

// received is one request the fake server took: what the provider
// put on the wire, parsed as the contract says.
type received struct {
	path    string
	headers http.Header
	body    []byte
}

// fakeServer is an https server on loopback that records every request
// and answers with what the handler returns. It stands in for the
// operator's API the way the lab's scripted server does.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	got []received
	// handler answers one request; it runs under the server's
	// goroutine and must not touch the test's state.
	handler func(w http.ResponseWriter, r received)
}

// newFakeServer serves TLS with httptest's certificate; the endpoint's
// ca-certificate is that certificate (fakeCA).
func newFakeServer(t *testing.T, handler func(w http.ResponseWriter, r received)) *fakeServer {
	t.Helper()
	f := &fakeServer{t: t, handler: handler}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := received{path: r.URL.Path, headers: r.Header.Clone(), body: body}
	f.mu.Lock()
	f.got = append(f.got, rec)
	h := f.handler
	f.mu.Unlock()
	h(w, rec)
}

func (f *fakeServer) setHandler(h func(w http.ResponseWriter, r received)) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

func (f *fakeServer) requests() []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]received(nil), f.got...)
}

// url is the endpoint's url leaf for this server.
func (f *fakeServer) url() string { return f.srv.URL }

// ca is the PEM of the server's certificate, the endpoint's trust.
func (f *fakeServer) ca() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}))
}

// answer replies the status with a JSON body.
func answer(status int, body string) func(w http.ResponseWriter, r received) {
	return func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

// acceptAll answers every authenticate with a plain accept and every
// accounting document with 200.
func acceptAll() func(w http.ResponseWriter, r received) {
	return answer(http.StatusOK, `{"version": 1, "accept": true}`)
}

// jsonEscape renders a PEM leaf's text inside a JSON string.
func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// endpointJSON is one endpoint entry e1 over the server with the
// bearer token the tests use; extra is appended inside the config.
// The timeout is a second of the tests' scaled clock (fifty units):
// an exchange is a TLS handshake on loopback, which overran one unit
// (20 ms) on a busy runner and failed a case that tests no timeout
// (TestARedirectIsNotFollowed in the PR gate, 2026-12-06). A case
// about the timeout names its own with shortTimeout.
func endpointJSON(name string, f *fakeServer, extra string) string {
	return fmt.Sprintf(`{"config": {"name": %q, "url": %q, "nas-identifier": "cp1", "timeout": 50, "dead-time": 2, "authentication-method": "BEARER", "token": "tok3n", "ca-certificate": %s%s}}`,
		name, f.url(), jsonEscape(f.ca()), extra)
}

// labJSON is a configuration with the pools and service profiles the
// reader checks against, the endpoints given, and policy p under the
// provider with the http selections given (JSON members).
func labJSON(provider, httpCfg string, endpoints ...string) string {
	return `{"subscriber-management": {
	  "service-profiles": {"service-profile": [{"config": {"name": "basic"}}, {"config": {"name": "gold", "acct-interim-interval": 120}}]},
	  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99"}}]},
	  "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
	  "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}, {"config": {"name": "slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}}]},
	  "aaa": {"http": {"endpoints": {"endpoint": [` + strings.Join(endpoints, ",") + `]}},
	    "policies": {"policy": [{"config": {"name": "p", "authentication-provider": "` + provider + `", "username-format": "$remote-id$"}, "http": {"config": {` + httpCfg + `}}}]}}}}`
}

// authJSON is the lab under an HTTP policy authenticating at e1.
func authJSON(f *fakeServer, extra string) string {
	return labJSON("HTTP", `"authentication-endpoint": "e1"`, endpointJSON("e1", f, extra))
}

// acctJSON is the lab under the provider given, accounting at e1.
func acctJSON(provider string, f *fakeServer) string {
	cfg := `"accounting-endpoint": "e1"`
	if provider == "HTTP" {
		cfg = `"authentication-endpoint": "e1", "accounting-endpoint": "e1"`
	}
	// Accounting keeps one unit: its cases are about what a failed
	// attempt does next, and an attempt that overruns is retried.
	return labJSON(provider, cfg, endpointJSON("e1", f, shortTimeout))
}

// shortTimeout is an endpoint's timeout of one scaled unit (20 ms),
// for a case that makes the exchange time out.
const shortTimeout = `, "timeout": 1`

// acks records what the provider acknowledged to the core.
type acks struct {
	mu   sync.Mutex
	got  []pipeline.AccountingAck
	wake chan struct{}
}

func newAcks() *acks { return &acks{wake: make(chan struct{}, 64)} }

func (a *acks) AccountingAcked(ack pipeline.AccountingAck) {
	a.mu.Lock()
	a.got = append(a.got, ack)
	a.mu.Unlock()
	a.wake <- struct{}{}
}

func (a *acks) all() []pipeline.AccountingAck {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]pipeline.AccountingAck(nil), a.got...)
}

// waitAcks waits until the core holds n acknowledgements.
func waitAcks(t *testing.T, a *acks, n int) []pipeline.AccountingAck {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if got := a.all(); len(got) >= n {
			return got
		}
		select {
		case <-a.wake:
		case <-deadline:
			t.Fatalf("waited for %d acks, have %d", n, len(a.all()))
		}
	}
}

// newProvider is a provider over a fresh datastore holding js, its
// seconds scaled to 20 ms so a timeout and a dead time run in a blink.
func newProvider(t *testing.T, js string) (*Provider, *acks, *config.Datastore) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, js); err != nil {
		t.Fatal(err)
	}
	a := newAcks()
	pr := NewProvider(slog.Default(), ds, a)
	pr.unit = 20 * time.Millisecond
	return pr, a, ds
}

func run(t *testing.T, pr *Provider) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pr.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func ipoeRequest() pipeline.AuthRequest {
	return pipeline.AuthRequest{SubscriberKey: "ac-1/02:00:00:00:00:07", AccessProtocol: "IPOE", Circuit: "ac-1", SubscriberProfile: "homes",
		ClientMAC: "02:00:00:00:00:07", OuterVlan: 100, InnerVlan: 7, AccountingSessionID: "sess-ac-1-020000000007-00112233aabbccdd",
		Evidence: pipeline.Evidence{CircuitID: "dslam1/7", RemoteID: "r-7", Hostname: "cpe-a"}}
}

// counted flattens the provider's counters the way the assertions
// read them: an endpoint's by "name/counter" with "dead-since" as unix
// seconds while dead, a policy's by its key, the drops by reason.
func (pr *Provider) counted() map[string]uint64 {
	counts, drops, endpoints := pr.snapshot()
	out := map[string]uint64{}
	for k, v := range counts {
		out[k] = v
	}
	for k, v := range drops {
		out[k] = v
	}
	for name, e := range endpoints {
		for k, v := range e.counters {
			out[name+"/"+k] = v
		}
		if !e.deadSince.IsZero() {
			out[name+"/dead-since"] = uint64(e.deadSince.Unix())
		}
	}
	return out
}

// selfSigned makes a CA and a leaf it signed for 127.0.0.1, as PEM,
// for the client certificate tests.
func selfSigned(t *testing.T) (caPEM, certPEM, keyPEM string, caCert *x509.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "lab ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ = x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "client"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(leafKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})), caCert
}

// requireClientCert makes the fake server demand a client certificate
// signed by the CA.
func (f *fakeServer) requireClientCert(ca *x509.Certificate) {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	f.srv.TLS.ClientAuth = tls.RequireAndVerifyClientCert
	f.srv.TLS.ClientCAs = pool
}
