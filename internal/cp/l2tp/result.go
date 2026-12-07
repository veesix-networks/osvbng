// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"encoding/binary"
	"fmt"
)

// The Result Code AVP's values (rfc2661 4.4.2) and the ones this
// component sends, row by row of the table "The result and error codes
// we send" in context/design/l2tp.md. rfc3308's two codes and the
// rfc3145 table join with their own issue.

// "Defined Result Code values for the StopCCN message" (4.4.2). 0 is
// reserved.
const (
	stopGeneralRequest     uint16 = 1 // "General request to clear control connection"
	stopGeneralError       uint16 = 2 // "General error--Error Code indicates the problem"
	stopAlreadyExists      uint16 = 3 // "Control channel already exists"
	stopNotAuthorized      uint16 = 4 // "Requester is not authorized to establish a control channel"
	stopVersionUnsupported uint16 = 5 // "The protocol version of the requester is not supported"
	stopShuttingDown       uint16 = 6 // "Requester is being shut down"
	stopFsmError           uint16 = 7 // "Finite State Machine error"
)

// "Defined Result Code values for the CDN message" (4.4.2). 0 is
// reserved.
const (
	cdnLossOfCarrier       uint16 = 1  // "Call disconnected due to loss of carrier"
	cdnGeneralError        uint16 = 2  // "Call disconnected for the reason indicated in error code"
	cdnAdministrative      uint16 = 3  // "Call disconnected for administrative reasons"
	cdnNoFacilityTemporary uint16 = 4  // "lack of appropriate facilities being available (temporary condition)"
	cdnNoFacilityPermanent uint16 = 5  // "lack of appropriate facilities being available (permanent condition)"
	cdnInvalidDestination  uint16 = 6  // "Invalid destination"
	cdnNoCarrier           uint16 = 7  // "Call failed due to no carrier detected"
	cdnBusy                uint16 = 8  // "Call failed due to detection of a busy signal"
	cdnNoDialTone          uint16 = 9  // "Call failed due to lack of a dial tone"
	cdnNotInTime           uint16 = 10 // "Call was not established within time allotted by LAC"
	cdnNoFraming           uint16 = 11 // "Call was connected but no appropriate framing was detected"
)

// The General Error codes (4.4.2), read when the Result Code is the
// general error of either list.
const (
	generalNone                uint16 = 0 // "No general error"
	generalNoControlConnection uint16 = 1 // "No control connection exists yet for this LAC-LNS pair"
	generalLengthWrong         uint16 = 2 // "Length is wrong"
	generalValueOutOfRange     uint16 = 3 // "One of the field values was out of range or reserved field was non-zero"
	generalNoResources         uint16 = 4 // "Insufficient resources to handle this operation now"
	generalInvalidSessionID    uint16 = 5 // "The Session ID is invalid in this context"
	generalVendorSpecific      uint16 = 6 // "A generic vendor-specific error occurred in the LAC"
	generalTryAnother          uint16 = 7 // "Try another."
	generalUnknownMandatoryAvp uint16 = 8 // "shutdown due to receipt of an unknown AVP with the M-bit set"
)

// result is the value of a Result Code AVP (4.4.2): the Result Code,
// and the Error Code and Error Message when the AVP's Length says
// they are there. A message without an Error Code cannot be written,
// as on the wire.
type result struct {
	code    uint16
	hasErr  bool
	err     uint16
	message string
}

// general is result 2 with an Error Code, the same number in the
// StopCCN and the CDN list, so one value serves a tunnel message and
// a call message alike.
func general(err uint16, message string) result {
	return result{code: stopGeneralError, hasErr: true, err: err, message: message}
}

