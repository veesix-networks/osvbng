// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Core is what the frontend needs of the pipeline beyond a frame: a
// way to reach the peer when no frame is being answered (a
// retransmit from the timer, the goodbye of ADR 0032 point 2,
// injected by circuit, group and client MAC toward the active member
// of the session's group, ADR 0065 point 3) and the one terminate
// routine for the endings its timers decide. The pipeline implements
// it.
type Core interface {
	Inject(acID, group, clientMAC string, protocol cpriv1.Protocol, payload []byte) error
	Terminate(key string, cause journalv1.TerminateCause) error
}

const (
	// The AC-Cookie is valid for the bucket it was minted in and the
	// one before: a client's PADR follows its PADO within its discovery
	// timeout (bngblaster 5 s, pppd a few seconds); 60 s is v0's TTL
	// (research/pppoe.md, AC-Cookie). Not a leaf.
	cookieLifetime = 60 * time.Second
	// An ended session's id is kept out of its pair's space for this
	// long (research/pppoe.md, session id allocation): a late frame of
	// the old session never lands on a new one.
	idQuarantine = 60 * time.Second
	// rfc1661 4.6 defaults, for a goodbye after a restart when the
	// circuit's profile is gone.
	defaultRestart      = 3 * time.Second
	defaultMaxTerminate = 2
)

// Frontend is the PPPoE access-protocol component on the pipeline:
// discovery (rfc2516 sec 5), the PPP link over the session (rfc1661,
// rfc1334, rfc1994, rfc1332), the entity and the goodbye of ADR 0032.
// Everything subscriber-generic (identity, auth, address, install,
// terminate) is a call into the core; the leakage test: nothing here
// changes when DHCPv4 grows a feature, nothing in the core changed
// for this frontend beyond the ADR 0032 seam.
//
// Three locks, always in this order: the pipeline's per-key lock
// (held by every frame path through Serialize and by every ending),
// a session's own mutex, then mu for the tables and clmu for the
// closing set. An ending is never started under a session's mutex
// from the timer, because the ending takes the key lock.
type Frontend struct {
	log *slog.Logger
	// Storm-shaped warnings and errors, one line per message per
	// interval (design/cp-performance-and-logging.md logging rule 4).
	sample *logging.Sampler
	ds     *config.Datastore
	core   Core
	now    func() time.Time
	// The AC-Cookie key: process-local and never persisted (a restart
	// during discovery costs the client one PADI retry, rfc2516 sec 8).
	cookieKey []byte
	// The step 6 DHCPv6 engine, driven in-band over the PPP link (ADR
	// 0040 point 1; dhcpv6.go here). Stateless.
	engine6 *dhcpv6.Server

	mu         sync.Mutex
	sessions   map[string]*pppSession // by subscriber key
	quarantine map[string]time.Time   // circuit|mac|id -> until
	view       *deliveryView

	// The memory behind pppoe/statistics and pppoe/drops (ADR 0044
	// point 7, OS-38): the closed set counted by the schema's leaf
	// name, the open-ended refusals and drops by reason. Read by the
	// provider in state.go.
	cmu    sync.Mutex
	counts map[string]uint64
	drops  map[string]uint64

	// The closing set (ADR 0032 point 2; research/pppoe.md,
	// Termination): the goodbyes in progress by key, and how the peer
	// ended a session whose ending is about to run, so Ending picks
	// the right one.
	clmu    sync.Mutex
	closing map[string]*closing
	silent  map[string]bool // a PADT was received: no goodbye (rfc2516 5.5)
	acked   map[string]bool // a Terminate-Request was acked: PADT after one Restart time (rfc1661 3.7)
	done    map[string]bool // LCP sent its Terminate-Requests to their end: PADT at once (rfc1661 3.7)
}

// closing is one goodbye in progress: Terminate-Requests left to send
// at the Restart timer, then the PADT; or the PADT alone at its
// instant.
type closing struct {
	acID, mac string
	// group is the ended session's resilience group: its goodbye
	// leaves through that group's active member (ADR 0065 point 3).
	group    string
	id       uint16
	termID   uint8
	left     int
	nextAt   time.Time
	padtOnly bool
	restart  time.Duration
}

// New builds the frontend over the datastore it renders deliveries
// from and the core it ends sessions and injects goodbyes through.
func New(log *slog.Logger, ds *config.Datastore, core Core) *Frontend {
	return &Frontend{
		log: log, sample: logging.NewSampler(log), ds: ds, core: core, now: time.Now,
		cookieKey:  randomBytes(32),
		engine6:    &dhcpv6.Server{},
		sessions:   map[string]*pppSession{},
		quarantine: map[string]time.Time{},
		counts:     map[string]uint64{},
		drops:      map[string]uint64{},
		closing:    map[string]*closing{},
		silent:     map[string]bool{},
		acked:      map[string]bool{},
		done:       map[string]bool{},
	}
}

// count increments one leaf of pppoe/statistics/state/counters by its
// schema name; a name the schema does not declare is refused by the
// view at read time and logged (OS-20), which the provider's test
// catches.
func (f *Frontend) count(leaf string) {
	f.cmu.Lock()
	f.counts[leaf]++
	f.cmu.Unlock()
}

// drop increments one reason of pppoe/drops: a refusal, a dropped
// frame, a parse failure. A reason never embeds a profile, port or
// peer value (the log line carries those), so the list stays the
// code's size.
func (f *Frontend) drop(reason string) {
	f.cmu.Lock()
	f.drops[reason]++
	f.cmu.Unlock()
}

// snapshot copies the counters out under the lock so the merges run
// without it (OS-35).
func (f *Frontend) snapshot() (counts, drops map[string]uint64) {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	counts = make(map[string]uint64, len(f.counts))
	for k, n := range f.counts {
		counts[k] = n
	}
	drops = make(map[string]uint64, len(f.drops))
	for k, n := range f.drops {
		drops[k] = n
	}
	return counts, drops
}

func (f *Frontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION}
}

// AccessProtocol is the identity this frontend's session-context
// records name (osvbng-pppoe PPPOE).
func (f *Frontend) AccessProtocol() string { return "PPPOE" }

// HandleFrame classifies one punted PPPoE frame: discovery by code,
// a session frame by its PPP protocol, each under the subscriber
// key's serialization where it touches a session.
func (f *Frontend) HandleFrame(fctx *pipeline.FrameContext) {
	fr, err := Parse(fctx.Payload())
	if err != nil {
		f.drop("unparseable")
		f.sample.Warn("pppoe punt not parseable", "err", err)
		return
	}
	if !fr.Discovery {
		f.sessionFrame(fctx, fr)
		return
	}
	switch fr.Code {
	case codePADI:
		f.padi(fctx, fr)
	case codePADR:
		f.padr(fctx, fr)
	case codePADT:
		f.padt(fctx, fr)
	default:
		// A PADO or PADS is the AC's to send (rfc2516 5.2, 5.4).
		f.drop("dropped: unexpected discovery code")
	}
}

