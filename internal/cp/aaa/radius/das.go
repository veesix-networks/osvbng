// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/ipv4"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc3576"
	"layeh.com/radius/rfc6911"

	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// The dynamic authorization server (rfc5176; ADR 0045;
// design/pppoe-and-radius.md "Dynamic authorization and Disconnect"
// and "CoA"). It lives beside the provider because this is the one
// package allowed the codec (ADR 0033 point 1): it owns the socket,
// the client table, both authenticators, the duplicate cache, the
// Event-Timestamp check, the attribute tables and the Error-Cause
// mapping, and never reads a session. A Disconnect-Request becomes a
// pipeline.Match handed to the core's Disconnect, a CoA-Request a
// Match and a pipeline.Change handed to its Change; the core's outcome
// becomes the reply.
//
// Resilience contract (rule 10): nothing here is per UP or per
// session; a Disconnect is the routine, which withdraws from every
// member, and a CoA's entities reach every member as one batch. The duplicate cache is in memory on the leader and a
// failover forgets it (ADR 0045 consequences).

// Core is the core's half (pipeline.Pipeline's Disconnect and Change).
type Core interface {
	Disconnect(m pipeline.Match, class [][]byte) (pipeline.Disconnected, error)
	Change(m pipeline.Match, c pipeline.Change) (pipeline.Changed, error)
}

// DAS is the server. Only the shard leader runs it (ADR 0011: the CP
// process is the leader today).
type DAS struct {
	log *slog.Logger
	// Storm-shaped warnings and errors, one line per message per
	// interval (design/cp-performance-and-logging.md logging rule 4).
	sample *logging.Sampler
	pr     *Provider
	core   Core
	now    func() time.Time

	mu   sync.Mutex
	conn *net.UDPConn
	// pc is conn with the destination address of every datagram
	// (IP_PKTINFO), so a reply can leave from the address the request
	// was sent to when the socket is on the unspecified address (ADR
	// 0056).
	pc    *ipv4.PacketConn
	bound string
	// failed is the endpoint whose bind last failed, so the error is
	// logged once per endpoint rather than every tick.
	failed string
	cache  map[cacheKey]*cacheEntry
	// counts is per client by the schema's leaf name, causes the NAKs
	// per client by Error-Cause, drops the discards with no client.
	counts map[string]map[string]uint64
	causes map[string]map[uint32]uint64
	drops  map[string]uint64
	work   chan job
}

// The duplicate cache key (rfc5176 2.3 Identifier: source address,
// source port and Identifier).
type cacheKey struct {
	addr netip.AddrPort
	id   byte
}

// cacheEntry is one request seen inside the window: its Request
// Authenticator and the reply, nil while the request is in progress.
type cacheEntry struct {
	auth  [16]byte
	at    time.Time
	reply []byte
}

// job is one validated request waiting for the core.
type job struct {
	pc  *ipv4.PacketConn
	src netip.AddrPort
	// dst is the address the request was sent to, the reply's source
	// (ADR 0056); nil when the kernel gave none.
	dst    net.IP
	client string
	cl     dasClientConfig
	req    *radius.Packet
	secret []byte
	v      *view
}

// queueDepth bounds the requests waiting for the core; a request that
// finds it full is NAKed 506 at once (research/coa-disconnect.md,
// "Work and backpressure": an honest "not now", never a silent drop).
const queueDepth = 256

// maxPacket is rfc5176 2.3's maximum Length.
const maxPacket = 4096

// NewDAS builds the server over the provider (its per-generation view
// carries the configuration) and the core.
func NewDAS(log *slog.Logger, pr *Provider, core Core) *DAS {
	return &DAS{log: log, sample: logging.NewSampler(log), pr: pr, core: core, now: time.Now, cache: map[cacheKey]*cacheEntry{},
		counts: map[string]map[string]uint64{}, causes: map[string]map[uint32]uint64{}, drops: map[string]uint64{}, work: make(chan job, queueDepth)}
}

// Run binds, rebinds or closes the socket against the running tree and
// sweeps the cache once a second, and runs the worker that hands
// requests to the core in arrival order, until ctx ends.
func (d *DAS) Run(ctx context.Context) {
	go d.worker(ctx)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		d.sync()
		d.sweep()
		select {
		case <-ctx.Done():
			d.mu.Lock()
			if d.conn != nil {
				d.conn.Close()
				d.conn = nil
			}
			d.mu.Unlock()
			return
		case <-t.C:
		}
	}
}

