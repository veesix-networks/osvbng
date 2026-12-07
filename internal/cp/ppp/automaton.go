// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import "time"

// The option negotiation automaton of rfc1661 sec 4, driven by the
// state transition table of 4.1 transcribed cell by cell, shared by
// LCP and IPCP (rfc1332 sec 2: the same mechanism with a different
// option set). v0 deviated from the table in four cells and never
// applied Max-Failure (research/pppoe.md, v0 defect 4); this one is
// the table, with a test per cell, and nothing else decides a
// transition. The protocol layer classifies what it receives into an
// event (RCR+ or RCR-, RXJ+ or RXJ-), feeds it here and performs the
// actions the cell names through act.

type state uint8

// The ten states of 4.2, in the table's column order.
const (
	stInitial state = iota
	stStarting
	stClosed
	stStopped
	stClosing
	stStopping
	stReqSent
	stAckRcvd
	stAckSent
	stOpened
)

var stateNames = [...]string{"Initial", "Starting", "Closed", "Stopped", "Closing", "Stopping", "Req-Sent", "Ack-Rcvd", "Ack-Sent", "Opened"}

func (s state) String() string { return stateNames[s] }

type event uint8

// The sixteen events of 4.3, in the table's row order.
const (
	evUp event = iota
	evDown
	evOpen
	evClose
	evTOPlus
	evTOMinus
	evRCRPlus
	evRCRMinus
	evRCA
	evRCN
	evRTR
	evRTA
	evRUC
	evRXJPlus
	evRXJMinus
	evRXR
)

var eventNames = [...]string{"Up", "Down", "Open", "Close", "TO+", "TO-", "RCR+", "RCR-", "RCA", "RCN", "RTR", "RTA", "RUC", "RXJ+", "RXJ-", "RXR"}

func (e event) String() string { return eventNames[e] }

type action uint8

// The actions of 4.4. irc takes the counter it initializes from the
// action beside it in the cell (Max-Terminate before str, else
// Max-Configure), so the table carries two spellings of it.
const (
	actTLU action = iota // This-Layer-Up
	actTLD               // This-Layer-Down
	actTLS               // This-Layer-Started
	actTLF               // This-Layer-Finished
	actIRC               // Initialize-Restart-Count to Max-Configure
	actIRT               // Initialize-Restart-Count to Max-Terminate
	actZRC               // Zero-Restart-Count
	actSCR               // Send-Configure-Request
	actSCA               // Send-Configure-Ack
	actSCN               // Send-Configure-Nak/Rej
	actSTR               // Send-Terminate-Request
	actSTA               // Send-Terminate-Ack
	actSCJ               // Send-Code-Reject
	actSER               // Send-Echo-Reply
)

// cell is one entry of the table: the actions in the order written
// and the next state; illegal is the dash.
type cell struct {
	actions []action
	next    state
	illegal bool
}

func c(next state, actions ...action) cell { return cell{actions: actions, next: next} }

var illegal = cell{illegal: true}

