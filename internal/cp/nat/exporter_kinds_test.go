// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

// CGN-78 to CGN-81, CGN-84 (rfc8158 4.6.5, 4.6.6, 4.6.7.3, 4.6.10;
// rfc7422 3; rfc7011 10.3.3): every kind the event log holds reaches
// the collector in its own template with its elements: the addresses
// exhausted record with the pool, the quota record with the limit and
// the subscriber, the configuration record with the deterministic
// variables, the de-allocation; over UDP no message exceeds 512 octets,
// so a burst of allocations is split across messages with the sequence
// counting on; the exporter binds the configured source address.
func TestEveryEventKindHasItsTemplateAndUdpMessagesAreBounded(t *testing.T) {
	j := newMemJournal()
	events := nat.NewEvents(slog.Default(), j)
	events.SetEnabled(true)
	at := time.Now().Add(-10 * time.Minute) // inside the hour's retention whenever the test runs
	for i := 0; i < 40; i++ {
		events.Record(allocation(fmt.Sprintf("10.1.%d.%d", i/256, i%256), at))
	}
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_ADDRESSES_EXHAUSTED, Pool: "cgn-tiny", PoolId: 3})
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_QUOTA, Pool: "cgn-quota", PoolId: 5,
		NetworkInstance: "default", InsideAddress: "10.1.2.3", Protocol: 6, Limit: 8})
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_CONFIGURATION, Pool: "det-1", PoolId: 4,
		Configuration: &journalv1.NatEventRecord_Configuration{InsidePrefixes: "default:10.20.0.0/24", OutsidePrefixes: "100.64.2.0/30 excluded 100.64.2.0",
			DynamicFactor: 2, MaxPorts: 1024, Algorithm: 0, ReservedPorts: "0-1023"}})
	events.Record(&journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_DEALLOCATION, At: timestamppb.New(at), Pool: "cgn-1", PoolId: 1,
		InsideAddress: "10.1.0.0", OutsideAddress: "100.64.0.2", PortStart: 1024, PortEnd: 1279})
	conn, col := udpCollector(t, "col", time.Hour)
	col.SourceAddress = netip.MustParseAddr("127.0.0.1")
	x := nat.NewExporter(slog.Default(), j, events)
	defer x.Stop()
	x.Configure(nat.LoggingConfig{ObservationDomainID: 9, Retention: time.Hour, Collectors: []nat.Collector{col}})
	c := newCollector()
	var recs []map[string]string
	data := 0
	for len(recs) < 44 {
		b := readUDP(t, conn)
		if len(b) > 512 {
			t.Fatalf("a UDP message of %d octets", len(b))
		}
		m := c.decode(t, b)
		if len(m.records) > 0 {
			if m.sequence != uint32(len(recs)) {
				t.Fatalf("sequence %d after %d records", m.sequence, len(recs))
			}
			data++
		}
		recs = append(recs, m.records...)
	}
	if data < 3 {
		t.Fatalf("%d data messages carried 44 records", data)
	}
	byTemplate := map[string][]map[string]string{}
	for _, r := range recs {
		byTemplate[r["template"]] = append(byTemplate[r["template"]], r)
	}
	if blocks := byTemplate["256"]; len(blocks) != 41 || blocks[40]["230"] != "17" || blocks[40]["8"] != "10.1.0.0" || blocks[39]["230"] != "16" {
		t.Fatalf("block records %v", blocks)
	}
	if ae := byTemplate["257"]; len(ae) != 1 || ae[0]["230"] != "3" || ae[0]["283"] != "3" || ae[0]["463"] != "3" {
		t.Fatalf("addresses exhausted %v", ae)
	}
	if q := byTemplate["259"]; len(q) != 1 || q[0]["230"] != "13" || q[0]["466"] != "3" || q[0]["473"] != "8" || q[0]["8"] != "10.1.2.3" || q[0]["463"] != "5" || q[0]["66471/1"] != "default" {
		t.Fatalf("quota %v", q)
	}
	if cfg := byTemplate["260"]; len(cfg) != 1 || cfg[0]["463"] != "4" || cfg[0]["66471/2"] != "default:10.20.0.0/24" || cfg[0]["66471/3"] != "100.64.2.0/30 excluded 100.64.2.0" ||
		cfg[0]["66471/4"] != "2" || cfg[0]["66471/5"] != "1024" || cfg[0]["66471/6"] != "0" || cfg[0]["66471/7"] != "0-1023" {
		t.Fatalf("configuration %v", cfg)
	}
	waitFor(t, "state", func() bool { st := x.States()["col"]; return st.RecordsSent == 44 && st.Sequence == 44 })
}

// syncLog is a log sink the exporter's goroutines write while the test
// reads.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The journal's failures are logged and survived: an event log that
// cannot be read (the run counts the failure, waits the interval and
// drains when it can), a cursor that cannot be persisted, a sweep whose
// deletion is refused; a retention left unset is the default day.
func TestExporterSurvivesJournalFailures(t *testing.T) {
	j := newMemJournal()
	log := &syncLog{}
	logger := slog.New(slog.NewTextHandler(log, nil))
	events := nat.NewEvents(logger, j)
	events.SetEnabled(true)
	events.Record(allocation("10.1.2.3", time.Now()))
	conn, col := udpCollector(t, "col", time.Hour)
	j.replayErr = errors.New("disk gone")
	x := nat.NewExporter(logger, j, events)
	defer x.Stop()
	x.Configure(nat.LoggingConfig{ObservationDomainID: 1, Collectors: []nat.Collector{col}})
	waitFor(t, "the read failure counted", func() bool { return x.States()["col"].SendErrors >= 1 })
	if !strings.Contains(log.String(), "read the event log") {
		t.Fatalf("log %s", log.String())
	}
	j.replayErr = nil
	j.refuse = errors.New("disk full")
	c := newCollector()
	var recs []map[string]string
	for len(recs) < 1 {
		recs = append(recs, c.decode(t, readUDP(t, conn)).records...)
	}
	waitFor(t, "the cursor failure logged", func() bool { return strings.Contains(log.String(), "ipfix cursor not persisted") })
	if n := x.Sweep(); n != 0 || !strings.Contains(log.String(), "nat event sweep failed") {
		t.Fatalf("sweep under a refused deletion: %d, log %s", n, log.String())
	}
	j.refuse = nil
	if n := x.Sweep(); n != 1 || len(j.live(journalv1.Kind_KIND_NAT_EVENT)) != 0 {
		t.Fatalf("sweep %d", n)
	}
}
