// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"net"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// An IPoE session's BFD session (ADR 0109; research/
// ipoe-subscriber-bfd.md): single hop (rfc5880, rfc5881) between the
// subscriber's gateway and the gateway address its DHCP lease named,
// run whole by the user plane as the Passive end. Whether BFD is on
// for a session and with which timers is the core's services stage
// (pipeline bfd.go: the service profile's bfd container and RADIUS's
// Veesix-BFD over it). What is here is what only IPoE knows (rule 6):
// the session's identity on the wire, kept on its record, and the
// rule for whether a session BFD is enabled for gets one.
//
// The identity is two values, written at every DHCPv4 acknowledgement:
//
//   - The local discriminator (rfc5880 6.8.1), drawn once per session:
//     random, nonzero, unique among the shard's sessions. It is drawn
//     when the session first holds an IPv4 lease, whether or not BFD is
//     enabled for it then, so a CoA or a profile change that turns BFD
//     on later finds it on the record and needs no write of its own.
//   - The gateway address the acknowledgement named as the subscriber's
//     router, which is the address the subscriber sends BFD to.
//
// Resilience (rule 10): both values are on the session's record and on
// the entity every member of its group is sent, so every member
// answers for the one session whichever receives the gateway's packet
// (ADR 0109 point 4), a restart or a takeover re-asserts the same
// entity (rule 12), and nothing here asks which member is active.
// Neither is a node-local handle (rule 5). The set of discriminators
// in use is memory derived from the records.

// The reasons a session BFD is enabled for holds no BFD session, as
// the subscriber's bfd/not-installed-reason names them
// (osvbng-subscriber-management).
const (
	bfdNoIPv4Address   = "NO_IPV4_ADDRESS"
	bfdNoGatewayAddr   = "NO_GATEWAY_ADDRESS"
	bfdMemberNoSupport = "MEMBER_WITHOUT_CAPABILITY"
)

// BfdRefusal is the rule (pipeline.BfdFrontend; ADR 0109 points 5 and
// 8): BFD is IPv4 only, so a session without an IPv4 lease has none;
// one whose acknowledgement named no gateway address of ours has no
// address to be spoken to at; and every associated user plane the
// session is placed on must advertise ipoe_bfd (BFD-76), a member that
// did not being unable to answer after a switchover. A session that
// fails any of them is admitted and forwarded as before: BFD reports
// liveness and provides no service, so it never refuses an admission.
func (f *Frontend) BfdRefusal(sc *journalv1.SessionContext, members []*upv1.Capabilities) string {
	id := sc.GetIpoeBfd()
	switch {
	case sc.GetIpv4Address() == "":
		return bfdNoIPv4Address
	case id.GetLocalAddress() == "" || id.GetLocalDiscriminator() == 0:
		return bfdNoGatewayAddr
	}
	for _, caps := range members {
		if !caps.GetIpoeBfd() {
			return bfdMemberNoSupport
		}
	}
	return ""
}

// bfdEntity is the entity's BFD member: the core's resolved timers
// with the record's identity, nil for a session BFD is off for or the
// rule refuses.
func (f *Frontend) bfdEntity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.SubscriberBfd {
	if common.Bfd == nil || f.BfdRefusal(sc, common.MemberCapabilities) != "" {
		return nil
	}
	return &upv1.SubscriberBfd{
		LocalDiscriminator: sc.GetIpoeBfd().GetLocalDiscriminator(),
		LocalAddress:       sc.GetIpoeBfd().GetLocalAddress(),
		DesiredMinTxMs:     common.Bfd.DesiredMinTxMs,
		RequiredMinRxMs:    common.Bfd.RequiredMinRxMs,
		DetectMultiplier:   common.Bfd.DetectMultiplier,
	}
}

