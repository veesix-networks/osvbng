// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"strings"
	"testing"
	"time"
)

// recordingLayer records the actions the automaton asks for.
type recordingLayer struct{ actions []string }

var actionNames = map[action]string{actTLU: "tlu", actTLD: "tld", actTLS: "tls", actTLF: "tlf", actIRC: "irc", actIRT: "irc", actZRC: "zrc",
	actSCR: "scr", actSCA: "sca", actSCN: "scn", actSTR: "str", actSTA: "sta", actSCJ: "scj", actSER: "ser"}

func (r *recordingLayer) act(a action) { r.actions = append(r.actions, actionNames[a]) }

// The state transition table of rfc1661 4.1 as the RFC prints it, one
// row per event, the ten states in order, footnote letters kept: a
// second transcription the automaton's table is checked against cell
// by cell. The automaton records irc for both counters, since the
// RFC writes one action.
var rfcTable = map[event]string{
	evUp:       "2 | irc,scr/6 | - | - | - | - | - | - | - | -",
	evDown:     "- | - | 0 | tls/1 | 0 | 1 | 1 | 1 | 1 | tld/1",
	evOpen:     "tls/1 | 1 | irc,scr/6 | 3r | 5r | 5r | 6 | 7 | 8 | 9r",
	evClose:    "0 | tlf/0 | 2 | 2 | 4 | 4 | irc,str/4 | irc,str/4 | irc,str/4 | tld,irc,str/4",
	evTOPlus:   "- | - | - | - | str/4 | str/5 | scr/6 | scr/6 | scr/8 | -",
	evTOMinus:  "- | - | - | - | tlf/2 | tlf/3 | tlf/3p | tlf/3p | tlf/3p | -",
	evRCRPlus:  "- | - | sta/2 | irc,scr,sca/8 | 4 | 5 | sca/8 | sca,tlu/9 | sca/8 | tld,scr,sca/8",
	evRCRMinus: "- | - | sta/2 | irc,scr,scn/6 | 4 | 5 | scn/6 | scn/7 | scn/6 | tld,scr,scn/6",
	evRCA:      "- | - | sta/2 | sta/3 | 4 | 5 | irc/7 | scr/6x | irc,tlu/9 | tld,scr/6x",
	evRCN:      "- | - | sta/2 | sta/3 | 4 | 5 | irc,scr/6 | scr/6x | irc,scr/8 | tld,scr/6x",
	evRTR:      "- | - | sta/2 | sta/3 | sta/4 | sta/5 | sta/6 | sta/6 | sta/6 | tld,zrc,sta/5",
	evRTA:      "- | - | 2 | 3 | tlf/2 | tlf/3 | 6 | 6 | 8 | tld,scr/6",
	evRUC:      "- | - | scj/2 | scj/3 | scj/4 | scj/5 | scj/6 | scj/7 | scj/8 | scj/9",
	evRXJPlus:  "- | - | 2 | 3 | 4 | 5 | 6 | 6 | 8 | 9",
	evRXJMinus: "- | - | tlf/2 | tlf/3 | tlf/2 | tlf/3 | tlf/3 | tlf/3 | tlf/3 | tld,irc,str/5",
	evRXR:      "- | - | 2 | 3 | 4 | 5 | 6 | 7 | 8 | ser/9",
}

// rfc1661 4.1, PP-37: every cell of the table, the actions in the
// cell's order and the next state, with an illegal cell taking no
// transition and no action (4.4); the Restart timer runs exactly in
// the states with TO events and is started by scr, str and zrc.
func TestAutomatonTransitionTable(t *testing.T) {
	if stOpened.String() != "Opened" || evRXR.String() != "RXR" {
		t.Fatal("names")
	}
	for ev := evUp; ev <= evRXR; ev++ {
		cells := strings.Split(rfcTable[ev], "|")
		for st := stInitial; st <= stOpened; st++ {
			cell := strings.TrimSpace(cells[st])
			r := &recordingLayer{}
			a := &automaton{layer: r, state: st, restartTimer: 3 * time.Second, maxConfigure: 10, maxTerminate: 2, maxFailure: 5, counter: 7}
			if timed(st) {
				a.deadline = t0.Add(time.Second)
			}
			a.handle(ev, t0)
			if cell == "-" {
				if a.state != st || len(r.actions) != 0 {
					t.Errorf("%s in %s: illegal cell took %v to %s", ev, st, r.actions, a.state)
				}
				continue
			}
			var wantActions []string
			nextS := cell
			if i := strings.Index(cell, "/"); i >= 0 {
				wantActions = strings.Split(cell[:i], ",")
				nextS = cell[i+1:]
			}
			nextS = strings.TrimRight(nextS, "rpx")
			want := state(nextS[0] - '0')
			if a.state != want || strings.Join(r.actions, ",") != strings.Join(wantActions, ",") {
				t.Errorf("%s in %s: %v to %s, want %v to %s", ev, st, r.actions, a.state, wantActions, want)
			}
			running := !a.deadline.IsZero()
			if running != timed(a.state) {
				t.Errorf("%s in %s: timer running %v in %s", ev, st, running, a.state)
			}
		}
	}
}

