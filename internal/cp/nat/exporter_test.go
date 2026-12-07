// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/nat/ipfix"
)

// message is one IPFIX message as a collector reads it: the header and
// the data records by template with their fields by element id (the
// Veesix elements as pen/id), templates learned across messages.
type message struct {
	sequence, domain, exportTime uint32
	templates                    []uint16
	records                      []map[string]string
}

type collector struct {
	templates map[uint16]ipfix.Template
}

func newCollector() *collector { return &collector{templates: map[uint16]ipfix.Template{}} }

func (c *collector) decode(t *testing.T, b []byte) message {
	t.Helper()
	if len(b) < ipfix.HeaderLength || binary.BigEndian.Uint16(b) != ipfix.Version || int(binary.BigEndian.Uint16(b[2:])) != len(b) {
		t.Fatalf("not one IPFIX message: %d octets", len(b))
	}
	m := message{exportTime: binary.BigEndian.Uint32(b[4:]), sequence: binary.BigEndian.Uint32(b[8:]), domain: binary.BigEndian.Uint32(b[12:])}
	for off := ipfix.HeaderLength; off < len(b); {
		setID := binary.BigEndian.Uint16(b[off:])
		setLen := int(binary.BigEndian.Uint16(b[off+2:]))
		body := b[off+4 : off+setLen]
		switch {
		case setID == 2 || setID == 3:
			for len(body) > 0 {
				tmpl := ipfix.Template{ID: binary.BigEndian.Uint16(body)}
				n := int(binary.BigEndian.Uint16(body[2:]))
				body = body[4:]
				if setID == 3 {
					tmpl.Scope = int(binary.BigEndian.Uint16(body))
					body = body[2:]
				}
				for i := 0; i < n; i++ {
					f := ipfix.Field{ID: binary.BigEndian.Uint16(body) & 0x7fff, Length: binary.BigEndian.Uint16(body[2:])}
					enterprise := binary.BigEndian.Uint16(body)&0x8000 != 0
					body = body[4:]
					if enterprise {
						f.Enterprise = binary.BigEndian.Uint32(body)
						body = body[4:]
					}
					tmpl.Fields = append(tmpl.Fields, f)
				}
				c.templates[tmpl.ID] = tmpl
				m.templates = append(m.templates, tmpl.ID)
			}
		default:
			tmpl, ok := c.templates[setID]
			if !ok {
				t.Fatalf("data set %d before its template", setID)
			}
			for len(body) > 0 {
				rec := map[string]string{"template": fmt.Sprint(setID)}
				for _, f := range tmpl.Fields {
					var val []byte
					if f.Length == ipfix.VariableLength {
						n := int(body[0])
						val, body = body[1:1+n], body[1+n:]
					} else {
						val, body = body[:f.Length], body[f.Length:]
					}
					name := fmt.Sprint(f.ID)
					if f.Enterprise != 0 {
						name = fmt.Sprintf("%d/%d", f.Enterprise, f.ID)
					}
					switch {
					case f.Length == ipfix.VariableLength:
						rec[name] = string(val)
					case f.Enterprise == 0 && (f.ID == ipfix.IESourceIPv4Address || f.ID == ipfix.IEPostNATSourceIPv4Address):
						rec[name] = netip.AddrFrom4([4]byte(val)).String()
					case len(val) == 8:
						rec[name] = fmt.Sprint(binary.BigEndian.Uint64(val))
					case len(val) == 4:
						rec[name] = fmt.Sprint(binary.BigEndian.Uint32(val))
					case len(val) == 2:
						rec[name] = fmt.Sprint(binary.BigEndian.Uint16(val))
					default:
						rec[name] = fmt.Sprint(val[0])
					}
				}
				m.records = append(m.records, rec)
			}
		}
		off += setLen
	}
	return m
}

// readTCP reads one message from a stream (rfc7011 10.4.3: the header's
// length separates them).
func readTCP(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	hdr := make([]byte, ipfix.HeaderLength)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		t.Fatalf("read header: %v", err)
	}
	n := int(binary.BigEndian.Uint16(hdr[2:]))
	b := make([]byte, n)
	copy(b, hdr)
	if _, err := io.ReadFull(conn, b[ipfix.HeaderLength:]); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b
}

func readUDP(t *testing.T, conn net.PacketConn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, 2048)
	n, _, err := conn.ReadFrom(b)
	if err != nil {
		t.Fatalf("read datagram: %v", err)
	}
	return b[:n]
}

func allocation(inside string, at time.Time) *journalv1.NatEventRecord {
	return &journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_ALLOCATION, At: timestamppb.New(at), Pool: "cgn-1", PoolId: 1,
		InsideAddress: inside, OutsideAddress: "100.64.0.2", PortStart: 1024, PortEnd: 1279}
}

