// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"layeh.com/radius"

	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// The transport (research/radius.md, "Retransmit, identifier and
// source port", "Server order, dead time, recovery"; ADR 0033 point
// 1): one UDP socket per server, bound to its bind-interface and its
// source-address when set (research/radius-vrf.md: the device first,
// so the address is checked inside a VRF's table) and opened at first
// use (an unreachable server never stops the CP),
// whose 256 Identifiers are the outstanding-request space (rfc2865
// 2.5); a retransmission to the same server resends the same bytes
// (same Identifier and Request Authenticator, 2.5 MUST) on the
// server's timeout, attempts times; then the next server of the group
// in list order with a new request (new Identifier and Authenticator,
// the password hidden under that secret). A server that answered
// nothing through its schedule is dead for the group's dead time and
// skipped; the next real request after the dead time is the probe
// (2.6), or a Status-Server when the server says so (rfc5997 4.1).

type server struct {
	group, addr        string
	authPort, acctPort uint16
	secret             []byte
	source             net.IP
	// device is the bind-interface leaf: the device of the CP's own
	// namespace the socket is bound to, empty for an unbound socket.
	device       string
	timeout      time.Duration
	attempts     int
	statusServer bool

	mu sync.Mutex
	// The socket and its reader, nil until the first send; replies by
	// Identifier go to the waiter that holds it.
	conn    *net.UDPConn
	waiting map[byte]chan []byte
	// The free Identifiers; a request holds one until its reply or
	// its final timeout, the 257th waits behind the server's timeout.
	ids chan byte
	// Dead marking: since when, and until when it is skipped.
	deadSince, deadUntil time.Time
	// replies counts the valid replies received (markAlive), so a
	// timeout can tell a silent server from one that lost a request.
	replies  uint64
	probing  bool
	counters map[string]uint64
}

// group is one server group as the running configuration has it, its
// servers in failover order.
type group struct {
	name          string
	nasIdentifier string
	deadTime      time.Duration
	requireMA     bool
	servers       []*server
	// sources is every server's configured source-address, the
	// NAS-IP-Address values this group sends, which a dynamic
	// authorization request's NAS-IP-Address is checked against (das.go).
	sources []net.IP
	// attrMap is the group's attribute map (ADR 0123), nil without one:
	// its reply rules translate the group's Accepts and its clients'
	// CoA and Disconnect requests, its request and accounting rules add
	// to what the group is sent.
	attrMap *attrMap
}

const (
	kindAuth = iota
	kindAcct
)

var (
	errAllDead   = errors.New("every server of the group is dead")
	errQueueFull = errors.New("identifier space full")
	errTimeout   = errors.New("no reply through the schedule")
	errSocket    = errors.New("socket")
	// errUnreachable is a send the kernel refused (no route, no
	// neighbour): the server did not answer, so it is dead like one
	// that was silent through its schedule.
	errUnreachable = errors.New("unreachable")
)

func newServer(groupName, addr string) *server {
	s := &server{group: groupName, addr: addr, waiting: map[byte]chan []byte{}, ids: make(chan byte, 256), counters: map[string]uint64{}}
	for i := 0; i < 256; i++ {
		s.ids <- byte(i)
	}
	return s
}

func (s *server) count(what string) {
	s.mu.Lock()
	s.counters[what]++
	s.mu.Unlock()
}

// dead reports whether the server is skipped now: within its dead
// time, or past it while a Status-Server probe stands in for the
// request (research/radius.md: the request is the probe otherwise).
func (s *server) dead(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deadSince.IsZero() {
		return false
	}
	return now.Before(s.deadUntil) || s.statusServer
}

