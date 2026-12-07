// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"strings"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The documents of design/http-aaa.md (ADR 0054 point 1): the
// authenticate request and the accounting record, version 1, field
// names fixed here and nowhere else. encoding/json renders a []byte as
// base64 (the CHAP values, the Class) and omits what is empty where the
// tag says so, so an absent evidence member is absent on the wire.
// Nothing node-local is named (rule 5, HTA-27): the circuit, the tags
// and the evidence identify the line, the NAS identity the CP.

// contractVersion is the version both documents carry and the only one
// the reader accepts in a reply.
const contractVersion = 1

type evidence struct {
	CircuitID string `json:"circuit_id,omitempty"`
	RemoteID  string `json:"remote_id,omitempty"`
	Hostname  string `json:"hostname,omitempty"`
	PeerID    string `json:"peer_id,omitempty"`
}

// credentials is the PPP peer's credential as the frontend handed it
// over (pipeline.Credentials): PAP's password, or CHAP's identifier,
// the challenge we sent and the response the peer computed (rfc1994
// 4.1), so the server verifies it against its own secret. A DHCP
// admission carries none and the member is absent.
type credentials struct {
	Protocol  string `json:"protocol"`
	Password  string `json:"password,omitempty"`
	ID        *uint8 `json:"id,omitempty"`
	Challenge []byte `json:"challenge,omitempty"`
	Response  []byte `json:"response,omitempty"`
}

type authenticateDocument struct {
	Version        int          `json:"version"`
	NasIdentifier  string       `json:"nas_identifier"`
	Policy         string       `json:"policy"`
	Username       string       `json:"username"`
	AccessProtocol string       `json:"access_protocol"`
	Circuit        string       `json:"circuit"`
	ClientMAC      string       `json:"client_mac"`
	OuterVlan      uint32       `json:"outer_vlan"`
	InnerVlan      uint32       `json:"inner_vlan"`
	Evidence       *evidence    `json:"evidence,omitempty"`
	Credentials    *credentials `json:"credentials,omitempty"`
	AcctSessionID  string       `json:"acct_session_id"`
}

// evidenceOf is the document's evidence member, nil when the protocol
// learned nothing beyond the identity. The tunnel a session arrived
// through is no member of the document until its design names a form
// (ADR 0074 point 12), so it decides nothing here.
func evidenceOf(ev pipeline.Evidence) *evidence {
	if ev.CircuitID == "" && ev.RemoteID == "" && ev.Hostname == "" && ev.PeerID == "" {
		return nil
	}
	return &evidence{CircuitID: ev.CircuitID, RemoteID: ev.RemoteID, Hostname: ev.Hostname, PeerID: ev.PeerID}
}

func credentialsOf(c pipeline.Credentials) *credentials {
	switch c.Protocol {
	case "PAP":
		return &credentials{Protocol: "PAP", Password: c.Password}
	case "CHAP":
		id := c.ChapID
		return &credentials{Protocol: "CHAP", ID: &id, Challenge: c.ChapChallenge, Response: c.ChapResponse}
	}
	return nil
}

// authenticate builds the request for one admission.
func authenticate(nasIdentifier, policy, username string, req pipeline.AuthRequest) authenticateDocument {
	return authenticateDocument{
		Version: contractVersion, NasIdentifier: nasIdentifier, Policy: policy, Username: username,
		AccessProtocol: req.AccessProtocol, Circuit: req.Circuit, ClientMAC: req.ClientMAC,
		OuterVlan: req.OuterVlan, InnerVlan: req.InnerVlan,
		Evidence: evidenceOf(req.Evidence), Credentials: credentialsOf(req.Credentials),
		AcctSessionID: req.AccountingSessionID,
	}
}

// accountingDocument is one record of the lifecycle: the identity set
// on every event, the counters and the session time on interim and
// stop, the cause on stop. established_at, event_at and sent_at are
// RFC 3339 in UTC; delay is the seconds since event_at at this send
// (Acct-Delay-Time's analogue, rfc2866 5.2), so a repeat is the same
// record (acct_session_id, event, event_at) with a larger delay.
type accountingDocument struct {
	Version        int       `json:"version"`
	Event          string    `json:"event"`
	NasIdentifier  string    `json:"nas_identifier"`
	AcctSessionID  string    `json:"acct_session_id"`
	Policy         string    `json:"policy"`
	Username       string    `json:"username"`
	AccessProtocol string    `json:"access_protocol"`
	Circuit        string    `json:"circuit"`
	ClientMAC      string    `json:"client_mac"`
	OuterVlan      uint32    `json:"outer_vlan"`
	InnerVlan      uint32    `json:"inner_vlan"`
	Evidence       *evidence `json:"evidence,omitempty"`
	Class          [][]byte  `json:"class,omitempty"`
	Authentic      string    `json:"authentic,omitempty"`
	// The addresses bound, following the binding as the
	// Accounting-Request does (#347): absent once released.
	IPv4Address     string  `json:"ipv4_address,omitempty"`
	IPv6Address     string  `json:"ipv6_address,omitempty"`
	DelegatedPrefix string  `json:"delegated_prefix,omitempty"`
	SLAACPrefix     string  `json:"slaac_prefix,omitempty"`
	EstablishedAt   string  `json:"established_at"`
	EventAt         string  `json:"event_at"`
	SentAt          string  `json:"sent_at"`
	Delay           uint32  `json:"delay"`
	InputOctets     *uint64 `json:"input_octets,omitempty"`
	OutputOctets    *uint64 `json:"output_octets,omitempty"`
	InputPackets    *uint64 `json:"input_packets,omitempty"`
	OutputPackets   *uint64 `json:"output_packets,omitempty"`
	SessionTime     *uint32 `json:"session_time,omitempty"`
	TerminateCause  string  `json:"terminate_cause,omitempty"`
}

