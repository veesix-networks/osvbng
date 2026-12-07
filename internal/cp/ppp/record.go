// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

// Record is what one end kept of a link's negotiation, as a LAC
// forwards it and an LNS is handed it (ADR 0077 point 1): the first
// LCP Configure-Request received, the last sent and the last received
// as raw packets, and the authentication type, name, challenge,
// identifier and response. A raw packet is the LCP packet from its
// Code field to the end its Length gives (rfc1661 5.1), padding left
// out; the options start at its fifth octet. A Link fills one
// (Record) and adopts one (Inputs.Proxy). An end that has no
// authentication exchange to hand over leaves AuthenticationProtocol
// zero.
type Record struct {
	FirstReceived []byte
	LastSent      []byte
	LastReceived  []byte

	// AuthenticationProtocol is the PPP Protocol field value of the
	// protocol LCP agreed, zero for none.
	AuthenticationProtocol uint16
	// Name is the Peer-ID of the PAP Authenticate-Request (rfc1334
	// 2.2.1) or the Name of the CHAP Response (rfc1994 4.1).
	Name string
	// Challenge is the Value of the CHAP Challenge the Response
	// answered, nil under PAP.
	Challenge []byte
	// Identifier is the Challenge's under CHAP and the
	// Authenticate-Request's under PAP (rfc2661 4.4.5, Proxy Authen
	// ID, reads it so).
	Identifier uint8
	// Response is the Value of the CHAP Response, or the PAP Password.
	Response []byte
}

// Record is the link's negotiation as it stands: the Configure-
// Requests LCP kept and the credential the Authentication phase was
// given, which is set from the moment Host.Authenticate is called with
// it. Memory only (ADR 0077 point 1): the Response is a password
// under PAP, so a host never journals or logs one.
func (l *Link) Record() Record {
	a := l.auth
	return Record{
		FirstReceived: l.lcp.firstReceived, LastSent: l.lcp.lastSent, LastReceived: l.lcp.lastReceived,
		AuthenticationProtocol: a.proto, Name: a.peerName, Challenge: a.challenge, Identifier: a.replyID, Response: a.response,
	}
}