// open binds the socket at first use. A server whose source-address
// the host does not hold, or whose bind-interface its namespace lacks
// (ENODEV), is an error per send, counted, never fatal and never
// retried unbound (research/radius-vrf.md RVRF-9, Decisions 3).
func (s *server) open(pr *Provider) (*net.UDPConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn, nil
	}
	local := ":0"
	if s.source != nil {
		local = net.JoinHostPort(s.source.String(), "0")
	}
	lc := net.ListenConfig{Control: aaa.BindToDevice(s.device)}
	pc, err := lc.ListenPacket(context.Background(), "udp4", local)
	if err != nil {
		return nil, fmt.Errorf("radius %w for %s: %w", errSocket, s.addr, err)
	}
	conn := pc.(*net.UDPConn)
	s.conn = conn
	go s.read(pr, conn)
	return conn, nil
}

// read demultiplexes replies by Identifier to their waiters; a reply
// nobody waits for (late, or a duplicate after the waiter left) is
// counted and dropped (rfc2865 sec 3: silently discarded).
func (s *server) read(pr *Provider, conn *net.UDPConn) {
	buf := make([]byte, radius.MaxPacketLength)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 20 {
			s.count("malformed")
			continue
		}
		s.mu.Lock()
		ch := s.waiting[buf[1]]
		s.mu.Unlock()
		if ch == nil {
			s.count("unmatched-replies")
			pr.log.Debug("radius reply for no outstanding request", "server", s.addr, "id", buf[1])
			continue
		}
		select {
		case ch <- append([]byte(nil), buf[:n]...):
		default:
			s.count("unmatched-replies")
		}
	}
}

// acquire takes an Identifier, waiting up to the server's timeout for
// one when all 256 are outstanding (rfc2865 2.5: a second source
// port is the lever if this ever fills in the lab).
func (s *server) acquire() (byte, chan []byte, error) {
	select {
	case id := <-s.ids:
		ch := make(chan []byte, 4)
		s.mu.Lock()
		s.waiting[id] = ch
		s.mu.Unlock()
		return id, ch, nil
	case <-time.After(s.timeout):
		s.count("queue-overflow")
		return 0, nil, errQueueFull
	}
}

func (s *server) release(id byte) {
	s.mu.Lock()
	delete(s.waiting, id)
	s.mu.Unlock()
	s.ids <- id
}

// builder makes the packet for one send: the server (its secret) and
// the attempt, so an accounting record carries the delay of that
// send. The transport sets the Identifier and finishes the packet.
type builder func(s *server, attempt int) (*radius.Packet, error)

// finish is the last step of a packet: Message-Authenticator and the
// encoding for an Access-Request or Status-Server (rfc2869 5.14), the
// accounting Request Authenticator for an Accounting-Request (rfc2866
// sec 3, the codec's).
func finish(p *radius.Packet) ([]byte, error) {
	if p.Code == radius.CodeAccountingRequest {
		return p.Encode()
	}
	return sign(p)
}

// exchange runs one request through the group: servers in list order,
// the dead ones skipped, each tried on its schedule, the first valid
// reply returned with the server that gave it. Every server dead is
// the refusal of rule 8a (never an accept). rebuild makes every send
// a new packet (accounting, rfc2866 4.1: Acct-Delay-Time changes the
// Identifier); otherwise a retransmission is the same bytes.
func (pr *Provider) exchange(g *group, kind int, rebuild bool, build builder) (*radius.Packet, *server, error) {
	now := pr.now()
	unanswered := false
	for _, s := range g.servers {
		if s.dead(now) {
			continue
		}
		before := s.replied()
		reply, err := pr.send(g, s, kind, rebuild, build)
		switch {
		case err == nil:
			return reply, s, nil
		case errors.Is(err, errTimeout) && s.replied() != before:
			// The server answered other requests while this one ran
			// out its schedule: it is alive and this request was lost
			// (Brandon, 2026-12-10; research/radius-at-scale.md M6).
			// One Accounting-Request unanswered in 3.6 million marked
			// a group's only server dead and refused every
			// authentication for the dead time. The request fails by
			// itself, counted, and the next server is tried.
			s.count("timeouts-while-answering")
			unanswered = true
		case errors.Is(err, errTimeout), errors.Is(err, errUnreachable):
			pr.markDead(g, s)
		case errors.Is(err, errSocket):
			// A source address this host does not hold: this server
			// cannot be reached from here and the next may; logged,
			// counted, not a dead marking (the server did nothing).
			pr.log.Error("radius socket for the server could not be opened", "group", g.name, "server", s.addr, "err", err)
		default:
			return nil, s, err
		}
	}
	if kind == kindAuth {
		pr.countGroup(g.name, "refused")
	}
	if unanswered {
		return nil, nil, fmt.Errorf("radius: %w: %s", errTimeout, g.name)
	}
	return nil, nil, fmt.Errorf("radius: %w: %s", errAllDead, g.name)
}