// padi answers a PADI with a PADO when the AC can serve it (rfc2516
// 5.1, 5.2) and with nothing otherwise (5.2: MUST NOT respond): a
// malformed PADI, a circuit without a profile or without the
// unnumbered interface IPCP needs, a service name the policy refuses
// (sec 9), or a member of the circuit's group that cannot run the
// LCP echo offload (ADR 0032 point 5: checked here so no session id
// is consumed and the client sees silence, a counter and a log line
// naming the UP). Discovery holds no state (sec 3): every PADI gets a
// fresh PADO, the cookie makes that free.
func (f *Frontend) padi(fctx *pipeline.FrameContext, fr *Frame) {
	acID := fctx.Trigger().ACID
	if fr.SessionID != 0 || fr.count(tagServiceName) != 1 || fr.Size > maxPADI {
		f.drop("dropped: malformed padi")
		return
	}
	d, reason := f.delivery(acID)
	if reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("pppoe padi refused", "ac", acID, "mac", fr.SrcMAC.String(), "reason", reason)
		return
	}
	// Stage 2b (ADR 0065 point 3; TR-459 4.5.47.1: the group is chosen
	// before the first reply): the PADO's source is the group's virtual
	// MAC, which the host answers with its PADR (rfc2516 5.2, 5.3), so
	// the group is resolved here. Nothing is recorded for a PADI (sec
	// 9); the group rides the AC-Cookie to the PADR.
	if !f.place(fctx, fctx.Identify(fr.SrcMAC.String()), "") {
		return
	}
	// A configured circuit is placed on at least the UP that holds its
	// port (the access verifier refuses a port no user plane has). A
	// member that is not associated is skipped, logged and counted
	// (ADR 0032 point 5 as amended 2026-11-10, SGA-1 to SGA-3): its
	// absence is the fault the group absorbs, TR-459 4.5.47.1
	// establishes on the members that are there, and the member gets
	// the session from its full sync when it returns. A member
	// associated without the offload refuses by name, a Hello that
	// advertises nothing yet included (SGA-5).
	for _, up := range fctx.Members() {
		caps, ok := fctx.Capabilities(up)
		if !ok {
			f.drop("admitted: member absent")
			f.sample.Log(slog.LevelInfo, "pppoe padi with a member absent", "ac", acID, "logical_up", up)
			continue
		}
		if !caps.GetLcpEchoOffload() {
			f.drop("refused: lcp_echo_offload missing")
			f.sample.Warn("pppoe padi refused, user plane lacks lcp_echo_offload", "ac", acID, "logical_up", up)
			return
		}
	}
	name, _ := fr.Tag(tagServiceName)
	if !d.acceptAny && len(name) > 0 && !slices.Contains(d.serviceNames, string(name)) {
		f.drop("refused: service name")
		return
	}
	tags := []Tag{{Type: tagServiceName, Value: name}, {Type: tagACName, Value: []byte(d.acName)}, {Type: tagACCookie, Value: f.cookie(fctx, fr.SrcMAC, f.bucket(f.now()), fctx.Group())}}
	if !d.acceptAny {
		// sec 5.2: other Service-Name tags for the other services
		// offered, under the listed policy only (sec 9).
		for _, sn := range d.serviceNames {
			if sn != string(name) {
				tags = append(tags, Tag{Type: tagServiceName, Value: []byte(sn)})
			}
		}
	}
	tags = append(tags, f.echoTags(fr, d)...)
	if err := fctx.Reply(BuildDiscovery(codePADO, 0, tags), fr.SrcMAC.String()); err != nil {
		f.count("inject-failures")
		f.sample.Error("pado inject failed", "err", err)
		return
	}
	f.count("pado-sent")
}

// echoTags are the tags a PADO or PADS returns unmodified: Host-Uniq
// (App A 0x0103), Relay-Session-Id (App A 0x0110) and, when the
// client asked for more than 1492 and the profile supports it, the
// PPP-Max-Payload tag (rfc4638 sec 4).
func (f *Frontend) echoTags(fr *Frame, d delivery) []Tag {
	var tags []Tag
	if v, ok := fr.Tag(tagHostUniq); ok {
		tags = append(tags, Tag{Type: tagHostUniq, Value: v})
	}
	if v, ok := fr.Tag(tagRelaySessionID); ok {
		tags = append(tags, Tag{Type: tagRelaySessionID, Value: v})
	}
	if v := maxPayloadTag(fr); v > pppoeMRU && v <= d.maxPayload {
		tags = append(tags, Tag{Type: tagPPPMaxPayload, Value: be16(v)})
	}
	return tags
}

// maxPayloadTag is the PPP-Max-Payload the client sent, zero when
// absent or malformed (rfc4638 sec 4: two octets).
func maxPayloadTag(fr *Frame) uint16 {
	if v, ok := fr.Tag(tagPPPMaxPayload); ok && len(v) == 2 {
		return u16(v)
	}
	return 0
}

// bucket is the cookie's timestamp bucket (research/pppoe.md).
func (f *Frontend) bucket(now time.Time) uint32 {
	return uint32(now.Unix() / int64(cookieLifetime/time.Second))
}

// cookie is the AC-Cookie (rfc2516 sec 9, App A 0x0104): HMAC-SHA256
// over the host MAC, the circuit, the exact arrival, the bucket and
// the resilience group the PADI was placed in, truncated to 16 octets
// with the bucket and the group's name appended, keyed by the
// process-local key. Regenerable from the PADR alone, which is the
// section's SHOULD: no state is allocated until a PADR proves the
// host reachable on that circuit. The group is in it because the PADO
// left from that group's virtual MAC and the PADR must be placed in
// the same one with nothing kept in between (ADR 0065 point 3); the
// name is authenticated with the rest, so a host cannot choose its
// group. A circuit in no group appends nothing.
func (f *Frontend) cookie(fctx *pipeline.FrameContext, mac net.HardwareAddr, bucket uint32, group string) []byte {
	arrival, _ := proto.MarshalOptions{Deterministic: true}.Marshal(fctx.Trigger().Circuit)
	h := hmac.New(sha256.New, f.cookieKey)
	h.Write(mac)
	h.Write([]byte(fctx.Trigger().ACID))
	h.Write(arrival)
	h.Write(be32(bucket))
	h.Write([]byte(group))
	return append(append(h.Sum(nil)[:16], be32(bucket)...), group...)
}

// cookieValid checks a PADR's cookie against the current and the
// previous bucket and returns the group it carries.
func (f *Frontend) cookieValid(fctx *pipeline.FrameContext, mac net.HardwareAddr, c []byte) (group string, ok bool) {
	if len(c) < 20 {
		return "", false
	}
	b := u32(c[16:20])
	now := f.bucket(f.now())
	if b != now && b != now-1 {
		return "", false
	}
	group = string(c[20:])
	return group, hmac.Equal(c, f.cookie(fctx, mac, b, group))
}