// sync makes the socket match the configuration: enabled binds it on
// listen-address, or on the unspecified address when none is set (ADR
// 0056: every address of this replica, the reply from the one the
// request was sent to), any change rebinds (the bind-interface
// included: the listener is bound to the device before its address,
// research/radius-vrf.md RVRF-4, Decisions 5), disabled closes. A
// change is hitless for the clients (ADR 0045 point 2): a request in
// flight is answered on the socket it arrived on.
func (d *DAS) sync() {
	cfg := d.pr.current().das.Config
	want, endpoint := "", ""
	if cfg.Enabled {
		addr := cfg.ListenAddress
		if addr == "" {
			addr = "0.0.0.0"
		}
		endpoint = net.JoinHostPort(addr, strconv.Itoa(int(cfg.Port)))
		want = endpoint
		if cfg.BindInterface != "" {
			want += "%" + cfg.BindInterface
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if want == d.bound {
		return
	}
	if d.conn != nil {
		d.conn.Close()
		d.conn, d.pc, d.bound = nil, nil, ""
		d.log.Info("radius dynamic authorization server closed")
	}
	if want == "" {
		d.failed = ""
		return
	}
	lc := net.ListenConfig{Control: aaa.BindToDevice(cfg.BindInterface)}
	pc, err := lc.ListenPacket(context.Background(), "udp4", endpoint)
	if err != nil {
		if d.failed != want {
			d.log.Error("radius dynamic authorization server cannot bind, retrying every second", "listen", want, "err", err)
		}
		d.failed = want
		return
	}
	conn := pc.(*net.UDPConn)
	p := ipv4.NewPacketConn(conn)
	// The destination address with every datagram (IP_PKTINFO), the
	// reply's source on the unspecified address (ADR 0056 point 1).
	if err := p.SetControlMessage(ipv4.FlagDst, true); err != nil { // covskip: Linux always takes IP_PKTINFO on a UDP socket
		conn.Close()
		d.log.Error("radius dynamic authorization server cannot read destination addresses, retrying every second", "listen", want, "err", err)
		d.failed = want
		return
	}
	d.conn, d.pc, d.bound, d.failed = conn, p, want, ""
	d.log.Info("radius dynamic authorization server listening", "listen", want)
	go d.read(p)
}

// sweep forgets cache entries older than the window (rfc5176 6.3: the
// duplicate window is the Event-Timestamp window).
func (d *DAS) sweep() {
	window := d.window(d.pr.current())
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, e := range d.cache {
		if now.Sub(e.at) > window {
			delete(d.cache, k)
		}
	}
}

func (d *DAS) window(v *view) time.Duration {
	return time.Duration(v.das.Config.ReplayWindow) * time.Second
}

// read handles every datagram until the socket closes: one RADIUS
// packet per datagram (rfc5176 2.3), with the address it was sent to.
func (d *DAS) read(p *ipv4.PacketConn) {
	buf := make([]byte, 65535)
	for {
		n, cm, from, err := p.ReadFrom(buf)
		if err != nil {
			return
		}
		// The source as a 4-byte address, the duplicate cache's key
		// shape (ReadFrom hands a 16-byte IPv4 address).
		a := from.(*net.UDPAddr).AddrPort()
		src := netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
		var dst net.IP
		if cm != nil {
			dst = cm.Dst
		}
		d.handle(p, append([]byte(nil), buf[:n]...), src, dst)
	}
}

// discard is a silently discarded request (rfc5176 1.3): counted, and
// logged at debug with its contents.
func (d *DAS) discard(client, leaf string, src netip.AddrPort, b []byte) {
	d.mu.Lock()
	if client == "" {
		d.drops[leaf]++
	} else {
		d.countLocked(client, leaf)
	}
	d.mu.Unlock()
	d.log.Debug("radius dynamic authorization request discarded", "reason", leaf, "source", src.String(), "packet", hex.EncodeToString(b))
}

func (d *DAS) countLocked(client, leaf string) {
	if d.counts[client] == nil {
		d.counts[client] = map[string]uint64{}
	}
	d.counts[client][leaf]++
}

// handle validates one datagram in rfc5176's order; every failure is
// a silent discard with its counter. A valid request is answered from
// the cache when it is a duplicate, else queued for the core.
func (d *DAS) handle(p *ipv4.PacketConn, b []byte, src netip.AddrPort, dst net.IP) {
	v := d.pr.current()
	// The secret is chosen by the source address (rfc5176 2.3, 6.1); a
	// source with no client is untrusted and MUST be discarded (6.1,
	// rfc2865 sec 3).
	client, ok := d.client(v, src.Addr())
	if !ok {
		d.discard("", "unknown-source", src, b)
		return
	}
	addr := src.Addr().Unmap().String()
	// Length is 20 to 4096; a packet shorter than Length is discarded,
	// octets beyond it are padding (rfc5176 2.3 Length).
	if len(b) < 20 {
		d.discard("", "malformed", src, b)
		return
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if length < 20 || length > maxPacket || length > len(b) {
		d.discard("", "malformed", src, b)
		return
	}
	wire := b[:length]
	// Only Disconnect-Request and CoA-Request reach a DAS (rfc5176 2.3
	// Code).
	code := radius.Code(wire[0])
	if code != radius.CodeDisconnectRequest && code != radius.CodeCoARequest {
		d.discard("", "invalid-code", src, wire)
		return
	}
	secret := []byte(client.Config.SecretKey)
	// The Request Authenticator as for an Accounting-Request (rfc5176
	// 2.3, rfc2866 sec 3); a mismatch is discarded (research/
	// coa-disconnect.md DA-4, our choice).
	if !radius.IsAuthenticRequest(wire, secret) {
		d.discard(addr, "invalid-authenticator", src, wire)
		return
	}
	req, err := radius.Parse(wire, secret)
	if err != nil {
		d.discard("", "malformed", src, wire)
		return
	}
	// Message-Authenticator (rfc5176 3.4): verified whenever present,
	// required when the client says so. Nothing failing here touches
	// the cache (rfc5080 2.2.2).
	switch n := len(all(req, rfc2869.MessageAuthenticator_Type)); {
	case n > 1:
		d.discard("", "malformed", src, wire)
		return
	case n == 1 && !requestMessageAuthentic(wire, secret):
		d.discard(addr, "invalid-authenticator", src, wire)
		return
	case n == 0 && client.Config.RequireMessageAuthenticator:
		d.discard(addr, "invalid-authenticator", src, wire)
		return
	}
	window := d.window(v)
	now := d.now()
	key := cacheKey{addr: src, id: req.Identifier}
	d.mu.Lock()
	if e := d.cache[key]; e != nil && e.auth == req.Authenticator && now.Sub(e.at) <= window {
		// A duplicate (rfc5176 2.3, rfc5080 2.2.2): the cached reply is
		// sent again without reprocessing; one still in progress is
		// discarded.
		d.countLocked(addr, "duplicates")
		reply := e.reply
		d.mu.Unlock()
		if reply != nil {
			d.send(p, dst, src, reply)
		}
		return
	}
	d.mu.Unlock()
	// Event-Timestamp within the window either way (rfc5176 6.3,
	// rfc2869 5.3: seconds since 1970 UTC); absent, discarded only when
	// required.
	stamps := all(req, rfc2869.EventTimestamp_Type)
	switch {
	case len(stamps) == 0 && v.das.Config.RequireEventTimestamp,
		len(stamps) > 1,
		len(stamps) == 1 && (len(stamps[0]) != 4 || absDuration(now.Sub(time.Unix(int64(binary.BigEndian.Uint32(stamps[0])), 0))) > window):
		d.discard(addr, "stale-timestamps", src, wire)
		return
	}
	d.mu.Lock()
	// A new Request Authenticator on the key replaces the entry
	// (rfc5080 2.2.2), which is also a DAC that wrapped its 256
	// Identifiers inside the window (rfc5176 6.3).
	d.cache[key] = &cacheEntry{auth: req.Authenticator, at: now}
	if code == radius.CodeDisconnectRequest {
		d.countLocked(addr, "disconnect-requests")
	} else {
		d.countLocked(addr, "coa-requests")
	}
	d.mu.Unlock()
	j := job{pc: p, src: src, dst: dst, client: addr, cl: client, req: req, secret: secret, v: v}
	select {
	case d.work <- j:
	default:
		d.finish(j, nak(req), rfc3576.ErrorCause_Value_ResourcesUnavailable)
	}
}

// client is the configured client for an exact source address.
func (d *DAS) client(v *view, a netip.Addr) (dasClientConfig, bool) {
	for _, c := range v.das.Clients.Client {
		if ca, err := netip.ParseAddr(c.Config.Address); err == nil && ca == a.Unmap() {
			return c, true
		}
	}
	return dasClientConfig{}, false
}

// requestMessageAuthentic verifies a request's Message-Authenticator:
// HMAC-MD5 under the secret over the packet with the Request
// Authenticator and the attribute's value both sixteen zero octets
// (rfc5176 3.4).
func requestMessageAuthentic(wire, secret []byte) bool {
	ma, at := messageAuthenticator(wire)
	if at < 0 {
		return false
	}
	signed := append([]byte(nil), wire...)
	clear(signed[4:20])
	clear(signed[at : at+messageAuthenticatorLen])
	mac := hmac.New(md5.New, secret)
	mac.Write(signed)
	return subtle.ConstantTimeCompare(mac.Sum(nil), ma) == 1
}

// all is every value of one attribute type, in packet order.
func all(p *radius.Packet, t radius.Type) []radius.Attribute {
	var out []radius.Attribute
	for _, avp := range p.Attributes {
		if avp.Type == t {
			out = append(out, avp.Attribute)
		}
	}
	return out
}

func absDuration(x time.Duration) time.Duration {
	if x < 0 {
		return -x
	}
	return x
}

func (d *DAS) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-d.work:
			d.answer(j)
		}
	}
}