// table is 4.1 verbatim, [event][state]. The footnotes: [p], the
// passive option in Req-Sent, Ack-Rcvd and Ack-Sent on TO-, is not
// taken (tlf is used; it SHOULD NOT be used for switched circuits and
// a subscriber session is one); [r], the restart option on Open in
// Stopped, Closing, Stopping and Opened, is not taken (the Open is
// not a renegotiation); [x], the crossed connection on RCA and RCN in
// Ack-Rcvd and Opened, is logged by the layer (4.3 RCA SHOULD be
// logged).
var table = [16][10]cell{
	evUp:       {c(stClosed), c(stReqSent, actIRC, actSCR), illegal, illegal, illegal, illegal, illegal, illegal, illegal, illegal},
	evDown:     {illegal, illegal, c(stInitial), c(stStarting, actTLS), c(stInitial), c(stStarting), c(stStarting), c(stStarting), c(stStarting), c(stStarting, actTLD)},
	evOpen:     {c(stStarting, actTLS), c(stStarting), c(stReqSent, actIRC, actSCR), c(stStopped), c(stStopping), c(stStopping), c(stReqSent), c(stAckRcvd), c(stAckSent), c(stOpened)},
	evClose:    {c(stInitial), c(stInitial, actTLF), c(stClosed), c(stClosed), c(stClosing), c(stClosing), c(stClosing, actIRT, actSTR), c(stClosing, actIRT, actSTR), c(stClosing, actIRT, actSTR), c(stClosing, actTLD, actIRT, actSTR)},
	evTOPlus:   {illegal, illegal, illegal, illegal, c(stClosing, actSTR), c(stStopping, actSTR), c(stReqSent, actSCR), c(stReqSent, actSCR), c(stAckSent, actSCR), illegal},
	evTOMinus:  {illegal, illegal, illegal, illegal, c(stClosed, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), illegal},
	evRCRPlus:  {illegal, illegal, c(stClosed, actSTA), c(stAckSent, actIRC, actSCR, actSCA), c(stClosing), c(stStopping), c(stAckSent, actSCA), c(stOpened, actSCA, actTLU), c(stAckSent, actSCA), c(stAckSent, actTLD, actSCR, actSCA)},
	evRCRMinus: {illegal, illegal, c(stClosed, actSTA), c(stReqSent, actIRC, actSCR, actSCN), c(stClosing), c(stStopping), c(stReqSent, actSCN), c(stAckRcvd, actSCN), c(stReqSent, actSCN), c(stReqSent, actTLD, actSCR, actSCN)},
	evRCA:      {illegal, illegal, c(stClosed, actSTA), c(stStopped, actSTA), c(stClosing), c(stStopping), c(stAckRcvd, actIRC), c(stReqSent, actSCR), c(stOpened, actIRC, actTLU), c(stReqSent, actTLD, actSCR)},
	evRCN:      {illegal, illegal, c(stClosed, actSTA), c(stStopped, actSTA), c(stClosing), c(stStopping), c(stReqSent, actIRC, actSCR), c(stReqSent, actSCR), c(stAckSent, actIRC, actSCR), c(stReqSent, actTLD, actSCR)},
	evRTR:      {illegal, illegal, c(stClosed, actSTA), c(stStopped, actSTA), c(stClosing, actSTA), c(stStopping, actSTA), c(stReqSent, actSTA), c(stReqSent, actSTA), c(stReqSent, actSTA), c(stStopping, actTLD, actZRC, actSTA)},
	evRTA:      {illegal, illegal, c(stClosed), c(stStopped), c(stClosed, actTLF), c(stStopped, actTLF), c(stReqSent), c(stReqSent), c(stAckSent), c(stReqSent, actTLD, actSCR)},
	evRUC:      {illegal, illegal, c(stClosed, actSCJ), c(stStopped, actSCJ), c(stClosing, actSCJ), c(stStopping, actSCJ), c(stReqSent, actSCJ), c(stAckRcvd, actSCJ), c(stAckSent, actSCJ), c(stOpened, actSCJ)},
	evRXJPlus:  {illegal, illegal, c(stClosed), c(stStopped), c(stClosing), c(stStopping), c(stReqSent), c(stReqSent), c(stAckSent), c(stOpened)},
	evRXJMinus: {illegal, illegal, c(stClosed, actTLF), c(stStopped, actTLF), c(stClosed, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), c(stStopped, actTLF), c(stStopping, actTLD, actIRT, actSTR)},
	evRXR:      {illegal, illegal, c(stClosed), c(stStopped), c(stClosing), c(stStopping), c(stReqSent), c(stAckRcvd), c(stAckSent), c(stOpened, actSER)},
}

// timed reports whether the Restart timer runs in a state (4.1: the
// states with TO events; the timer stops on leaving them).
func timed(s state) bool {
	return s == stClosing || s == stStopping || s == stReqSent || s == stAckRcvd || s == stAckSent
}

// layer performs the automaton's packet and layer actions: the
// protocol layer that owns the options and the wire. The automaton
// owns the Restart timer and the counters.
type layer interface {
	act(a action)
}