// place runs the Place stage for the frame's subscriber (stage 2b,
// ADR 0065 point 3) before any reply, with the group an earlier step
// carried, if any. False when the frame goes no further: another
// member's copy of a frame of a placed subscriber, which the core
// counted and which is dropped in silence, or a refusal, counted and
// logged here.
func (f *Frontend) place(fctx *pipeline.FrameContext, key, carried string) bool {
	err := fctx.Place(key, carried)
	if err == nil {
		return true
	}
	if !errors.Is(err, pipeline.ErrNotGroupsActive) {
		f.drop("refused: placement")
		f.sample.Warn("pppoe frame refused at the place stage", "ac", fctx.Trigger().ACID, "key", key, "err", err)
	}
	return false
}

// placeSession is place for a frame of a session past discovery: the
// group is the one the session in memory was placed in at its PADR, or
// the goodbye's, which is what a link not yet admitted has in place of
// a record. With neither, the core resolves it from the record.
func (f *Frontend) placeSession(fctx *pipeline.FrameContext, key string) bool {
	carried := ""
	f.mu.Lock()
	if s := f.sessions[key]; s != nil {
		carried = s.group
	}
	f.mu.Unlock()
	if carried == "" {
		f.clmu.Lock()
		if c := f.closing[key]; c != nil {
			carried = c.group
		}
		f.clmu.Unlock()
	}
	return f.place(fctx, key, carried)
}

// padr answers a PADR with a PADS and starts the PPP link (rfc2516
// 5.3, 5.4). A PADR without a valid cookie is dropped and counted
// (App A 0x0104: the host MUST return it unmodified); a service name
// the listed policy refuses draws a PADS with Service-Name-Error and
// SESSION_ID 0 (5.4). Under the key's serialization: a repeated PADR
// of the exchange that created the session re-emits the same PADS; a
// PADR with another Host-Uniq or a fresh cookie is a client that
// restarted, whose old session ends through the routine with a PADT
// before the new one is admitted (research/pppoe.md, duplicate PADR;
// v0 defect 7).
func (f *Frontend) padr(fctx *pipeline.FrameContext, fr *Frame) {
	acID := fctx.Trigger().ACID
	if fr.SessionID != 0 || fr.count(tagServiceName) != 1 {
		f.drop("dropped: malformed padr")
		return
	}
	cookie, ok := fr.Tag(tagACCookie)
	if !ok {
		f.drop("dropped: padr cookie")
		return
	}
	group, ok := f.cookieValid(fctx, fr.SrcMAC, cookie)
	if !ok {
		f.drop("dropped: padr cookie")
		return
	}
	d, reason := f.delivery(acID)
	if reason != "" {
		f.drop("refused: " + reason)
		return
	}
	mac := fr.SrcMAC.String()
	key := fctx.Identify(mac)
	name, _ := fr.Tag(tagServiceName)
	hostUniq, _ := fr.Tag(tagHostUniq)
	if !d.acceptAny && len(name) > 0 && !slices.Contains(d.serviceNames, string(name)) {
		// The error leaves from the group the PADO left from.
		if !f.place(fctx, key, group) {
			return
		}
		tags := append([]Tag{{Type: tagServiceNameError}}, f.echoTags(fr, d)...)
		err := fctx.Reply(BuildDiscovery(codePADS, 0, tags), fr.SrcMAC.String())
		// The discovery this PADR belonged to ends with the error
		// (rfc2516 5.4: SESSION_ID 0, no session exists), so its
		// placement is given back, unless the host has a link of an
		// earlier discovery, whose placement it also is.
		f.mu.Lock()
		linked := f.sessions[key] != nil
		f.mu.Unlock()
		if !linked {
			fctx.Unplace(key)
		}
		if err != nil {
			f.count("inject-failures")
			return
		}
		f.count("pads-service-name-errors")
		return
	}
	now := f.now()
	err := fctx.Serialize(key, func() {
		// Stage 2b (ADR 0065 point 3): the group the PADO was sent
		// from, as the cookie carried it back.
		if !f.place(fctx, key, group) {
			return
		}
		d = f.forGroup(d, fctx.Group())
		f.mu.Lock()
		old := f.sessions[key]
		f.mu.Unlock()
		if old != nil {
			old.mu.Lock()
			same := string(old.hostUniq) == string(hostUniq) && string(old.cookie) == string(cookie)
			if same {
				old.fctx = fctx
				if err := fctx.Reply(old.lastPADS, mac); err != nil {
					f.count("inject-failures")
				}
				old.fctx = nil
				old.mu.Unlock()
				f.count("pads-repeated")
				return
			}
			old.fctx, old.at = fctx, now
			f.count("client-restarts")
			f.end(old, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER, now)
			old.mu.Unlock()
		} else if _, installed := fctx.Context(key); installed {
			// Installed before a restart and not in memory: the same
			// client restarted; the record's session ends with its PADT.
			f.count("client-restarts")
			if err := fctx.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil {
				f.sample.Error("ending the previous session failed", "key", key, "err", err)
				return
			}
		}
		id, ok := f.allocID(acID, mac, now)
		if !ok {
			f.drop("refused: no session id")
			return
		}
		s := &pppSession{fe: f, key: key, acID: acID, group: fctx.Group(), mac: fr.SrcMAC, macS: mac, id: id, d: d, trig: fctx.Trigger(), fctx: fctx, at: now,
			serviceName: string(name), hostUniq: append([]byte(nil), hostUniq...), cookie: append([]byte(nil), cookie...)}
		if v, ok := fr.Tag(tagVendorSpecific); ok {
			s.circuitID, s.remoteID = vendorEvidence(v)
		}
		// A discovery packet's payload is its tags (rfc2516 5.3).
		var cut bool
		if s.discoveryTags, cut = pipeline.KeptRequest(fr.Payload); cut {
			f.count("request-truncated")
		}
		if v := maxPayloadTag(fr); v > pppoeMRU && v <= d.maxPayload {
			s.maxPayload = v
		}
		s.link = ppp.New(s, d.ppp, s.inputs())
		tags := append([]Tag{{Type: tagServiceName, Value: name}}, f.echoTags(fr, d)...)
		s.lastPADS = BuildDiscovery(codePADS, id, tags)
		if err := fctx.Reply(s.lastPADS, mac); err != nil {
			f.count("inject-failures")
			f.sample.Error("pads inject failed", "err", err)
			return
		}
		f.count("pads-sent")
		f.mu.Lock()
		f.sessions[key] = s
		f.mu.Unlock()
		// The link is up once the PADS leaves (rfc2516 sec 3: resources
		// allocated once the session exists): LCP opens and the first
		// Configure-Request follows the PADS.
		s.mu.Lock()
		s.link.Open(now)
		s.fctx = nil
		s.mu.Unlock()
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("pppoe padr refused", "ac", acID, "key", key, "err", err)
	}
}

// allocID picks the session's SESSION_ID: random in 1 to 0xfffe,
// unique per circuit identity and host MAC pair (rfc2516 sec 4, 5.4;
// 0xffff reserved), outside the pair's quarantined ids: a random pick
// first, then the first free id from a random start, so the space is
// refused only when the pair has none left. The pair's one live id
// was ended before this is called.
func (f *Frontend) allocID(acID, mac string, now time.Time) (uint16, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	free := func(id uint16) bool {
		until, held := f.quarantine[pair(acID, mac, id)]
		return !held || !now.Before(until)
	}
	start := uint16(u32(randomBytes(4))%(sessionIDReserved-1)) + 1
	if free(start) {
		return start, true
	}
	for id := start%(sessionIDReserved-1) + 1; id != start; id = id%(sessionIDReserved-1) + 1 {
		if free(id) {
			return id, true
		}
	}
	return 0, false
}

func pair(acID, mac string, id uint16) string {
	return acID + "|" + mac + "|" + string(be16(id))
}

// padt ends the session a PADT names (rfc2516 5.5), validated against
// the host MAC and the session id together, which define the session
// (sec 4; v0 defect 6 looked up the id alone): no reply at all, not
// even PPP termination (5.5 MUST NOT), the ending through the one
// routine as the peer's own request. A PADT for a session in the
// closing set ends the goodbye; one for an unknown session is dropped
// and counted.
func (f *Frontend) padt(fctx *pipeline.FrameContext, fr *Frame) {
	mac := fr.SrcMAC.String()
	key := fctx.Identify(mac)
	err := fctx.Serialize(key, func() {
		if !f.placeSession(fctx, key) {
			return
		}
		now := f.now()
		f.mu.Lock()
		s := f.sessions[key]
		f.mu.Unlock()
		if s == nil {
			s = f.rebuild(fctx, key, fr.SessionID)
		}
		if s != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.id != fr.SessionID {
				f.drop("dropped: padt for an unknown session")
				return
			}
			s.fctx, s.at = fctx, now
			s.padtReceived = true
			f.count("padt-received")
			f.end(s, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST, now)
			return
		}
		if f.handedOffPADT(fctx, key, fr.SessionID) {
			return
		}
		f.clmu.Lock()
		defer f.clmu.Unlock()
		if c := f.closing[key]; c != nil && c.id == fr.SessionID {
			delete(f.closing, key)
			f.count("padt-answered-goodbye")
			return
		}
		f.drop("dropped: padt for an unknown session")
	})
	if err != nil {
		f.drop("refused: lock")
	}
}