// answer runs one request through the core and replies.
func (d *DAS) answer(j job) {
	r, cause := readRequest(j.v, j.cl, j.req)
	d.pr.countAll(r.mapCounts)
	if cause != 0 {
		d.finish(j, nak(j.req), cause)
		return
	}
	for _, reason := range r.drops {
		d.pr.drop(reason)
	}
	if j.req.Code == radius.CodeCoARequest {
		d.change(j, r)
		return
	}
	res, err := d.core.Disconnect(r.m, r.class)
	switch {
	case errors.Is(err, pipeline.ErrNoSession):
		d.finish(j, nak(j.req), rfc3576.ErrorCause_Value_SessionContextNotFound)
	case err != nil:
		d.sample.Warn("radius disconnect refused, resources unavailable", "client", j.client, "err", err)
		d.finish(j, nak(j.req), rfc3576.ErrorCause_Value_ResourcesUnavailable)
	default:
		if d.log.Enabled(context.Background(), slog.LevelDebug) {
			d.log.Debug("radius disconnect acknowledged", "client", j.client, "ended", res.Ended, "already_ending", res.Ending)
		}
		d.finish(j, radius.CodeDisconnectACK, 0)
	}
}

// change runs a CoA through the core (ADR 0045 points 6, 8 and 9): the
// ACK once every matched session's change is journaled and its entity
// asserted, or nothing changed because nothing differed (TR-459 4.5.33
// step 2); a profile the configuration lacks is 407, no session in
// scope 503, anything else (a lock or the journal refused) 506.
func (d *DAS) change(j job, r dasRequest) {
	res, err := d.core.Change(r.m, r.change)
	switch {
	case errors.Is(err, pipeline.ErrNoSession):
		d.finish(j, radius.CodeCoANAK, rfc3576.ErrorCause_Value_SessionContextNotFound)
	case errors.Is(err, pipeline.ErrUnchangeable):
		// An L2GW line takes no policy (ADR 0091 point 5, L2GW-8):
		// rfc5176 3.5's 405.
		d.finish(j, radius.CodeCoANAK, rfc3576.ErrorCause_Value_UnsupportedService)
	case errors.Is(err, pipeline.ErrUnknownProfile), errors.Is(err, pipeline.ErrUnknownNatPool), errors.Is(err, pipeline.ErrNatPoolExhausted), errors.Is(err, pipeline.ErrUnknownQos):
		// A profile or a pool the configuration lacks, and a pool with no
		// block for the session (ADR 0062 point 10: the session untouched).
		d.finish(j, radius.CodeCoANAK, errorCauseInvalidAttributeValue)
	case err != nil:
		d.sample.Warn("radius coa refused, resources unavailable", "client", j.client, "err", err)
		d.finish(j, radius.CodeCoANAK, rfc3576.ErrorCause_Value_ResourcesUnavailable)
	default:
		if d.log.Enabled(context.Background(), slog.LevelDebug) {
			d.log.Debug("radius coa acknowledged", "client", j.client, "changed", res.Changed, "unchanged", res.Unchanged)
		}
		d.finish(j, radius.CodeCoAACK, 0)
	}
}