func udpCollector(t *testing.T, name string, refresh time.Duration) (net.PacketConn, nat.Collector) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ap := netip.MustParseAddrPort(conn.LocalAddr().String())
	return conn, nat.Collector{Name: name, Address: ap.Addr(), Port: ap.Port(), Transport: "UDP", TemplateRefresh: refresh, ReconnectInterval: time.Second}
}

// CGN-77, CGN-82 to CGN-84, CGN-86 (rfc7011 3.1, 8.4, 10.3): over UDP
// the templates go twice ahead of the first data record and again at
// the refresh with the sequence unchanged; data records carry the
// event's own time and the sequence counts them; nothing is written
// while no collector is configured; the exhaustion records are rate
// limited per key and the suppressed count is in the state; the cursor
// and the sequence are persisted after every message.
func TestUdpTemplatesAheadRefreshedAndSequence(t *testing.T) {
	j := newMemJournal()
	events := nat.NewEvents(slog.Default(), j)
	events.Record(allocation("10.1.2.3", time.Now()))
	if len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 0 {
		t.Fatal("an event was written with no collector configured")
	}
	conn, col := udpCollector(t, "col-udp", 500*time.Millisecond)
	x := nat.NewExporter(slog.Default(), j, events)
	defer x.Stop()
	if n := x.Configure(nat.LoggingConfig{ObservationDomainID: 4201, Retention: time.Hour, Collectors: []nat.Collector{col}}); n != 1 {
		t.Fatalf("configure changed %d runs", n)
	}
	c := newCollector()
	first := c.decode(t, readUDP(t, conn))
	second := c.decode(t, readUDP(t, conn))
	if len(first.templates) != 5 || len(second.templates) != 5 || first.domain != 4201 || first.sequence != 0 || len(first.records) != 0 {
		t.Fatalf("the templates did not go twice ahead of the data: %+v %+v", first, second)
	}
	at := time.Now().Add(-10 * time.Minute) // inside the hour's retention whenever the test runs
	events.Record(allocation("10.1.2.3", at))
	events.Record(allocation("10.1.2.4", at.Add(time.Second)))
	var data message
	for i := 0; ; i++ {
		if data = c.decode(t, readUDP(t, conn)); len(data.records) > 0 {
			break
		}
		if i > 40 {
			t.Fatal("no data message among forty template messages")
		}
	}
	if data.sequence != 0 || data.domain != 4201 {
		t.Fatalf("first data message %+v", data)
	}
	got := data.records
	for len(got) < 2 {
		m := c.decode(t, readUDP(t, conn))
		got = append(got, m.records...)
	}
	if got[0]["323"] != fmt.Sprint(at.UnixMilli()) || got[0]["8"] != "10.1.2.3" || got[0]["230"] != "16" || got[0]["66471/1"] != "default" || got[1]["8"] != "10.1.2.4" {
		t.Fatalf("records %v", got)
	}
	if data.exportTime < uint32(time.Now().Add(-time.Minute).Unix()) {
		t.Fatalf("export time %d is not the send's", data.exportTime)
	}
	// Rate limit (reading 6): two Ports Exhausted for one address and
	// protocol inside the interval are one record, counted suppressed.
	exhausted := &journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_PORTS_EXHAUSTED, Pool: "cgn-1", PoolId: 1, OutsideAddress: "100.64.0.2", Protocol: 17}
	events.Record(exhausted)
	events.Record(exhausted)
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_PORTS_EXHAUSTED, Pool: "cgn-1", PoolId: 1, OutsideAddress: "100.64.0.2", Protocol: 6})
	var recs []map[string]string
	for len(recs) < 2 {
		m := c.decode(t, readUDP(t, conn))
		recs = append(recs, m.records...)
	}
	if recs[0]["template"] != "258" || recs[0]["4"] != "17" || recs[1]["4"] != "6" || events.Suppressed() != 1 {
		t.Fatalf("exhaustion records %v, suppressed %d", recs, events.Suppressed())
	}
	// The refresh: a template message with the sequence where the data
	// left it (templates advance nothing).
	var refresh message
	deadline := time.Now().Add(5 * time.Second)
	for refresh = c.decode(t, readUDP(t, conn)); len(refresh.templates) == 0 && time.Now().Before(deadline); refresh = c.decode(t, readUDP(t, conn)) {
	}
	if len(refresh.templates) != 5 || refresh.sequence != 4 {
		t.Fatalf("refresh %+v", refresh)
	}
	waitFor(t, "state", func() bool {
		st := x.States()["col-udp"]
		return st.RecordsSent == 4 && st.Sequence == 4 && st.Suppressed == 1 && st.Connected && st.TemplatesSent >= 3 && st.MessagesSent >= 2
	})
	raw, ok, _ := j.GetMeta("nat-export-col-udp")
	if !ok || !strings.Contains(string(raw), `"sequence":4`) || !strings.Contains(string(raw), `"cursor":"00000000000000000003"`) {
		t.Fatalf("cursor meta %s %v", raw, ok)
	}
	// A collector removed from the tree stops; events stop being written.
	if n := x.Configure(nat.LoggingConfig{}); n != 1 || len(x.States()) != 0 || events.Enabled() {
		t.Fatalf("removal changed %d, states %v, enabled %v", n, x.States(), events.Enabled())
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tcpListener(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// CGN-76, CGN-87 (rfc7011 5.1, 10.4; ADR 0062 point 12): over TCP the
// exporter connects and sends the templates once per connection; when
// the collector is unreachable the events are kept and the exporter
// retries at the reconnect interval, never faster; when it returns the
// templates go again and every missed record follows in order with its
// original time, the sequence continuing: at-least-once. A new exporter
// over the same journal resumes at the persisted cursor and repeats
// nothing.
func TestTcpReplaysAfterTheCollectorWasUnreachable(t *testing.T) {
	j := newMemJournal()
	events := nat.NewEvents(slog.Default(), j)
	ln := tcpListener(t, "127.0.0.1:0")
	ap := netip.MustParseAddrPort(ln.Addr().String())
	col := nat.Collector{Name: "col-tcp", Address: ap.Addr(), Port: ap.Port(), Transport: "TCP", ReconnectInterval: 200 * time.Millisecond,
		SourceAddress: netip.MustParseAddr("127.0.0.1")}
	x := nat.NewExporter(slog.Default(), j, events)
	x.Configure(nat.LoggingConfig{ObservationDomainID: 7, Retention: time.Hour, Collectors: []nat.Collector{col}})
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c := newCollector()
	if m := c.decode(t, readTCP(t, conn)); len(m.templates) != 5 || m.sequence != 0 {
		t.Fatalf("first message %+v", m)
	}
	at := time.Now().Add(-10 * time.Minute) // inside the hour's retention whenever the test runs
	events.Record(allocation("10.1.2.3", at))
	if m := c.decode(t, readTCP(t, conn)); len(m.records) != 1 || m.sequence != 0 || m.records[0]["323"] != fmt.Sprint(at.UnixMilli()) {
		t.Fatalf("data %+v", m)
	}
	// The outage: the listener and the connection go (the collector's
	// close is read, rfc7011 10.4.4); two events happen while it lasts.
	conn.Close()
	ln.Close()
	waitFor(t, "the outage noticed", func() bool { st := x.States()["col-tcp"]; return !st.Connected && st.Reconnects >= 1 })
	events.Record(allocation("10.1.2.4", at.Add(time.Minute)))
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_DEALLOCATION, At: timestamppb.New(at.Add(2 * time.Minute)), Pool: "cgn-1", PoolId: 1,
		InsideAddress: "10.1.2.3", OutsideAddress: "100.64.0.2", PortStart: 1024, PortEnd: 1279})
	before := x.States()["col-tcp"].Reconnects
	time.Sleep(650 * time.Millisecond)
	if after := x.States()["col-tcp"].Reconnects; after-before > 5 {
		t.Fatalf("%d reconnect attempts in 650 ms at a 200 ms interval", after-before)
	}
	// The collector returns on the same endpoint.
	ln = tcpListener(t, ap.String())
	defer ln.Close()
	conn, err = ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c = newCollector()
	if m := c.decode(t, readTCP(t, conn)); len(m.templates) != 5 || m.sequence != 1 {
		t.Fatalf("templates after the reconnect %+v", m)
	}
	var recs []map[string]string
	var seq uint32
	for len(recs) < 2 {
		m := c.decode(t, readTCP(t, conn))
		if len(recs) == 0 {
			seq = m.sequence
		}
		recs = append(recs, m.records...)
	}
	if seq != 1 || recs[0]["8"] != "10.1.2.4" || recs[0]["323"] != fmt.Sprint(at.Add(time.Minute).UnixMilli()) || recs[1]["230"] != "17" {
		t.Fatalf("replayed %v from sequence %d", recs, seq)
	}
	x.Stop()
	conn.Close()

	// A new exporter over the same journal (a CP restart) resumes at the
	// cursor: templates, then only what came after.
	conn2 := make(chan net.Conn, 1)
	go func() {
		cn, err := ln.Accept()
		if err == nil {
			conn2 <- cn
		}
	}()
	events2 := nat.NewEvents(slog.Default(), j)
	if err := events2.Restore(); err != nil {
		t.Fatal(err)
	}
	x2 := nat.NewExporter(slog.Default(), j, events2)
	defer x2.Stop()
	x2.Configure(nat.LoggingConfig{ObservationDomainID: 7, Retention: time.Hour, Collectors: []nat.Collector{col}})
	cn := <-conn2
	c = newCollector()
	if m := c.decode(t, readTCP(t, cn)); len(m.templates) != 5 || m.sequence != 3 {
		t.Fatalf("templates after the restart %+v", m)
	}
	events2.Record(allocation("10.1.2.9", at.Add(time.Hour)))
	if m := c.decode(t, readTCP(t, cn)); len(m.records) != 1 || m.sequence != 3 || m.records[0]["8"] != "10.1.2.9" {
		t.Fatalf("after the restart %+v", m)
	}
	if len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 4 {
		t.Fatalf("%d event records", len(j.live(journalv1.Kind_KIND_NAT_EVENT)))
	}
	// The sweep: the events every collector has are deleted.
	waitFor(t, "cursor", func() bool { return x2.States()["col-tcp"].Cursor == "00000000000000000003" })
	if n := x2.Sweep(); n != 4 || len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 0 {
		t.Fatalf("sweep deleted %d, %d left", n, len(j.live(journalv1.Kind_KIND_NAT_EVENT)))
	}
}