// rfc1661 4.4 irc and zrc, 4.6, PP-42: Initialize-Restart-Count sets
// the counter to Max-Configure before a Configure-Request and to
// Max-Terminate before a Terminate-Request; each transmission
// decrements it, the first included, and restarts the timer; TO+
// fires while the counter is above zero and TO- once it is not;
// Zero-Restart-Count zeroes it and times one Restart time so the
// peer can process the Terminate-Ack (3.7); the timer stops on
// leaving a timed state.
func TestRestartCountersAndZeroRestartCount(t *testing.T) {
	r := &recordingLayer{}
	a := &automaton{layer: r, state: stClosed, restartTimer: 3 * time.Second, maxConfigure: 3, maxTerminate: 2, maxFailure: 5}
	a.handle(evOpen, t0)
	if a.state != stReqSent || a.counter != 2 || !a.deadline.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("after open: %s counter %d deadline %v", a.state, a.counter, a.deadline)
	}
	a.tick(t0.Add(2 * time.Second))
	if a.counter != 2 {
		t.Fatal("ticked early")
	}
	a.tick(t0.Add(3 * time.Second))
	a.tick(t0.Add(6 * time.Second))
	if a.counter != 0 || a.state != stReqSent || strings.Join(r.actions, ",") != "irc,scr,scr,scr" {
		t.Fatalf("after retransmits: counter %d %s %v", a.counter, a.state, r.actions)
	}
	a.tick(t0.Add(9 * time.Second))
	if a.state != stStopped || r.actions[len(r.actions)-1] != "tlf" || !a.deadline.IsZero() {
		t.Fatalf("after max-configure: %s %v", a.state, r.actions)
	}
	// Close from Opened: Max-Terminate transmissions.
	a.state = stOpened
	r.actions = nil
	a.handle(evClose, t0)
	if a.state != stClosing || a.counter != 1 {
		t.Fatalf("after close: %s counter %d", a.state, a.counter)
	}
	a.tick(t0.Add(3 * time.Second))
	a.tick(t0.Add(6 * time.Second))
	if a.state != stClosed || strings.Join(r.actions, ",") != "tld,irc,str,str,tlf" {
		t.Fatalf("terminate sequence %s %v", a.state, r.actions)
	}
	// zrc: a Terminate-Request in Opened waits one Restart time.
	a.state, r.actions = stOpened, nil
	a.handle(evRTR, t0)
	if a.state != stStopping || a.counter != 0 || !a.deadline.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("after rtr: %s counter %d deadline %v", a.state, a.counter, a.deadline)
	}
	a.tick(t0.Add(3 * time.Second))
	if a.state != stStopped || strings.Join(r.actions, ",") != "tld,zrc,sta,tlf" {
		t.Fatalf("after zrc: %s %v", a.state, r.actions)
	}
	// Crossed connections are counted for the log (4.3 RCA SHOULD be
	// logged).
	a.state = stAckRcvd
	a.handle(evRCA, t0)
	a.state = stOpened
	a.handle(evRCN, t0)
	if a.crossed != 2 {
		t.Fatalf("crossed %d", a.crossed)
	}
}

// rfc1661 4.3 RTR note, PP-40: a Terminate-Request does not override
// the local Open: after the Terminate-Ack and one Restart time the
// automaton sits in Stopped, and a new Configure-Request opens it
// again without administrative intervention.
func TestTerminateRequestDoesNotOverrideOpen(t *testing.T) {
	r := &recordingLayer{}
	a := &automaton{layer: r, state: stOpened, restartTimer: 3 * time.Second, maxConfigure: 10, maxTerminate: 2, maxFailure: 5}
	a.handle(evRTR, t0)
	a.tick(t0.Add(3 * time.Second))
	if a.state != stStopped {
		t.Fatalf("after the terminate-request: %s", a.state)
	}
	a.handle(evRCRPlus, t0.Add(4*time.Second))
	if a.state != stAckSent || strings.Join(r.actions, ",") != "tld,zrc,sta,tlf,irc,scr,sca" || a.counter != 9 {
		t.Fatalf("reopen: %s %v counter %d", a.state, r.actions, a.counter)
	}
}

// rfc1661 4.6 Max-Configure, PP-43, PP-44: a peer that never answers
// is given Max-Configure Configure-Requests at the Restart timer, then
// the attempt is abandoned and the link reports itself finished with
// no cause of its own, which the frontend ends as Lost Carrier (the
// frontend's test of the same name proves the PADT).
func TestMaxConfigureAbandons(t *testing.T) {
	cfg := stdConfig()
	cfg.RestartTimer, cfg.MaxConfigure = time.Second, 2
	s, core := unit(t, cfg)
	s.Tick(t0.Add(500 * time.Millisecond))
	if rs := core.take(t); len(rs) != 0 {
		t.Fatalf("early retransmit %+v", rs)
	}
	s.Tick(t0.Add(time.Second))
	if rs := core.take(t); len(rs) != 1 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("retransmit %+v", rs)
	}
	s.Tick(t0.Add(2 * time.Second))
	if rs := core.take(t); len(rs) != 0 || len(core.events) != 1 || core.events[0] != "finished" || s.CloseCause() != 0 || s.Reason() != "" {
		t.Fatalf("abandon: sent %+v events %v cause %v", rs, core.events, s.CloseCause())
	}
}
