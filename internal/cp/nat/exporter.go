// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/nat/ipfix"
)

// Exporter is the IPFIX exporting process (rfc7011 2) of the nat
// component (ADR 0062 point 12; design/cgnat.md, the fourth section's
// "The event record and the exporter"): one goroutine per configured
// collector reading the event log after its cursor, UDP with the
// templates ahead of the data and refreshed (rfc7011 8.4, 10.3), TCP
// with the templates at connect and the reconnect rule (10.4), the
// retention drop counted (10.4.1's MUST), the cursor and the sequence
// number persisted in the journal's meta after every message so a
// restart or a failover resumes where the export stopped, and a sweep
// that deletes the events every collector has or that aged out.
//
// Resilience contract (rule 10): the event records and the meta ship
// with the journal (ADR 0055), so a replica that takes the shard
// exports from the same cursor; a collector sees templates again and
// no gap but what the retention dropped and counted.
type Exporter struct {
	log    *slog.Logger
	j      Journal
	events *Events
	// now and dial are the clock and the dialer, a test's to fix.
	now  func() time.Time
	dial func(ctx context.Context, network, local, remote string) (net.Conn, error)

	mu        sync.Mutex
	cfg       LoggingConfig
	runs      map[string]*collectorRun
	configure int
}

// Message bounds (rfc7011 10.3.3: a UDP message MUST fit the PMTU and
// 512 octets is the SHOULD when it is unknown, which the CP never knows;
// over TCP a message is kept to one segment's worth so a failed send
// never splits a record).
const (
	udpMessageBytes = 512
	tcpMessageBytes = 1400
	// templateCopies is how many times the templates go ahead of the
	// first data record of a UDP transport session (rfc7011 8.4's
	// SHOULD, CGN-84).
	templateCopies = 2
	// readBatch bounds one journal read.
	readBatch = 256
	// sweepInterval is how often consumed and aged events are deleted.
	sweepInterval = time.Minute
	// sweepBatch bounds one sweep's deletions.
	sweepBatch = 10000
)

// CollectorState is one collector's run as the state tree shows it.
type CollectorState struct {
	Connected                                   bool
	Cursor                                      string
	Sequence                                    uint32
	RecordsSent, MessagesSent, TemplatesSent    uint64
	Dropped, Suppressed, SendErrors, Reconnects uint64
	LastExport                                  time.Time
}

// cursor is what the journal's meta holds per collector: the key of the
// last event sent and the next sequence number.
type cursor struct {
	Cursor   string `json:"cursor"`
	Sequence uint32 `json:"sequence"`
}

func metaName(collector string) string { return "nat-export-" + collector }

func NewExporter(log *slog.Logger, j Journal, e *Events) *Exporter {
	return &Exporter{log: log, j: j, events: e, now: time.Now, dial: dialCollector, runs: map[string]*collectorRun{}}
}

func dialCollector(ctx context.Context, network, local, remote string) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	if local != "" {
		switch network {
		case "udp":
			d.LocalAddr = &net.UDPAddr{IP: net.ParseIP(local)}
		default:
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(local)}
		}
	}
	return d.DialContext(ctx, network, remote)
}

// Configure takes the committed nat/logging: a collector that joined
// starts, one that left or changed stops (a changed one is a new
// transport session: templates again), the rest run on; the event log
// is on while any collector exists. Returns how many runs changed.
func (x *Exporter) Configure(cfg LoggingConfig) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.cfg = cfg
	x.configure++
	x.events.SetEnabled(len(cfg.Collectors) > 0)
	want := map[string]Collector{}
	for _, c := range cfg.Collectors {
		want[c.Name] = c
	}
	changed := 0
	for name, r := range x.runs {
		if c, ok := want[name]; !ok || c != r.c {
			r.stop()
			delete(x.runs, name)
			changed++
		}
	}
	for name, c := range want {
		if _, ok := x.runs[name]; ok {
			continue
		}
		r := x.newRun(c)
		x.runs[name] = r
		go r.loop()
		changed++
	}
	return changed
}

// Stop ends every run (the CP stopping; rfc7011 10.4.4: a TCP connection
// is shut down cleanly).
func (x *Exporter) Stop() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for name, r := range x.runs {
		r.stop()
		delete(x.runs, name)
	}
}