// nak is the request's NAK code.
func nak(req *radius.Packet) radius.Code {
	if req.Code == radius.CodeCoARequest {
		return radius.CodeCoANAK
	}
	return radius.CodeDisconnectNAK
}

// finish builds, sends and caches the reply, and counts it.
func (d *DAS) finish(j job, code radius.Code, cause rfc3576.ErrorCause) {
	b, err := buildReply(j.req, code, j.secret, cause)
	if err != nil {
		// The request's Proxy-States filled it so close to 4096 that
		// our own attributes do not fit (rfc5176 2.3 Length): there is
		// no reply that echoes them all (3.1), so none is sent and the
		// cache entry stays in progress for the window.
		d.sample.Warn("radius dynamic authorization reply too long to send", "client", j.client, "err", err)
		return
	}
	d.mu.Lock()
	if e := d.cache[cacheKey{addr: j.src, id: j.req.Identifier}]; e != nil && e.auth == j.req.Authenticator {
		e.reply = b
	}
	leaf := map[radius.Code]string{radius.CodeDisconnectACK: "disconnect-acks", radius.CodeDisconnectNAK: "disconnect-naks", radius.CodeCoAACK: "coa-acks", radius.CodeCoANAK: "coa-naks"}[code]
	d.countLocked(j.client, leaf)
	if cause != 0 {
		if d.causes[j.client] == nil {
			d.causes[j.client] = map[uint32]uint64{}
		}
		d.causes[j.client][uint32(cause)]++
	}
	d.mu.Unlock()
	if cause != 0 && d.log.Enabled(context.Background(), slog.LevelDebug) {
		d.log.Debug("radius dynamic authorization refused", "client", j.client, "code", code.String(), "error_cause", causeName(cause))
	}
	d.send(j.pc, j.dst, j.src, b)
}

