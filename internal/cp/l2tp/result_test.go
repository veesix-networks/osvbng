// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"testing"
	"unicode/utf8"
)

// L2TP-38, L2TP-39, L2TP-40, L2TP-43: rfc2661 4.4.2, the Result Code
// values of the StopCCN and of the CDN and the General Error codes;
// and the rows of the design's table "The result and error codes we
// send" that are rfc2661's.
func TestTheResultAndErrorCodeTableIsRfc2661s(t *testing.T) {
	// The three lists of 4.4.2 in the order the RFC prints them, from
	// 1 for the Result Codes (0 is reserved) and from 0 for the
	// General Error codes.
	lists := []struct {
		name  string
		first uint16
		codes []uint16
	}{
		{"StopCCN Result Code", 1, []uint16{
			stopGeneralRequest, stopGeneralError, stopAlreadyExists, stopNotAuthorized,
			stopVersionUnsupported, stopShuttingDown, stopFsmError}},
		{"CDN Result Code", 1, []uint16{
			cdnLossOfCarrier, cdnGeneralError, cdnAdministrative, cdnNoFacilityTemporary,
			cdnNoFacilityPermanent, cdnInvalidDestination, cdnNoCarrier, cdnBusy, cdnNoDialTone,
			cdnNotInTime, cdnNoFraming}},
		{"General Error", 0, []uint16{
			generalNone, generalNoControlConnection, generalLengthWrong, generalValueOutOfRange,
			generalNoResources, generalInvalidSessionID, generalVendorSpecific, generalTryAnother,
			generalUnknownMandatoryAvp}},
	}
	for _, list := range lists {
		for i, code := range list.codes {
			if want := list.first + uint16(i); code != want {
				t.Errorf("%s number %d of the list is %d, 4.4.2 gives %d", list.name, i, code, want)
			}
		}
	}

	// The design's rows, by number: the Result Code, and the Error
	// Code where the row has one ("-" in the table is none).
	none := -1
	rows := []struct {
		row  string
		got  result
		code uint16
		err  int
	}{
		{"S1", resultHostNameRefused, 4, none},
		{"S2", resultTunnelLimit, 2, 4},
		{"S3, S4", resultVersionUnsupported, 5, 0x0100},
		{"S5, S6", resultAuthenticationFailed, 4, none},
		{"S7", resultNoSecret, 4, none},
		{"S8", resultServerNameRefused, 4, none},
		{"S11, S12", resultUnknownAvp(0, 98), 2, 8},
		{"S13 length", resultLengthWrong, 2, 2},
		{"S13 value", resultValueOutOfRange, 2, 3},
		{"S14", resultMissingAvp(attrHostName), 2, 6},
		{"S15", resultUnknownMessageType(20), 2, 6},
		{"S16", resultTunnelOutOfSequence, 7, none},
		{"S17", resultCallOutOfSequence(msgICCN, "wait-reply"), 2, 6},
		{"S19, S20", resultTunnelCleared, 1, none},
		{"S22", resultOutgoingCallRefused, 5, none},
		{"S23", resultSessionLimit, 4, none},
		{"S24", resultSequencingUnsupported, 5, none},
		{"S25 lost carrier", resultCallLostCarrier, 1, none},
		{"S25 every other cause", resultCallAdministrative, 3, none},
		{"S34", resultTunnelWithdrawn, 1, none},
		{"S35", resultCallWithdrawn, 4, none},
		{"S37", resultUnknownSession, 2, 5},
	}
	for _, r := range rows {
		if r.got.code != r.code {
			t.Errorf("%s: Result Code %d, the table gives %d", r.row, r.got.code, r.code)
		}
		if r.got.hasErr != (r.err != none) || (r.got.hasErr && int(r.got.err) != r.err) {
			t.Errorf("%s: Error Code %d (present %v), the table gives %d", r.row, r.got.err, r.got.hasErr, r.err)
		}
		// 4.4.2: the Error Code is read when the Result Code is the
		// general error, and S3's when it is the version's.
		if r.got.hasErr && r.got.code != 2 && r.got.code != 5 {
			t.Errorf("%s: an Error Code beside Result Code %d", r.row, r.got.code)
		}
		// L2TP-43: "When a General Error Code of 6 is used, additional
		// information about the error SHOULD be included in the Error
		// Message field." The table sends text with errors 6 and 8 and
		// with no other.
		if text := r.got.message != ""; text != (r.got.hasErr && (r.got.err == 6 || r.got.err == 8)) {
			t.Errorf("%s: Error Message %q beside Error Code %d", r.row, r.got.message, r.got.err)
		}
	}

	// What the texts name.
	for got, want := range map[string]string{
		resultUnknownAvp(9, 258).message:                        "vendor 9 attribute 258",
		resultMissingAvp(attrAssignedSessionID).message:         "missing Assigned Session ID",
		resultUnknownMessageType(21).message:                    "unknown message type 21",
		resultCallOutOfSequence(msgICCN, "wait-reply").message:  "ICCN in state wait-reply",
		resultCallOutOfSequence(msgICRQ, "established").message: "ICRQ in state established",
	} {
		if got != want {
			t.Errorf("Error Message %q, want %q", got, want)
		}
	}
}