// States is every collector's run for the state provider.
func (x *Exporter) States() map[string]CollectorState {
	x.mu.Lock()
	defer x.mu.Unlock()
	suppressed := x.events.Suppressed()
	out := make(map[string]CollectorState, len(x.runs))
	for name, r := range x.runs {
		st := r.state()
		st.Suppressed = suppressed
		out[name] = st
	}
	return out
}

// Run is the sweep: once a minute the events below every collector's
// cursor, and those older than the retention, are deleted (bounded per
// pass). With no collector configured there is nothing to sweep and
// nothing was written.
func (x *Exporter) Run(ctx context.Context) {
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			x.Sweep()
		}
	}
}

// Sweep is one pass of Run's, callable by a test.
func (x *Exporter) Sweep() int {
	x.mu.Lock()
	lowest := ""
	first := true
	for _, r := range x.runs {
		c := r.state().Cursor
		if first || c < lowest {
			lowest, first = c, false
		}
	}
	x.mu.Unlock()
	oldest := x.now().Add(-x.retention())
	var gone []string
	_ = x.events.After("", sweepBatch, func(key string, rec *journalv1.NatEventRecord) error {
		if (!first && key <= lowest) || rec.GetAt().AsTime().Before(oldest) {
			gone = append(gone, key)
		}
		return nil
	})
	deleted := 0
	for _, key := range gone {
		if err := x.events.Forget(key); err != nil {
			x.log.Error("nat event sweep failed", "key", key, "err", err)
			break
		}
		deleted++
	}
	return deleted
}

// collectorRun is one collector's goroutine and its state.
type collectorRun struct {
	x      *Exporter
	c      Collector
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu   sync.Mutex
	st   CollectorState
	conn net.Conn
	// lost is closed by the connection's reader when the collector
	// closes or resets it (rfc7011 10.4.4: a collector that no longer
	// wants messages closes its end): a write into a dead socket can
	// land in the kernel's buffer and report nothing, so the close is
	// watched, not inferred from the next send. One per connection.
	lost chan struct{}
	// templatesSent: the templates went ahead of this transport
	// session's data (reset by a TCP reconnect; refreshed over UDP).
	templatesSent bool
}

func (x *Exporter) newRun(c Collector) *collectorRun {
	ctx, cancel := context.WithCancel(context.Background())
	r := &collectorRun{x: x, c: c, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	if raw, ok, err := x.j.GetMeta(metaName(c.Name)); err == nil && ok {
		var cur cursor
		if json.Unmarshal(raw, &cur) == nil {
			r.st.Cursor, r.st.Sequence = cur.Cursor, cur.Sequence
		}
	}
	return r
}

func (r *collectorRun) stop() {
	r.cancel()
	<-r.done
}

func (r *collectorRun) state() CollectorState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st
}

func (r *collectorRun) udp() bool { return identity(r.c.Transport, "UDP") }

// loop is the run: wait for an event, the template refresh (UDP) or the
// reconnect timer (TCP); connect when needed; send the templates ahead
// of this session's data; drain the log after the cursor in messages
// of the transport's size; persist the cursor after every message.
func (r *collectorRun) loop() {
	defer close(r.done)
	defer r.disconnect(true)
	var refresh <-chan time.Time
	if r.udp() && r.c.TemplateRefresh > 0 {
		t := time.NewTicker(r.c.TemplateRefresh)
		defer t.Stop()
		refresh = t.C
	}
	var retry <-chan time.Time
	for {
		changed := r.x.events.Changed()
		r.mu.Lock()
		lost := r.lost
		r.mu.Unlock()
		if r.conn == nil {
			if err := r.connect(); err != nil {
				r.x.log.Warn("ipfix collector unreachable", "collector", r.c.Name, "endpoint", r.c.Endpoint(), "err", err)
				retry = time.After(r.c.ReconnectInterval)
				select {
				case <-r.ctx.Done():
					return
				case <-retry:
				}
				continue
			}
		}
		r.mu.Lock()
		fresh := !r.templatesSent
		r.mu.Unlock()
		if fresh {
			if err := r.sendTemplates(); err != nil {
				r.failed(err)
				continue
			}
		}
		if err := r.drain(); err != nil {
			r.failed(err)
			continue
		}
		select {
		case <-r.ctx.Done():
			return
		case <-changed:
		case <-lost:
			r.failed(errConnectionClosed)
		case <-refresh:
			// rfc7011 8.4: every active template retransmitted at the
			// interval, no withdrawal ever sent.
			if err := r.sendTemplates(); err != nil {
				r.failed(err)
			}
		}
	}
}

