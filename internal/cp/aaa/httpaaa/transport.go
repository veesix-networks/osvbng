// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// The transport (design/http-aaa.md "The provider"; ADR 0054 points 2
// and 3): one http.Client per endpoint whose dialer is bound as the
// RADIUS socket is (aaa.BindToDevice before the dial, the
// source-address as the local address), TLS 1.2 at least with the
// configured trust and client pair, no proxy, no redirect followed
// (rfc9110 15.4: Authorization would be stripped, and the URL is the
// operator's), the whole exchange under the endpoint's timeout. A
// request is sent once; what the status means is the caller's
// (provider.go), the dead marking here.

// maxIdlePerHost keeps the connections of a storm alive between
// requests instead of a TLS handshake per request (the toolchain's
// default is two); 32 is the punt worker count, the most authenticate
// requests ever in flight.
const maxIdlePerHost = 32

type endpoint struct {
	name string

	mu  sync.Mutex
	cfg endpointConfig
	// key is what the client was built from; a change is a new client
	// at the next request, the old one closed after its in-flight
	// requests (RVRF-10's rule).
	key    string
	client *http.Client
	// Dead marking: since when, and until when it is skipped.
	deadSince, deadUntil time.Time
	counters             map[string]uint64
}

func newEndpoint(name string) *endpoint {
	return &endpoint{name: name, counters: map[string]uint64{}}
}

func (e *endpoint) count(what string) {
	e.mu.Lock()
	e.counters[what]++
	e.mu.Unlock()
}

// transportKey is the part of the config a client is built from.
func transportKey(c endpointConfig) string {
	return c.URL + "\x00" + c.SourceAddress + "\x00" + c.BindInterface + "\x00" + c.CACertificate + "\x00" + c.ClientCertificate + "\x00" + c.ClientKey + "\x00" + strconv.FormatUint(uint64(c.Timeout), 10)
}

// configure takes the endpoint's config from a new generation; the
// client is rebuilt lazily when the transport key moved.
func (e *endpoint) configure(c endpointConfig) {
	e.mu.Lock()
	e.cfg = c
	if transportKey(c) != e.key && e.client != nil {
		e.client.CloseIdleConnections()
		e.client = nil
	}
	e.mu.Unlock()
}

// dead reports whether the endpoint is skipped now.
func (e *endpoint) dead(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return now.Before(e.deadUntil)
}

// open builds the client from the config: the verifier parsed the
// trust and the pair at commit, so a failure here is a device the
// namespace lacks at the first dial, not here.
func (e *endpoint) open(unit time.Duration) (*http.Client, endpointConfig, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.cfg
	if e.client != nil {
		return e.client, c, nil
	}
	pool, err := trust(c.CACertificate)
	if err != nil { // covskip: the verifier refused it at commit
		return nil, c, err
	}
	pair, err := clientPair(c.ClientCertificate, c.ClientKey)
	if err != nil { // covskip: the verifier refused it at commit
		return nil, c, err
	}
	dialer := &net.Dialer{Control: aaa.BindToDevice(c.BindInterface)}
	if ip := net.ParseIP(c.SourceAddress); ip != nil {
		dialer.LocalAddr = &net.TCPAddr{IP: ip}
	}
	transport := &http.Transport{
		// No proxy from the environment (ADR 0054 point 2): the
		// subscriber's credentials go where the tree says.
		Proxy:       nil,
		DialContext: dialer.DialContext,
		// rfc8446 D.1, D.5 (HTA-20): 1.2 at least, the toolchain's
		// suites; rfc6750 5.3 (HTA-12): verification never off; the
		// server name is the URL's host (rfc8446 4.4.2.2, HTA-19).
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, Certificates: pair},
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: maxIdlePerHost,
		IdleConnTimeout:     90 * time.Second,
	}
	e.client = &http.Client{
		Transport: transport,
		Timeout:   time.Duration(c.Timeout) * unit,
		// rfc9110 15.4 (HTA-4): a 3xx is a failure by status.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	e.key = transportKey(c)
	return e.client, c, nil
}

// outcome is what one send came back with.
type outcome struct {
	status      int
	contentType string
	body        []byte
	// retryAfter is a 503's delay-seconds Retry-After (rfc9110 10.2.3),
	// zero when absent or an HTTP-date.
	retryAfter time.Duration
}