// accountingUsername is the username every record carries: the reply's
// accounting_username when it gave one, else the policy's (the RADIUS
// rule, rfc2865 5.1).
func accountingUsername(sc *journalv1.SessionContext) string {
	if name := sc.GetAccountingUsername(); name != "" {
		return name
	}
	return sc.GetUsername()
}

// authenticOf renders the record's Acct-Authentic (rfc2866 5.6) as the
// document's word; empty when the plan set none.
func authenticOf(a journalv1.AcctAuthentic) string {
	switch a {
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS:
		return "radius"
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL:
		return "local"
	case journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE:
		return "remote"
	}
	return ""
}

// record builds one accounting document for an event at an instant,
// sent now: the counters (both families summed, the fold the core
// computed) and the session time on interim and stop, the cause on
// stop. The stamps are UTC so two CPs render the same instant alike.
func record(nasIdentifier string, kind pipeline.AckKind, sc *journalv1.SessionContext, total *upv1.SessionCounters, event, now time.Time) accountingDocument {
	ev := sc.GetAuthEvidence()
	doc := accountingDocument{
		Version: contractVersion, Event: eventOf(kind), NasIdentifier: nasIdentifier,
		AcctSessionID: sc.GetAccountingSessionId(), Policy: sc.GetAaaPolicy(), Username: accountingUsername(sc),
		AccessProtocol: sc.GetAccessProtocol(), Circuit: sc.GetCircuit(), ClientMAC: sc.GetMacAddress(),
		OuterVlan: sc.GetOuterVlan(), InnerVlan: sc.GetInnerVlan(),
		Evidence: evidenceOf(pipeline.Evidence{CircuitID: ev.GetCircuitId(), RemoteID: ev.GetRemoteId(), Hostname: ev.GetHostname(), PeerID: ev.GetPeerId()}),
		Class:    sc.GetClass(), Authentic: authenticOf(sc.GetAcctAuthentic()),
		IPv4Address: sc.GetIpv4Address(), IPv6Address: sc.GetIpv6Address(), DelegatedPrefix: sc.GetDelegatedPrefix(), SLAACPrefix: sc.GetSlaacPrefix(),
		EstablishedAt: stamp(sc.GetEstablishedAt().AsTime()), EventAt: stamp(event), SentAt: stamp(now),
	}
	if d := now.Sub(event); d > 0 {
		doc.Delay = uint32(d / time.Second)
	}
	if kind != pipeline.AckStart {
		// Both IP families and an L2GW line's frames (zero elsewhere).
		in := total.GetIpv4RxBytes() + total.GetIpv6RxBytes() + total.GetL2RxBytes()
		out := total.GetIpv4TxBytes() + total.GetIpv6TxBytes() + total.GetL2TxBytes()
		inP := total.GetIpv4RxPackets() + total.GetIpv6RxPackets() + total.GetL2RxPackets()
		outP := total.GetIpv4TxPackets() + total.GetIpv6TxPackets() + total.GetL2TxPackets()
		doc.InputOctets, doc.OutputOctets, doc.InputPackets, doc.OutputPackets = &in, &out, &inP, &outP
		var t uint32
		if d := event.Sub(sc.GetEstablishedAt().AsTime()); d > 0 {
			t = uint32(d / time.Second)
		}
		doc.SessionTime = &t
	}
	if kind == pipeline.AckStop {
		doc.TerminateCause = strings.TrimPrefix(sc.GetTerminateCause().String(), "TERMINATE_CAUSE_")
	}
	return doc
}

func eventOf(kind pipeline.AckKind) string {
	switch kind {
	case pipeline.AckStart:
		return "start"
	case pipeline.AckInterim:
		return "interim"
	}
	return "stop"
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