// handedOffPADT ends a handed-off session by its PADT, the one frame
// of it that returns here (ADR 0077 point 3; design/l2tp.md call table
// row A12): the frontend holds no link for it, so the PADT is checked
// against the record, the host MAC in the key and the session id
// together (rfc2516 sec 4), and the session ends through the one
// routine as the peer's own request with no goodbye (5.5), the routine
// releasing the handoff. Reports whether the PADT was such a
// session's.
func (f *Frontend) handedOffPADT(fctx *pipeline.FrameContext, key string, id uint16) bool {
	sc, ok := fctx.Context(key)
	if !ok || sc.GetHandoffTunnelType() == 0 || sc.GetPppoe().GetSessionId() != uint32(id) {
		return false
	}
	f.clmu.Lock()
	f.silent[key] = true
	f.clmu.Unlock()
	f.count("padt-received")
	if err := fctx.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST); err != nil {
		f.sample.Error("pppoe terminate failed", "key", key, "err", err)
	}
	return true
}

// sessionFrame hands a session frame's PPP frame to the session's link
// (rfc2516 sec 6; ppp.Link.Receive for the dispatch by PPP protocol).
// A session this table does not know is rebuilt from the
// session-context record (a restart, a failover); a frame for no
// session is dropped and counted, never answered with a PADT
// (research/pppoe.md: the DoS amplifier).
func (f *Frontend) sessionFrame(fctx *pipeline.FrameContext, fr *Frame) {
	mac := fr.SrcMAC.String()
	key := fctx.Identify(mac)
	err := fctx.Serialize(key, func() {
		// Stage 2b for a frame of a link past discovery (ADR 0065 point
		// 3): the session's own group, so a copy of the frame another
		// member of the port punted is dropped before the automaton
		// sees it twice.
		if !f.placeSession(fctx, key) {
			return
		}
		now := f.now()
		f.mu.Lock()
		s := f.sessions[key]
		f.mu.Unlock()
		if s == nil {
			s = f.rebuild(fctx, key, fr.SessionID)
		}
		if s == nil {
			f.closingFrame(fctx, key, fr, now)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.id != fr.SessionID {
			f.drop("dropped: frame for an unknown session")
			return
		}
		s.fctx, s.at = fctx, now
		defer func() { s.fctx = nil }()
		// The UP punts a session's IPv6 only for the in-band DHCPv6
		// (UDP 547, ADR 0042 amendment point 4), which the link hands
		// back through the session's IPv6; anything else of the family
		// the UP forwards or drops itself.
		s.link.Receive(fr.Payload, now)
	})
	if err != nil {
		f.drop("refused: lock")
	}
}

// closingFrame answers a frame for a session whose goodbye is in
// progress: the peer's Terminate-Ack ends the Terminate-Request
// sequence and the PADT follows at once (rfc1661 3.7: the sender of
// the Terminate-Request SHOULD disconnect after receiving a
// Terminate-Ack). Anything else for no session is dropped.
func (f *Frontend) closingFrame(fctx *pipeline.FrameContext, key string, fr *Frame, now time.Time) {
	f.clmu.Lock()
	c := f.closing[key]
	if c == nil || c.id != fr.SessionID {
		f.clmu.Unlock()
		f.drop("dropped: frame for an unknown session")
		return
	}
	if !ppp.IsTerminateAck(fr.Payload, pppoeMRU) || c.padtOnly {
		f.clmu.Unlock()
		return
	}
	bye := send{c: *c, padt: true}
	delete(f.closing, key)
	f.clmu.Unlock()
	f.farewell(bye)
}

// rebuild recreates a session's state from its session-context
// record (RS-7: memory is derived; ADR 0032 point 1): LCP and IPCP
// Opened with both MRUs and both magics from the record, the
// authentication outcome kept so a repeated Response draws the same
// code, the binding from the Address stage. Nothing is renegotiated.
// A handed-off session is never rebuilt: its PPP is the far end's and
// no link of it runs here (ADR 0077 point 3), so a restored CP gives it
// no link to answer echoes or NCPs on, and a frame of it other than
// the PADT is a frame for no session.
func (f *Frontend) rebuild(fctx *pipeline.FrameContext, key string, id uint16) *pppSession {
	sc, ok := fctx.Context(key)
	if !ok || sc.GetPppoe() == nil || sc.GetPppoe().GetSessionId() != uint32(id) || sc.GetHandoffTunnelType() != 0 {
		return nil
	}
	pe := sc.GetPppoe()
	d, reason := f.delivery(sc.GetCircuit())
	if reason != "" {
		f.drop("refused: " + reason)
		return nil
	}
	// The group is the frame's, which Place resolved from this record.
	d = f.forGroup(d, fctx.Group())
	mac, _ := net.ParseMAC(sc.GetMacAddress())
	s := &pppSession{fe: f, key: key, acID: sc.GetCircuit(), group: fctx.Group(), mac: mac, macS: sc.GetMacAddress(), id: id, d: d, trig: fctx.Trigger(),
		serviceName: pe.GetServiceName(), circuitID: pe.GetAgentCircuitId(), remoteID: pe.GetAgentRemoteId(),
		discoveryTags: pe.GetDiscoveryTags(), admitted: true, installed: true, v4Installed: pe.GetIpcpOpened()}
	st := ppp.State{
		LocalMRU: uint16(pe.GetLocalMru()), PeerMRU: uint16(pe.GetPeerMru()),
		LocalMagic: pe.GetLocalMagic(), PeerMagic: pe.GetPeerMagic(),
		AuthenticationProtocol: pe.GetAuthenticationProtocol(), AuthenticationOutcome: pe.GetAuthenticationOutcome(),
		LocalInterfaceID: pe.GetLocalInterfaceId(), PeerInterfaceID: pe.GetPeerInterfaceId(),
	}
	// The IPv6 half from the record (PP-97, PP-106): both identifiers
	// and Opened, so the peer's in-band DHCPv6 and the entity's next
	// hop need no renegotiation; the link-local is the delivery's. A
	// rebuilt session follows the profile as it is now: with its ipv6
	// disabled since the record was written the link runs no IPv6CP,
	// the peer's next IPv6CP packet draws a Protocol-Reject as at a
	// fresh open (openIPv6), and no in-band DHCPv6 is served from a
	// container that is no longer the operator's word.
	var v6 *ppp.IPv6
	if pe.GetIpv6CpOpened() && d.ipv6.linkLocal != nil && d.ipv6.enabled {
		v6 = &ppp.IPv6{LinkLocal: d.ipv6.linkLocal, PeerMAC: mac}
	}
	bind, _ := fctx.Allocator().Lookup(key)
	s.link = ppp.Restore(s, d.ppp, s.inputs(), st, s.ipv4(bind), pe.GetIpcpOpened(), v6)
	s.v6Installed = s.link.IPv6Opened()
	s.adm, _ = fctx.Admitted(key)
	if pe.GetIpv6CpOpened() && !s.v6Installed {
		// The record's IPv6 half has no IPv6CP under it any more: its
		// arms go as at an IPv6CP that went down, in this frame, since
		// no later event of the link would take them (vbng #601).
		s.fctx = fctx
		f.releaseIPv6(s, "rebuilt without ipv6")
	}
	f.mu.Lock()
	f.sessions[key] = s
	f.mu.Unlock()
	f.count("sessions-rebuilt")
	return s
}

// ipv6Down is This-Layer-Down of IPv6CP: every IPv6 arm of the session
// goes (releaseIPv6; v0 defect 32 left the routes in place). The next
// IPv6CP open offers a prefix again (installV6) and the peer's DHCPv6
// starts over. Only IPv6CP closing on its own releases: when the link
// itself is leaving the Network phase (lcpDown, the peer's or our
// Terminate-Request, a renegotiation) every NCP goes down together and
// the session keeps its addressing for the accounting Stop (rfc6911
// 2.1: the SLAAC prefix on every record), as IPCP keeps the IPv4
// address; the ending releases the arms.
func (f *Frontend) ipv6Down(s *pppSession) {
	if !s.v6Installed || !s.link.InNetwork() || s.fctx == nil {
		return
	}
	s.v6Installed = false
	f.releaseIPv6(s, "closed")
}

// releaseIPv6 takes the IPv6 half off a session whose IPv6CP is no
// longer Opened: the SLAAC prefix, and the IA_NA address and the
// delegated prefix the in-band DHCPv6 bound, which were served on a
// link that no longer carries IPv6 (ADR 0040's amendment of
// 2026-12-06; before vbng #601 the two DHCPv6 arms stayed bound and
// installed with no next hop until their leases ran out). The session
// is re-asserted through Commit in the same step, whose fill drops
// IPv6CP from the record's evidence, so the entity loses the
// addresses, the peer's next hop and the link's RA together (a narrow
// refreshes the addresses alone and would leave an RA on a link that
// no longer speaks IPv6). The link stays whatever is left, with IPv4
// or with nothing bound (rfc1661 3.7: an NCP that closed "is not
// sufficient reason to cause the termination of the PPP link, even if
// that NCP was the only NCP currently in the Opened state").
func (f *Frontend) releaseIPv6(s *pppSession, why string) {
	alloc := s.fctx.Allocator()
	for _, arm := range []pipeline.Arm{pipeline.ArmSLAAC, pipeline.ArmNA, pipeline.ArmPD} {
		alloc.ReleaseArm(s.key, arm)
	}
	bind, _ := alloc.Lookup(s.key)
	f.commit(s, bind, "ipv6cp", why)
}

// lcpFinished is This-Layer-Finished of LCP: the link is done, its
// Terminate-Requests sent to their end when we closed it (3.7: the
// sender disconnects after the Terminate-Ack or the counter's expiry,
// so the goodbye is the PADT alone), and the session ends with the
// cause whoever closed it set, Lost Carrier when the peer simply
// stopped answering. From the timer the ending is deferred until the
// session's mutex is released (see Frontend).
func (f *Frontend) lcpFinished(s *pppSession) {
	s.pppDone = true
	cause := s.link.CloseCause()
	if cause == journalv1.TerminateCause_TERMINATE_CAUSE_UNSPECIFIED {
		cause = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	}
	if s.fctx == nil {
		s.closeCause, s.endPending = cause, true
		return
	}
	f.end(s, cause, s.at)
}

// installV4 is stage 6 for the session at the IPCP Configure-Ack: the
// address bound with zero instants (held for the session's life) and
// the context committed with the pppoe arm; the core asks Entity for
// the PppoeSession. The same Commit re-asserts a session IPv6CP
// installed first (PP-106). Reports whether the IPv4 half is installed.
func (f *Frontend) installV4(s *pppSession) bool {
	bind, err := s.fctx.Allocator().Bind(s.key, time.Time{}, time.Time{}, time.Time{}, time.Time{})
	if err != nil {
		f.count("install-failures")
		f.sample.Error("pppoe session install failed", "key", s.key, "err", err)
		return false
	}
	s.v4Installed = true
	if !f.commit(s, bind, "ip", bind.Address.String()) {
		s.v4Installed = false
		return false
	}
	return true
}

// installV6 is stage 6 at the IPv6CP Configure-Request we Ack (TR-459
// 4.5.18 step 11: the link programmed before the IPv6CP ack): the SLAAC
// prefix bound with zero instants when one was offered (offered again
// after an IPv6CP down), and the context committed or re-asserted with
// the peer's link-local and the link's RA. A link with no SLAAC source
// is committed without a prefix: the RA with M or O is what starts the
// peer's DHCPv6, so the entity must exist (PP-106).
func (f *Frontend) installV6(s *pppSession) bool {
	alloc := s.fctx.Allocator()
	bind, _ := alloc.Lookup(s.key)
	if bind.SLAAC == nil {
		req := pipeline.AddressRequest{Key: s.key, Circuit: s.acID, ClientIdentity: s.macS, SubscriberProfile: s.trig.SubscriberProfile}
		if adm := s.admission(); adm != nil {
			req.Addressing6(adm.AuthResult)
		}
		b, err := alloc.OfferSLAAC(req, s.at.Add(s.d.ipv6.v6.OfferTimeout))
		if err != nil {
			f.count("install-failures")
			f.sample.Error("pppoe slaac prefix refused at the install", "key", s.key, "err", err)
			return false
		}
		bind = b
	}
	if bind.SLAAC != nil && !bind.SLAAC.Bound {
		b, err := alloc.BindSLAAC(s.key)
		if err != nil {
			f.count("install-failures")
			f.sample.Error("pppoe slaac bind failed", "key", s.key, "err", err)
			return false
		}
		bind = b
	}
	if bind.SLAAC == nil {
		f.drop("slaac: no source")
	}
	s.v6Installed = true
	prefix := "none"
	if bind.SLAAC != nil {
		prefix = bind.SLAAC.Prefix.String()
	}
	if !f.commit(s, bind, "slaac", prefix) {
		s.v6Installed = false
		return false
	}
	return true
}

// commit is the one Commit of a PPPoE session: the first installs, the
// later ones re-assert the entity with the arms the binding now holds
// (the core rewrites the record when the evidence changed). The log
// line is the lab's "pppoe session installed".
func (f *Frontend) commit(s *pppSession, bind pipeline.Binding, what, value string) bool {
	err := s.fctx.Commit(s.admission(), bind, s.fill)
	// The goodbye has one owner, and installed names it: Ending for a
	// session the core holds, retire for one it does not. A Commit
	// that fails after the context is on record (the store's Apply
	// refused) leaves the session with the core, whose routine will
	// call Ending, so installed follows what the core holds and never
	// the Commit's error: retire saying goodbye for it as well told
	// the client twice, and sent Terminate-Requests after the peer's
	// PADT (rfc2516 5.5 MUST NOT) since the first goodbye had consumed
	// how the peer ended the link.
	first := !s.installed && (err == nil || s.fctx.Installed(s.key))
	if first {
		s.installed = true
		f.count("sessions-installed")
	}
	if err != nil {
		f.count("install-failures")
		f.sample.Error("pppoe session install failed", "key", s.key, "err", err)
		return false
	}
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("pppoe session installed", "key", s.key, what, value, "session_id", s.id, "first", first)
	}
	return true
}