// Reading 5 (rfc7011 10.4.1): an event older than the retention when the
// collector reads it is dropped for that collector and counted, the
// cursor passing it; the sweep deletes aged events whatever the cursors.
func TestRetentionDropsAndCounts(t *testing.T) {
	j := newMemJournal()
	events := nat.NewEvents(slog.Default(), j)
	events.SetEnabled(true)
	events.Record(allocation("10.1.2.3", time.Now().Add(-2*time.Hour)))
	events.Record(allocation("10.1.2.4", time.Now()))
	conn, col := udpCollector(t, "col", time.Hour)
	x := nat.NewExporter(slog.Default(), j, events)
	defer x.Stop()
	x.Configure(nat.LoggingConfig{ObservationDomainID: 1, Retention: time.Hour, Collectors: []nat.Collector{col}})
	c := newCollector()
	var recs []map[string]string
	for len(recs) < 1 {
		recs = append(recs, c.decode(t, readUDP(t, conn)).records...)
	}
	if recs[0]["8"] != "10.1.2.4" {
		t.Fatalf("the aged event was sent: %v", recs)
	}
	waitFor(t, "dropped counted", func() bool {
		st := x.States()["col"]
		return st.Dropped == 1 && st.RecordsSent == 1 && st.Cursor == "00000000000000000001"
	})
	if n := x.Sweep(); n != 2 || len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 0 {
		t.Fatalf("sweep %d", n)
	}
}