// send writes a reply from the address the request was sent to (from)
// on the socket the request arrived on, so its source is the request's
// destination with the ports reversed (rfc5176 2.3) whether the socket
// is bound to that address or to the unspecified one (ADR 0056).
func (d *DAS) send(p *ipv4.PacketConn, from net.IP, to netip.AddrPort, b []byte) {
	var cm *ipv4.ControlMessage
	if from != nil {
		cm = &ipv4.ControlMessage{Src: from}
	}
	if _, err := p.WriteTo(b, cm, net.UDPAddrFromAddrPort(to)); err != nil {
		d.sample.Warn("radius dynamic authorization reply not sent", "destination", to.String(), "err", err)
	}
}

// buildReply encodes an ACK or NAK: Message-Authenticator first, every
// Proxy-State of the request in order (rfc5176 3.1), the State of a
// CoA-Request (3.3), then Error-Cause on a NAK or Acct-Terminate-Cause
// Admin-Reset on a Disconnect-ACK (2.1). Message-Authenticator is
// HMAC-MD5 over the reply with the request's authenticator in the
// header (3.4), then the Response Authenticator is MD5 over the
// finished reply (2.3).
func buildReply(req *radius.Packet, code radius.Code, secret []byte, cause rfc3576.ErrorCause) ([]byte, error) {
	rp := req.Response(code)
	rp.Secret = secret
	rp.Add(rfc2869.MessageAuthenticator_Type, make(radius.Attribute, messageAuthenticatorLen))
	for _, ps := range all(req, rfc2865.ProxyState_Type) {
		rp.Add(rfc2865.ProxyState_Type, ps)
	}
	if req.Code == radius.CodeCoARequest {
		if st, ok := req.Lookup(rfc2865.State_Type); ok {
			rp.Add(rfc2865.State_Type, st)
		}
	}
	switch {
	case cause != 0:
		rfc3576.ErrorCause_Add(rp, cause)
	case code == radius.CodeDisconnectACK:
		rfc2866.AcctTerminateCause_Add(rp, rfc2866.AcctTerminateCause_Value_AdminReset)
	}
	b, err := rp.MarshalBinary()
	if err != nil {
		return nil, err
	}
	// MarshalBinary copies the request's authenticator into the header;
	// the attribute's value starts at octet 22.
	mac := hmac.New(md5.New, secret)
	mac.Write(b)
	copy(b[22:22+messageAuthenticatorLen], mac.Sum(nil))
	h := md5.New()
	h.Write(b)
	h.Write(secret)
	copy(b[4:20], h.Sum(nil))
	return b, nil
}

// The attribute types the Disconnect table admits (rfc5176 3, 3.6;
// research/coa-disconnect.md, the identification set). Every other
// type is 401.
const (
	attrUserName        = rfc2865.UserName_Type
	attrNASIPAddress    = rfc2865.NASIPAddress_Type
	attrFramedIP        = rfc2865.FramedIPAddress_Type
	attrClass           = rfc2865.Class_Type
	attrVendorSpecific  = rfc2865.VendorSpecific_Type
	attrCallingStation  = rfc2865.CallingStationID_Type
	attrNASIdentifier   = rfc2865.NASIdentifier_Type
	attrProxyState      = rfc2865.ProxyState_Type
	attrAcctSessionID   = rfc2866.AcctSessionID_Type
	attrEventTimestamp  = rfc2869.EventTimestamp_Type
	attrMessageAuth     = rfc2869.MessageAuthenticator_Type
	attrNASPortID       = rfc2869.NASPortID_Type
	attrFramedIPv6Pfx   = rfc3162.FramedIPv6Prefix_Type
	attrFramedIPv6Addr  = rfc6911.FramedIPv6Address_Type
	dslForumSubAttrsMin = 2
)

// errorCauseInvalidAttributeValue is rfc5176 3.5's 407, which layeh's
// generated table lacks.
const errorCauseInvalidAttributeValue rfc3576.ErrorCause = 407

// causeName is the Error-Cause's name for the log line.
func causeName(c rfc3576.ErrorCause) string {
	if c == errorCauseInvalidAttributeValue {
		return "Invalid-Attribute-Value"
	}
	return rfc3576.ErrorCause_Strings[c]
}

// The CoA-mutable integers (research/coa-disconnect.md, the CoA-mutable
// set) and the minimum interim interval (rfc2869 5.16).
const (
	attrServiceType    = rfc2865.ServiceType_Type
	attrState          = rfc2865.State_Type
	attrFilterID       = rfc2865.FilterID_Type
	attrSessionTimeout = rfc2865.SessionTimeout_Type
	attrIdleTimeout    = rfc2865.IdleTimeout_Type
	attrInterim        = rfc2869.AcctInterimInterval_Type
	minInterim         = 60
)