// end runs a session's ending on the frame path, under the key's
// serialization and the session's mutex: retire, then the one routine
// through the frame.
func (f *Frontend) end(s *pppSession, cause journalv1.TerminateCause, now time.Time) {
	if !f.retire(s, cause, now) {
		return
	}
	if err := s.fctx.Terminate(s.key, cause); err != nil {
		f.sample.Error("pppoe terminate failed", "key", s.key, "err", err)
	}
}

// retire takes a session out of the table and its id into the
// quarantine, records how the peer ended it for the goodbye, and
// sends the goodbye itself for a session the core holds no record of
// (one not installed: Ending is called for installed sessions only).
// Reports whether the one routine must run: for an installed session,
// whose Ending sends the goodbye, and for an admitted one, whose
// lease and admission it releases. Caller holds the session's mutex
// and runs the routine itself, outside the mutex when it comes from
// the timer.
func (f *Frontend) retire(s *pppSession, cause journalv1.TerminateCause, now time.Time) bool {
	f.mu.Lock()
	delete(f.sessions, s.key)
	f.quarantine[pair(s.acID, s.macS, s.id)] = now.Add(idQuarantine)
	f.mu.Unlock()
	var bye send
	var sending bool
	if !s.installed {
		restart, left := f.closingTimers(s.acID)
		f.clmu.Lock()
		f.silent[s.key], f.acked[s.key], f.done[s.key] = s.padtReceived, s.termReqReceived, s.pppDone
		bye, sending = f.goodbye(s.key, s.acID, s.group, s.macS, s.id, cause, pppOurs, now, restart, left)
		f.clmu.Unlock()
	} else {
		f.clmu.Lock()
		f.silent[s.key], f.acked[s.key], f.done[s.key] = s.padtReceived, s.termReqReceived, s.pppDone
		f.clmu.Unlock()
	}
	if sending {
		f.farewell(bye)
	}
	// One line per ending, whatever started it: the lab reads the cause
	// (rfc2866 5.10 values) and the refusal's reason from here. An
	// installed session's line is Ending's, once the routine has run
	// (a keepalive or timer ending never passes through here; the lab's
	// suite 10 found that line missing).
	if !s.installed && f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("pppoe session ended", "key", s.key, "cause", cause, "reason", s.link.Reason(), "installed", false)
	}
	return s.installed || s.admitted
}