var errConnectionClosed = fmt.Errorf("the collector closed the connection")

// watch reads the connection until the collector closes or resets it
// and then closes lost; the collector never sends, so a byte read is
// discarded. Over UDP there is no peer to close, so nothing is read.
func (r *collectorRun) watch(conn net.Conn, lost chan struct{}) {
	buf := make([]byte, 256)
	for {
		if _, err := conn.Read(buf); err != nil {
			close(lost)
			return
		}
	}
}

func (r *collectorRun) connect() error {
	network := "tcp"
	if r.udp() {
		network = "udp"
	}
	local := ""
	if r.c.SourceAddress.IsValid() {
		local = r.c.SourceAddress.String()
	}
	conn, err := r.x.dial(r.ctx, network, local, r.c.Endpoint())
	if err != nil {
		r.mu.Lock()
		r.st.Reconnects++
		r.mu.Unlock()
		return err
	}
	lost := make(chan struct{})
	r.mu.Lock()
	r.conn, r.st.Connected, r.templatesSent, r.lost = conn, true, false, lost
	r.mu.Unlock()
	if network == "tcp" {
		go r.watch(conn, lost)
	}
	return nil
}

// failed is a send or connect that did not land: counted, the
// connection dropped, and the reconnect interval waited before the
// next attempt (rfc7011 10.4.4's MUST NOT retry more often than the
// interval). Over UDP a send error is the socket's (an unreachable
// network); the event stays at the cursor for the next attempt.
func (r *collectorRun) failed(err error) {
	r.x.log.Warn("ipfix export failed", "collector", r.c.Name, "err", err)
	r.mu.Lock()
	r.st.SendErrors++
	r.mu.Unlock()
	r.disconnect(false)
	select {
	case <-r.ctx.Done():
	case <-time.After(r.c.ReconnectInterval):
	}
}

func (r *collectorRun) disconnect(final bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
	r.lost = nil
	r.st.Connected = false
	r.templatesSent = false
	if !final {
		r.st.Reconnects++
	}
}

// sendTemplates is one message holding the template and options
// template sets (rfc7011 8: ahead of the data they describe), sent
// templateCopies times at the start of a UDP transport session and
// once at a TCP connect or a refresh. The sequence number does not
// advance (3.1).
func (r *collectorRun) sendTemplates() error {
	copies := 1
	r.mu.Lock()
	if r.udp() && !r.templatesSent {
		copies = templateCopies
	}
	r.mu.Unlock()
	for i := 0; i < copies; i++ {
		m := ipfix.NewMessage(r.x.domain(), r.state().Sequence, r.x.now())
		m.AddTemplates(ipfix.Templates...)
		if err := r.send(m.Bytes()); err != nil {
			return err
		}
		r.mu.Lock()
		r.st.TemplatesSent++
		r.templatesSent = true
		r.mu.Unlock()
	}
	return nil
}

func (x *Exporter) domain() uint32 {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.cfg.ObservationDomainID
}

// retention is the configured retention, the day of the tree's default
// when the configuration left it unset (a test's, or an exporter not
// yet configured).
func (x *Exporter) retention() time.Duration {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.cfg.Retention == 0 {
		return time.Duration(defaultRetention) * time.Second
	}
	return x.cfg.Retention
}