// bfdIdentity writes the identity onto the record at a DHCPv4
// acknowledgement: the discriminator the record holds, or one drawn
// now, and the gateway the acknowledgement named (nil for none of
// ours, which leaves the session without BFD). It returns the
// discriminator it drew, zero when the record had one, for the caller
// to give back if the Commit is refused (bfdUnclaim).
func (f *Frontend) bfdIdentity(sc *journalv1.SessionContext, gateway net.IP) uint32 {
	next := &journalv1.IpoeBfd{LocalDiscriminator: sc.GetIpoeBfd().GetLocalDiscriminator()}
	if gw := gateway.To4(); gw != nil {
		next.LocalAddress = gw.String()
	}
	var drew uint32
	if next.LocalDiscriminator == 0 {
		drew = f.drawDiscriminator(sc.GetSubscriberKey())
		next.LocalDiscriminator = drew
	}
	sc.IpoeBfd = next
	return drew
}

// drawDiscriminator draws a discriminator for a session by rfc5880
// 6.8.1's bfd.LocalDiscr: "It MUST be unique across all BFD sessions
// on this system, and nonzero. It SHOULD be set to a random (but still
// unique) value to improve security." The system is the shard, the
// value being the same on every member; a zero or a collision draws
// again.
//
// The draw is a keyed hash of the subscriber's key (keyedDiscriminator),
// so a subscriber whose session ended and is admitted again is given
// the value it had. tests/59 found why that matters: a gateway told
// AdminDown keeps the discriminator it learned (FRR's bfdd does, and
// rfc5880 6.8.1 has it forget only when a Detection Time expires, which
// no timer runs for once it is Down), so its packets after the renew
// name the old value in Your Discriminator, and a session with a new
// one discards every one of them (6.8.6) and never comes Up. To anyone
// without the key the value is as hard to guess as a random one, which
// is what section 9 leans on for an unauthenticated session.
func (f *Frontend) drawDiscriminator(key string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rebuildDiscriminatorsLocked()
	for attempt := uint32(0); ; attempt++ {
		d := f.discriminator(key, attempt)
		if d == 0 {
			continue
		}
		if _, used := f.discriminators[d]; used {
			continue
		}
		f.discriminators[d] = key
		return d
	}
}

// rebuildDiscriminatorsLocked derives the discriminators in use from
// the core's live records, once after a start or a takeover (RS-7):
// the journal is the truth. A frontend with no core bound (a test of
// the engine alone) starts empty.
func (f *Frontend) rebuildDiscriminatorsLocked() {
	if f.discriminators != nil {
		return
	}
	f.discriminators = map[uint32]string{}
	if f.core == nil {
		return
	}
	for _, s := range f.core.Sessions(f.AccessProtocol()) {
		if d := s.Context.GetIpoeBfd().GetLocalDiscriminator(); d != 0 {
			f.discriminators[d] = s.Key
		}
	}
}

// releaseDiscriminator frees a session's discriminator when the
// session ends; one held by another key by now is left alone.
func (f *Frontend) releaseDiscriminator(d uint32, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d != 0 && f.discriminators[d] == key {
		delete(f.discriminators, d)
	}
}

// bfdUnclaim gives back a discriminator drawn for a Commit the core
// refused, unless the record on file holds it: a Commit that journaled
// the record and failed at the install leaves the session installed
// with that discriminator, and the client's retransmission finds it
// there.
func (f *Frontend) bfdUnclaim(fctx *pipeline.FrameContext, key string, drew uint32) {
	if drew == 0 {
		return
	}
	if sc, ok := fctx.Context(key); ok && sc.GetIpoeBfd().GetLocalDiscriminator() == drew {
		return
	}
	f.releaseDiscriminator(drew, key)
}

// keyedDiscriminator is the source outside a test: 32 bits of
// HMAC-SHA256 over the subscriber's key and the attempt, under a secret
// read from the kernel's random source when this control plane started.
// The same key draws the same value for as long as this control plane
// runs; one that restarts or takes over reads the discriminators of
// the sessions on record from their records, and gives a subscriber
// admitted anew a value under its own secret.
func keyedDiscriminator() func(key string, attempt uint32) uint32 {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil { // covskip: the kernel's random source does not fail
		panic(err)
	}
	return func(key string, attempt uint32) uint32 {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(key))
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], attempt)
		mac.Write(n[:])
		return binary.BigEndian.Uint32(mac.Sum(nil))
	}
}