// The optional interface is what lets an answer with tunnel sets
// reach this frontend at all (L2TP-RAD-5: the core refuses one to a
// frontend without it), so losing the method must not compile.
var _ pipeline.HandedOff = (*Frontend)(nil)

// HandedOff is the provider's word that the session is established at
// the far end, after the record and the entity carry its side
// (pipeline.HandedOff; ADR 0077 points 2 and 3): the held
// Authenticate-Ack or Success leaves now, so the peer's first NCP
// packet is bridged, and the link is let go with its record. From here
// the frontend holds nothing of the session in memory, as after a
// restart, and acts only on its PADT (handedOffPADT) and its Ending.
// Under the session's key, from the provider's goroutine: the reply
// is injected toward the group's active member like a timer's packet.
// A session with no link here (handed off in an earlier CP life) has
// no reply to send.
func (f *Frontend) HandedOff(sc *journalv1.SessionContext) {
	key := sc.GetSubscriberKey()
	f.mu.Lock()
	s := f.sessions[key]
	delete(f.sessions, key)
	f.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.link.SendHeldReply()
	s.mu.Unlock()
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("pppoe session handed off", "key", key, "session_id", s.id)
	}
}

// LinkMTU is the peer's acknowledged MRU (rfc1661 6.1; 1492 or the
// rfc4638 value, PP-57), the largest IP packet the PPP link carries and
// what the core derives the MSS clamp from (ADR 0043 point 4), read
// from the record as Entity's ppp_mtu is.
func (f *Frontend) LinkMTU(sc *journalv1.SessionContext) uint32 {
	return sc.GetPppoe().GetPeerMru()
}

