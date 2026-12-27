// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

var errWrite = errors.New("journal closed")

// stopsAt is a journal that takes its writes until the one numbered
// failAt, counted from 0, and refuses that one and every one after; it
// refuses the replay of one kind when asked.
type stopsAt struct {
	*memJournal
	failAt, writes int
	noReplayOf     journalv1.Kind
}

func (j *stopsAt) refused() bool {
	j.writes++
	return j.writes > j.failAt
}

func (j *stopsAt) Append(rec *journalv1.Record) (uint64, error) {
	if j.refused() {
		return 0, errWrite
	}
	return j.memJournal.Append(rec)
}

func (j *stopsAt) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if j.refused() {
		return 0, errWrite
	}
	return j.memJournal.Delete(kind, key)
}

func (j *stopsAt) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	if j.noReplayOf != journalv1.Kind_KIND_UNSPECIFIED && kind == j.noReplayOf {
		return errWrite
	}
	return j.memJournal.Replay(kind, fn)
}

// everyWrite runs step against a journal that refuses its nth write,
// for every n until step makes fewer writes than that, and holds step
// to an error each time it was refused one and to none when it was
// not. It returns how many writes step makes when none is refused.
func everyWrite(t *testing.T, seed func() *memJournal, step func(j *stopsAt) error) int {
	t.Helper()
	for n := 0; ; n++ {
		j := &stopsAt{memJournal: seed(), failAt: n}
		err := step(j)
		if j.writes <= n {
			if err != nil {
				t.Fatalf("with every write taken: %v", err)
			}
			return j.writes
		}
		if !errors.Is(err, errWrite) {
			t.Fatalf("write %d refused: %v", n, err)
		}
		if n > 200 {
			t.Fatal("the step never ran out of writes")
		}
	}
}