// replied is how many valid replies the server has given: a request
// that times out reads it before and after, and a server that moved it
// meanwhile is answering.
func (s *server) replied() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replies
}

// markDead starts the server's dead time; a server already dead is
// extended (a probe that failed).
func (pr *Provider) markDead(g *group, s *server) {
	now := pr.now()
	s.mu.Lock()
	wasLive := s.deadSince.IsZero()
	if wasLive {
		s.deadSince = now
	}
	s.deadUntil = now.Add(g.deadTime)
	s.mu.Unlock()
	pr.log.Warn("radius server dead", "group", g.name, "server", s.addr, "dead_time", g.deadTime)
	if wasLive {
		pr.serverChanged(g, s)
	}
}

// markAlive ends the dead time on a validly signed reply (rfc5997
// 4.1: any such response returns the server to rotation).
func (pr *Provider) markAlive(g *group, s *server) {
	s.mu.Lock()
	s.replies++
	wasDead := !s.deadSince.IsZero()
	s.deadSince, s.deadUntil = time.Time{}, time.Time{}
	s.mu.Unlock()
	if wasDead {
		pr.log.Info("radius server alive", "group", g.name, "server", s.addr)
		pr.serverChanged(g, s)
	}
}

// serverChanged publishes the server entry's state.changed (ADR 0044
// point 3): dead-since moved. A counter never publishes, the counters
// are sampled.
func (pr *Provider) serverChanged(g *group, s *server) {
	if pr.bus == nil {
		return
	}
	pr.bus.Publish(bus.StateChanged("radius", serverEntry(g.name, s.addr).String()))
}

// send runs the schedule against one server: attempts sends, each
// waited on for the server's timeout, a reply that does not verify
// discarded with its counter and the wait continued. Returns the
// verified reply, errTimeout when the schedule ran out, or a build or
// socket error.
func (pr *Provider) send(g *group, s *server, kind int, rebuild bool, build builder) (*radius.Packet, error) {
	conn, err := s.open(pr)
	if err != nil {
		s.count("socket-errors")
		return nil, err
	}
	port := s.authPort
	if kind == kindAcct {
		port = s.acctPort
	}
	to := &net.UDPAddr{IP: net.ParseIP(s.addr), Port: int(port)}
	var wire []byte
	var id byte
	var replies chan []byte
	for attempt := 0; attempt < s.attempts; attempt++ {
		if attempt == 0 || rebuild {
			if attempt > 0 {
				s.release(id)
			}
			if id, replies, err = s.acquire(); err != nil {
				return nil, err
			}
			p, err := build(s, attempt)
			if err != nil {
				s.release(id)
				return nil, err
			}
			p.Identifier = id
			if wire, err = finish(p); err != nil { // covskip: a request's attributes are bounded by their leaves, far below the codec's 4096 octets
				s.release(id)
				return nil, fmt.Errorf("encode: %w", err)
			}
		}
		if attempt == 0 {
			s.count(requestCounter(kind, false))
		} else {
			s.count(requestCounter(kind, true))
		}
		if _, err := conn.WriteToUDP(wire, to); err != nil {
			// A neighbour that never answered ARP surfaces here as the
			// kernel's pending error on the next send.
			s.count("socket-errors")
			s.release(id)
			pr.sample.Warn("radius send refused by the kernel", "server", s.addr, "err", err)
			return nil, fmt.Errorf("%w: send to %s: %w", errUnreachable, s.addr, err)
		}
		deadline := time.After(s.timeout)
	wait:
		for {
			select {
			case raw := <-replies:
				reply, err := verify(raw, wire, s.secret, kind == kindAuth && g.requireMA)
				if err != nil {
					s.count(discardCounter(err))
					pr.sample.Warn("radius reply discarded", "group", g.name, "server", s.addr, "err", err)
					continue
				}
				if !pr.expectedCode(kind, reply.Code) {
					s.count("malformed")
					pr.sample.Warn("radius reply discarded", "group", g.name, "server", s.addr, "err", errUnexpectedCode, "code", reply.Code)
					continue
				}
				s.release(id)
				pr.markAlive(g, s)
				return reply, nil
			case <-deadline:
				break wait
			}
		}
	}
	s.release(id)
	s.count(timeoutCounter(kind))
	return nil, errTimeout
}