// LinkHeld is true: a PPPoE session is the authenticated PPP link and
// stands with no address bound (rfc1661 3.7; ADR 0040's amendment of
// 2026-12-06). It ends by LCP, the PADT or the session's timers.
func (f *Frontend) LinkHeld(*journalv1.SessionContext) bool { return true }

// Narrowed drops the in-band DHCPv6 evidence of a record whose IA_NA
// and IA_PD are gone: released, declined, expired, or taken with
// IPv6CP (releaseIPv6).
func (f *Frontend) Narrowed(sc *journalv1.SessionContext) bool { return dhcpv6.TrimEvidence(sc) }

// Entity is the PppoeSession the core installs (ADR 0032 point 1):
// the common fields, the session id on the wire, the peer's MRU as
// the PPP MTU, and the LCP echo offload with both magics from the
// record's pppoe arm (point 6; TR-459 R-27, 6.9.8), disabled when the
// profile said echo-interval 0 (R-28, point 8). Built from the record
// alone, so a restored CP re-asserts the same entity.
//
// A handed-off session (the record's handoff_tunnel_type set) is the
// same entity with nothing terminated here: no addressing, no MSS
// clamp, no link RA and no echo offload (ADR 0077 point 3, R-28,
// L2TP-TR-9: the far end keeps the link alive; L2TP-TR-24), and of its
// services the policers, the downstream scheduler and the stats push
// its accounting octets come from (ADR 0079 point 14). Its handoff
// member is built from the record's l2tp evidence once the provider
// wrote it (design/l2tp.md, "A LAC session" step 7), so the entity the
// handoff commits has none and the one Established applies again has
// it, a change in place (L2TP-TR-15).
func (f *Frontend) Entity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.Entity {
	pe := sc.GetPppoe()
	e := &upv1.PppoeSession{
		Id:             common.ID,
		AcId:           common.Circuit,
		PppoeSessionId: pe.GetSessionId(),
		ClientMac:      common.ClientMAC,
		PppMtu:         pe.GetPeerMru(),
		SrgId:          common.SrgID,
	}
	if sc.GetHandoffTunnelType() != 0 {
		sv := common.Services
		e.Services = &upv1.ServiceBundle{StatsIntervalSeconds: sv.GetStatsIntervalSeconds(),
			UpstreamPolicer: sv.GetUpstreamPolicer(), DownstreamPolicer: sv.GetDownstreamPolicer(), DownstreamScheduler: sv.GetDownstreamScheduler()}
		if ev := sc.GetL2Tp(); ev != nil {
			e.Handoff = &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{
				TunnelId: ev.GetTunnelId(), LocalSessionId: ev.GetLocalSessionId(), PeerSessionId: ev.GetPeerSessionId()}}
		}
		return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: e}}
	}
	e.Addressing, e.Services = common.Addressing, common.Services
	e.LcpEchoOffload = &upv1.LcpEchoOffload{
		Enabled:         pe.GetEchoIntervalSeconds() > 0,
		IntervalSeconds: pe.GetEchoIntervalSeconds(),
		MaxMissed:       pe.GetEchoMisses(),
		TxMagic:         pe.GetLocalMagic(),
		RxMagic:         pe.GetPeerMagic(),
	}
	// The IPv6 half (PP-97, PP-98, PP-102; ADR 0041 amendment): the
	// peer's link-local from its identifier as the next hop, and the
	// link's RA from the profile the record names with the bound SLAAC
	// prefix. A record without IPv6CP Opened carries neither.
	if pe.GetIpv6CpOpened() && common.Addressing != nil {
		if peer, err := hex.DecodeString(pe.GetPeerInterfaceId()); err == nil && len(peer) == interfaceIDLen {
			ll := make(net.IP, 16)
			ll[0], ll[1] = 0xfe, 0x80
			copy(ll[8:], peer)
			common.Addressing.Ipv6NextHop = ll.String()
		}
		if d, reason := f.delivery(sc.GetCircuit()); reason == "" && d.ipv6.enabled {
			e.Ipv6Ra = linkRA(&d.ipv6, sc.GetAaaAddressing(), common.Addressing.GetSlaacPrefix())
		}
	}
	return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: e}}
}

// Ending is the goodbye of ADR 0032 point 2, once per ending after
// the deletions, from the record alone: the session's id is
// quarantined and its state dropped, then by cause: nothing for a
// PADT received (rfc2516 5.5), the PADT one Restart time after the
// Terminate-Ack we sent (rfc1661 3.7), the PADT alone for a dead peer
// (Lost Carrier, Lost Service: PPP cannot be used, rfc2516 5.5 MAY),
// Terminate-Request up to Max-Terminate at the Restart timer and
// then the PADT for a live one (rfc1661 5.5, 4.6; rfc2516 5.5
// SHOULD). Synchronous and non-blocking: the first packet leaves and
// the closing set does the rest on the timer.
//
// A handed-off session's goodbye is by how far the handoff got, read
// from the record as Entity reads it. One the far end never took (no
// l2tp evidence: the handoff failed, or ended in its exchange) gets
// the Terminate-Requests whatever the cause, then the PADT, and no
// authentication verdict, since its reply was held and the credentials
// were not wrong (rfc2809 4.1.2.2, L2TP-RAD-39, L2TP-RAD-40; ADR 0076
// point 10). One established there gets one Terminate-Request and the
// PADT behind it, unless its own PADT ended it: its PPP is the far
// end's, which this end does not run (ADR 0077 point 3; ADR 0071
// point 5), and the Terminate-Request is the one rfc2809 4.1.2.2
// requires of a NAS whose tunnel or call ended (L2TP-RAD-39).
func (f *Frontend) Ending(sc *journalv1.SessionContext, cause journalv1.TerminateCause) {
	pe := sc.GetPppoe()
	if pe == nil {
		f.drop("ending without pppoe evidence")
		return
	}
	key, now := sc.GetSubscriberKey(), f.now()
	id := uint16(pe.GetSessionId())
	f.mu.Lock()
	delete(f.sessions, key)
	f.quarantine[pair(sc.GetCircuit(), sc.GetMacAddress(), id)] = now.Add(idQuarantine)
	f.mu.Unlock()
	restart, left := f.closingTimers(sc.GetCircuit())
	whose := pppOurs
	if sc.GetHandoffTunnelType() != 0 {
		whose = pppHeld
		if sc.GetL2Tp() != nil {
			whose = pppFarEnd
		}
	}
	f.clmu.Lock()
	bye, sending := f.goodbye(key, sc.GetCircuit(), sc.GetResilienceGroup(), sc.GetMacAddress(), id, cause, whose, now, restart, left)
	f.clmu.Unlock()
	if sending {
		if whose == pppFarEnd {
			// rfc2809 4.1.2.2 (L2TP-RAD-39; ADR 0084 point 13): when the
			// control connection or the call ends "at any future time"
			// the NAS "MUST send an LCP-Terminate" to the client. One
			// Terminate-Request, straight ahead of the PADT and with no
			// wait for its Ack: the LCP was the far end's, so an Ack
			// would be bridged to a call that is gone.
			term := bye
			term.padt, term.c.termID = false, uint8(now.UnixNano())
			f.count("goodbye-terminate-requests")
			f.farewell(term)
		}
		f.farewell(bye)
	}
	if f.log.Enabled(context.Background(), slog.LevelDebug) {
		f.log.Debug("pppoe session ended", "key", key, "cause", cause, "reason", "", "installed", true)
	}
}