// drain sends the events after the cursor: a batch read, the events
// older than the retention dropped and counted, the rest packed into
// messages of the transport's bound, the cursor and the sequence
// persisted after each message.
func (r *collectorRun) drain() error {
	limit := tcpMessageBytes
	if r.udp() {
		limit = udpMessageBytes
	}
	for {
		st := r.state()
		var keys []string
		var events []ipfix.Event
		oldest := r.x.now().Add(-r.x.retention())
		dropped := uint64(0)
		if err := r.x.events.After(st.Cursor, readBatch, func(key string, rec *journalv1.NatEventRecord) error {
			keys = append(keys, key)
			if rec.GetAt().AsTime().Before(oldest) {
				dropped++
				events = append(events, ipfix.Event{})
				return nil
			}
			events = append(events, eventOf(rec))
			return nil
		}); err != nil {
			return fmt.Errorf("read the event log: %w", err)
		}
		if len(keys) == 0 {
			return nil
		}
		if dropped > 0 {
			r.x.log.Warn("ipfix events older than the retention dropped for the collector", "collector", r.c.Name, "dropped", dropped)
		}
		// Pack into messages up to the bound; an event alone always
		// goes (a record is far below either bound).
		i := 0
		for i < len(keys) {
			m := ipfix.NewMessage(r.x.domain(), st.Sequence, r.x.now())
			var batch []ipfix.Event
			n := uint32(0)
			for i < len(keys) {
				e := events[i]
				if e.Template == 0 {
					i++ // dropped: the cursor passes it
					continue
				}
				if len(batch) > 0 && m.Len()+4+ipfix.RecordLength(e)+recordsLength(batch) > limit {
					break
				}
				batch = append(batch, e)
				n++
				i++
			}
			if len(batch) > 0 {
				if err := m.AddRecords(batch...); err != nil { // covskip: every event the log holds names a template of this build
					return err
				}
				if err := r.send(m.Bytes()); err != nil {
					return err
				}
			}
			st.Sequence += n
			st.Cursor = keys[i-1]
			st.RecordsSent += uint64(n)
			st.Dropped += dropped
			dropped = 0
			if len(batch) > 0 {
				st.MessagesSent++
				st.LastExport = r.x.now()
			}
			r.mu.Lock()
			r.st.Sequence, r.st.Cursor, r.st.RecordsSent, r.st.Dropped, r.st.MessagesSent, r.st.LastExport =
				st.Sequence, st.Cursor, st.RecordsSent, st.Dropped, st.MessagesSent, st.LastExport
			r.mu.Unlock()
			raw, _ := json.Marshal(cursor{Cursor: st.Cursor, Sequence: st.Sequence})
			if err := r.x.j.SetMeta(metaName(r.c.Name), raw); err != nil {
				r.x.log.Error("ipfix cursor not persisted", "collector", r.c.Name, "err", err)
			}
		}
		if len(keys) < readBatch {
			return nil
		}
	}
}

func recordsLength(events []ipfix.Event) int {
	n := 0
	for _, e := range events {
		n += ipfix.RecordLength(e)
	}
	return n
}

func (r *collectorRun) send(b []byte) error {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("collector %s: not connected", r.c.Name)
	}
	_ = conn.SetWriteDeadline(r.x.now().Add(10 * time.Second))
	_, err := conn.Write(b)
	return err
}

// eventOf maps a journal event to the record its template encodes
// (design/cgnat.md, the fourth section's template table).
func eventOf(rec *journalv1.NatEventRecord) ipfix.Event {
	e := ipfix.Event{At: rec.GetAt().AsTime(), PoolID: rec.GetPoolId(), InsideInstance: orDefaultName(rec.GetNetworkInstance()),
		PortStart: uint16(rec.GetPortStart()), PortEnd: uint16(rec.GetPortEnd()), Protocol: uint8(rec.GetProtocol()), Limit: rec.GetLimit()}
	e.Inside, _ = netip.ParseAddr(rec.GetInsideAddress())
	e.Outside, _ = netip.ParseAddr(rec.GetOutsideAddress())
	switch rec.GetKind() {
	case journalv1.NatEventRecord_KIND_ALLOCATION:
		e.Template, e.NatEvent = ipfix.TemplateBlock, ipfix.EventPortBlockAllocation
	case journalv1.NatEventRecord_KIND_DEALLOCATION:
		e.Template, e.NatEvent = ipfix.TemplateBlock, ipfix.EventPortBlockDeallocation
	case journalv1.NatEventRecord_KIND_ADDRESSES_EXHAUSTED:
		e.Template, e.NatEvent = ipfix.TemplateAddressesExhausted, ipfix.EventAddressesExhausted
	case journalv1.NatEventRecord_KIND_PORTS_EXHAUSTED:
		e.Template, e.NatEvent = ipfix.TemplatePortsExhausted, ipfix.EventPortsExhausted
	case journalv1.NatEventRecord_KIND_QUOTA:
		e.Template, e.NatEvent = ipfix.TemplateQuota, ipfix.EventQuotaExceeded
	case journalv1.NatEventRecord_KIND_CONFIGURATION:
		c := rec.GetConfiguration()
		e.Template = ipfix.TemplateConfiguration
		e.Configuration = &ipfix.Configuration{InsidePrefixes: c.GetInsidePrefixes(), OutsidePrefixes: c.GetOutsidePrefixes(),
			DynamicFactor: c.GetDynamicFactor(), MaxPorts: uint16(c.GetMaxPorts()), Algorithm: uint8(c.GetAlgorithm()), ReservedPorts: c.GetReservedPorts()}
	}
	return e
}
