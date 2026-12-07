// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"crypto/hmac"
	"crypto/md5"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"layeh.com/radius"
	"layeh.com/radius/rfc2869"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// fakeServer is a RADIUS server on loopback that records every request
// it receives and answers with what the handler returns (nil: silence,
// the shape of a dead server). It stands in for FreeRADIUS the way the
// lab's container does for the suites.
type fakeServer struct {
	t       *testing.T
	conn    *net.UDPConn
	port    int
	secret  []byte
	mu      sync.Mutex
	raw     [][]byte
	from    []*net.UDPAddr
	handler func(req *radius.Packet, raw []byte) *radius.Packet
}

func newFakeServer(t *testing.T, secret string, handler func(req *radius.Packet, raw []byte) *radius.Packet) *fakeServer {
	t.Helper()
	// Every loopback address, so a group may list the same fake under
	// 127.0.0.1 and 127.0.0.2 (the server list is keyed by address).
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{t: t, conn: conn, port: conn.LocalAddr().(*net.UDPAddr).Port, secret: []byte(secret), handler: handler}
	t.Cleanup(func() { conn.Close() })
	go f.serve()
	return f
}

func (f *fakeServer) serve() {
	buf := make([]byte, 4096)
	for {
		n, from, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		raw := append([]byte(nil), buf[:n]...)
		f.mu.Lock()
		f.raw = append(f.raw, raw)
		f.from = append(f.from, from)
		h := f.handler
		f.mu.Unlock()
		req, err := radius.Parse(raw, f.secret)
		if err != nil {
			continue
		}
		if reply := h(req, raw); reply != nil {
			b, err := reply.Encode()
			if err != nil {
				panic(err)
			}
			f.conn.WriteToUDP(b, from)
		}
	}
}

// received is every request so far, parsed.
func (f *fakeServer) received() []*radius.Packet {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*radius.Packet, 0, len(f.raw))
	for _, raw := range f.raw {
		p, err := radius.Parse(raw, f.secret)
		if err != nil {
			f.t.Fatalf("server received a packet it cannot parse: %v", err)
		}
		out = append(out, p)
	}
	return out
}

func (f *fakeServer) rawReceived() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.raw...)
}

func (f *fakeServer) setHandler(h func(req *radius.Packet, raw []byte) *radius.Packet) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

// accept answers Accept with the attributes fill adds, signed the way
// FreeRADIUS does: Message-Authenticator computed with the request's
// authenticator in the field, then the Response Authenticator over the
// finished reply (rfc2869 5.14).
func accept(fill ...func(*radius.Packet)) func(req *radius.Packet, raw []byte) *radius.Packet {
	return answer(radius.CodeAccessAccept, fill...)
}

func answer(code radius.Code, fill ...func(*radius.Packet)) func(req *radius.Packet, raw []byte) *radius.Packet {
	return func(req *radius.Packet, _ []byte) *radius.Packet {
		p := req.Response(code)
		for _, f := range fill {
			f(p)
		}
		if code != radius.CodeAccountingResponse {
			signReply(p)
		}
		return p
	}
}

// signReply adds Message-Authenticator to a reply over the request's
// authenticator (which Response copied into the packet).
func signReply(p *radius.Packet) {
	rfc2869.MessageAuthenticator_Add(p, make([]byte, 16))
	b, _ := p.MarshalBinary()
	mac := hmac.New(md5.New, p.Secret)
	mac.Write(b)
	p.Attributes.Del(rfc2869.MessageAuthenticator_Type)
	rfc2869.MessageAuthenticator_Add(p, mac.Sum(nil))
}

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

// serverJSON is one server entry of a group's list.
func serverJSON(address string, port int, extra string) string {
	return fmt.Sprintf(`{"config": {"address": %q, "secret-key": "testing123", "auth-port": %d, "acct-port": %d, "timeout": 1, "retransmit-attempts": 2%s}}`, address, port, port, extra)
}

// labJSON is a configuration with the pools and service profiles the
// Accept reader checks against, group g1 over the given servers, and
// policy p with the radius selections given.
func labJSON(provider, radiusCfg string, servers ...string) string {
	list := ""
	for i, s := range servers {
		if i > 0 {
			list += ","
		}
		list += s
	}
	return `{"subscriber-management": {
	  "service-profiles": {"service-profile": [{"config": {"name": "basic"}}, {"config": {"name": "gold", "acct-interim-interval": 120}}]},
	  "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99"}}]},
	  "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
	  "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
	  "aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1", "dead-time": 2}, "servers": {"server": [` + list + `]}}]}},
	    "policies": {"policy": [{"config": {"name": "p", "authentication-provider": "` + provider + `", "username-format": "$remote-id$"}, "radius": {"config": {` + radiusCfg + `}}}]}}}}`
}

// newProvider is a provider over a fresh datastore holding js, its
// seconds scaled to 20 ms so a schedule runs in a blink.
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

func ipoeRequest() pipeline.AuthRequest {
	return pipeline.AuthRequest{SubscriberKey: "ac-1/02:00:00:00:00:07", Circuit: "ac-1", SubscriberProfile: "homes",
		ClientMAC: "02:00:00:00:00:07", OuterVlan: 100, InnerVlan: 7, AccountingSessionID: "sess-ac-1-020000000007-00112233aabbccdd",
		Evidence: pipeline.Evidence{CircuitID: "dslam1/7", RemoteID: "r-7", Hostname: "cpe-a"}}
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

// contextOf is the session context Commit would write for a request,
// as far as the provider reads it.
func contextOf(req pipeline.AuthRequest) *journalv1.SessionContext {
	return &journalv1.SessionContext{SubscriberKey: req.SubscriberKey, Circuit: req.Circuit, MacAddress: req.ClientMAC, Username: "r-7",
		AaaPolicy: "p", ServiceProfile: "basic", OuterVlan: req.OuterVlan, InnerVlan: req.InnerVlan, AccountingSessionId: req.AccountingSessionID,
		AuthEvidence: &journalv1.AuthEvidence{CircuitId: req.Evidence.CircuitID, RemoteId: req.Evidence.RemoteID, Hostname: req.Evidence.Hostname, PeerId: req.Evidence.PeerID},
		Ipv4Address:  "10.1.1.10", EstablishedAt: timestamppb.New(time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))}
}

// counted flattens the provider's counters the way the assertions
// read them: a server's by "group/address/name" with "dead-since" as
// unix seconds while dead, a group's and a policy's by their keys, the
// drops by reason.
func (pr *Provider) counted() map[string]uint64 {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	out := make(map[string]uint64, len(pr.counts)+len(pr.drops))
	for k, v := range pr.counts {
		out[k] = v
	}
	for k, v := range pr.drops {
		out[k] = v
	}
	for key, s := range pr.servers {
		s.mu.Lock()
		for k, v := range s.counters {
			out[key+"/"+k] = v
		}
		if !s.deadSince.IsZero() {
			out[key+"/dead-since"] = uint64(s.deadSince.Unix())
		}
		s.mu.Unlock()
	}
	return out
}