// dasRequest is a request read into the core's terms: the Match, the
// Class a Disconnect carries into the Stop, a CoA's Change, and the
// provider's drop reasons the reading counted (the Accept's).
type dasRequest struct {
	m      pipeline.Match
	class  [][]byte
	change pipeline.Change
	drops  []string
	// mapCounts are the attribute map's rule counters to increment,
	// whatever the answer (ADR 0123 point 7).
	mapCounts []string
}

// readRequest reads a Disconnect-Request's or a CoA-Request's
// attributes, or the Error-Cause that refuses it (rfc5176 2.3
// Attributes, 3, 3.5, 3.6; ADR 0045 points 5, 7 and 8): 405 for any
// Service-Type in a CoA (DA-26, so Authorize Only is never ACKed, 3.2),
// 401 for an attribute outside the code's table (DA-15, DA-22, DA-29),
// 404 for an identification attribute repeated or malformed, 407 for a
// mutable value we cannot apply (an integer that is not four octets,
// one repeated, rfc5080 2.4's one profile), 402 with no session
// identification attribute or a CoA that changes nothing (3), 403 for
// a NAS identity that is not the client's group's (3.5). The scope is
// the client's group (ADR 0045 point 3).
func readRequest(v *view, cl dasClientConfig, req *radius.Packet) (dasRequest, rfc3576.ErrorCause) {
	var r dasRequest
	m := &r.m
	coa := req.Code == radius.CodeCoARequest
	var nasID, profile, filterID string
	var nasIP net.IP
	seen := map[string]bool{}
	unsupported, invalid, identified := false, false, false
	serviceType, cannotApply, changed := false, false, false
	// The map of the client's group rewrites what it matches into
	// osvbng's own attributes before the table below reads them (ADR
	// 0123 point 5, RAM-6): a mapped attribute is then applied, or
	// refused 401 or 407, exactly as its native attribute; a matched
	// value it cannot read is a value that cannot be applied, 407
	// (rfc5176 3.5). A vendor attribute it does not match stays and is
	// 401 as before.
	if g := v.groups[cl.Config.ServerGroup]; g != nil {
		var ev mapEvents
		req, ev = g.attrMap.translate(req)
		r.mapCounts = ev.counts
		cannotApply = ev.unusable
	}
	// once marks one identification value; a second is 404.
	once := func(name string) bool {
		if seen[name] {
			invalid = true
			return false
		}
		seen[name] = true
		return true
	}
	// onceValue marks one mutable value; a second is 407: two values
	// for one authorization cannot both be applied.
	onceValue := func(name string) bool {
		if seen[name] {
			cannotApply = true
			return false
		}
		seen[name] = true
		changed = true
		return true
	}
	// integer reads a mutable 32-bit value (rfc2865 5: four octets).
	integer := func(name string, a radius.Attribute) (*uint32, bool) {
		if len(a) != 4 {
			cannotApply = true
			return nil, false
		}
		if !onceValue(name) {
			return nil, false
		}
		n := binary.BigEndian.Uint32(a)
		return &n, true
	}
	text := func(a radius.Attribute) (string, bool) {
		if len(a) == 0 || !utf8.Valid(a) {
			invalid = true
			return "", false
		}
		return string(a), true
	}
	for _, avp := range req.Attributes {
		a := avp.Attribute
		switch avp.Type {
		case attrProxyState, attrMessageAuth, attrEventTimestamp:
			// The DAS's own (rfc5176 3.1, 3.4, 6.3), never a match.
		case attrClass:
			// A Disconnect's goes into the Stop (3.6 Note 4); a CoA's
			// replaces every Class (Note 3, DA-38).
			if len(a) == 0 {
				invalid = true
				continue
			}
			r.class = append(r.class, append([]byte(nil), a...))
			changed = true
		case attrState:
			// Echoed in a CoA-ACK or NAK, never interpreted (3.3,
			// DA-14); not in a Disconnect's table.
			unsupported = unsupported || !coa
		case attrServiceType:
			// Any Service-Type in a CoA is 405 (2.2, 3.2, DA-26); in a
			// Disconnect it is 0 in the table, so 401 (DA-28).
			serviceType = serviceType || coa
			unsupported = unsupported || !coa
		case attrFilterID:
			// The profile when Veesix-Service-Profile is absent, the
			// Accept's rule (rfc2865 5.11).
			if !coa {
				unsupported = true
			} else if s, ok := text(a); ok && onceValue("filter-id") {
				filterID = s
			}
		case attrSessionTimeout, attrIdleTimeout, attrInterim:
			if !coa {
				unsupported = true
				continue
			}
			switch avp.Type {
			case attrSessionTimeout:
				// N more seconds from receipt, 0 lifts the limit (ADR
				// 0045 point 8; rfc2865 5.27 defines it for the Accept).
				r.change.SessionTimeout, _ = integer("session-timeout", a)
			case attrIdleTimeout:
				r.change.IdleTimeout, _ = integer("idle-timeout", a)
			default:
				// Never below 60 (rfc2869 5.16, DA-37), as in the Accept;
				// the profile's local value still overrides it (2.1),
				// which the core applies.
				if n, ok := integer("acct-interim-interval", a); ok {
					if *n < minInterim {
						r.drops = append(r.drops, "acct-interim-interval floored at 60")
						*n = minInterim
					}
					r.change.AcctInterimInterval = n
				}
			}
		case attrNASIdentifier:
			if s, ok := text(a); ok && once("nas-identifier") {
				nasID = s
			}
		case attrNASIPAddress:
			if len(a) != net.IPv4len {
				invalid = true
			} else if once("nas-ip-address") {
				nasIP = net.IP(a)
			}
		case attrAcctSessionID:
			if s, ok := text(a); ok && once("acct-session-id") {
				m.AcctSessionID, identified = s, true
			}
		case attrUserName:
			if s, ok := text(a); ok && once("user-name") {
				m.UserName, identified = s, true
			}
		case attrNASPortID:
			if s, ok := text(a); ok && once("nas-port-id") {
				m.NASPortID, identified = s, true
			}
		case attrFramedIP:
			// Section 3 lists it and section 7's trace uses it although
			// the 3.6 table marks it 0 (research/coa-disconnect.md): it
			// identifies, it never assigns (Note 6, DA-20).
			ip, ok := netip.AddrFromSlice(a)
			if len(a) != net.IPv4len || !ok {
				invalid = true
			} else if once("framed-ip-address") {
				m.IPv4, identified = ip, true
			}
		case attrFramedIPv6Addr:
			ip, ok := netip.AddrFromSlice(a)
			if len(a) != net.IPv6len || !ok {
				invalid = true
			} else if once("framed-ipv6-address") {
				m.IPv6Address, identified = ip, true
			}
		case attrFramedIPv6Pfx:
			n, err := radius.IPv6Prefix(a)
			if err != nil {
				invalid = true
				continue
			}
			addr, _ := netip.AddrFromSlice(n.IP.To16())
			bits, _ := n.Mask.Size()
			if once("framed-ipv6-prefix") {
				m.IPv6Prefix, identified = netip.PrefixFrom(addr, bits).Masked(), true
			}
		case attrCallingStation:
			s, ok := text(a)
			if !ok {
				continue
			}
			mac, ok := parseMAC(s)
			if !ok {
				invalid = true
			} else if once("calling-station-id") {
				m.MAC, identified = mac, true
			}
		case attrVendorSpecific:
			// The DSL Forum pair identifies (rfc4679 3.3.1, DA-21); our
			// Veesix-Service-Profile is a CoA's profile (ADR 0045 point
			// 8) and not in a Disconnect's table (DA-21); any other
			// vendor or sub-type is 401.
			vendor, value, err := radius.VendorSpecific(a)
			if err != nil {
				invalid = true
				continue
			}
			if vendor == veesixVendorID {
				for len(value) > 0 {
					if len(value) < 2 || int(value[1]) < 2 || int(value[1]) > len(value) {
						invalid = true
						break
					}
					sub, body := value[0], value[2:value[1]]
					value = value[value[1]:]
					if sub == veesixNetworkInstance {
						// The instance identifies, in a Disconnect and a
						// CoA alike (ADR 0124 point 3; Cisco's vrf-id
						// beside the address as the session key): an
						// address is unique within its instance only.
						if len(body) == 0 || !utf8.Valid(body) {
							invalid = true
						} else if once("veesix-network-instance") {
							m.NetworkInstance = string(body)
						}
						continue
					}
					if !coa {
						// Every other Veesix attribute changes
						// authorization, which a Disconnect does not
						// (DA-21).
						unsupported = true
						continue
					}
					switch sub {
					case veesixUpstreamPolicer, veesixDownstreamPolicer, veesixDownstreamScheduler:
						// The QoS policy by name (ADR 0124 point 4, in
						// the CoA-mutable set): rfc2865 5's string;
						// empty, invalid UTF-8 or a second value is 407,
						// and a name the configuration lacks is 407 from
						// the core.
						dst, name := &r.change.UpstreamPolicer, "veesix-upstream-policer"
						switch sub {
						case veesixDownstreamPolicer:
							dst, name = &r.change.DownstreamPolicer, "veesix-downstream-policer"
						case veesixDownstreamScheduler:
							dst, name = &r.change.DownstreamScheduler, "veesix-downstream-scheduler"
						}
						if len(body) == 0 || !utf8.Valid(body) {
							cannotApply = true
						} else if onceValue(name) {
							*dst = string(body)
						}
					case veesixServiceProfile:
						if len(body) == 0 || !utf8.Valid(body) {
							invalid = true
						} else if onceValue("veesix-service-profile") {
							profile = string(body)
						}
					case veesixNatPool:
						// The pool (ADR 0062 point 10, ADR 0045 point 8
						// amended, in the CoA-mutable set): rfc2865 5's
						// string of one or more octets; empty, invalid
						// UTF-8 or a second value is 407; a pool the
						// configuration lacks is 407 from the core.
						if len(body) == 0 || !utf8.Valid(body) {
							cannotApply = true
						} else if onceValue("veesix-nat-pool") {
							r.change.NatPool = string(body)
							changed = true
						}
					case veesixUpstreamRate, veesixDownstreamRate:
						// The rates (ADR 0060 point 7, in the CoA-mutable
						// set): a four-octet integer in kbit/s, bits per
						// second in the change, 0 lifting an earlier
						// override; another length is 407 like any
						// mutable integer.
						name, dst := "veesix-upstream-rate", &r.change.UpstreamBps
						if sub == veesixDownstreamRate {
							name, dst = "veesix-downstream-rate", &r.change.DownstreamBps
						}
						if n, ok := integer(name, radius.Attribute(body)); ok {
							bps := uint64(*n) * kbps
							*dst = &bps
						}
					case veesixBfd:
						// Veesix-BFD (ADR 0109 point 5, in the CoA-mutable
						// set): 0 turns the session's BFD off and 1 on;
						// another length, another value or a second
						// instance is 407 like any mutable integer that
						// cannot be applied.
						if on, ok := bfdValue(body); !ok {
							cannotApply = true
						} else if onceValue("veesix-bfd") {
							r.change.Bfd = &on
						}
					default:
						unsupported = true
					}
				}
				continue
			}
			if vendor != dslForumVendorID {
				unsupported = true
				continue
			}
			for len(value) > 0 {
				if len(value) < dslForumSubAttrsMin || int(value[1]) < dslForumSubAttrsMin || int(value[1]) > len(value) {
					invalid = true
					break
				}
				sub, body := value[0], value[2:value[1]]
				value = value[value[1]:]
				switch {
				case sub != agentCircuitID && sub != agentRemoteID:
					unsupported = true
				case len(body) == 0:
					invalid = true
				case sub == agentCircuitID && once("agent-circuit-id"):
					m.CircuitID, identified = string(body), true
				case sub == agentRemoteID && once("agent-remote-id"):
					m.RemoteID, identified = string(body), true
				}
			}
		default:
			// NAS-Port-Type, Framed-Interface-Id, Error-Cause,
			// Reply-Message, EAP-Message, the identification attributes
			// we never send; in a CoA also Framed-Route (no driver
			// installs it yet, ADR 0038 point 4), the pools and the
			// addressing attributes (identification only, Note 6),
			// Framed-MTU, Termination-Action, NAS-Filter-Rule, the
			// tunnel set; any other attribute (rfc5176 3.6, DA-22,
			// DA-29).
			unsupported = true
		}
	}
	switch {
	case serviceType:
		return r, rfc3576.ErrorCause_Value_UnsupportedService
	case unsupported:
		return r, rfc3576.ErrorCause_Value_UnsupportedAttribute
	case invalid:
		return r, rfc3576.ErrorCause_Value_InvalidRequest
	case cannotApply:
		return r, errorCauseInvalidAttributeValue
	case !identified, coa && !changed:
		return r, rfc3576.ErrorCause_Value_MissingAttribute
	}
	if coa {
		r.change.Class = r.class
		r.change.ServiceProfile = profile
		if profile == "" {
			r.change.ServiceProfile = filterID
		} else if filterID != "" && filterID != profile {
			r.drops = append(r.drops, "filter-id shadowed by veesix-service-profile")
		}
	}
	// The client's server-group is a mandatory leafref, so the group is
	// in the same generation's view.
	g := v.groups[cl.Config.ServerGroup]
	if nasID != "" && nasID != g.nasIdentifier {
		return r, rfc3576.ErrorCause_Value_NASIdentificationMismatch
	}
	if nasIP != nil {
		ours := false
		for _, s := range g.sources {
			ours = ours || s.Equal(nasIP)
		}
		if !ours {
			return r, rfc3576.ErrorCause_Value_NASIdentificationMismatch
		}
	}
	for name, pol := range v.policies {
		if pol.authGroup == cl.Config.ServerGroup || pol.acctGroup == cl.Config.ServerGroup {
			m.Policies = append(m.Policies, name)
		}
	}
	return r, 0
}

// parseMAC reads Calling-Station-Id as a MAC in the common spellings:
// colon, hyphen or dot separated (net.ParseMAC), or twelve hex digits.
func parseMAC(s string) (net.HardwareAddr, bool) {
	if mac, err := net.ParseMAC(s); err == nil && len(mac) == 6 {
		return mac, true
	}
	if len(s) == 12 {
		if b, err := hex.DecodeString(s); err == nil {
			return net.HardwareAddr(b), true
		}
	}
	return nil, false
}