// The rows of the design's table whose code is fixed. A row that
// sends nothing (S10, S18, S21, S26) has no value.
var (
	// S1: an SCCRQ without the Host Name its peer entry requires.
	resultHostNameRefused = result{code: stopNotAuthorized}
	// S2: an SCCRQ over the tunnel limit per peer.
	resultTunnelLimit = general(generalNoResources, "")
	// S3, S4: a Protocol Version that is not 1.0; the "Error Code
	// indicates highest version supported", written as the Protocol
	// Version AVP writes it.
	resultVersionUnsupported = result{code: stopVersionUnsupported, hasErr: true, err: protocolVersion}
	// S5, S6: a Challenge Response absent or wrong (5.1.1).
	resultAuthenticationFailed = result{code: stopNotAuthorized}
	// S7: a peer's Challenge when we hold no secret for it.
	resultNoSecret = result{code: stopNotAuthorized}
	// S8: the SCCRP's Host Name is not the set's Tunnel-Server-Auth-ID.
	resultServerNameRefused = result{code: stopNotAuthorized}
	// S13: a known AVP of the wrong length.
	resultLengthWrong = general(generalLengthWrong, "")
	// S13: a known AVP with a value its type forbids.
	resultValueOutOfRange = general(generalValueOutOfRange, "")
	// S16: a tunnel message out of sequence.
	resultTunnelOutOfSequence = result{code: stopFsmError}
	// S19, S20: the clear action; an empty tunnel closed.
	resultTunnelCleared = result{code: stopGeneralRequest}
	// S22: an OCRQ. There is no bearer to dial on.
	resultOutgoingCallRefused = result{code: cdnNoFacilityPermanent}
	// S23: an ICRQ over the session limit.
	resultSessionLimit = result{code: cdnNoFacilityTemporary}
	// S24: an ICCN with Sequencing Required where a member lacks the
	// capability.
	resultSequencingUnsupported = result{code: cdnNoFacilityPermanent}
	// S38: an ICRQ on a tunnel that is not established (rfc2661 5.0).
	// 4.4.2 has the line, "No control connection exists yet for this
	// LAC-LNS pair", and the table's rule is that such a line is the
	// code.
	resultNoControlConnection = general(generalNoControlConnection, "")
	// S39: an ICRQ when no frontend serves the L2TP access protocol
	// (design "An LNS session", step 3: "the group is not served"). The
	// code is S22's and S24's, a facility this LNS does not have.
	resultCallsNotServed = result{code: cdnNoFacilityPermanent}
	// S40: an ICCN whose L2tpSession could not be applied to the
	// members (ADR 0087 point 1). The facility is not there now, and the
	// same call can be placed again, as S23 and S35.
	resultCallNotInstalled = result{code: cdnNoFacilityTemporary}
	// S25: a session ended from our side because the subscriber's side
	// went away (LOST_CARRIER, USER_REQUEST).
	resultCallLostCarrier = result{code: cdnLossOfCarrier}
	// S25: a session ended from our side for every other cause.
	resultCallAdministrative = result{code: cdnAdministrative}
	// S34: a tunnel withdrawn from its exchange at a restore.
	resultTunnelWithdrawn = result{code: stopGeneralRequest}
	// S35: a call withdrawn from its exchange at a restore.
	resultCallWithdrawn = result{code: cdnNoFacilityTemporary}
	// S42 (ADR 0087 point 13): a tunnel whose peer acknowledged our
	// SCCRQ or SCCRP and sent no SCCRP or SCCCN within one cycle of its
	// exchange. The general request of S19 and S34.
	resultTunnelStalled = result{code: stopGeneralRequest}
	// S43 (ADR 0087 point 13): a call whose peer acknowledged our ICRQ
	// or ICRP and sent no ICRP or ICCN within one cycle. The temporary
	// condition of S23 and S35, the same call can be placed again.
	resultCallStalled = result{code: cdnNoFacilityTemporary}
	// S37: a message other than a CDN for a session we do not hold.
	resultUnknownSession = general(generalInvalidSessionID, "")
)

// resultUnknownAvp is S11 and S12: an unrecognized AVP with M set.
// 4.4.2, error 8: "The Error Message SHOULD contain the attribute of
// the offending AVP in (human readable) text form."
func resultUnknownAvp(vendor uint16, t attr) result {
	return general(generalUnknownMandatoryAvp, fmt.Sprintf("vendor %d attribute %d", vendor, t))
}

// resultMissingAvp is S14: a message without an AVP section 6 requires
// in it. 4.4.2 has no line for it; error 6 is the list's catch-all and
// "additional information about the error SHOULD be included in the
// Error Message field".
func resultMissingAvp(t attr) result {
	return general(generalVendorSpecific, "missing "+avpSpecs[t].name)
}

// resultUnknownMessageType is S15: an unknown Message Type with M set
// (4.4.1: "the tunnel MUST be cleared"), error 6 with the type named.
func resultUnknownMessageType(t messageType) result {
	return general(generalVendorSpecific, fmt.Sprintf("unknown message type %d", t))
}

// resultCallOutOfSequence is S17: a call message its state table has
// no row for. The CDN list has no state machine line, so error 6 with
// the message and the state named.
func resultCallOutOfSequence(t messageType, state string) result {
	return general(generalVendorSpecific, fmt.Sprintf("%s in state %s", t, state))
}

// avpResult is the Result Code AVP (4.4.2): Length 8 with the Result
// Code alone, 10 with an Error Code, 10 plus the message with both.
func avpResult(r result) avp {
	v := binary.BigEndian.AppendUint16(nil, r.code)
	if r.hasErr {
		v = binary.BigEndian.AppendUint16(v, r.err)
		v = append(v, r.message...)
	}
	return avpOctets(attrResultCode, v)
}

// result reads the Result Code AVP of a received StopCCN or CDN. The
// Error Message is the peer's octets as they came: 4.4.2 says UTF-8
// and nothing here checks it.
func (m *message) result() (result, bool) {
	v, ok := m.value(0, attrResultCode)
	if !ok {
		return result{}, false
	}
	r := result{code: binary.BigEndian.Uint16(v)}
	// parseMessage took the AVP with 2 octets or at least 4.
	if len(v) > 2 {
		r.hasErr = true
		r.err = binary.BigEndian.Uint16(v[2:])
		r.message = string(v[4:])
	}
	return r, true
}