// expectedCode is the reply code a request admits: an Access-Request
// draws Accept, Reject or Challenge, an Accounting-Request an
// Accounting-Response (rfc2865 4.2 to 4.4, rfc2866 4.2); anything else
// is discarded as an invalid code (rfc2865 sec 3).
func (pr *Provider) expectedCode(kind int, code radius.Code) bool {
	if kind == kindAcct {
		return code == radius.CodeAccountingResponse
	}
	return code == radius.CodeAccessAccept || code == radius.CodeAccessReject || code == radius.CodeAccessChallenge
}

func requestCounter(kind int, retry bool) string {
	switch {
	case kind == kindAcct && retry:
		return "retried-accounting-requests"
	case kind == kindAcct:
		return "accounting-requests"
	case retry:
		return "retried-access-requests"
	}
	return "access-requests"
}

func timeoutCounter(kind int) string {
	if kind == kindAcct {
		return "timeout-accounting-requests"
	}
	return "timeout-access-requests"
}

// discardCounter is the module's counter for a discarded reply:
// invalid-authenticator for the two signatures, malformed for the
// rest (rfc2865 1.2: every discard counted).
func discardCounter(err error) string {
	if errors.Is(err, errNotAuthentic) || errors.Is(err, errBadMessageAuth) || errors.Is(err, errNoMessageAuth) {
		return "invalid-authenticator"
	}
	return "malformed"
}

// probe sends one Status-Server to a dead server whose dead time has
// passed (rfc5997 sec 3, 4.1: a new Identifier and Authenticator, never
// retransmitted); a validly signed Access-Accept or Accounting-Response
// returns it to rotation, silence extends the dead time.
func (pr *Provider) probe(g *group, s *server) {
	s.mu.Lock()
	if s.probing {
		s.mu.Unlock()
		return
	}
	s.probing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.probing = false
		s.mu.Unlock()
	}()
	s.count("status-server-probes")
	_, err := pr.send(g, &server{group: s.group, addr: s.addr, authPort: s.authPort, acctPort: s.acctPort, secret: s.secret, source: s.source, device: s.device,
		timeout: s.timeout, attempts: 1, conn: s.conn, waiting: s.waiting, ids: s.ids, counters: s.counters}, kindAuth, false,
		func(_ *server, _ int) (*radius.Packet, error) {
			p := radius.New(radius.CodeStatusServer, s.secret)
			b, err := statusServer(g, s)
			if err != nil { // covskip: the probe's three attributes never fail to encode
				return nil, err
			}
			parsed, _ := radius.Parse(b, s.secret)
			p.Attributes = parsed.Attributes
			return p, nil
		})
	if err != nil {
		pr.markDead(g, s)
		return
	}
	pr.markAlive(g, s)
}