// L2TP-37: rfc2661 4.4.2, "Human readable text in all error messages
// MUST be provided in the UTF-8 charset".
func TestEveryErrorMessageWeSendIsUtf8(t *testing.T) {
	var texts []string
	for typ := range avpSpecs {
		texts = append(texts, resultMissingAvp(typ).message, resultUnknownAvp(0xffff, typ).message)
	}
	for typ := range messageSpecs {
		texts = append(texts, resultCallOutOfSequence(typ, "wait-connect").message)
	}
	texts = append(texts, resultUnknownMessageType(0xffff).message, resultUnknownAvp(0, 0xffff).message)
	for _, text := range texts {
		if text == "" || !utf8.ValidString(text) {
			t.Errorf("Error Message %q", text)
		}
		// The text is the AVP's last field with no terminator, and
		// the whole AVP fits its 10 bit Length.
		if _, err := (message{typ: msgCDN, avps: []avp{avpResult(general(6, text))}}).marshal(header{}, nil); err != nil {
			t.Errorf("Error Message %q does not fit a Result Code AVP: %v", text, err)
		}
	}
}

// L2TP-38, L2TP-39, L2TP-40: rfc2661 4.4.2, "If an L2TP reply
// indicates in its Result Code that a general error occurred, the
// General Error value should be examined".
func TestAReceivedResult2IsReadWithItsErrorCode(t *testing.T) {
	// A peer's StopCCN: Assigned Tunnel ID 100, Result Code 2, Error
	// Code 7 and the Error Message "try lns2", Length 10 plus 8.
	stop := "8008 0000 0000 0004" +
		"8008 0000 0009 0064" +
		"8012 0000 0001 0002 0007 747279206c6e7332"
	m, v, _ := parseMessage(hx(t, stop), nil)
	if v != verdictAccept {
		t.Fatalf("StopCCN: verdict %d", v)
	}
	r, ok := m.result()
	if !ok || r != (result{code: stopGeneralError, hasErr: true, err: generalTryAnother, message: "try lns2"}) {
		t.Fatalf("StopCCN: result %+v, %v", r, ok)
	}

	// A peer's CDN with Result Code 2 and Error Code 4 and no message,
	// Length 10.
	m, _, _ = parseMessage(hx(t, "8008 0000 0000 000e"+"800a 0000 0001 0002 0004"+"8008 0000 000e 0005"), nil)
	if r, ok := m.result(); !ok || r != (result{code: cdnGeneralError, hasErr: true, err: generalNoResources}) {
		t.Fatalf("CDN: result %+v, %v", r, ok)
	}

	// A Result Code alone, Length 8: there is no Error Code to read,
	// which is not Error Code 0.
	m, _, _ = parseMessage(hx(t, "8008 0000 0000 000e"+"8008 0000 0001 0003"+"8008 0000 000e 0005"), nil)
	if r, ok := m.result(); !ok || r != (result{code: cdnAdministrative}) {
		t.Fatalf("CDN with a Result Code alone: result %+v, %v", r, ok)
	}

	// A message with no Result Code AVP.
	m, _, _ = parseMessage(hx(t, peerICRQ), nil)
	if r, ok := m.result(); ok {
		t.Fatalf("an ICRQ gave a result: %+v", r)
	}
}