// automaton is one instance of the 4.1 machine with the counters and
// timers of 4.6 (rfc1661 4.6: the Restart timer, Max-Terminate,
// Max-Configure and Max-Failure, each MUST be configurable, taken
// from the profile's ppp-config leaves when the link is made). No
// backoff.
type automaton struct {
	layer layer
	state state

	restartTimer time.Duration
	maxConfigure int
	maxTerminate int
	maxFailure   int

	// The Restart counter (4.4 irc, zrc) and the timer's deadline,
	// zero while the timer is not running.
	counter  int
	deadline time.Time
	// Configure-Naks sent since the last Configure-Ack sent (4.6
	// Max-Failure); the layer asks exhausted() before building a Nak
	// and tells nakSent after sending one.
	naks int
	// The cell's RCA or RCN in Ack-Rcvd or Opened is a crossed
	// connection [x], counted for the log.
	crossed int
}

// handle applies one event: the cell's actions in order, then the
// transition; an illegal cell is an internal error that takes no
// transition (4.4 Illegal-Event: reported, never reset).
func (a *automaton) handle(e event, now time.Time) {
	cl := table[e][a.state]
	if cl.illegal {
		return
	}
	if (e == evRCA || e == evRCN) && (a.state == stAckRcvd || a.state == stOpened) {
		a.crossed++
	}
	for _, act := range cl.actions {
		// The counter and timer actions are the automaton's own; the
		// layer sees every action so a test can read the cell back.
		switch act {
		case actIRC:
			a.counter = a.maxConfigure
			a.layer.act(act)
		case actIRT:
			a.counter = a.maxTerminate
			a.layer.act(act)
		case actZRC:
			// 4.4: the counter is zeroed and the timeout set to a value
			// that lets the peer process the Terminate-Ack: one Restart
			// time, which is 3.7's MUST NOT disconnect until at least
			// one Restart time has passed after sending a Terminate-Ack.
			a.counter = 0
			a.deadline = now.Add(a.restartTimer)
			a.layer.act(act)
		case actSCR, actSTR:
			// 4.4: the counter is decremented for each transmission,
			// including the first, and the timer (re)started.
			a.counter--
			a.deadline = now.Add(a.restartTimer)
			a.layer.act(act)
		case actSCA:
			a.naks = 0
			a.layer.act(act)
		default:
			a.layer.act(act)
		}
	}
	if cl.next == stOpened && a.state == stClosing {
		// This-Layer-Up closed the layer it was told is up (the
		// admission refused under NONE, Link.lcpUp; a host that closes
		// the link from Authenticate) and Close took its own transition
		// and timer. This cell's would undo it: the link would read
		// Opened with one Terminate-Request sent and never repeated
		// (4.3 Close).
		return
	}
	a.state = cl.next
	if !timed(a.state) {
		a.deadline = time.Time{}
	}
}

// tick fires the Timeout event when the Restart timer has expired:
// TO+ while the counter is above zero, TO- once it is not (4.3).
func (a *automaton) tick(now time.Time) {
	if a.deadline.IsZero() || now.Before(a.deadline) {
		return
	}
	if a.counter > 0 {
		a.handle(evTOPlus, now)
	} else {
		a.handle(evTOMinus, now)
	}
}

// exhausted reports Max-Failure reached: further Configure-Naks for
// the peer's options become Configure-Rejects and locally desired
// options are no longer appended (4.6).
func (a *automaton) exhausted() bool { return a.naks >= a.maxFailure }

// nakSent counts a Configure-Nak toward Max-Failure (4.6).
func (a *automaton) nakSent() { a.naks++ }

// opened reports the Opened state, the one in which Echo and Discard
// packets are sent and answered (5.8, 5.9) and a Protocol-Reject is
// sent (5.7).
func (a *automaton) opened() bool { return a.state == stOpened }

// active reports the automaton negotiating or Opened (Req-Sent,
// Ack-Rcvd, Ack-Sent, Opened): an NCP that may still carry a network
// layer, which the "no NCP left" rule of ncpFinished reads.
func (a *automaton) active() bool {
	return a.state == stReqSent || a.state == stAckRcvd || a.state == stAckSent || a.state == stOpened
}