// A journal that refuses the append loses one record and logs it; the
// sequence does not advance so the next event takes the key.
func TestEventRefusedAppendIsLogged(t *testing.T) {
	j := newMemJournal()
	var log strings.Builder
	events := nat.NewEvents(slog.New(slog.NewTextHandler(&log, nil)), j)
	events.SetEnabled(true)
	j.refuse = fmt.Errorf("disk full")
	events.Record(allocation("10.1.2.3", time.Now()))
	j.refuse = nil
	events.Record(allocation("10.1.2.4", time.Now()))
	if !strings.Contains(log.String(), "nat event record failed") || len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 1 {
		t.Fatalf("log %q, records %d", log.String(), len(j.live(journalv1.Kind_KIND_NAT_EVENT)))
	}
	if _, ok := j.live(journalv1.Kind_KIND_NAT_EVENT)["00000000000000000000"]; !ok {
		t.Fatal("the sequence advanced past a refused append")
	}
	// A deleted record (the sweep's) is skipped by the restore.
	if _, err := j.Delete(journalv1.Kind_KIND_NAT_EVENT, "00000000000000000000"); err != nil {
		t.Fatal(err)
	}
	if err := nat.NewEvents(slog.Default(), j).Restore(); err != nil {
		t.Fatal(err)
	}
	// A record whose key is not a sequence refuses the restore.
	j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_NAT_EVENT, Key: "junk", Body: &journalv1.Record_NatEvent{NatEvent: allocation("x", time.Now())}})
	if err := nat.NewEvents(slog.Default(), j).Restore(); err == nil {
		t.Fatal("a junk key restored")
	}
}