// send is one goodbye packet decided under clmu and injected after it
// is released (design/cp-performance-and-logging.md rule 2): a copy of
// the closing entry, so the set may move on meanwhile, and which of
// the two packets it is.
type send struct {
	c    closing
	padt bool
}

// farewell injects one decided goodbye packet; never under clmu.
func (f *Frontend) farewell(s send) {
	if s.padt {
		f.sendPADT(&s.c)
	} else {
		f.sendTerminateRequest(&s.c)
	}
}

// closingTimers are the circuit's current profile's Restart timer and
// Max-Terminate, the rfc1661 4.6 defaults when the circuit is gone;
// read before clmu, since the delivery view may render the tree.
func (f *Frontend) closingTimers(acID string) (time.Duration, int) {
	if d, reason := f.delivery(acID); reason == "" {
		return d.ppp.RestartTimer, d.ppp.MaxTerminate
	}
	return defaultRestart, defaultMaxTerminate
}

// pppOwner is whose PPP an ending session's link is, which decides
// what its goodbye may say in PPP (Ending).
type pppOwner uint8

const (
	// pppOurs: terminated here, the goodbye is by the cause.
	pppOurs pppOwner = iota
	// pppHeld: handing off and never established at the far end; the
	// link is still ours and its authentication reply was held.
	pppHeld
	// pppFarEnd: handed off and established; no PPP of ours.
	pppFarEnd
)

// goodbye starts the closing sequence for one session and returns the
// first packet for the caller to send once clmu is released. Caller
// holds clmu.
func (f *Frontend) goodbye(key, acID, group, mac string, id uint16, cause journalv1.TerminateCause, whose pppOwner, now time.Time, restart time.Duration, left int) (send, bool) {
	silent, acked, done := f.silent[key], f.acked[key], f.done[key]
	delete(f.silent, key)
	delete(f.acked, key)
	delete(f.done, key)
	delete(f.closing, key)
	if silent {
		f.count("goodbye-none")
		return send{}, false
	}
	c := &closing{acID: acID, group: group, mac: mac, id: id, restart: restart, left: left}
	switch {
	case acked:
		c.padtOnly, c.nextAt = true, now.Add(c.restart)
		f.closing[key] = c
		f.count("goodbye-padts-after-ack")
		return send{}, false
	case done || whose == pppFarEnd ||
		whose == pppOurs && (cause == journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER || cause == journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE):
		f.count("goodbye-padts")
		return send{c: *c, padt: true}, true
	default:
		c.termID = uint8(now.UnixNano())
		first := send{c: *c}
		c.left--
		c.nextAt = now.Add(c.restart)
		f.closing[key] = c
		f.count("goodbye-terminate-requests")
		return first, true
	}
}

func (f *Frontend) sendTerminateRequest(c *closing) {
	payload := BuildSession(c.id, ppp.ProtoLCP, ppp.TerminateRequest(c.termID))
	if err := f.core.Inject(c.acID, c.group, c.mac, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, payload); err != nil {
		f.count("inject-failures")
		f.sample.Error("terminate-request inject failed", "ac", c.acID, "mac", c.mac, "err", err)
	}
}

func (f *Frontend) sendPADT(c *closing) {
	if err := f.core.Inject(c.acID, c.group, c.mac, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, BuildDiscovery(codePADT, c.id, nil)); err != nil {
		f.count("inject-failures")
		f.sample.Error("padt inject failed", "ac", c.acID, "mac", c.mac, "err", err)
		return
	}
	f.count("padt-sent")
}

// Tick is the frontend's timer: the closing set's next sends, the
// quarantine's expiry, and every session's Restart timers (LCP and
// IPCP) and authentication retry. An ending a timer decides runs
// after the session's mutex is released (the ending takes the key
// lock, which a frame path may hold while waiting for the mutex).
func (f *Frontend) Tick(now time.Time) {
	// The closing set's due packets are decided under clmu and sent
	// after it: a mass teardown is thousands of injects a tick, which
	// an Ending must not wait behind.
	var due []send
	f.clmu.Lock()
	for key, c := range f.closing {
		if now.Before(c.nextAt) {
			continue
		}
		if c.padtOnly || c.left <= 0 {
			due = append(due, send{c: *c, padt: true})
			delete(f.closing, key)
			continue
		}
		due = append(due, send{c: *c})
		c.left--
		c.nextAt = now.Add(c.restart)
	}
	f.clmu.Unlock()
	for _, s := range due {
		f.farewell(s)
	}

	f.mu.Lock()
	for k, until := range f.quarantine {
		if !now.Before(until) {
			delete(f.quarantine, k)
		}
	}
	sessions := make([]*pppSession, 0, len(f.sessions))
	for _, s := range f.sessions {
		sessions = append(sessions, s)
	}
	f.mu.Unlock()

	for _, s := range sessions {
		// A session whose frame path holds its mutex is skipped until
		// the next tick: that path may be in a RADIUS exchange or a
		// commit (seconds), and every session after it would wait
		// (design/cp-performance-and-logging.md rule 2). Its timers
		// are absolute, so a second late is all a skip costs.
		if !s.mu.TryLock() {
			continue
		}
		s.at = now
		s.link.Tick(now)
		pending, cause := s.endPending, s.closeCause
		s.endPending = false
		terminate := pending && f.retire(s, cause, now)
		s.mu.Unlock()
		if terminate {
			if err := f.core.Terminate(s.key, cause); err != nil {
				f.sample.Error("pppoe terminate failed", "key", s.key, "err", err)
			}
		}
	}
}

// Run drives the timer until ctx ends, once a second: finer than the
// Restart timer the profile admits (1 s minimum).
func (f *Frontend) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			f.Tick(now)
		}
	}
}

// randomBytes reads the kernel's random source; it never fails on the
// platforms this runs on (crypto/rand documents the panic).
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