// mixed is a journal holding every shape a restore meets: a tunnel in
// this format with a message and a call beside its record, a tunnel in
// the format before with its queue and calls inside its record, and a
// message and a call no tunnel record names.
func mixed() *memJournal {
	j := &memJournal{}
	put := func(kind journalv1.Kind, key string, rec *journalv1.Record) {
		rec.Kind, rec.Key = kind, key
		j.Append(rec)
	}
	put(journalv1.Kind_KIND_L2TP_TUNNEL, "t-new", &journalv1.Record{Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{Id: "t-new", Ns: 5}}})
	put(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey("t-new", 4), &journalv1.Record{Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-new", Ns: 4, Message: []byte{4}}}})
	put(journalv1.Kind_KIND_L2TP_CALL, callKey("t-new", "a"), &journalv1.Record{Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: "t-new", Call: &journalv1.L2TpTunnelRecord_Call{Key: "a", LocalSessionId: 7}}}})
	put(journalv1.Kind_KIND_L2TP_TUNNEL, "t-old", &journalv1.Record{Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{Id: "t-old", Ns: 3,
		Queue: [][]byte{{1}, {2}}, Calls: []*journalv1.L2TpTunnelRecord_Call{{Key: "b", LocalSessionId: 9}}}}})
	// A record of before beside one of this format for the same
	// tunnel: what a write that stopped half way leaves.
	put(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey("t-old", 1), &journalv1.Record{Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-old", Ns: 1, Message: []byte{1}}}})
	put(journalv1.Kind_KIND_L2TP_CALL, callKey("t-old", "b"), &journalv1.Record{Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: "t-old", Call: &journalv1.L2TpTunnelRecord_Call{Key: "b"}}}})
	put(journalv1.Kind_KIND_L2TP_MESSAGE, messageKey("t-gone", 1), &journalv1.Record{Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-gone", Ns: 1}}})
	put(journalv1.Kind_KIND_L2TP_CALL, callKey("t-gone", "c"), &journalv1.Record{Body: &journalv1.Record_L2TpCall{L2TpCall: &journalv1.L2TpCallRecord{TunnelId: "t-gone", Call: &journalv1.L2TpTunnelRecord_Call{Key: "c"}}}})
	return j
}

// ADR 0103: the restore makes the tunnel records whole, and the way
// back to data format 1 folds them again, in writes a journal may
// refuse at any one. Each refusal is the step's error, never a restore
// or a conversion reported done on a journal that holds half of it.
func TestARefusedWriteStopsTheRestoreAndTheWayBack(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	made := everyWrite(t, mixed, func(j *stopsAt) error {
		r, err := replay(j)
		if err != nil {
			t.Fatal(err)
		}
		return assemble(j, quiet, r)
	})
	if made < 6 {
		t.Fatalf("making the records whole took %d writes, want the removals and the rewrite", made)
	}
	if back := everyWrite(t, mixed, func(j *stopsAt) error { return ToFormat1(j, quiet) }); back < 4 {
		t.Fatalf("the way back took %d writes", back)
	}
	// A journal whose message or call records cannot be read restores
	// nothing and says which.
	for kind, want := range map[journalv1.Kind]string{
		journalv1.Kind_KIND_L2TP_MESSAGE: "replay of the message records",
		journalv1.Kind_KIND_L2TP_CALL:    "replay of the call records",
	} {
		if _, err := replay(&stopsAt{memJournal: mixed(), failAt: 1000, noReplayOf: kind}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", kind, err)
		}
	}
}

// recordedTunnel is a tunnel that only keeps its record: enough of one
// for write and erase.
func recordedTunnel(j tunnelJournal, log *slog.Logger) *tunnel {
	return &tunnel{
		cfg:        tunnelConfig{log: log, id: "t-1", journal: j},
		kept:       journalled{calls: map[string]callMark{}},
		calls:      map[string]*call{},
		exchanging: map[string]*call{},
	}
}

// ADR 0070 point 2 with ADR 0103: a write brings the journal to the
// tunnel as it stands, the removals of what was acknowledged, the new
// messages, the calls, and the tunnel's record last. A write the
// journal refuses at any step is the write's error, and the next one
// carries on from what was written.
func TestATunnelsRecordIsWrittenInStepsAJournalMayRefuse(t *testing.T) {
	exchange := func(tn *tunnel, key string, local uint16) {
		c := &call{key: key, state: callWaitTunnel, local: local}
		tn.calls[key], tn.exchanging[key] = c, c
	}
	// The journal's own account of the tunnel, whatever was refused.
	settle := func(j *stopsAt, tn *tunnel, st channelState) replayed {
		t.Helper()
		j.failAt = 1 << 30
		if err := tn.write(st); err != nil {
			t.Fatal(err)
		}
		r, err := replay(j)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	steps := []struct {
		name string
		do   func(tn *tunnel) channelState
	}{
		{"two messages queued and a call in its exchange", func(tn *tunnel) channelState {
			exchange(tn, "a", 7)
			return channelState{ns: 2, queue: [][]byte{{0}, {1}}}
		}},
		{"the first acknowledged, the call established, another begun", func(tn *tunnel) channelState {
			tn.calls["a"].state = callEstablished
			exchange(tn, "b", 8)
			return channelState{ns: 3, queue: [][]byte{{1}, {2}}}
		}},
		{"a queued message given back, the second call gone", func(tn *tunnel) channelState {
			delete(tn.calls, "b")
			return channelState{ns: 2, queue: [][]byte{{1}}}
		}},
	}
	// Every step, with every one of its writes refused in turn and the
	// step then settled: the journal reads the same as with none
	// refused.
	want := func(upTo int) replayed {
		j := &stopsAt{memJournal: &memJournal{}, failAt: 1 << 30}
		tn := recordedTunnel(j, slog.New(slog.DiscardHandler))
		var r replayed
		for _, s := range steps[:upTo+1] {
			r = settle(j, tn, s.do(tn))
		}
		return r
	}
	for i, s := range steps {
		clean := want(i)
		for n := 0; n < 12; n++ {
			j := &stopsAt{memJournal: &memJournal{}, failAt: 1 << 30}
			tn := recordedTunnel(j, slog.New(slog.DiscardHandler))
			for _, before := range steps[:i] {
				settle(j, tn, before.do(tn))
			}
			st := s.do(tn)
			j.writes, j.failAt = 0, n
			err := tn.write(st)
			if j.writes <= n {
				if err != nil {
					t.Fatalf("%s, every write taken: %v", s.name, err)
				}
				break
			}
			if !errors.Is(err, errWrite) {
				t.Fatalf("%s, write %d refused: %v", s.name, n, err)
			}
			got := settle(j, tn, st)
			if len(got.messages) != len(clean.messages) || len(got.calls) != len(clean.calls) || got.tunnels["t-1"].GetNs() != clean.tunnels["t-1"].GetNs() {
				t.Fatalf("%s, write %d refused and then settled: %d messages and %d calls at Ns %d, want %d and %d at %d", s.name, n,
					len(got.messages), len(got.calls), got.tunnels["t-1"].GetNs(), len(clean.messages), len(clean.calls), clean.tunnels["t-1"].GetNs())
			}
		}
	}
	// After the last step: one message, no call in its exchange.
	if last := want(len(steps) - 1); len(last.messages) != 1 || len(last.calls) != 0 || last.tunnels["t-1"].GetNs() != 2 {
		t.Fatalf("the journal after the steps: %d messages, %d calls, Ns %d", len(last.messages), len(last.calls), last.tunnels["t-1"].GetNs())
	}
}

// A tunnel that ends takes its record first, then its messages and its
// calls. A removal the journal refuses is said and the rest is left for
// the next restore, which removes what no tunnel record names.
func TestATunnelsErasureSaysWhatItCouldNotRemove(t *testing.T) {
	for n := 0; n < 3; n++ {
		var said bytes.Buffer
		j := &stopsAt{memJournal: &memJournal{}, failAt: 1 << 30}
		tn := recordedTunnel(j, slog.New(slog.NewTextHandler(&said, nil)))
		c := &call{key: "a", state: callWaitTunnel, local: 7}
		tn.calls["a"], tn.exchanging["a"] = c, c
		if err := tn.write(channelState{ns: 1, queue: [][]byte{{0}}}); err != nil {
			t.Fatal(err)
		}
		j.writes, j.failAt = 0, n
		tn.erase()
		if !strings.Contains(said.String(), "tunnel record not deleted") {
			t.Fatalf("removal %d refused, said:\n%s", n, said.String())
		}
		r, err := replay(j)
		if err != nil {
			t.Fatal(err)
		}
		// The record goes first: with any removal after it refused, no
		// tunnel record is left to resume with a hole in its queue.
		if _, left := r.tunnels["t-1"]; left != (n == 0) {
			t.Fatalf("removal %d refused: tunnel record left %v", n, left)
		}
	}
}

// noDeletes is the shard journal refusing every removal.
type noDeletes struct{ *journal.Journal }

func (noDeletes) Delete(journalv1.Kind, string) (uint64, error) { return 0, errWrite }

// ADR 0103: a restore that cannot make the tunnel records whole is the
// component's error, so the CP does not serve on a journal that holds
// a message no tunnel record names.
func TestARestoreThatCannotMakeTheRecordsWholeFails(t *testing.T) {
	st := newStation(t, twoLNS())
	if _, err := st.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_L2TP_MESSAGE, Key: messageKey("t-gone", 1),
		Body: &journalv1.Record_L2TpMessage{L2TpMessage: &journalv1.L2TpMessageRecord{TunnelId: "t-gone", Ns: 1}}}); err != nil {
		t.Fatal(err)
	}
	c := New(slog.New(slog.DiscardHandler), st.ds, st.pipe, st.plane, noDeletes{st.j}, "v1.4.2")
	if err := c.Restore(); !errors.Is(err, errWrite) || !strings.Contains(err.Error(), "the tunnel records made whole") {
		t.Fatalf("the restore: %v", err)
	}
}

