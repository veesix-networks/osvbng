// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"encoding/binary"
	"fmt"
	"net"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// A Router Solicitation as what starts an IPoE session (ADR 0105,
// research/ipoe-rs-trigger.md). A subscriber that sends no DHCP has no
// session and so no prefix (ADR 0104 starts one from DHCP alone); on a
// circuit whose punt-protocol lists ND_RS the user plane copies each
// Router Solicitation from a link-local source here, having answered
// it itself. The copy is never answered from the control plane: it is
// evidence that a subscriber is there, and it is admitted as a DHCP
// client's first message is.
//
// The session installs only with a SLAAC prefix, which is all it is
// for. It has no lease, so nothing a client sends ends it: the user
// plane probes the subscriber's link-local with Neighbor Solicitations
// and reports it silent (the pipeline ends the session with Lost
// Carrier), or the service profile's or RADIUS's idle or session
// timeout ends it. A DHCP exchange from the same subscriber joins the
// session as a family joins any other.

// rsFrame is what a punted Router Solicitation says: who sent it.
type rsFrame struct {
	mac net.HardwareAddr
	src net.IP
}

const (
	etherTypeIPv6    = 0x86dd
	etherTypeDot1Q   = 0x8100
	etherTypeDot1AD  = 0x88a8
	icmp6RouterSolic = 133
	nextHeaderICMPv6 = 58
)

// parseRS reads the frame from its Ethernet header: the tags skipped,
// an IPv6 packet whose next header is ICMPv6 and whose message is a
// Router Solicitation from a link-local source with hop limit 255
// (rfc4861 6.1.1). The user plane validated the rest (the checksum,
// the options) before it answered and copied the frame; what is
// checked here is what this code reads.
func parseRS(b []byte) (rsFrame, error) {
	if len(b) < 14 {
		return rsFrame{}, fmt.Errorf("frame of %d octets", len(b))
	}
	mac := net.HardwareAddr(append([]byte(nil), b[6:12]...))
	off := 12
	for len(b) >= off+4 {
		t := binary.BigEndian.Uint16(b[off:])
		if t != etherTypeDot1Q && t != etherTypeDot1AD && t != 0x9100 && t != 0x9200 {
			break
		}
		off += 4
	}
	if len(b) < off+2 || binary.BigEndian.Uint16(b[off:]) != etherTypeIPv6 {
		return rsFrame{}, fmt.Errorf("not an IPv6 frame")
	}
	ip := b[off+2:]
	if len(ip) < 40+8 || ip[0]>>4 != 6 {
		return rsFrame{}, fmt.Errorf("IPv6 packet of %d octets", len(ip))
	}
	if ip[6] != nextHeaderICMPv6 || ip[40] != icmp6RouterSolic || ip[41] != 0 {
		return rsFrame{}, fmt.Errorf("not a router solicitation")
	}
	if ip[7] != 255 {
		return rsFrame{}, fmt.Errorf("hop limit %d", ip[7])
	}
	src := net.IP(append([]byte(nil), ip[8:24]...))
	if !src.IsLinkLocalUnicast() {
		return rsFrame{}, fmt.Errorf("source %s is not link-local", src)
	}
	return rsFrame{mac: mac, src: src}, nil
}

// handleRS admits the solicitor and installs its session with a SLAAC
// prefix, under the subscriber key's serialization. A key whose
// session is installed needs nothing: the user plane answered the
// solicitation with the session's own RA.
func (f *Frontend) handleRS(fctx *pipeline.FrameContext) {
	rs, err := parseRS(fctx.Payload())
	if err != nil {
		f.drop("rs unparseable")
		f.sample.Warn("router solicitation punt not usable", "err", err)
		return
	}
	acID := fctx.Trigger().ACID
	mac := rs.mac.String()
	d, reason := f.delivery(acID)
	if reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("rs admission refused", "ac", acID, "mac", mac, "reason", reason)
		return
	}
	if !d.IPv6Enabled {
		f.drop("refused: profile serves no ipv6")
		return
	}
	if reason := d.familyRefusal(true); reason != "" {
		f.drop("refused: " + reason)
		f.sample.Warn("rs admission refused", "ac", acID, "mac", mac, "reason", reason)
		return
	}
	key := fctx.Identify(mac)
	err = fctx.Serialize(key, func() {
		if fctx.Installed(key) {
			return
		}
		if !f.place(fctx, key) {
			return
		}
		if !f.gate(fctx, acID, false, true) {
			return
		}
		// Every member of the group must punt the solicitation, probe
		// the subscriber and report its silence (rule 10): a session
		// only one member could end would outlive a switchover.
		for _, up := range fctx.Members() {
			if caps, ok := fctx.Capabilities(up); ok && !caps.GetIpoeRsTrigger() {
				f.drop("refused: rs trigger not advertised")
				f.sample.Warn("rs admission refused, user plane does not advertise the rs trigger", "ac", acID, "logical_up", up)
				return
			}
		}
		adm, err := fctx.Admit(key, mac, pipeline.Evidence{}, pipeline.Credentials{})
		if err != nil {
			f.drop("refused: authenticate")
			f.sample.Warn("rs admission refused", "ac", acID, "key", key, "err", err)
			return
		}
		// The session is its prefix: without one there is nothing to
		// install, and the attempt's record goes. slaacArm counted and
		// logged why a named source gave none.
		bind := f.slaacArm(fctx, key, acID, adm, d, pipeline.Binding{})
		if bind.SLAAC == nil {
			f.drop("rs: no slaac prefix for the subscriber")
			fctx.Abandon(key)
			return
		}
		if held, ok := fctx.Allocator().Lookup(key); ok {
			// The binding as the allocator resolved it (the network
			// instance of the prefix's pool), with the arm bound.
			bind = held
		}
		ev := &journalv1.IpoeRsEvidence{Profile: d.Profile, LinkLocal: rs.src.String()}
		fill := func(sc *journalv1.SessionContext) {
			sc.AccessProtocol = "IPOE"
			sc.IpoeRs = ev
		}
		if err := fctx.Commit(adm, bind, fill); err != nil {
			// The prefix is bound and the session is not: the next
			// solicitation, one interval of the host's later (rfc4861
			// 6.3.7), is admitted again and finds the prefix held.
			f.count("install-failures")
			f.sample.Error("session install failed", "key", key, "err", err)
			return
		}
		f.count("rs-sessions-started")
	})
	if err != nil {
		f.drop("refused: lock")
		f.sample.Warn("rs frame refused", "ac", acID, "key", key, "err", err)
	}
}