var (
	errTimeout   = errors.New("timeout")
	errTransport = errors.New("transport")
)

// post sends one document to the endpoint's resource and reads the
// reply within the bound (HTA-18). A timeout or a transport error is
// counted on the endpoint and returned as such; the status is the
// caller's to sort.
func (pr *Provider) post(e *endpoint, resource string, body []byte) (outcome, error) {
	client, c, err := e.open(pr.unit)
	if err != nil { // covskip: see open
		e.count("transport-errors")
		return outcome{}, fmt.Errorf("%w: %w", errTransport, err)
	}
	req, err := http.NewRequest(http.MethodPost, c.URL+resource, bytes.NewReader(body))
	if err != nil { // covskip: the URL's pattern admits only what NewRequest parses
		e.count("transport-errors")
		return outcome{}, fmt.Errorf("%w: %w", errTransport, err)
	}
	// rfc9110 8.3 (HTA-3), 12.5.1; the credentials preemptively on
	// every request (rfc9110 11.6.2, rfc7617 2.2, rfc6750 2.1; HTA-8,
	// HTA-11).
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	switch c.AuthenticationMethod {
	case "BASIC":
		req.SetBasicAuth(c.Username, c.Password)
	case "BEARER":
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			e.count("timeouts")
			return outcome{}, fmt.Errorf("%w: %s: %w", errTimeout, c.URL+resource, err)
		}
		e.count("transport-errors")
		return outcome{}, fmt.Errorf("%w: %s: %w", errTransport, c.URL+resource, err)
	}
	defer resp.Body.Close()
	out := outcome{status: resp.StatusCode}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		// The media type without its parameters (rfc9110 8.3.1).
		if mt, _, err := mime.ParseMediaType(ct); err == nil {
			out.contentType = mt
		}
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.ParseUint(ra, 10, 32); err == nil {
			out.retryAfter = time.Duration(secs) * pr.unit
		} else {
			pr.drop("retry-after http-date ignored")
		}
	}
	// One byte past the bound tells a reply that exceeds it from one
	// that fills it.
	out.body, err = io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes+1))
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			e.count("timeouts")
			return outcome{}, fmt.Errorf("%w: %s: reading the reply: %w", errTimeout, c.URL+resource, err)
		}
		e.count("transport-errors")
		return outcome{}, fmt.Errorf("%w: %s: reading the reply: %w", errTransport, c.URL+resource, err)
	}
	return out, nil
}

// markDead starts the endpoint's dead time (ADR 0054 point 3): a
// transport failure, a timeout or a 5xx; a 503's Retry-After extends
// it when longer (rfc9110 15.6.4, HTA-6). An endpoint already dead is
// extended (a probe that failed).
func (pr *Provider) markDead(e *endpoint, retryAfter time.Duration) {
	now := pr.now()
	e.mu.Lock()
	wasLive := e.deadSince.IsZero()
	if wasLive {
		e.deadSince = now
	}
	dead := time.Duration(e.cfg.DeadTime) * pr.unit
	if retryAfter > dead {
		dead = retryAfter
	}
	e.deadUntil = now.Add(dead)
	e.mu.Unlock()
	pr.log.Warn("http aaa endpoint dead", "endpoint", e.name, "dead_time", dead)
	if wasLive {
		pr.endpointChanged(e)
	}
}

// markAlive ends the dead time on any reply (the server answered,
// whatever it said).
func (pr *Provider) markAlive(e *endpoint) {
	e.mu.Lock()
	wasDead := !e.deadSince.IsZero()
	e.deadSince, e.deadUntil = time.Time{}, time.Time{}
	e.mu.Unlock()
	if wasDead {
		pr.log.Info("http aaa endpoint alive", "endpoint", e.name)
		pr.endpointChanged(e)
	}
}

// endpointChanged publishes the endpoint entry's state.changed (ADR
// 0044 point 3): dead-since moved. A counter never publishes.
func (pr *Provider) endpointChanged(e *endpoint) {
	if pr.bus == nil {
		return
	}
	pr.bus.Publish(bus.StateChanged("http-aaa", endpointEntry(e.name).String()))
}