// rfc2661 6.14 with design reading 23: a Set-Link-Info of the LNS is
// taken and acknowledged, and changes nothing of a session whose
// access is PPPoE, which has no ACCM to apply.
func TestALacTakesASetLinkInfoAndTheSessionStands(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	a.take()
	st.deliver(ev.GetTunnelId(), a.say(t, ev.GetTunnelId(), uint16(ev.GetLocalSessionId()), msgSLI, avpOctets(attrACCM, make([]byte, 10))))
	st.settled()
	if st.evidence(key) == nil || st.sessions() != 1 || len(st.fe.ended()) != 0 {
		t.Fatalf("after the SLI: %d sessions, ended %v", st.sessions(), st.fe.ended())
	}
}

// A tunnel group's peer is a prefix by the schema's type, which
// refuses what is none before the verifier reads it: the verifier's
// own refusal of an unparsable peer has no input.
func TestATunnelGroupsPeerIsAPrefix(t *testing.T) {
	for _, p := range []string{"198.51.100.0/99", "1:2:3:4:5:6:7:8:9/64", "1::2::3/64", "2001:db8::/129", "::1.2.3.4.5/96", "12345::/16", "::ffff:300.1.1.1/96", "1:2:3:4:5:6:7::8/64", ":/0", "1:2:3/48"} {
		refusals(t, map[string]refusal{
			p: {func(w *world) { w.tgPeers = `{"config": {"prefix": "` + p + `"}}` }, "is none of ipv4-prefix, ipv6-prefix"},
		})
	}
}
