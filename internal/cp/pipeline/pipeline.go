// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pipeline is the CP session admission pipeline core
// (cp-admission-pipeline.md): the protocol-generic stages that turn
// establishment triggers into installed sessions and back. Protocol
// frontends (internal/cp/ipoe, internal/cp/pppoe) classify frames,
// run their FSMs and render replies; everything subscriber-generic
// lives here, including the subscriber-management root of the
// configuration tree (module.go, ADR 0030). The leakage test from the
// doc is the law: adding an access protocol must not touch this
// package. The core names no protocol: the frontend supplies the
// session entity it installs and the goodbye it sends when the session
// ends (ADR 0032 points 1 and 2), and the core finds the frontend by
// the access protocol the session-context record names.
//
// The Authenticate and Address stages are providers behind interfaces
// (ADR 0016, DH4-26): the aaa component (LOCAL and ACCEPT_ALL by
// identity, RADIUS at step 4) and the ipam component (the configured
// pools, the journal's lease record). The core hands each provider
// the circuit's subscriber profile name and the provider reads its
// own leaf of that profile (the policy, the pool), so the core never
// decodes an augmenting module's leaves.
//
// The core owns two journal records (ADR 0031 point 1): the
// `admission`, written when an attempt starts and withdrawn when it
// ends either way, so a restart finishes or withdraws what a crash
// interrupted (RS-12); and the `session-context`, written at install
// before the Apply reaches a UP (RS-2), holding what the UP does not:
// the identity, the profiles captured at admission, the timers and
// the protocol's evidence. The per-key serialization is the shard's
// Redis lock (ADR 0031 point 5) behind a process mutex. Every ending
// (release, decline, lease expiry, session timeout, the server's
// fault drops, the UP's keepalive timeout) converges on one routine,
// terminate (DH4-25, RS-12), with one TerminateCause (ADR 0032 point
// 3).
package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// Injector sends reply frames down the CPRi; the CPRi server
// implements it.
type Injector interface {
	Inject(logicalUP string, frame *cpriv1.CpFrame) error
}

// Store asserts desired state; the CP server implements it. Install
// and Terminate write here and nowhere else: the journal is the only
// way state moves (pipeline doc, position in the CP). HasEntity is
// what restore asks before re-applying a session whose context the
// journal holds. Associated is the SCi association of a UP, which a
// punt is gated on (HandlePunt); Capabilities is what that UP said in
// its Hello, kept per association (ADR 0032 point 5), absent while it
// is not associated. UpStatus is the UP's latest StatusReport, nil
// when it has not reported: the port links the Place stage reads
// before it chooses a group whose active member would serve nobody
// (place.go, TR-459 R-74).
type Store interface {
	Apply(entities []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	HasEntity(typeName, id string) bool
	Associated(logicalUP string) bool
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
	UpStatus(logicalUP string) *upv1.StatusReport
	// PlacedEntity and SrgOrders are the CP's own orders: the state
	// requested of each member of a group, which names the member that
	// serves it (contract.Serving, ADR 0067 point 7), and the counter
	// that moves when an order does, which is when the view's
	// placements are stale.
	PlacedEntity(logicalUP, typeName, id string) (*upv1.Entity, bool)
	SrgOrders() uint64
	// QueryStats asks one UP for the sessions' counters now (TR-459
	// 4.5.46 polling, R-95): the fold at a switchover and a UP whose
	// push did not come (ADR 0033 points 6 and 7). The answer arrives
	// as a SessionStatsReport on the bus like a push.
	QueryStats(logicalUP string, sessionIDs []string) error
}

// Journal is what the core needs of the shard journal for its two
// record kinds and the accounting metadata (ADR 0033 point 8).
type Journal interface {
	Append(rec *journalv1.Record) (uint64, error)
	Delete(kind journalv1.Kind, key string) (uint64, error)
	Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error
	GetMeta(name string) ([]byte, bool, error)
	SetMeta(name string, val []byte) error
}

// Locker is the per-subscriber-key lock across the shard (ADR 0031
// point 5): internal/cp/lock over Redis. An error is a refusal: the
// frame is dropped and counted, the protocol retransmits.
type Locker interface {
	Lock(ctx context.Context, key string) (release func(), err error)
}

// There is deliberately NO gateway-MAC concept anywhere in this
// package: the CP is L2-ignorant (cp-component-architecture.md,
// gateway identity). Replies carry L3-up payloads, or a PPPoE payload
// the UP frames by the CpFrame's protocol; the UP builds the Ethernet
// header from its own local identity.

// Binding is the Address stage's record of one subscriber key, the
// in-memory shape of the journal's lease record (ADR 0031): the
// address held for it, the pool it lies in with the prefix, the DNS
// servers and the network instance the client is told and routed in
// (design/subscriber-management.md, "the pool the address came from
// carries the servers"; a session's instance is its address's), and
// the instants that govern it. Offered means reserved and not yet
// acknowledged (rfc2131 4.3.1). ReleaseAt is when the address returns
// to the pool unprompted: the offer's timeout, or the lease's expiry
// plus the protocol profile's grace; zero instants mean the address
// is held for the session's life (a PPP lease, research/pppoe.md).
type Binding struct {
	Address         net.IP
	Pool            string
	Network         *net.IPNet
	DNS             []net.IP
	NetworkInstance string // empty in the default instance, the entity's vrf_id otherwise
	Bound           bool
	ExpiresAt       time.Time
	ReleaseAt       time.Time
	RenewalAt       time.Time
	RebindingAt     time.Time
	// The upstream arm (ADR 0039 points 4 and 7): set when an external
	// authority granted the address through Grant. The server that
	// granted it, its absolute expiry and its T1, after which a proxied
	// renewal goes upstream instead of being answered from the record.
	UpstreamServer    net.IP
	UpstreamExpiresAt time.Time
	UpstreamRenewalAt time.Time

	// The IPv6 arms (ADR 0040 point 7): one IA_NA and one IA_PD per
	// key beside the IPv4 address, each a lease of its own with its own
	// instants, so a family expires, is released or is ended by the
	// operator alone and the session narrows to what remains
	// (Reinstall). Nil means the key holds no lease of that kind. DNS6
	// is the IPv6 DNS servers an authority gave the key (RADIUS, the
	// local user); nil means the protocol profile's apply.
	NA   *Lease6
	PD   *Lease6
	DNS6 []net.IP
	// The SLAAC arm (issue #205; ADR 0041 amendment point 2): the /64 a
	// PPP peer forms its addresses in, advertised with A=1 on the link's
	// RA and routed to the session whole. Zero instants once bound (held
	// for the session's life, as the PPP IPv4 lease is); IAID and DUID
	// unused. Nil means the key holds none.
	SLAAC *Lease6
}

// Lease6 is one IPv6 arm of a binding: the IA_NA address (a /128) or
// the IA_PD prefix at its delegated length (rfc9915 21.6, 21.22), the
// pool it came from (empty for a static assignment standing on its
// own), the IAID and DUID the client named it by (rfc9915 12: the
// server's binding is per DUID, IA type and IAID; the key carries the
// rest), whether the Reply committed it, and the absolute instants:
// the preferred lifetime's end, the valid lifetime's end (ExpiresAt),
// the release instant (the offer's timeout or the valid lifetime's end),
// T1 and T2. The upstream arm is #204's (the proxy's record of the
// server that granted it).
type Lease6 struct {
	Address net.IP
	Prefix  *net.IPNet
	Pool    string
	IAID    uint32
	DUID    []byte
	Bound   bool
	// Retired: the server ended the lease while the client still holds
	// it (the operator cleared the family): no longer bound, no longer
	// forwarded, kept until the client's next Renew or Rebind is
	// answered with lifetimes 0 (rfc9915 18.2.10.1, the one way a
	// client discards a lease; ADR 0040 point 6) or the valid lifetime
	// ends.
	Retired        bool
	PreferredUntil time.Time
	ExpiresAt      time.Time
	ReleaseAt      time.Time
	RenewalAt      time.Time
	RebindingAt    time.Time

	// The upstream arm (ADR 0040 points 8 and 10): set when an external
	// DHCPv6 server granted the arm through Grant6. The server's DUID
	// (the proxy restores it on a Request, Renew, Release or Decline
	// and the relay never rewrites it), the upstream's valid and
	// preferred lifetime ends and its T1, after which a proxied Renew
	// goes upstream instead of being answered from the record.
	UpstreamDUID           []byte
	UpstreamExpiresAt      time.Time
	UpstreamPreferredUntil time.Time
	UpstreamRenewalAt      time.Time
}

// Arm names one lease of a binding for the per-family operations:
// the IPv4 address, the IA_NA address, the IA_PD prefix.
type Arm int

const (
	ArmIPv4 Arm = iota
	ArmNA
	ArmPD
	ArmSLAAC
)

func (a Arm) String() string {
	switch a {
	case ArmIPv4:
		return "ipv4"
	case ArmNA:
		return "ia-na"
	case ArmPD:
		return "ia-pd"
	case ArmSLAAC:
		return "slaac"
	}
	return "?"
}

// AnyBound reports whether the binding has an address the session is
// installed with: the IPv4 arm when present (it reaches Commit only
// bound, at the ACK) or a committed IPv6 arm (a reserved one is an
// Advertise's, not a session's).
func (b Binding) AnyBound() bool {
	// The IPv4 arm counts once bound: a PPP session whose IPv6CP opened
	// first holds an IPv4 arm offered for IPCP and not yet acked.
	return (b.Address != nil && b.Bound) || (b.NA != nil && b.NA.Bound) || (b.PD != nil && b.PD.Bound) || (b.SLAAC != nil && b.SLAAC.Bound)
}

// Leased reports whether a bound arm with a lease of its own exists:
// the IPv4 address, the IA_NA address or the delegated prefix. A SLAAC
// prefix is not one: nothing renews it and nothing releases it
// (rfc8273 section 5: the router never knows when a subscriber stops
// using addresses from a prefix), so it never holds a session by
// itself. A session whose frontend holds no link (LinkHeld) ends with
// its last lease, and its SLAAC prefix with it (ADR 0104 point 4).
func (b Binding) Leased() bool {
	return (b.Address != nil && b.Bound) || (b.NA != nil && b.NA.Bound) || (b.PD != nil && b.PD.Bound)
}

// Held reports whether the binding holds any arm at all, bound or
// reserved.
func (b Binding) Held() bool {
	return b.Address != nil || b.NA != nil || b.PD != nil || b.SLAAC != nil
}

// HasIPv6 reports whether a bound IPv6 arm exists.
func (b Binding) HasIPv6() bool {
	return (b.NA != nil && b.NA.Bound) || (b.PD != nil && b.PD.Bound) || (b.SLAAC != nil && b.SLAAC.Bound)
}

// IA6Want is what a DHCPv6 client asked for in one message (rfc9915
// 21.4, 21.21): which IA types, their IAIDs, the address or prefix
// hints and the prefix-length hint, under the client's DUID. Exact
// makes a hint binding (rfc9915 18.3.5's Rebind that recreates a lost
// binding: the address the client holds or nothing).
type IA6Want struct {
	DUID      []byte
	NA        bool
	NAIAID    uint32
	NAHint    net.IP
	PD        bool
	PDIAID    uint32
	PDHint    *net.IPNet
	PDHintLen uint8
	Exact     bool
}

// IA6Status is the Address stage's answer for one IA: reserved, no
// pool to allocate from (the status inside the IA), the pool exhausted,
// the hint held by another client, or the hint outside the key's pool
// (NotOnLink, or lifetimes 0 on a Rebind).
type IA6Status int

const (
	IA6Reserved IA6Status = iota
	IA6NoPool
	IA6Exhausted
	IA6Held
	IA6NotOnLink
)

// IA6Result is Offer6's verdict per IA the client asked for.
type IA6Result struct {
	NA, PD IA6Status
}

// Lifetimes6 is what Bind6 commits for the IPv6 arms: the instants of
// the IA Address and IA Prefix options (rfc9915 21.6, 21.22), the
// release instant and T1, T2 (21.4, 21.21), the same for every arm of
// a Reply (18.3.2).
type Lifetimes6 struct {
	PreferredUntil, ExpiresAt, ReleaseAt, RenewalAt, RebindingAt time.Time
}

// Grant is what an external authority allocated for a subscriber key
// (ADR 0039 point 4: under a relayed protocol the Address stage records
// rather than chooses): the address with its own mask and DNS servers
// as the authority stated them, the network instance the circuit is
// in, and the authority's identity and lease instants for the
// binding's upstream arm. Protocol-neutral: a DHCPv6 relay records a
// delegated prefix the same way.
type Grant struct {
	Address         net.IP
	Netmask         net.IPMask
	DNS             []net.IP
	NetworkInstance string
	Server          net.IP
	ExpiresAt       time.Time
	RenewalAt       time.Time
}

// Grant6 is what an external DHCPv6 server granted a subscriber key
// (ADR 0040 point 8; design/dhcpv6-ipoe.md, "Server to client"): the
// IA_NA address and the IA_PD prefix as the server's Advertise or
// Reply carried them, each with the client's IAID and DUID and the
// server's lifetimes and timers as instants, the server's DUID and
// the circuit's network instance. An arm the server did not grant is
// nil and the key's arm of that kind is left as it is.
type Grant6 struct {
	NA, PD          *Grant6Arm
	Server          []byte
	NetworkInstance string
	DNS             []net.IP
}

// Grant6Arm is one granted IA: the address or the prefix, the IAID
// and DUID, and the upstream's instants (the preferred and valid
// lifetimes' ends, T1 and T2).
type Grant6Arm struct {
	Address        net.IP
	Prefix         *net.IPNet
	IAID           uint32
	DUID           []byte
	PreferredUntil time.Time
	ExpiresAt      time.Time
	RenewalAt      time.Time
	RebindingAt    time.Time
}

// Expired is one key whose arms the allocator freed on its own clock:
// what was freed (Freed, with its bound state as it was) and what the
// key still holds (Remaining). A session whose Remaining has a bound
// arm narrows; one with none ends; an attempt whose last reservation
// timed out is abandoned.
type Expired struct {
	Key       string
	Arm       Arm
	WasBound  bool
	Remaining Binding
}

// AddressRequest is what the Address stage allocates for: the key and
// the identity the lease record carries, the circuit's subscriber
// profile (whose pool the allocator reads itself) and what the
// Authenticate stage decided ahead of it in the precedence table
// (design/subscriber-management.md): the user's static address with
// its own mask and DNS servers when set, the user's pool, else the
// profile's pool, which supplies the defaults a static address
// inherits.
type AddressRequest struct {
	Key               string
	Circuit           string
	ClientIdentity    string
	SubscriberProfile string
	Address           net.IP
	Netmask           net.IPMask
	DNS               []net.IP
	Pool              string
	// The IPv6 decisions (ADR 0040 point 7, RAD-72 to RAD-74): a static
	// IA_NA address and a static delegated prefix, the pools the user
	// or the Accept named ahead of the profile's, the IPv6 DNS servers.
	IPv6Address     net.IP
	IPv6Pool        string
	DelegatedPrefix *net.IPNet
	PDPool          string
	DNS6            []net.IP
	// The SLAAC decisions of a PPP session (research/pppoe.md PP-108,
	// PP-109; rfc6911 2.1, 2.4): a static /64 and the pd-pool of length
	// 64 it comes from.
	SLAACPrefix *net.IPNet
	SLAACPool   string
	// ResilienceGroup is the session's group as the Place stage
	// resolved it (ADR 0065 point 5): of the pools a subscriber profile
	// names for a kind, the provider allocates from the one bound to
	// this group, else from the one bound to none. Set by the frame's
	// Allocator, never by a frontend; "" for a circuit in no group.
	ResilienceGroup string
	// NetworkInstance is the instance the provider named for the
	// session, as the entity's vrf_id ("" for none named and for the
	// default instance): where a static address no pool applies to is
	// routed (ADR 0151). Set by the frame's Allocator from the
	// admission or the session's record, never by a frontend.
	NetworkInstance string
}

// Addressing6 copies the IPv6 decisions of an AuthResult onto the
// request, the one place the two shapes meet.
func (r *AddressRequest) Addressing6(a AuthResult) {
	r.IPv6Address, r.IPv6Pool, r.DelegatedPrefix, r.PDPool, r.DNS6 = a.IPv6Address, a.IPv6Pool, a.DelegatedPrefix, a.PDPool, a.DNS6
	r.SLAACPrefix, r.SLAACPool = a.SLAACPrefix, a.SLAACPool
}

// Allocator is the Address stage provider (stage 4): pool selection
// and binding lifecycle for one subscriber key, driven by the protocol
// frontend through the FrameContext. Offer applies the selection order
// of rfc2131 4.3.1 (the current binding, the previous address if
// free, the hint if valid and free, else a new address) and reserves
// the result until the instant given; Bind acknowledges the offered
// or bound address with its new instants; Release frees the address
// and keeps it as the key's previous address (4.3.4); Decline withholds
// the address until the instant given (4.3.3); Expire frees every
// binding past its ReleaseAt and reports them. Grant records an address
// an external authority allocated for the key (ADR 0039 point 4): the
// key's binding becomes the grant, offered until the instant given,
// unless it is already bound to the same address, when it stays bound
// and only the upstream arm moves. Every change is durable before it
// returns (RS-2): the reply that announces it follows.
//
// The IPv6 arms (ADR 0040 point 7; design/dhcpv6-ipoe.md): Offer6
// reserves the IA_NA and IA_PD a client asked for until the instant
// given and says per IA why it could not (IA6Result); Bind6 commits
// the reserved arms with the Reply's lifetimes and extends bound ones;
// Decline6 withholds an IA_NA address and frees its arm; OnLink6 is
// the Confirm test (rfc9915 18.3.3: an address inside the prefix the
// key allocates from); ReleaseArm frees one arm and keeps the rest,
// which is how a family ends on its own (a Release of one IA, the
// family's lease expiry, the operator clearing the family) while the
// session keeps the other. Grant6 is Grant for the IPv6 arms (ADR 0040
// point 8): the granted arms become the key's, offered until the
// instant given unless already bound to the same address or prefix,
// when they stay bound and only the upstream arm moves; Bind6 then
// binds them with the client's instants.
type Allocator interface {
	Lookup(key string) (Binding, bool)
	Offer(req AddressRequest, hint net.IP, until time.Time) (Binding, error)
	Grant(req AddressRequest, g Grant, until time.Time) (Binding, error)
	Bind(key string, expires, release, renewal, rebinding time.Time) (Binding, error)
	Release(key string)
	Decline(key string, addr net.IP, until time.Time)
	Expire(now time.Time) []Expired

	Offer6(req AddressRequest, want IA6Want, until time.Time) (Binding, IA6Result, error)
	Grant6(req AddressRequest, g Grant6, until time.Time) (Binding, error)
	Bind6(key string, na, pd bool, l Lifetimes6) (Binding, error)
	Decline6(key string, addr net.IP, until time.Time)
	OnLink6(req AddressRequest, addr net.IP) (onLink, known bool)
	ReleaseArm(key string, arm Arm)
	RetireArm(key string, arm Arm)

	// The SLAAC arm of a PPP session (issue #205): OfferSLAAC reserves
	// the /64 the request names (its static prefix, its pool, else the
	// subscriber profile's slaac-pool) until the instant given, or
	// reports no source with a nil SLAAC arm and no error; BindSLAAC
	// binds it with zero instants at the IPv6CP Configure-Ack.
	OfferSLAAC(req AddressRequest, until time.Time) (Binding, error)
	BindSLAAC(key string) (Binding, error)
}

// Evidence is what a protocol learned about the client beyond its
// identity, for the username a policy builds (osvbng-aaa
// username-format): the access node's circuit id and remote id
// (rfc3046 3.1, 3.2; the PPPoE vendor tags of rfc4679 carry the same
// two), the client's hostname (rfc2132 3.14) and the PPP peer's own
// name (the PAP Peer-ID or the CHAP Name, rfc1334 2.2.1, rfc1994 4.1;
// $peer-id$). The core carries them and reads none of them.
type Evidence struct {
	CircuitID string
	RemoteID  string
	Hostname  string
	PeerID    string
	// Tunnel is the tunnel a terminated session arrived through, as a
	// tunnel terminator names it to its AAA (rfc2868 3.1: the protocol
	// in use; ADR 0074 point 9). Zero for a session that arrived on no
	// tunnel. Password and Preference are never set here.
	Tunnel TunnelSet
}

// Credentials is the Authenticate stage's credential arm
// (research/pppoe.md, "CHAP and PAP verification against the
// providers"): what a protocol with a credential hands the provider,
// which reads it against its own store (the local user's password,
// RADIUS's User-Password or CHAP-Password and CHAP-Challenge). DHCPv4
// carries none and leaves it empty. The core carries it and reads
// none of it, exactly as it carries Evidence.
type Credentials struct {
	// "" for a protocol without a credential, "PAP" or "CHAP".
	Protocol string
	// PAP: the Password field of the Authenticate-Request (rfc1334
	// 2.2.1).
	Password string
	// CHAP: the Challenge Identifier and Value we sent and the Response
	// Value the peer computed (rfc1994 4.1).
	ChapID        uint8
	ChapChallenge []byte
	ChapResponse  []byte
}

// AuthRequest is what the Authenticate stage (stage 3) is asked with:
// the identity stage 2 built, the circuit's subscriber profile, the
// arrival's tags ($svlan$ and $cvlan$, zero when the circuit has none),
// the protocol's evidence and its credential, if it carries one.
type AuthRequest struct {
	SubscriberKey string
	// AccessProtocol is the frontend's identity as the session context
	// records it ("IPOE", "PPPOE"), for a provider that names the
	// protocol to its server (the HTTP document, ADR 0054 point 1)
	// instead of inferring it from the credential arm.
	AccessProtocol    string
	Circuit           string
	SubscriberProfile string
	ClientMAC         string
	OuterVlan         uint32
	InnerVlan         uint32
	Evidence          Evidence
	Credentials       Credentials
	// Acct-Session-Id, allocated at Identify (rfc2866 5.5 MAY carry it
	// in the Access-Request; the session's Accounting-Requests then
	// MUST carry the same, which the context holds from Commit).
	AccountingSessionID string
}

// AuthResult is the stage's outcome for an accepted subscriber: the
// username the policy built, the policy that decided (captured on the
// session context), and what the provider's user record says ahead of
// the subscriber profile in the precedence table (the local user's
// leaves at step 3, the RADIUS Access-Accept's attributes, as named
// fields, never a map); empty means the profile's choice applies.
type AuthResult struct {
	Username       string
	Policy         string
	ServiceProfile string
	IPv4Address    net.IP
	IPv4Pool       string
	// The static address's own mask and DNS servers (the local user's
	// ipv4-netmask and dns-server, RADIUS's Framed-IP-Netmask and the
	// MS DNS attributes); nil means the pool's defaults apply.
	IPv4Netmask net.IPMask
	DNS         []net.IP
	// Session-Timeout and Idle-Timeout ahead of the service profile's
	// leaves (rfc2865 5.27, 5.28); zero means the profile's apply.
	SessionTimeout uint32
	IdleTimeout    uint32
	// Acct-Interim-Interval BEHIND the service profile's
	// acct-interim-interval (rfc2869 2.1: a locally configured value
	// MUST override); zero means the Accept gave none.
	AcctInterimInterval uint32
	// Veesix-Upstream-Rate and Veesix-Downstream-Rate (ADR 0060 point
	// 7) in bits per second, the provider having converted the
	// attributes' kbps once (research/qos.md option 7); zero means the
	// Accept gave none and the profile's policer keeps its rate.
	UpstreamRateBps, DownstreamRateBps uint64
	// Veesix-Nat-Pool (ADR 0062 point 10): a configured pool's name
	// over the service profile's nat/config/pool for this session; ""
	// means the Accept gave none.
	NatPool string
	// Veesix-BFD (ADR 0109 point 5): the provider's word on the
	// session's BFD session over the service profile's bfd enabled
	// leaf, false for off and true for on; nil means the Accept gave
	// none and the profile's leaf applies.
	Bfd *bool
	// NetworkInstance is the provider's word on the instance the session
	// is routed in (ADR 0124 point 2): a configured instance's name,
	// which the pool the session draws from must be in; a session's
	// instance is still its address's. "" means the provider said
	// nothing.
	NetworkInstance string
	// The provider's QoS policy by name (ADR 0124 point 4): a configured
	// policer per direction or a scheduler profile downstream, over the
	// service profile's for this session; "" means the profile's.
	UpstreamPolicer, DownstreamPolicer, DownstreamScheduler string
	// Class, every instance, echoed in every Accounting-Request (rfc2865
	// 5.25); the Accept's User-Name for accounting (5.1); Framed-Route
	// texts (5.22) as the entity's framed routes.
	Class              [][]byte
	AccountingUsername string
	FramedRoutes       []string
	// FramedRouteTags is the route tag of a framed route that carried
	// one ("tag N", research/framed-route.md FR-14), keyed by the route
	// as FramedRoutes holds it; the routing stack's policy matches it
	// in a group with subscriber routes (ADR 0118).
	FramedRouteTags map[string]uint32
	// The IPv6 decisions (RAD-72 to RAD-74; the local user's ipv6
	// leaves): a static IA_NA address, the IPv6 pool, a static delegated
	// prefix, the PD pool, the IPv6 DNS servers in the order received.
	// Empty means the profile's choice applies.
	IPv6Address     net.IP
	IPv6Pool        string
	DelegatedPrefix *net.IPNet
	PDPool          string
	DNS6            []net.IP
	// The SLAAC decisions (PP-107 to PP-109; rfc3162 2.2, 2.3, 2.6 as
	// rfc6911 2.1 and 2.4 read them): the static /64, the pd-pool of
	// length 64, and Framed-Interface-Id's 8 octets, the suggestion
	// IPv6CP Naks a zero or colliding peer identifier with. Read by a
	// frontend that advertises a prefix; the ipoe frontend counts a
	// prefix it cannot advertise and applies nothing.
	SLAACPrefix *net.IPNet
	SLAACPool   string
	InterfaceID []byte
	// The tunnel sets of the answer (handoff.go; ADR 0071 point 3), in
	// the order the provider sorted them: lowest preference first, an
	// absent preference last (ADR 0074 point 5). Empty means the
	// session terminates here. A frontend that finds any hands the
	// session off (FrameContext.HandOff) instead of addressing it.
	Tunnels []TunnelSet
	// Where a wholesale line leaves (ADR 0091 point 5): RADIUS's
	// Veesix-L2GW-Handoff-Group, -SVLAN and -CVLAN. Empty and zero mean
	// the Accept gave none and the circuit's default and the handoff
	// group's allocator apply (L2GW-4). Read by the l2gw frontend only.
	L2gwHandoffGroup string
	L2gwSvlan        uint32
	L2gwCvlan        uint32
}

// SetFramedRouteTag records a framed route's tag; a route without one
// (0) is left out, as the contract's map leaves it out.
func (r *AuthResult) SetFramedRouteTag(route string, tag uint32) {
	if tag == 0 {
		return
	}
	if r.FramedRouteTags == nil {
		r.FramedRouteTags = map[string]uint32{}
	}
	r.FramedRouteTags[route] = tag
}

// Authenticator is the Authenticate stage provider: the aaa component,
// which selects LOCAL, ACCEPT_ALL or a later identity by the subscriber
// profile's policy (DH4-26). A refusal is an error naming the reason.
type Authenticator interface {
	Authenticate(AuthRequest) (AuthResult, error)
}

// EntityCommon is what the core knows of a session when it asks the
// frontend for the entity (ADR 0032 point 1): the id, the circuit,
// the client MAC, the addressing from the binding and the services
// from the service profile. The frontend wraps it in its entity kind
// and adds what only its protocol knows, from the session-context
// record's protocol arm, so a restored CP rebuilds the same entity.
type EntityCommon struct {
	ID         string
	Circuit    string
	ClientMAC  string
	Addressing *upv1.SubscriberAddressing
	Services   *upv1.ServiceBundle
	// SrgID is the session's resilience group from the record (TR-459
	// 4.4.3; ADR 0065 point 4, contract v0.14): the UP takes the local
	// MAC, the echo gate and the announce from it. "" when the circuit
	// is in no group.
	SrgID string
	// InnerVlan is the session's access line on a circuit that matches
	// any inner tag (ADR 0129; contract v0.31), from the record. Zero on
	// a circuit with exact tags, which are the session's.
	InnerVlan uint32
	// Bfd is set when the services stage resolved BFD enabled for the
	// session (ADR 0109 point 5; bfd.go), with the profile's timers, and
	// MemberCapabilities beside it is what each associated user plane
	// the session is placed on advertised, for the frontend's own rule
	// on whether a BFD session is installed (BfdFrontend). Both nil for
	// a session BFD is off for, which is every session of a frontend
	// that reads neither.
	Bfd                *Bfd
	MemberCapabilities []*upv1.Capabilities
}

// Frontend is the protocol interface of the design doc (ADR 0032):
// which punt protocols it consumes and which ACCESS_PROTOCOL identity
// its session-context records name (the core routes Entity and Ending
// by it); a handler that classifies the frame, runs its FSM against
// the core and renders replies; Entity, which builds the session
// entity from the record and the common fields, called at every
// install (a renewal re-asserts the same entity); and Ending, called
// exactly once per ending by the one routine after the journal holds
// the deletions, synchronous and never blocking, with the cause, so
// the frontend says its wire-level goodbye (PPPoE) or nothing (IPoE).
// LinkMTU (ADR 0043 point 4) is the one fact the MSS clamp derives
// from that only the protocol knows: the largest IP packet the
// subscriber's link carries as the protocol learnt it (the peer's MRU
// for PPPoE, Ethernet's 1500 for IPoE), read from the record so a
// restored CP derives the same values; 0 when the protocol has none.
// LinkHeld (ADR 0040's amendment of 2026-12-06) says whether the
// session is a link that stands without an address: a PPP link is the
// authenticated link and ends by LCP, its tunnel or the session's
// timers (rfc1661 3.7: an NCP that closed "is not sufficient reason to
// cause the termination of the PPP link, even if that NCP was the only
// NCP currently in the Opened state"), where an IPoE session is its
// leases and ends with the last one. The core asks it where a session
// narrows to nothing (narrow), so the rule is the protocol's and no
// access protocol is named here.
// Narrowed (vbng #601) is called whenever the core has refreshed an
// installed session's record from its binding (a Commit, a narrow, the
// lease timer's expiry of an arm), with the record's addresses already
// what the binding holds: the frontend drops from the record the
// evidence of an arm that is no longer bound (the DHCPv6 evidence when
// neither an IA_NA address nor a delegated prefix is left) and reports
// whether it changed the record, so the core rewrites it. The evidence
// is the frontend's, so the trimming is too; the core only says when.
// It runs under the core's lock: it reads and writes the record it is
// given and calls nothing.
type Frontend interface {
	Protocols() []cpriv1.Protocol
	AccessProtocol() string
	HandleFrame(fctx *FrameContext)
	Entity(sc *journalv1.SessionContext, common EntityCommon) *upv1.Entity
	Ending(sc *journalv1.SessionContext, cause journalv1.TerminateCause)
	LinkMTU(sc *journalv1.SessionContext) uint32
	LinkHeld(sc *journalv1.SessionContext) bool
	Narrowed(sc *journalv1.SessionContext) bool
}

// Trigger is stage 1's output: the circuit context a frame arrived
// with, everything establishment needs before any session exists. The
// subscriber profile is the circuit's binding in the core's own module
// (osvbng-subscriber-management), empty when the operator set none.
type Trigger struct {
	LogicalUP         string
	ACID              string
	Circuit           *cpriv1.CircuitRef
	Protocol          cpriv1.Protocol
	SubscriberProfile string
	// AnyInner says the circuit matches any inner tag, so the arrival's
	// is the subscriber's access line (line.go).
	AnyInner bool
}

// Admission is what the core hands back from stages 2, 3 and 5: the
// identity and AAA outcome for one subscriber, not yet installed.
type Admission struct {
	SubscriberKey string
	ClientMAC     string
	// Circuit is the circuit the attempt was admitted on, so a Commit
	// from a frame that did not arrive on it (a relayed server reply
	// redirected from the core side, ADR 0039) installs the session on
	// the right circuit; empty means the frame's own.
	Circuit string
	// ResilienceGroup is the group the Place stage put the attempt in
	// (ADR 0065 point 3), which Commit writes to the session context;
	// "" for a circuit in no group.
	ResilienceGroup string
	AuthResult
	// What the session context captures of the attempt beyond the
	// AuthResult: the Acct-Session-Id of the admission record, the
	// arrival's tags and the evidence the username was built from.
	AccountingSessionID string
	OuterVlan           uint32
	InnerVlan           uint32
	Evidence            Evidence
}

// FrameContext is a frontend's window into one frame and the core.
type FrameContext struct {
	p       *Pipeline
	fe      Frontend
	trigger Trigger
	payload []byte
	// What Place bound the frame to (place.go): the placement of the
	// subscriber's group, and whether the circuit's sessions are spread
	// over several groups, which is when a reply names its group and
	// leaves through that group's active member whatever member punted
	// the frame.
	placement placement
	placed    bool
	several   bool
}

func (f *FrameContext) Payload() []byte  { return f.payload }
func (f *FrameContext) Trigger() Trigger { return f.trigger }

// accessProtocol is the identity of the frontend the frame was routed
// to; HandlePunt builds every context, so the guard is for a nil none.
func (f *FrameContext) accessProtocol() string {
	if f.fe == nil { // covskip: HandlePunt sets the frontend on every context it builds
		return ""
	}
	return f.fe.AccessProtocol()
}

// Reply sends a payload back to the subscriber through the UP the
// frame came from, as the frame's own protocol: an IP header for the
// DHCP and IPoE case, a PPPoE header for a PPPoE frame. The UP builds
// the Ethernet header (dst from clientMAC or IP broadcast, src from
// its own circuit identity, tags from the circuit encapsulation, the
// ethertype from the protocol).
func (f *FrameContext) Reply(payload []byte, clientMAC string) error {
	return f.ReplyAs(f.trigger.Protocol, payload, clientMAC)
}

// ReplyAs is Reply with the payload's protocol named, for a reply of
// another stage than the frame's (the LCP Configure-Request that
// follows a PADS answers a discovery frame with a session frame).
//
// On a circuit whose sessions are spread over several groups the reply
// leaves through the placed group's active member and names the group
// (CpFrame.srg_id, contract v0.14), so the UP sources it from that
// group's virtual MAC (ADR 0065 point 3, LB-18; TR-459 4.5.47.1: the
// group is chosen before the reply). A circuit in one group replies
// as before, through the punting UP with no group named.
func (f *FrameContext) ReplyAs(protocol cpriv1.Protocol, payload []byte, clientMAC string) error {
	up, srg := f.trigger.LogicalUP, ""
	if f.several {
		up, srg = f.placement.active, f.placement.group
	}
	return f.p.injector.Inject(up, &cpriv1.CpFrame{
		Target:    &cpriv1.CpFrame_Circuit{Circuit: f.trigger.Circuit},
		ClientMac: clientMAC,
		Payload:   payload,
		Protocol:  protocol,
		SrgId:     srg,
	})
}

// Route sends an IP payload toward the core through the UP the frame
// came from, routed in a network instance (the contract's
// network_instance target, ADR 0039 point 2): a relay's unicast to an
// external server, whose source is an address the UP holds in that
// instance. Protocol-neutral: DHCPv6 relay uses the same primitive.
func (f *FrameContext) Route(networkInstance string, payload []byte) error {
	return f.p.injector.Inject(f.trigger.LogicalUP, &cpriv1.CpFrame{
		Target:   &cpriv1.CpFrame_NetworkInstance{NetworkInstance: networkInstance},
		Payload:  payload,
		Protocol: f.trigger.Protocol,
	})
}

// Send is Reply for a frame that did not arrive on the subscriber's
// circuit (a server's reply redirected from the core side): the
// payload goes to the circuit and client MAC named, with the arrival
// the subscriber's own frame carried (an N:1 circuit's inner tag is
// the arrival's, not the circuit's), through the active member of the
// group Place bound the frame to (ADR 0029, ADR 0065 point 3), as the
// frame's protocol.
func (f *FrameContext) Send(circuit *cpriv1.CircuitRef, clientMAC string, payload []byte) error {
	pl, several := f.placement, f.several
	if !f.placed || pl.forwarding() == "" {
		// Not placed, or placed for a key with no record (a reply for
		// an attempt that already ended): the circuit named says where.
		v := f.p.view()
		pl, several = v.placementOf(circuit.GetAcId(), ""), v.several(circuit.GetAcId())
	}
	return f.p.inject(pl, several, circuit, clientMAC, f.trigger.Protocol, payload)
}

// inject sends a payload to a circuit through the forwarding member of
// a placement, naming the group when the circuit's sessions are spread
// over several.
func (p *Pipeline) inject(pl placement, several bool, circuit *cpriv1.CircuitRef, clientMAC string, protocol cpriv1.Protocol, payload []byte) error {
	up := pl.forwarding()
	if up == "" {
		return fmt.Errorf("inject: circuit %s is placed on no user plane", circuit.GetAcId())
	}
	srg := ""
	if several {
		srg = pl.group
	}
	return p.injector.Inject(up, &cpriv1.CpFrame{
		Target:    &cpriv1.CpFrame_Circuit{Circuit: circuit},
		ClientMac: clientMAC,
		Payload:   payload,
		Protocol:  protocol,
		SrgId:     srg,
	})
}

// Members is every UP the frame's placement names (ADR 0029): the
// members of the subscriber's resilience group as Place resolved it
// (ADR 0065 point 3: the gates of SGA-1 and SGA-5 run over the chosen
// group's members), else the UPs that hold the port. A frontend gating
// an admission on a capability asks every one of them, because a
// backup that lacks it could not take the session over (ADR 0032 point
// 5, rule 10).
func (f *FrameContext) Members() []string {
	if f.placed {
		return f.placement.members
	}
	return f.p.view().placementOf(f.trigger.ACID, "").members
}

// Capabilities is what a UP advertised in its Hello, absent while it
// is not associated (ADR 0032 point 5).
func (f *FrameContext) Capabilities(logicalUP string) (*upv1.Capabilities, bool) {
	return f.p.store.Capabilities(logicalUP)
}

// Context is the session-context record of the key's installed
// session, if one is on record: the frontend's memory is derived from
// it (RS-7), so a frontend that finds a session frame it does not
// know rebuilds its state from here, after a restart or a failover.
func (f *FrameContext) Context(key string) (*journalv1.SessionContext, bool) {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	s, ok := f.p.sessions[SessionID(key)]
	if !ok {
		return nil, false
	}
	return proto.Clone(s.sc).(*journalv1.SessionContext), true
}

// session is the core's index of one installed session, rebuilt from
// the session-context records (RS-7): the record itself (what Entity
// and Ending are handed), the key the records hang off, the entity's
// type for its deletion, the absolute session timeout, and the
// accounting clocks of accounting.go, derived and never journaled.
type session struct {
	sc         *journalv1.SessionContext
	key        string
	circuit    string
	entityType string
	timeoutAt  time.Time
	acct       acctClocks
	// providerEnded is set by a handoff's Ended before the routine
	// runs (handoff.go): the provider already knows, so the routine
	// does not call its Release. Memory only, under mu.
	providerEnded bool
	// bfd is the session's BFD status as its forwarding member last
	// reported it (bfd.go). Memory only, under mu.
	bfd bfdSeen
}

// Pipeline is one shard's instance (ADR 0011: inside the shard
// leader).
type Pipeline struct {
	log *slog.Logger
	// Storm-shaped warnings and errors, one line per message per
	// interval (design/cp-performance-and-logging.md logging rule 4).
	sample    *logging.Sampler
	store     Store
	injector  Injector
	ds        *config.Datastore
	j         Journal
	locker    Locker
	auth      Authenticator
	allocator Allocator
	acct      Accounting
	// nat is the block allocator of the services stage (nat.go, ADR
	// 0062 point 8), noNat until main binds the component's.
	nat      NatAllocator
	byProto  map[cpriv1.Protocol]Frontend
	byAccess map[string]Frontend
	// The handoff providers by rfc2868 Tunnel-Type (handoff.go),
	// registered before Restore and read without a lock after, as the
	// frontends are.
	handoffs map[uint32]HandoffProvider
	now      func() time.Time
	rand     func(n int) []byte
	// bus carries the entries' state.changed (state.go); nil in a
	// pipeline nobody subscribes to.
	bus bus.Bus

	// Per-subscriber-key serialization (doc, Identify stage): the
	// process mutex keeps one goroutine per key here so the Redis
	// lock behind it is taken once per key, not polled by a crowd.
	//
	// A reader's lock as well, for the one read that takes it so
	// (state.go Cells): a table of every session is several pages read
	// at once, and each only reads the records.
	mu   sync.RWMutex
	keys map[string]*sync.Mutex
	// jmu orders the journal writes of live state against the memory
	// they snapshot (design/cp-performance-and-logging.md rule 2, the
	// SCi server's applyMu pattern from #272): a writer takes jmu, then
	// mu to change the memory and clone what it journals, releases mu
	// and writes under jmu alone (journalWrites). mu is what every frame
	// takes, so a journal write that stalls on a loaded disk stalls
	// writers only; jmu keeps a snapshot from landing after a newer one
	// of the same key, and a session's withdrawal after its last
	// rewrite. Never taken under mu.
	jmu sync.Mutex
	// The circuits' subscriber profile bindings, their placement and
	// the profiles' service profiles, rendered once per configuration
	// generation (the same pattern as the frontend's delivery view).
	// Stored under mu, read without it: every frame asks for the view,
	// and taking mu for it put every punt worker in line behind the
	// timers' walks (tests/55-scale-mlx5's profile, a quarter of the
	// CP's lock wait).
	profiles atomic.Pointer[profilesView]
	viewSeq  uint64
	// Derived, never stored (RS-7): the sessions by id, the keys with
	// an admission in flight, the server's drops not yet converged on
	// the routine (a refused ending is retried on the timer), the
	// endings whose Stop waits (accounting.go), and the configuration
	// generation the Accounting-On check last ran at.
	sessions   map[string]*session
	admissions map[string]admission
	drops      map[string]string // session id -> reason
	stopping   map[string]*stopping
	// stopBySession is stopping by the session's entity id, which is
	// what a final report names; kept by addStop and dropStop.
	stopBySession map[string][]*stopping
	onGen         uint64
	// The Place stage's memory (place.go), under mu: the subscribers
	// placed and not yet installed, and the sessions by forwarding
	// member, both derived and never journaled.
	pending map[string]*pendingPlacement
	// placeMu makes the rule's choice and its pending entry one step
	// (chooseAndHold). Taken before mu, never under it.
	placeMu sync.Mutex
	load    sessionLoad
	// kinds is the entity type each frontend installs, by access
	// protocol (FrameContext.entityType).
	kinds sync.Map
	// The memory behind subscriber-management/statistics and its drops
	// list (ADR 0044 point 7, OS-38): the closed set counted by the
	// schema's leaf name, the open-ended reasons as discards. Both under
	// mu; read by the provider in state.go.
	counts   map[string]uint64
	discards map[string]uint64
	// puntDrops is what the punt workers refused before a frame reached
	// the core, read into the drops list beside the discards (ADR 0099
	// point 6). Their own atomics, never under mu: the CPRi stream
	// counts a drop and must not wait on the core to do it.
	puntDrops func() map[string]uint64
	// injectDrops is the other direction: the frames the CPRi server
	// shed on their way to a UP, read into the same list.
	injectDrops func() uint64
}

// admission is an attempt in flight: when it started and the
// Acct-Session-Id allocated for it, both on the admission record.
type admission struct {
	started time.Time
	acctID  string
	// circuit is the one the attempt arrived on, what the ADMITTING
	// entry of the subscribers tree shows (state.go).
	circuit string
	// group is the resilience group the Place stage chose for the
	// attempt, on the admission record (ADR 0065 point 3): a later
	// frame of the attempt, whichever member punted it, resolves to
	// it. "" for a circuit in no group.
	group string
	// result is the Authenticate stage's answer for the attempt, kept
	// while it is in flight so AAA runs once per establishment (ADR
	// 0040 point 2): a retransmitted DISCOVER or Solicit, the REQUEST
	// or Request that follows the offer and the other family's first
	// message all reuse it; nil until the provider answered. evidence
	// is what the provider was asked with, the frame's that opened the
	// attempt: a cached admission carries it, not the reusing frame's
	// (the other family's first message may carry none, and the
	// context's auth evidence is the identity the policy used; found
	// by tests/25, a dual-stack session whose DHCPv6 Reply committed
	// first wrote an empty evidence into the accounting records).
	result   *AuthResult
	evidence Evidence
}

func New(log *slog.Logger, store Store, injector Injector, ds *config.Datastore, j Journal, locker Locker, auth Authenticator, allocator Allocator, frontends ...Frontend) *Pipeline {
	p := &Pipeline{
		log:           log,
		sample:        logging.NewSampler(log),
		store:         store,
		injector:      injector,
		ds:            ds,
		j:             j,
		locker:        locker,
		auth:          auth,
		allocator:     allocator,
		nat:           noNat{},
		byProto:       make(map[cpriv1.Protocol]Frontend),
		byAccess:      make(map[string]Frontend),
		handoffs:      make(map[uint32]HandoffProvider),
		now:           time.Now,
		rand:          randomBytes,
		keys:          make(map[string]*sync.Mutex),
		sessions:      make(map[string]*session),
		admissions:    make(map[string]admission),
		drops:         make(map[string]string),
		stopping:      make(map[string]*stopping),
		stopBySession: make(map[string][]*stopping),
		pending:       make(map[string]*pendingPlacement),
		counts:        make(map[string]uint64),
		discards:      make(map[string]uint64),
	}
	for _, fe := range frontends {
		p.Register(fe)
	}
	return p
}

// SetAccounting binds the accounting provider (ADR 0033 point 3), the
// aaa component's RADIUS module, built over the pipeline as the pppoe
// frontend is because its acknowledgements come back to the core.
// Without one every session is NONE and the routine deletes the
// context at the deletions. Set before Restore, which hands the
// provider the pending Starts and Stops it replays.
func (p *Pipeline) SetAccounting(a Accounting) { p.acct = a }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil { // covskip: the kernel's random source does not fail
		panic(err)
	}
	return b
}

// Register adds a frontend after construction, for one that needs the
// pipeline itself (the pppoe frontend injects its goodbye and ends
// sessions from its timers through the Core it is built over). Every
// frontend is registered before Restore, which hands it the sessions
// it withdraws.
func (p *Pipeline) Register(fe Frontend) {
	for _, proto := range fe.Protocols() {
		p.byProto[proto] = fe
	}
	p.byAccess[fe.AccessProtocol()] = fe
}

// count increments one leaf of subscriber-management/statistics/state/
// counters by its schema name; a name the schema does not declare is
// refused by the view at read time and logged (OS-20), which the
// provider's test catches. A handler that holds p.mu increments
// p.counts directly.
func (p *Pipeline) count(leaf string) {
	p.mu.Lock()
	p.counts[leaf]++
	p.mu.Unlock()
}

// discard increments one reason of subscriber-management/drops: an
// event or a report the core could not act on. A reason never embeds
// a session, member or key (the log line carries those).
func (p *Pipeline) discard(reason string) {
	p.mu.Lock()
	p.discards[reason]++
	p.mu.Unlock()
}

type serviceProfile struct {
	sessionTimeout, idleTimeout uint32
	// statsInterval is the operational push cadence (ADR 0044 point
	// 4), the schema's default materialised, never zero.
	statsInterval uint32
	mss           mssPolicy
	// The policer the profile names per direction (ADR 0060 point 6),
	// resolved through the qos module's list at view time; nil for an
	// unpoliced direction. Their names, for the subscriber state.
	upstream, downstream         *upv1.Policer
	upstreamName, downstreamName string
	// The downstream scheduler profile the profile names (ADR 0060
	// point 4) and its rate in bits per second; "" for an unshaped
	// downstream. The profile itself is the UP's entity (the qos
	// reconciler projects it); the session carries the name and the
	// rate.
	scheduler      string
	downstreamRate uint64
	// The CGNAT pool the profile names (ADR 0062 point 8; nat.go), ""
	// for an untranslated profile.
	natPool string
	// The profile's bfd container (ADR 0109 point 5; bfd.go).
	bfd bfdProfile
}

// placement is where a session lives (ADR 0029, ADR 0065): every UP it
// is placed on, and the member that serves it when those UPs form a
// resilience group, with the group's name and each member's logical
// ports in it. active is contract.Serving's answer (ADR 0067 point 7):
// the configured active member once the CP has requested it ACTIVE,
// the member that still holds the role while a switchover onto a
// member that is not ready is held. The zero placement is a session
// placed nowhere (placementOf).
type placement struct {
	members []string
	active  string
	group   string
	ports   map[string][]string // member -> its logical ports in the group
}

type profilesView struct {
	generation uint64
	// orders is the store's SrgOrders the placements were read at, and
	// seq numbers the views this pipeline built: a view is stale when
	// the configuration generation or the orders moved, and what is
	// derived from a view's placements (the session load) is keyed by
	// seq, since a held switchover's release moves the serving member
	// of sessions with no configuration generation.
	orders    uint64
	seq       uint64
	byCircuit map[string]string
	service   map[string]string // subscriber profile -> service profile
	services  map[string]serviceProfile
	// A circuit's candidate groups in name order (ADR 0065 point 2). A
	// session is resolved to one of them by placementOf (place.go).
	candidates map[string][]placement
	// Every group by name, for an inject addressed to an entity of the
	// group and to no circuit (handoff.go InjectEntity).
	groups map[string]placement
	// The circuit's logical port and, per UP, the ports that carry a
	// tree (ADR 0060 point 5): the hierarchy gate's inputs.
	portOf map[string]string
	trees  map[string]map[string]bool
	// The circuits that match any inner tag, each C-VLAN of one an
	// access line (line.go).
	lines map[string]lineCircuit
	// The cover rule's inputs (framed.go): each group's advertised
	// prefixes, each pool's instance and each profile's pools.
	advertised   map[string][]advertisedPrefix
	poolInstance map[string]string
	profilePools map[string]profilePools
	// The groups whose session routes go to the members' routing
	// stacks (ADR 0118): the cover rule does not apply to them.
	subscriberRoutes map[string]bool
	// The group each pool is bound to, by poolKey (ADR 0038 point 4):
	// what ties a lease, a profile's pool and an Accept's pool to a
	// session's group (ADR 0065 point 5).
	poolGroup map[string]string
	// The CGNAT pools of the tree by name (nat.go): the gate's and the
	// CoA's check that a named pool exists.
	natPools map[string]bool
	// Every network instance by name, to its vrf_id convention ("" for
	// the default instance): what an AAA instance is compared and
	// matched by (ADR 0124 points 2 and 3).
	instances map[string]string
	// The qos module's policers and scheduler profiles by name: what an
	// AAA QoS layer resolves through (ADR 0124 point 4).
	policers   map[string]*upv1.Policer
	schedulers map[string]bool
}

var (
	accessPath    = config.MustParsePath("/access")
	smPath        = config.MustParsePath("/subscriber-management")
	instancesPath = config.MustParsePath("/network-instances")
)

// view is the running tree's bindings the core owns (YM-18): the
// circuit's subscriber profile, the profile's service profile, the
// service profiles' timers, and the circuit's placement (the port it
// hangs off, the user planes that hold the port, the group whose
// members' logical ports carry it). Nothing else is consulted, there
// is no parent walk and no default (rule 8a).
func (p *Pipeline) view() *profilesView {
	// The tree is copied only when the generation moved (every frame
	// asks for the view); the copy is taken outside mu, as before.
	gen := p.ds.RunningGeneration()
	// Read before the placements are: an order that lands while this
	// view is built leaves it stale by this number, and the next
	// caller builds again.
	orders := p.store.SrgOrders()
	if v := p.profiles.Load(); v != nil && v.generation == gen && v.orders == orders {
		return v
	}
	// A caller racing this one renders the same generation again, which
	// is harmless.
	tree, gen := p.ds.Running()
	p.mu.Lock()
	defer p.mu.Unlock()
	var access accessView
	var sm struct {
		SubscriberProfiles struct {
			SubscriberProfile []struct {
				Config struct {
					Name           string   `json:"name"`
					ServiceProfile string   `json:"service-profile"`
					Ipv4Pool       []string `json:"ipv4-pool"`
					Ipv6Pool       []string `json:"ipv6-pool"`
					PdPool         []string `json:"pd-pool"`
					SlaacPool      []string `json:"slaac-pool"`
				} `json:"config"`
			} `json:"subscriber-profile"`
		} `json:"subscriber-profiles"`
		// The pools of the three kinds (the ipam module's augment): a
		// pool bound to a group is a prefix the group advertises (ADR
		// 0038 point 4), the cover rule's other half.
		Ipv4Pools struct {
			Ipv4Pool []poolEntry `json:"ipv4-pool"`
		} `json:"ipv4-pools"`
		Ipv6Pools struct {
			Ipv6Pool []poolEntry `json:"ipv6-pool"`
		} `json:"ipv6-pools"`
		PdPools struct {
			PdPool []poolEntry `json:"pd-pool"`
		} `json:"pd-pools"`
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name           string `json:"name"`
					SessionTimeout uint32 `json:"session-timeout"`
					IdleTimeout    uint32 `json:"idle-timeout"`
					StatsInterval  uint32 `json:"stats-interval"`
				} `json:"config"`
				TcpMssClamp struct {
					Config mssConfig `json:"config"`
				} `json:"tcp-mss-clamp"`
				Bfd struct {
					Config bfdConfig `json:"config"`
				} `json:"bfd"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
	}
	var instances struct {
		NetworkInstance []struct {
			Config struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"config"`
		} `json:"network-instance"`
	}
	// The modules are compiled in and the paths are theirs; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(accessPath, &access)
	_ = tree.Decode(smPath, &sm)
	_ = tree.Decode(instancesPath, &instances)
	// The default instance is "" in the entity's vrf_id convention, as
	// the allocator renders a pool's instance (ipam poolsView).
	defaultInstance := ""
	for _, ni := range instances.NetworkInstance {
		if isDefaultInstance(ni.Config.Type) {
			defaultInstance = ni.Config.Name
		}
	}
	instanceOf := func(name string) string {
		if name == defaultInstance {
			return ""
		}
		return name
	}
	p.viewSeq++
	candidates, groups := access.candidates(p.store)
	v := &profilesView{generation: gen, orders: orders, seq: p.viewSeq, byCircuit: map[string]string{}, service: map[string]string{}, services: map[string]serviceProfile{},
		candidates: candidates, groups: groups,
		portOf: map[string]string{}, trees: map[string]map[string]bool{}, lines: map[string]lineCircuit{},
		advertised: map[string][]advertisedPrefix{}, poolInstance: map[string]string{}, poolGroup: map[string]string{}, profilePools: map[string]profilePools{}, natPools: map[string]bool{},
		subscriberRoutes: map[string]bool{}, instances: map[string]string{}, schedulers: map[string]bool{}}
	for _, ni := range instances.NetworkInstance {
		v.instances[ni.Config.Name] = instanceOf(ni.Config.Name)
	}
	for _, g := range access.ResilienceGroups.ResilienceGroup {
		if g.Config.SubscriberRoutes {
			v.subscriberRoutes[g.Config.Name] = true
		}
	}
	// The nat module's pools and each profile's pool (nat.go; the
	// module's decode over a tree the loader accepted cannot fail).
	natPools, _ := nat.Pools(tree)
	for name := range natPools {
		v.natPools[name] = true
	}
	profileNat, _ := nat.ProfilePools(tree)
	portTrees, _ := qos.PortSchedulers(tree)
	for up, byPort := range portTrees {
		v.trees[up] = map[string]bool{}
		for port := range byPort {
			v.trees[up][port] = true
		}
	}
	for kind, pools := range map[string][]poolEntry{"ipv4-pool": sm.Ipv4Pools.Ipv4Pool, "ipv6-pool": sm.Ipv6Pools.Ipv6Pool, "pd-pool": sm.PdPools.PdPool} {
		for _, pe := range pools {
			c := pe.Config
			v.poolInstance[c.Name] = instanceOf(c.NetworkInstance)
			v.poolGroup[poolKey(kind, c.Name)] = c.ResilienceGroup
			if c.ResilienceGroup == "" {
				continue
			}
			pfx, err := netip.ParsePrefix(c.Prefix)
			if err != nil { // covskip: the leaf's type is a prefix
				continue
			}
			v.advertised[c.ResilienceGroup] = append(v.advertised[c.ResilienceGroup], advertisedPrefix{prefix: pfx.Masked(), instance: instanceOf(c.NetworkInstance)})
		}
	}
	for _, c := range access.Circuits.Circuit {
		v.byCircuit[c.Config.ID] = c.Config.SubscriberProfile
		port := c.parent()
		v.portOf[c.Config.ID] = port
		if c.anyInner() {
			v.lines[c.Config.ID] = lineCircuit{parent: port, terminator: c.Handover.Config.VxlanTerminator != ""}
		}
	}
	for _, sp := range sm.SubscriberProfiles.SubscriberProfile {
		v.service[sp.Config.Name] = sp.Config.ServiceProfile
		v.profilePools[sp.Config.Name] = profilePools{ipv4: sp.Config.Ipv4Pool, ipv6: sp.Config.Ipv6Pool, pd: sp.Config.PdPool, slaac: sp.Config.SlaacPool}
	}
	// The policers by name and each profile's names (the qos module's
	// decode; a view over a tree the loader accepted cannot fail it).
	policerList, _ := qos.Policers(tree)
	profilePolicers, _ := qos.ProfileNames(tree)
	schedulerList, _ := qos.SchedulerProfiles(tree)
	v.policers = policerList
	for name := range schedulerList {
		v.schedulers[name] = true
	}
	for _, s := range sm.ServiceProfiles.ServiceProfile {
		names := profilePolicers[s.Config.Name]
		v.services[s.Config.Name] = serviceProfile{sessionTimeout: s.Config.SessionTimeout, idleTimeout: s.Config.IdleTimeout, statsInterval: s.Config.StatsInterval, mss: s.TcpMssClamp.Config.policy(),
			upstream: policerList[names.Upstream], downstream: policerList[names.Downstream], upstreamName: names.Upstream, downstreamName: names.Downstream,
			scheduler: names.Scheduler, downstreamRate: names.DownstreamRate, natPool: profileNat[s.Config.Name], bfd: s.Bfd.Config.profile()}
	}
	p.profiles.Store(v)
	return v
}

// HandlePunt is the CPRi hook: stage 1. Frames without a frontend are
// someone else's punt.
func (p *Pipeline) HandlePunt(logicalUP string, frame *cpriv1.UpFrame) {
	fe, ok := p.byProto[frame.GetProtocol()]
	if !ok {
		return
	}
	acID := frame.GetCircuit().GetAcId()
	if !p.store.Associated(logicalUP) {
		// The CPRi and the SCi are separate connections (ADR 0010) that
		// reconnect on their own schedules, so a UP can punt before it
		// has re-associated, or after an audit ended its association.
		// A session admitted then has no UP to be placed on until the
		// next full sync, and the client is ACKed into a dead window
		// (tests/02-recovery "CP Fault Window" saw 12 s of it). Nothing
		// is answered for a UP that is not associated; the client
		// retransmits, the same stance as Redis away.
		p.sample.Warn("punt refused, up not associated", "logical_up", logicalUP, "ac", acID)
		return
	}
	v := p.view()
	_, anyInner := v.lines[acID]
	fe.HandleFrame(&FrameContext{
		p:  p,
		fe: fe,
		trigger: Trigger{
			LogicalUP:         logicalUP,
			ACID:              acID,
			Circuit:           frame.GetCircuit(),
			Protocol:          frame.GetProtocol(),
			SubscriberProfile: v.byCircuit[acID],
			AnyInner:          anyInner,
		},
		payload: frame.GetPayload(),
	})
}

// ReplyTaker is a frontend that forwards its subscribers' messages
// through the core side and so may be whom a server's reply redirected
// from there is for (ADR 0106 point 3). A protocol has one frontend
// here (Register), and a reply carries nothing that says which access
// type its subscriber is on: the protocol's frontend offers what is not
// its own, and the frontend whose record the reply matches takes it.
// TakeReply reports whether the frame was this frontend's; false means
// nothing was done with it.
type ReplyTaker interface {
	TakeReply(fctx *FrameContext) bool
}

// OfferReply hands the frame to every other frontend that takes
// replies, in a stable order, until one says it was its own. The
// frontend that owns the frame's protocol calls it for a reply that
// matches no transaction of its own and drops the frame when nobody
// took it. Neither it nor the core learns who did.
func (f *FrameContext) OfferReply() bool {
	for _, fe := range f.p.frontends() {
		taker, ok := fe.(ReplyTaker)
		if !ok || fe == f.fe {
			continue
		}
		if taker.TakeReply(&FrameContext{p: f.p, fe: fe, trigger: f.trigger, payload: f.payload}) {
			return true
		}
	}
	return false
}

// Identify is stage 2: the subscriber key from the arrival context and
// the protocol's client identity (rfc2131 4.2 for DHCPv4: the client
// identifier, else chaddr). One MAC on two circuits is two subscribers.
func (f *FrameContext) Identify(clientIdentity string) string {
	return subscriberKey(f.trigger, clientIdentity)
}

// Serialize runs fn as the one holder of the subscriber key across
// the shard: the per-key serialization of the Identify stage (RS-5). A
// frontend wraps its whole exchange step in it so that a retransmitted
// frame lands after the first one's effects, never beside them. The
// error is the lock's refusal (held elsewhere too long, Redis away):
// fn did not run, the frame is dropped, the protocol retransmits.
func (f *FrameContext) Serialize(key string, fn func()) error {
	unlock, err := f.p.lockKey(key)
	if err != nil {
		return err
	}
	defer unlock()
	fn()
	return nil
}

// Admit runs stage 3 for one subscriber: authenticate through the
// provider under the circuit's subscriber profile. A circuit the
// operator bound to no profile refuses every admission (rule 8a,
// YM-19). The attempt is an admission record from here until it ends
// (RS-12): a restart withdraws what it finds. Addressing is stage 4
// and runs through Allocator at the protocol's pace; Commit is stage
// 6, separately, which is exactly the delayed-timing knob from the
// doc (a DISCOVER admits, only an ACK commits).
func (f *FrameContext) Admit(key, clientMAC string, ev Evidence, cred Credentials) (*Admission, error) {
	if f.trigger.SubscriberProfile == "" {
		return nil, fmt.Errorf("authenticate stage: circuit %s has no subscriber-profile", f.trigger.ACID)
	}
	// Stage 2b runs before the attempt is a record: a frontend that
	// placed the frame at its trigger has done it, and one that did not
	// is placed here, so no attempt is admitted without its group.
	if !f.placed {
		if err := f.Place(key, ""); err != nil {
			return nil, err
		}
	}
	group := f.placement.group
	outer, inner := arrivalTags(f.trigger.Circuit)
	// AAA once per establishment: an attempt in flight whose provider
	// already answered is admitted again from that answer, with no
	// second Access-Request (ADR 0040 point 2).
	f.p.mu.Lock()
	a, inFlight := f.p.admissions[key]
	f.p.mu.Unlock()
	if inFlight && a.result != nil {
		return &Admission{SubscriberKey: key, ClientMAC: clientMAC, Circuit: f.trigger.ACID, ResilienceGroup: group, AuthResult: *a.result,
			AccountingSessionID: a.acctID, OuterVlan: outer, InnerVlan: inner, Evidence: a.evidence}, nil
	}
	acctID, err := f.p.admission(key, f.trigger.ACID, group, journalv1.AdmissionStage_ADMISSION_STAGE_IDENTIFIED)
	if err != nil {
		return nil, fmt.Errorf("identify stage: %w", err)
	}
	// Stage 3, authenticate. The ADR 0007 auth-decision hook attaches
	// HERE, after the provider.
	res, err := f.p.auth.Authenticate(AuthRequest{
		SubscriberKey:       key,
		AccessProtocol:      f.accessProtocol(),
		Circuit:             f.trigger.ACID,
		SubscriberProfile:   f.trigger.SubscriberProfile,
		ClientMAC:           clientMAC,
		OuterVlan:           outer,
		InnerVlan:           inner,
		Evidence:            ev,
		Credentials:         cred,
		AccountingSessionID: acctID,
	})
	if err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// An answer that names no tunnel set leaves the choice to the
	// circuit's own configuration, which a handoff provider holds (ADR
	// 0075 point 11; handoff.go, CircuitTunnels). From here the sets
	// are the session's whoever named them.
	if len(res.Tunnels) == 0 {
		res.Tunnels = f.p.circuitTunnels(f.trigger.ACID)
	}
	// A tunnel set on a frontend that hands nothing off (rfc2868 3.1;
	// ADR 0074 point 4, L2TP-RAD-5): the answer is treated as a
	// reject, never admitted as a session terminated here.
	if err := f.refuseTunnels(key, &res); err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// The Accept's framed routes against what the group advertises
	// and what other sessions hold (framed.go; ADR 0038 point 4): an
	// Accept the UPs cannot honour whole is refused like one naming an
	// unknown pool.
	if err := f.p.refuseFramedRoutes(key, f.trigger.ACID, f.placement, f.trigger.SubscriberProfile, &res); err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// The pools the provider named against the session's group (ADR
	// 0065 point 5): AAA has no say in the group, which was chosen
	// before it ran, so a pool of another group is refused by name.
	if err := f.p.view().refusePools(group, &res); err != nil {
		f.p.count("pool-of-another-group-refused")
		f.p.sample.Warn("admission refused, pool of another group", "key", key, "ac", f.trigger.ACID, "err", err)
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// The provider's network instance against the pools the session
	// draws from (framed.go; ADR 0124 point 2): never a session routed
	// in another instance than the one its AAA named.
	if err := f.p.view().refuseInstance(f.trigger.SubscriberProfile, group, &res); err != nil {
		f.p.count("network-instance-refused")
		f.p.sample.Warn("admission refused, network instance", "key", key, "ac", f.trigger.ACID, "err", err)
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// The service profile's policers and scheduler against what every
	// member advertises (qos.go; ADR 0060 point 8): a session is never
	// admitted unpoliced or unshaped where its profile says otherwise.
	if err := f.p.refuseQos(key, f.trigger.ACID, f.placement.members, f.trigger.SubscriberProfile, &res); err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	// The profile's or the Accept's NAT pool against what every member
	// advertises (nat.go; ADR 0062 point 8): a session is never admitted
	// untranslated where its profile says otherwise.
	if err := f.p.refuseNat(key, f.trigger.ACID, f.placement.members, f.trigger.SubscriberProfile, &res); err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	if _, err := f.p.admission(key, f.trigger.ACID, group, journalv1.AdmissionStage_ADMISSION_STAGE_AUTHENTICATED); err != nil {
		f.p.endAdmission(key)
		return nil, fmt.Errorf("authenticate stage: %w", err)
	}
	f.p.mu.Lock()
	if a, ok := f.p.admissions[key]; ok {
		a.result, a.evidence = &res, ev
		f.p.admissions[key] = a
	}
	f.p.mu.Unlock()
	// Stage 5, resolve services: ServiceBundle resolution and the
	// pre-install hook attach HERE. No L2 anything: gateway identity
	// is the UP's own business (cp-component-architecture.md).
	return &Admission{SubscriberKey: key, ClientMAC: clientMAC, Circuit: f.trigger.ACID, ResilienceGroup: group, AuthResult: res,
		AccountingSessionID: acctID, OuterVlan: outer, InnerVlan: inner, Evidence: ev}, nil
}

// admission writes the attempt's record at the stage reached and
// returns its Acct-Session-Id. The started-at instant and the id are
// the first write's; a later stage, and a re-admission of a key still
// in flight (a repeated DISCOVER), keep them. The id is the session id
// (the same for every session this subscriber ever has), a hyphen and
// 16 random hex digits, so Start and Stop of one session match and
// distinct sessions are told apart (rfc2866 5.5; v0's 32 random bits
// collided around 77 thousand sessions, research/radius.md). The group
// is the Place stage's choice, the first write's as well (ADR 0065
// point 3): the record is what a later frame of the attempt, punted by
// any member of the port, resolves its group from.
func (p *Pipeline) admission(key, acID, group string, stage journalv1.AdmissionStage) (string, error) {
	p.mu.Lock()
	a, inFlight := p.admissions[key]
	p.mu.Unlock()
	if !inFlight {
		a = admission{started: p.now(), acctID: SessionID(key) + "-" + hex.EncodeToString(p.rand(8)), circuit: acID, group: group}
	}
	_, err := p.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_ADMISSION, Key: key,
		Body: &journalv1.Record_Admission{Admission: &journalv1.Admission{Stage: stage, StartedAt: timestamppb.New(a.started), AccountingSessionId: a.acctID, ResilienceGroup: a.group}}})
	if err != nil {
		return "", fmt.Errorf("admission record: %w", err)
	}
	p.mu.Lock()
	p.admissions[key] = a
	p.mu.Unlock()
	if !inFlight {
		// The entry appears ADMITTING (ADR 0044 point 3).
		p.changed(SessionID(key))
	}
	return a.acctID, nil
}

// endAdmission withdraws the attempt's record, if one is in flight.
func (p *Pipeline) endAdmission(key string) {
	p.mu.Lock()
	_, had := p.admissions[key]
	delete(p.admissions, key)
	// The attempt's pending placement goes with it (place.go): an
	// installed session's was dropped at its Commit, so this is the
	// attempt that ended without one.
	p.dropPending(key)
	p.mu.Unlock()
	if !had {
		return
	}
	if _, err := p.j.Delete(journalv1.Kind_KIND_ADMISSION, key); err != nil {
		p.sample.Error("admission deletion record failed", "key", key, "err", err)
	}
	// The entry is ESTABLISHED by now or gone; the reader finds out.
	p.changed(SessionID(key))
}

// Admitted is the admission an installed session was committed under,
// rebuilt from its context: what a family joining the session later
// needs (the addressing decisions the Authenticate stage made, the
// identity, the circuit) with no second AAA exchange (ADR 0040 point
// 2). False when the key has no installed session.
func (f *FrameContext) Admitted(key string) (*Admission, bool) {
	sc, ok := f.Context(key)
	if !ok {
		return nil, false
	}
	adm := &Admission{SubscriberKey: key, ClientMAC: sc.GetMacAddress(), Circuit: sc.GetCircuit(), ResilienceGroup: sc.GetResilienceGroup(),
		AuthResult:          AuthResult{Username: sc.GetUsername(), Policy: sc.GetAaaPolicy(), ServiceProfile: sc.GetServiceProfile(), Class: sc.GetClass(), AccountingUsername: sc.GetAccountingUsername(), FramedRoutes: sc.GetFramedRoutes(), FramedRouteTags: sc.GetFramedRouteTags()},
		AccountingSessionID: sc.GetAccountingSessionId(), OuterVlan: sc.GetOuterVlan(), InnerVlan: sc.GetInnerVlan(),
		Evidence: Evidence{CircuitID: sc.GetAuthEvidence().GetCircuitId(), RemoteID: sc.GetAuthEvidence().GetRemoteId(), Hostname: sc.GetAuthEvidence().GetHostname(), PeerID: sc.GetAuthEvidence().GetPeerId()}}
	if a := sc.GetAaaAddressing(); a != nil {
		adm.IPv4Address = net.ParseIP(a.GetIpv4Address())
		if a.GetIpv4Netmask() != "" {
			adm.IPv4Netmask = net.IPMask(net.ParseIP(a.GetIpv4Netmask()).To4())
		}
		adm.IPv4Pool = a.GetIpv4Pool()
		for _, d := range a.GetDns() {
			adm.DNS = append(adm.DNS, net.ParseIP(d))
		}
		adm.IPv6Address = net.ParseIP(a.GetIpv6Address())
		adm.IPv6Pool = a.GetIpv6Pool()
		if a.GetDelegatedPrefix() != "" {
			_, adm.DelegatedPrefix, _ = net.ParseCIDR(a.GetDelegatedPrefix())
		}
		adm.PDPool = a.GetPdPool()
		for _, d := range a.GetDns6() {
			adm.DNS6 = append(adm.DNS6, net.ParseIP(d))
		}
		if a.GetSlaacPrefix() != "" {
			_, adm.SLAACPrefix, _ = net.ParseCIDR(a.GetSlaacPrefix())
		}
		adm.SLAACPool = a.GetSlaacPool()
		if a.GetInterfaceId() != "" {
			adm.InterfaceID, _ = hex.DecodeString(a.GetInterfaceId())
		}
	}
	return adm, true
}

// aaaAddressing is the AuthResult's address arm as the context keeps
// it; nil when the provider decided nothing (the profile's choice
// applies), so a context without decisions carries no block.
func aaaAddressing(r AuthResult) *journalv1.AaaAddressing {
	if r.IPv4Address == nil && r.IPv4Netmask == nil && r.IPv4Pool == "" && len(r.DNS) == 0 && r.IPv6Address == nil && r.IPv6Pool == "" && r.DelegatedPrefix == nil && r.PDPool == "" && len(r.DNS6) == 0 &&
		r.SLAACPrefix == nil && r.SLAACPool == "" && len(r.InterfaceID) == 0 {
		return nil
	}
	a := &journalv1.AaaAddressing{Ipv4Pool: r.IPv4Pool, Ipv6Pool: r.IPv6Pool, PdPool: r.PDPool, SlaacPool: r.SLAACPool, InterfaceId: hex.EncodeToString(r.InterfaceID)}
	if r.SLAACPrefix != nil {
		a.SlaacPrefix = r.SLAACPrefix.String()
	}
	if r.IPv4Address != nil {
		a.Ipv4Address = r.IPv4Address.String()
	}
	if r.IPv4Netmask != nil {
		a.Ipv4Netmask = net.IP(r.IPv4Netmask).String()
	}
	for _, d := range r.DNS {
		a.Dns = append(a.Dns, d.String())
	}
	if r.IPv6Address != nil {
		a.Ipv6Address = r.IPv6Address.String()
	}
	if r.DelegatedPrefix != nil {
		a.DelegatedPrefix = r.DelegatedPrefix.String()
	}
	for _, d := range r.DNS6 {
		a.Dns6 = append(a.Dns6, d.String())
	}
	return a
}

// Abandon ends an attempt that produced no session and no offer to
// wait for (a dropped or NAKed exchange after the Authenticate stage),
// under the frame's serialization: the admission record goes, the
// client starts over. An offer that timed out is abandoned by the
// timer.
func (f *FrameContext) Abandon(key string) { f.p.endAdmission(key) }

// Unplace ends an attempt that was placed and refused before the
// Authenticate stage, with its refusal already sent through the group
// Place bound the frame to (a PADS with Service-Name-Error, rfc2516
// 5.4): the pending placement goes, so the refused attempt weighs on
// its group no longer than its reply (pendingPlacement: dropped when
// the attempt ends; vbng #513). A key with an admission in flight
// keeps its placement, which is that attempt's and ends with it
// (Abandon, Commit); an installed session has none.
func (f *FrameContext) Unplace(key string) {
	p := f.p
	p.mu.Lock()
	if _, inFlight := p.admissions[key]; !inFlight {
		p.dropPending(key)
	}
	p.mu.Unlock()
}

// Installed reports whether the key's session is installed, which is
// whether its context is on record: a bound client whose context is
// missing (a crash or a refused record between the lease and the
// install) is admitted again rather than installed from a bare
// identity.
func (f *FrameContext) Installed(key string) bool {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	_, ok := f.p.sessions[SessionID(key)]
	return ok
}

// Allocator is the Address stage provider (stage 4) for the frontend's
// binding operations, under the key the frontend serialized on.
//
// On a placed frame its requests carry the session's group (place.go
// groupAllocator).
func (f *FrameContext) Allocator() Allocator {
	group := ""
	if f.placed {
		group = f.placement.group
	}
	return groupAllocator{Allocator: f.p.allocator, group: group, p: f.p}
}

// SubscriberProfileOf is the subscriber profile a circuit is bound to
// in the core's own module, "" when the operator set none: what
// Trigger.SubscriberProfile is for the frame's own circuit, for a
// frame that did not arrive on the circuit it acts for (a server's
// reply redirected from the core side).
func (f *FrameContext) SubscriberProfileOf(acID string) string {
	return f.p.view().byCircuit[acID]
}

// Commit is stage 6, delayed mode: the session context is journaled
// (RS-2), the admission ends, and the session entity is installed
// through the journal. The frontend's fill sets the protocol's arm of
// the context (the access protocol identity and its evidence block);
// the core sets everything subscriber-generic and asks the frontend
// the record names for the entity (ADR 0032 point 1). Idempotent by
// construction: a renewal re-asserts the same entity, which is a
// no-op downstream, and leaves the context it was admitted with
// untouched (a session is never re-read against its profiles).
func (f *FrameContext) Commit(adm *Admission, bind Binding, fill func(*journalv1.SessionContext)) error {
	// The circuit is the attempt's when the admission names one (a
	// server's reply redirected from the core side carries no circuit
	// of its own), else the frame's.
	acID, subscriberProfile := adm.Circuit, ""
	if acID == "" || acID == f.trigger.ACID {
		acID, subscriberProfile = f.trigger.ACID, f.trigger.SubscriberProfile
	} else {
		subscriberProfile = f.p.view().byCircuit[acID]
	}
	if acID == "" {
		// Trigger punts without a matched circuit cannot become
		// sessions yet; AC auto-creation is TriggerRange work.
		return fmt.Errorf("install stage: punt carried no ac_id")
	}
	p := f.p
	id := SessionID(adm.SubscriberKey)
	p.mu.Lock()
	s, installed := p.sessions[id]
	p.mu.Unlock()
	if !installed {
		v := p.view()
		service := adm.ServiceProfile
		if service == "" {
			service = v.service[subscriberProfile]
		}
		now := p.now()
		sc := &journalv1.SessionContext{
			SubscriberKey: adm.SubscriberKey,
			Circuit:       acID,
			// The session is tagged with its group at establishment
			// (TR-459 4.4.3; ADR 0065 point 3, LB-2, LB-23): the Place
			// stage's choice, a name and never a handle (rule 5),
			// journaled here so a restore and a takeover find it.
			ResilienceGroup:     adm.ResilienceGroup,
			MacAddress:          adm.ClientMAC,
			Username:            adm.Username,
			SubscriberProfile:   subscriberProfile,
			AaaPolicy:           adm.Policy,
			ServiceProfile:      service,
			EstablishedAt:       timestamppb.New(now),
			AccountingSessionId: adm.AccountingSessionID,
			OuterVlan:           adm.OuterVlan,
			InnerVlan:           adm.InnerVlan,
			AuthEvidence:        &journalv1.AuthEvidence{CircuitId: adm.Evidence.CircuitID, RemoteId: adm.Evidence.RemoteID, Hostname: adm.Evidence.Hostname, PeerId: adm.Evidence.PeerID},
			Class:               adm.Class,
			AccountingUsername:  adm.AccountingUsername,
			FramedRoutes:        adm.FramedRoutes,
			FramedRouteTags:     adm.FramedRouteTags,
			AaaAddressing:       aaaAddressing(adm.AuthResult),
			AaaTimers:           aaaTimers(adm.AuthResult, now),
			AaaRates:            aaaRates(adm.AuthResult),
			AaaNatPool:          aaaNatPool(adm.AuthResult),
			AaaBfd:              aaaBfd(adm.Bfd),
			AaaQos:              aaaQos(adm.AuthResult),
		}
		a := addressing(sc, bind)
		sc.Ipv4Address, sc.Ipv6Address, sc.DelegatedPrefix, sc.SlaacPrefix, sc.NetworkInstance = a.Ipv4Address, a.Ipv6Address, a.DelegatedPrefix, a.SlaacPrefix, a.VrfId
		resolveTimers(sc, v.services[service])
		p.discardUnpolicedRates(sc, v.sessionQos(sc.GetAaaQos(), v.services[service]))
		// Stage 5's block (nat.go): before the record, so a refusal ends
		// the admission and the frontend sends no acknowledgement.
		if err := p.allocateNat(sc, adm.SubscriberKey, acID, bind, v.services[service]); err != nil {
			return err
		}
		var sessionTimeout uint32
		if sc.SessionTimeoutAt != nil {
			sessionTimeout = uint32(sc.SessionTimeoutAt.AsTime().Sub(now) / time.Second)
		}
		fill(sc)
		fe, ok := p.byAccess[sc.GetAccessProtocol()]
		if !ok {
			return fmt.Errorf("install stage: no frontend for access protocol %q", sc.GetAccessProtocol())
		}
		p.planAccounting(sc, adm.AcctInterimInterval)
		if _, err := p.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: sc}}); err != nil {
			return fmt.Errorf("install stage: session context record: %w", err)
		}
		s = &session{sc: sc, key: adm.SubscriberKey, circuit: acID, entityType: entityTypeOf(fe, sc, id), timeoutAt: at(sc.SessionTimeoutAt), acct: p.newClocks(sc, now)}
		p.mu.Lock()
		p.sessions[id] = s
		// On its way no longer: the session counts as itself.
		p.dropPending(adm.SubscriberKey)
		p.loadChanged(s, true)
		p.mu.Unlock()
		// What the context captured, once per session: the lab reads the
		// profile the provider chose and the accounting plan from here.
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("session committed", "key", adm.SubscriberKey, "access_protocol", sc.GetAccessProtocol(), "service_profile", service,
				"session_timeout", sessionTimeout, "idle_timeout", sc.GetIdleTimeoutSeconds(), "accounting", sc.GetAccountingState().String(),
				"interim_interval", sc.GetAcctInterimIntervalSeconds(), "acct_session_id", sc.GetAccountingSessionId(),
				// Last: the suites match the keys above as one run of text.
				"resilience_group", sc.GetResilienceGroup())
		}
		// The Start leaves here, after the record and before the Apply
		// (ADR 0033 point 4: durable before visible, not held for the
		// EntityStatus).
		p.startAccounting(sc)
		p.changed(id)
	} else {
		// A family joining an installed session, or a renewal: the
		// frontend's fill adds its evidence arm and the binding's
		// addresses are refreshed; the record is rewritten only when
		// either changed (a renewal changes nothing). The profiles the
		// session was admitted with are untouched.
		// Under jmu the accounting paths cannot move the record between
		// the clone and the swap, and the write marshals a snapshot
		// outside mu (the Pipeline's jmu comment).
		p.jmu.Lock()
		p.mu.Lock()
		prev := s.sc
		next := proto.Clone(prev).(*journalv1.SessionContext)
		p.mu.Unlock()
		fill(next)
		var w journalWrites
		p.mu.Lock()
		s.sc = next
		p.refreshAddresses(s, bind)
		changed := !proto.Equal(prev, next)
		if changed {
			w.context(id, next)
		}
		p.mu.Unlock()
		err := p.write(&w)
		if err != nil {
			// RS-2: the record in memory is the journal's. A rewrite the
			// journal refused is undone, or the frontend's retransmitted
			// request would find nothing changed, write nothing and be
			// announced on evidence the journal never held (vbng #601).
			p.mu.Lock()
			if s.sc == next {
				s.sc = prev
			}
			p.mu.Unlock()
		}
		p.jmu.Unlock()
		if err != nil {
			return fmt.Errorf("install stage: session context record: %w", err)
		}
		if changed {
			p.changed(id)
		}
	}
	p.endAdmission(adm.SubscriberKey)
	return p.install(s, bind)
}

// install asserts the session entity the frontend builds over the
// common fields; the one place an entity is applied. The services
// carry the stats push period (ADR 0033 point 6: the smaller of the
// interim interval and the idle timeout, so an idle session is seen
// within one interval) and the TCP MSS clamp (ADR 0043 point 4: the
// service profile's policy over the link MTU the frontend reports).
func (p *Pipeline) install(s *session, bind Binding) error {
	// The supporting entities (stage 6): the NatMapping beside the
	// session, or its withdrawal when the IPv4 arm left (nat.go). The
	// mapping goes first in the batch: the agent applies a batch in
	// order, and a session programmed before its mapping forwards its
	// first packets untranslated (TR-459.2 4.1.1 step 3; found by
	// tests/36, where bngblaster records a flow's first source).
	mapping, deletion, err := p.natEntities(s, bind)
	if err != nil {
		return fmt.Errorf("install stage: %w", err)
	}
	var entities []*upv1.Entity
	if mapping != nil {
		entities = append(entities, mapping)
	}
	entities = append(entities, p.entity(s.sc, s.key, s.circuit, bind))
	var deletions []*upv1.Deletion
	if deletion != nil {
		deletions = append(deletions, deletion)
	}
	if _, err := p.store.Apply(entities, deletions); err != nil {
		return fmt.Errorf("install stage: %w", err)
	}
	return nil
}

// entity is the session entity the owning frontend builds over the
// common fields, the services resolved from the context's service
// profile: what install applies alone and Change applies as a batch
// (ADR 0045 point 9), so a CoA changes whatever the services stage
// resolves with no code per service.
func (p *Pipeline) entity(sc *journalv1.SessionContext, key, circuit string, bind Binding) *upv1.Entity {
	fe := p.byAccess[sc.GetAccessProtocol()]
	v := p.view()
	pl := v.placementFor(sc)
	common := EntityCommon{
		ID:         SessionID(key),
		Circuit:    circuit,
		ClientMAC:  sc.GetMacAddress(),
		Addressing: addressing(sc, bind),
		Services:   services(sc, v.sessionQos(sc.GetAaaQos(), v.services[sc.GetServiceProfile()]), fe.LinkMTU(sc)),
		// The group as the placement resolves the record's (place.go):
		// a record from before the session carried its group names the
		// circuit's one group here, so every member is told the same.
		SrgID: pl.group,
	}
	if _, any := v.lines[circuit]; any {
		common.InnerVlan = sc.GetInnerVlan()
	}
	// The BFD half of the services stage (bfd.go): resolved here for
	// Commit, a re-assert and a CoA alike, so a CoA that turns BFD on or
	// off changes the entity with no code of its own. The members'
	// capabilities are read only for a session BFD is enabled for.
	if bfd := resolveBfd(sc, v.services[sc.GetServiceProfile()]); bfd != nil {
		common.Bfd, common.MemberCapabilities = bfd, p.memberCapabilities(pl.members)
	}
	return fe.Entity(sc, common)
}

// aaaTimers is the Accept's timers as the context's AAA layer (ADR 0045
// point 9): the Session-Timeout counted from establishment, the
// Idle-Timeout and the interim interval; nil when the provider set
// none. Zero is "none" in an Accept (the profile's applies), so
// nothing is lifted here; only a CoA lifts.
func aaaTimers(r AuthResult, established time.Time) *journalv1.AaaTimers {
	if r.SessionTimeout == 0 && r.IdleTimeout == 0 && r.AcctInterimInterval == 0 {
		return nil
	}
	t := &journalv1.AaaTimers{IdleTimeoutSeconds: r.IdleTimeout, InterimIntervalSeconds: r.AcctInterimInterval}
	if r.SessionTimeout != 0 {
		t.SessionTimeoutAt = timestamppb.New(established.Add(time.Duration(r.SessionTimeout) * time.Second))
	}
	return t
}

// resolveTimers writes the context's session deadline and idle timeout
// from the AAA layer over the service profile's leaves
// (design/subscriber-management.md precedence; rfc2865 5.27, 5.28): a
// lifted limit is none, else the provider's value, else the profile's
// (its session-timeout counted from establishment), else none. One
// rule for Commit and Change, so a CoA that changes the profile brings
// the new profile's timers only where the provider set none.
func resolveTimers(sc *journalv1.SessionContext, sp serviceProfile) {
	t := sc.GetAaaTimers()
	switch {
	case t.GetSessionTimeoutLifted():
		sc.SessionTimeoutAt = nil
	case t.GetSessionTimeoutAt() != nil:
		sc.SessionTimeoutAt = timestamppb.New(t.GetSessionTimeoutAt().AsTime())
	case sp.sessionTimeout != 0:
		sc.SessionTimeoutAt = timestamppb.New(sc.GetEstablishedAt().AsTime().Add(time.Duration(sp.sessionTimeout) * time.Second))
	default:
		sc.SessionTimeoutAt = nil
	}
	switch {
	case t.GetIdleTimeoutLifted():
		sc.IdleTimeoutSeconds = 0
	case t.GetIdleTimeoutSeconds() != 0:
		sc.IdleTimeoutSeconds = t.GetIdleTimeoutSeconds()
	default:
		sc.IdleTimeoutSeconds = sp.idleTimeout
	}
}

// addressing is the entity's SubscriberAddressing from the binding's
// bound arms (contract v0.5, ADR 0042 point 1: a session holds IPv4,
// IPv6 or both; the driver programs what the entity carries): the IPv4
// address, the IA_NA address, the delegated prefix at its length, the
// instance and the framed routes. The next hop (the client's
// link-local) is the frontend's, from its evidence.
func addressing(sc *journalv1.SessionContext, bind Binding) *upv1.SubscriberAddressing {
	a := &upv1.SubscriberAddressing{VrfId: bind.NetworkInstance, FramedRoutes: sc.GetFramedRoutes(), FramedRouteTags: sc.GetFramedRouteTags()}
	if bind.Address != nil && bind.Bound {
		a.Ipv4Address = bind.Address.String()
	}
	if bind.NA != nil && bind.NA.Bound {
		a.Ipv6Address = bind.NA.Address.String()
	}
	if bind.PD != nil && bind.PD.Bound {
		a.DelegatedPrefix = bind.PD.Prefix.String()
	}
	if bind.SLAAC != nil && bind.SLAAC.Bound {
		a.SlaacPrefix = bind.SLAAC.Prefix.String()
	}
	return a
}

// refreshAddresses copies the binding's bound addresses onto the
// context (the accounting stop reads them after the lease is gone) and
// reports whether anything changed, so the record is rewritten only
// when a family joined or left.
//
// The record's frontend then trims its evidence to the addresses the
// record now holds (Frontend.Narrowed), here and not in a frontend's
// own path because an arm also leaves by paths no frontend runs (the
// lease timer's expiry).
func (p *Pipeline) refreshAddresses(s *session, bind Binding) bool {
	a := addressing(s.sc, bind)
	changed := s.sc.GetIpv4Address() != a.Ipv4Address || s.sc.GetIpv6Address() != a.Ipv6Address || s.sc.GetDelegatedPrefix() != a.DelegatedPrefix || s.sc.GetSlaacPrefix() != a.SlaacPrefix ||
		s.sc.GetNetworkInstance() != a.VrfId
	s.sc.Ipv4Address, s.sc.Ipv6Address, s.sc.DelegatedPrefix, s.sc.SlaacPrefix, s.sc.NetworkInstance = a.Ipv4Address, a.Ipv6Address, a.DelegatedPrefix, a.SlaacPrefix, a.VrfId
	// An installed session's record names a registered frontend
	// (Commit).
	if p.byAccess[s.sc.GetAccessProtocol()].Narrowed(s.sc) {
		changed = true
	}
	return changed
}

// entityTypeOf is the contract type name of the entity a frontend
// builds for a record, which the deletion and the restore check name.
func entityTypeOf(fe Frontend, sc *journalv1.SessionContext, id string) string {
	typeName, _, _ := contract.EntityKey(fe.Entity(sc, EntityCommon{ID: id}))
	return typeName
}

// Terminate is stage 8 from a frame (RELEASE, DECLINE, a PADT, an LCP
// Terminate-Request), under the frame's serialization: every ending
// converges on the pipeline's one routine, with its cause.
func (f *FrameContext) Terminate(key string, cause journalv1.TerminateCause) error {
	return f.p.terminate(key, cause)
}

// Reinstall is Narrow under the frame's serialization: after a frontend
// freed one family's arm (a Release or Decline of one IA, a DHCPv4
// RELEASE on a dual-stack session), the session keeps what the binding
// still holds or ends with the cause when nothing bound remains (ADR
// 0040 point 2: the session ends with its last family's lease), unless
// its frontend holds it by its link (narrow).
func (f *FrameContext) Reinstall(key string, cause journalv1.TerminateCause) (ended bool, err error) {
	return f.p.narrow(key, cause)
}

// Narrow is Reinstall taking the key's lock itself: the lease timer's
// expiry of one arm, the frontend's family sweep after a commit.
func (p *Pipeline) Narrow(key string, cause journalv1.TerminateCause) (ended bool, err error) {
	unlock, err := p.lockKey(key)
	if err != nil {
		return false, fmt.Errorf("narrow: %w", err)
	}
	defer unlock()
	return p.narrow(key, cause)
}

// narrow re-asserts the session entity from the binding the allocator
// now holds, refreshing the context's addresses, or ends the session
// through the one routine when no bound arm remains; a key with no
// session and nothing held is an attempt over (its record goes). The
// entity re-asserted without a family is a changed entity downstream:
// the driver removes the family's routes and keeps the rest.
//
// A session whose frontend holds it by its link (Frontend.LinkHeld, a
// PPP link: rfc1661 3.7) does not end here: with nothing bound its
// entity is re-asserted with no address, the link stays for the peer
// to open an NCP or solicit again, and it ends by LCP, its tunnel or
// the session's timers (ADR 0040's amendment of 2026-12-06).
func (p *Pipeline) narrow(key string, cause journalv1.TerminateCause) (ended bool, err error) {
	bind, held := p.allocator.Lookup(key)
	id := SessionID(key)
	p.mu.Lock()
	s, installed := p.sessions[id]
	var sc *journalv1.SessionContext
	if installed {
		sc = s.sc
	}
	p.mu.Unlock()
	if !installed {
		if !held || !bind.Held() {
			p.endAdmission(key)
		}
		return false, nil
	}
	// An installed session's record names a registered frontend (Commit).
	if (!held || !bind.Leased()) && !p.byAccess[sc.GetAccessProtocol()].LinkHeld(sc) {
		return true, p.terminate(key, cause)
	}
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	if p.refreshAddresses(s, bind) {
		w.rewrite(s)
	}
	p.mu.Unlock()
	err = p.write(&w)
	p.jmu.Unlock()
	if err != nil {
		return false, fmt.Errorf("narrow: session context record: %w", err)
	}
	return false, p.install(s, bind)
}

// Sessions lists a frontend's installed sessions by key and circuit,
// for a sweep the frontend runs over them (the ipoe frontend's family
// toggle after a commit). A snapshot: the frontend takes each key's
// lock through Narrow or Terminate before acting.
func (p *Pipeline) Sessions(accessProtocol string) []SessionRef {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []SessionRef
	for _, s := range p.sessions {
		if s.sc.GetAccessProtocol() == accessProtocol {
			out = append(out, SessionRef{Key: s.key, Circuit: s.circuit, Context: proto.Clone(s.sc).(*journalv1.SessionContext)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// SessionRef names one installed session for a frontend's sweep, with
// a copy of its record for what a frontend derives from its live
// sessions (the l2gw frontend's egress pairs in use).
type SessionRef struct {
	Key     string
	Circuit string
	Context *journalv1.SessionContext
}

// Allocator is the Address stage provider, for a frontend acting
// outside a frame (the family sweep).
func (p *Pipeline) Allocator() Allocator { return p.allocator }

// Terminate is stage 8 from a timer, an operator, the server or a
// frontend's own closing set: the same routine, taking the key
// itself.
func (p *Pipeline) Terminate(key string, cause journalv1.TerminateCause) error {
	unlock, err := p.lockKey(key)
	if err != nil {
		return fmt.Errorf("terminate: %w", err)
	}
	defer unlock()
	return p.terminate(key, cause)
}

// terminate is the one routine (DH4-25, RS-12), the same steps in
// every path and each step idempotent, so an ending that a crash cut
// short finishes on the next call: the admission is withdrawn, the
// lease released (its deletion record), the session context withdrawn,
// the entity deleted through the journal, then the owning frontend
// told once, with the cause, so it says goodbye on the wire (ADR 0032
// point 2: after the deletions, which the inject by circuit and client
// MAC does not need). The accounting stop (rfc2866) attaches after the
// deletions too (ADR 0033). A key with no session on record names no
// protocol, so every registered frontend's entity kind is withdrawn:
// withdrawing an entity that was never installed is a no-op
// downstream, so an offer that never bound and a bound session end the
// same way.
func (p *Pipeline) terminate(key string, cause journalv1.TerminateCause) error {
	p.endAdmission(key)
	p.allocator.Release(key)
	id := SessionID(key)
	// The withdrawal under jmu: an accounting rewrite queued before the
	// session left the index lands before its deletion record, never
	// after it (the Pipeline's jmu comment).
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	s, had := p.sessions[id]
	delete(p.sessions, id)
	if had {
		w.withdraw(id)
		p.loadChanged(s, false)
	}
	p.mu.Unlock()
	p.write(&w)
	p.jmu.Unlock()
	var deletions []*upv1.Deletion
	if had {
		// An accounted session's context is rewritten STOP_PENDING
		// under its Acct-Session-Id instead of deleted (ADR 0033 point
		// 5; accounting.go), so the Stop outlives the entity and a
		// subscriber back within the Stop's window never collides with
		// it; the rest is deleted as before.
		p.beginStop(s, cause)
		deletions = []*upv1.Deletion{{EntityType: s.entityType, EntityId: id}}
	} else {
		for _, typeName := range p.entityTypes() {
			deletions = append(deletions, &upv1.Deletion{EntityType: typeName, EntityId: id})
		}
	}
	// The mapping goes with the session and its blocks return to the
	// pool (nat.go; TR-459.2 4.1.3 step 5), when the session had one.
	deletions = append(deletions, p.natDeletions(id)...)
	if _, err := p.store.Apply(nil, deletions); err != nil {
		if had {
			// The entity could not be withdrawn (the server's journal
			// refused): the session stays on the index and in the drops
			// queue, so the timer retries the withdrawal with Lost
			// Service rather than forgetting an entity the UP still
			// forwards for (found by TestTimersEndSessionsThroughTheRoutine
			// once the stale-expiry artifact that hid it was gone).
			p.mu.Lock()
			p.sessions[id] = s
			p.loadChanged(s, true)
			p.drops[id] = withdrawalRefused + err.Error()
			p.mu.Unlock()
		}
		return fmt.Errorf("terminate: %w", err)
	}
	if had {
		// A handed-off session that ended from this side releases its
		// handoff (ADR 0071 point 5); one its provider ended has told us
		// so already.
		p.release(s, cause)
		p.byAccess[s.sc.GetAccessProtocol()].Ending(s.sc, cause)
		// The entry is TERMINATING while its Stop is pending, else gone
		// (ADR 0044 point 3: one event after the memory moved).
		p.changed(id)
	}
	return nil
}

// entityTypes is every entity kind a registered frontend installs,
// sorted so a deletion batch is the same on every call.
func (p *Pipeline) entityTypes() []string {
	seen := map[string]bool{}
	var out []string
	for proto, fe := range p.byAccess {
		typeName := entityTypeOf(fe, &journalv1.SessionContext{AccessProtocol: proto}, "")
		if !seen[typeName] {
			seen[typeName] = true
			out = append(out, typeName)
		}
	}
	sort.Strings(out)
	return out
}

// Inject sends a payload toward a subscriber by circuit, group and
// client MAC, through the active member of the session's group (ADR
// 0029, ADR 0065 point 3), for a frontend that has no frame to reply
// to: the PPPoE goodbye of ADR 0032 point 2, a Terminate-Request from a
// timer. The group is the one Place gave the frontend for the session
// (FrameContext.Group, or the record's), "" for a circuit in no group.
// The UP it reaches builds the Ethernet header from the circuit it
// holds; a circuit placed nowhere cannot be reached and the error says
// so. On a circuit that matches any inner tag the line says which tag
// the header takes (line.go).
func (p *Pipeline) Inject(to Line, group, clientMAC string, protocol cpriv1.Protocol, payload []byte) error {
	v := p.view()
	return p.inject(v.placementOf(to.Circuit, group), v.several(to.Circuit), v.lineRef(to), clientMAC, protocol, payload)
}

// forwards reports whether a UP is the forwarding member of an
// installed session's group now.
func (p *Pipeline) forwards(s *session, logicalUP string) bool {
	v := p.view()
	p.mu.Lock()
	pl := v.placementFor(s.sc)
	p.mu.Unlock()
	return pl.isActive(logicalUP)
}

// OnSessionsDropped is the bus handler for the server's own deletions
// (a UP fault window, a UP state loss): the entities are gone and the
// rest of each session ends through the routine, under the key's
// lock like any other ending, with Lost Service (ADR 0032 point 3).
// An ending the lock refuses stays queued and the timer retries it,
// so a drop during a Redis outage converges once Redis is back.
func (p *Pipeline) OnSessionsDropped(ev bus.Event) {
	dropped, ok := ev.Msg.(*eventsv1.SessionsDropped)
	if !ok {
		return
	}
	p.mu.Lock()
	for _, id := range dropped.GetEntityIds() {
		if _, held := p.sessions[id]; held {
			p.drops[id] = dropped.GetReason()
		}
	}
	p.mu.Unlock()
	p.drainDrops()
}

// OnSessionEvent is the bus handler for what a UP detected about a
// session (ADR 0032 point 4): a KEEPALIVE_TIMEOUT ends the session
// through the routine with Lost Carrier, under the key's lock. The
// event's key is the reporting UP; one from a member placement does
// not name as the circuit's active at receipt is stale or the member
// misbehaves (R-108: a backup generates nothing) and is dropped and
// counted, as is one for a session id not on record (unknown, or a
// repeat for a session already ended) and any other event type until
// it has a consumer (QUOTA_EXHAUSTED takes this path later). A refused
// ending (Redis away) is counted and left to the UP's repeat.
func (p *Pipeline) OnSessionEvent(ev bus.Event) {
	e, ok := ev.Msg.(*upv1.SessionEvent)
	if !ok {
		return
	}
	switch e.GetType() {
	case upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT:
	case upv1.SessionEvent_TYPE_BFD_STATE:
		// The session's BFD status and, where its profile says so, its
		// ending (bfd.go; ADR 0109 point 7).
		p.onBfdState(e, ev.Key)
		return
	case upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED, upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT:
		// The forwarding member's refusal report (nat.go): the next
		// block when the pool allows, or the quota record. A backup's
		// report is dropped as a keepalive timeout's is (R-108).
		p.mu.Lock()
		s := p.sessions[e.GetSessionId()]
		p.mu.Unlock()
		if s == nil {
			p.discard("nat exhaustion for a session not on record")
			return
		}
		if !p.forwards(s, ev.Key) {
			p.discard("nat exhaustion from a non-active member")
			return
		}
		if e.GetType() == upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT {
			p.onNatSessionLimit(s.key, e, ev.Key)
			return
		}
		p.onNatPortsExhausted(s.key, e, ev.Key)
		return
	default:
		p.discard("session event ignored: " + e.GetType().String())
		return
	}
	p.mu.Lock()
	s := p.sessions[e.GetSessionId()]
	p.mu.Unlock()
	if s == nil {
		p.discard("keepalive timeout for a session not on record")
		return
	}
	if !p.forwards(s, ev.Key) {
		p.discard("keepalive timeout from a non-active member")
		p.sample.Warn("keepalive timeout dropped, member is not the circuit's active", "logical_up", ev.Key, "key", s.key, "ac", s.circuit)
		return
	}
	if err := p.Terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil {
		p.discard("keepalive timeout refused")
		p.sample.Error("keepalive timeout terminate failed", "key", s.key, "err", err)
		return
	}
	p.count("keepalive-timeouts")
	if p.log.Enabled(context.Background(), slog.LevelDebug) {
		p.log.Debug("session ended on the up's keepalive timeout", "key", s.key, "logical_up", ev.Key, "detail", e.GetDetail())
	}
}

// OnSessionRejected is the bus handler for a session entity a UP will
// not take (ADR 0147): the subscriber holds an address and a session
// and the member forwards nothing for it, so the session ends through
// the routine with Lost Service and its address goes back. Only the
// word of the member that forwards for the session ends it: a backup's
// rejection leaves a session its active member carries (point 3), and
// is heard again at the UP's next retry should that member take over.
// A rejection for an id that is no session on record (ended since, or
// an entity of another kind) is dropped and counted, and a refused
// ending (Redis away) is left to the UP's repeat.
func (p *Pipeline) OnSessionRejected(ev bus.Event) {
	st, ok := ev.Msg.(*upv1.EntityStatus)
	if !ok {
		return
	}
	p.mu.Lock()
	s := p.sessions[st.GetEntityId()]
	p.mu.Unlock()
	if s == nil {
		p.discard("rejection for a session not on record")
		return
	}
	if !p.forwards(s, ev.Key) {
		p.discard("rejection from a non-active member")
		return
	}
	if err := p.Terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
		p.discard("rejection refused")
		p.sample.Error("ending a session its user plane rejected failed", "key", s.key, "err", err)
		return
	}
	p.sample.Warn("session ended, its user plane will not take it", "key", s.key, "logical_up", ev.Key, "type", st.GetEntityType(), "detail", st.GetDetail())
}

// drainDrops ends every queued drop it can; what it cannot stays for
// the next call.
func (p *Pipeline) drainDrops() {
	p.mu.Lock()
	pending := make(map[string]string, len(p.drops))
	for id, reason := range p.drops {
		pending[id] = reason
	}
	p.mu.Unlock()
	for id, reason := range pending {
		p.mu.Lock()
		s := p.sessions[id]
		p.mu.Unlock()
		if s == nil {
			// Ended by another path meanwhile.
			p.mu.Lock()
			delete(p.drops, id)
			p.mu.Unlock()
			continue
		}
		if err := p.Terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			p.sample.Error("dropped session terminate failed, retrying on the timer", "key", s.key, "err", err)
			continue
		}
		p.mu.Lock()
		delete(p.drops, id)
		p.mu.Unlock()
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("session ended after the server dropped it", "key", s.key, "reason", reason)
		}
	}
}

// Tick is the lease and session timer (stage 8 triggers "lease
// expiry" and "session timeout"): every binding past its release
// instant is freed by the allocator and the bound ones take their
// session with them (DH4-17, Lost Carrier); an offer that timed out
// had no session and its attempt is abandoned; every session past its
// service profile's session-timeout ends (Session Timeout); the
// server's drops still pending are retried. Returns how many sessions
// ended.
func (p *Pipeline) Tick(now time.Time) int {
	n := 0
	p.drainDrops()
	p.expirePending(now)
	p.tickAccounting(now)
	for _, key := range p.idle(now) {
		if err := p.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT); err != nil {
			p.sample.Error("idle timeout terminate failed", "key", key, "err", err)
			continue
		}
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("idle timeout, session terminated", "key", key)
		}
		n++
	}
	for _, e := range p.allocator.Expire(now) {
		// An arm expired: the session narrows to what it still holds
		// or ends with Lost Carrier when nothing bound remains; a
		// reservation that timed out with nothing else held abandons
		// its attempt.
		ended, err := p.Narrow(e.Key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER)
		if err != nil {
			p.sample.Error("lease expiry narrow failed", "key", e.Key, "arm", e.Arm.String(), "err", err)
			continue
		}
		if ended {
			if p.log.Enabled(context.Background(), slog.LevelDebug) {
				p.log.Debug("lease expired, session terminated", "key", e.Key, "arm", e.Arm.String())
			}
			n++
		} else if e.WasBound && p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("lease expired, session narrowed", "key", e.Key, "arm", e.Arm.String())
		}
	}
	var timedOut []string
	p.eachSession(p.sessionIDs(), func(s *session) {
		if !s.timeoutAt.IsZero() && !now.Before(s.timeoutAt) {
			timedOut = append(timedOut, s.key)
		}
	})
	for _, key := range timedOut {
		if err := p.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT); err != nil {
			p.sample.Error("session timeout terminate failed", "key", key, "err", err)
			continue
		}
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("session timeout, session terminated", "key", key)
		}
		n++
	}
	return n
}

// The timers walk every session each second (the timeouts, the
// interims, the idle verdicts). A walk under one hold of mu stopped
// every punt worker for as long as it took: at 100,000 sessions three
// walks a second were a seventh of the CP's lock wait and capped the
// setup rate (tests/55-scale-mlx5's profile). So a walk takes the ids
// under mu, then visits them sessionChunk at a time, mu held per chunk:
// each session is still seen whole, and the workers run between the
// chunks.
const sessionChunk = 256

// sessionIDs is every session's id now.
func (p *Pipeline) sessionIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.sessions))
	for id := range p.sessions {
		ids = append(ids, id)
	}
	return ids
}

// eachSession calls fn under mu for each session of ids still held,
// sessionChunk to a hold of mu.
func (p *Pipeline) eachSession(ids []string, fn func(s *session)) {
	for start := 0; start < len(ids); start += sessionChunk {
		p.mu.Lock()
		for _, id := range ids[start:min(start+sessionChunk, len(ids))] {
			if s, ok := p.sessions[id]; ok {
				fn(s)
			}
		}
		p.mu.Unlock()
	}
}

// Run drives the timer until ctx ends. One second is finer than any
// lease the profile admits (60 s minimum).
func (p *Pipeline) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			p.Tick(now)
		}
	}
}

// Restore replays the core's two kinds on start (RS-3, RS-12), before
// the first punt and so without the lock: an admission found was cut
// short by the crash and is withdrawn through the routine; a session
// context is indexed with its timeout rearmed from the record, and a
// context whose entity the store lacks is withdrawn, with Lost Service
// as the cause the frontend's goodbye reads. Nothing is read from a
// UP. Returns the sessions restored and the attempts and sessions
// withdrawn.
func (p *Pipeline) Restore() (sessions, withdrawn int, err error) {
	// The log holds every write of a key in order, so a key's state is
	// its last record: set on a write, gone on a deletion.
	err = p.j.Replay(journalv1.Kind_KIND_ADMISSION, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(p.admissions, rec.GetKey())
			return nil
		}
		p.admissions[rec.GetKey()] = admission{started: at(rec.GetAdmission().GetStartedAt()), acctID: rec.GetAdmission().GetAccountingSessionId(), group: rec.GetAdmission().GetResilienceGroup()}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	var inFlight []string
	for key := range p.admissions {
		inFlight = append(inFlight, key)
	}
	now := p.now()
	err = p.j.Replay(journalv1.Kind_KIND_SESSION_CONTEXT, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(p.sessions, rec.GetKey())
			p.dropStop(rec.GetKey())
			return nil
		}
		sc := rec.GetSessionContext()
		if sc.GetSubscriberKey() == "" {
			return fmt.Errorf("session context %s: no subscriber key", rec.GetKey())
		}
		fe, ok := p.byAccess[sc.GetAccessProtocol()]
		if !ok {
			return fmt.Errorf("session context %s: no frontend for access protocol %q", rec.GetKey(), sc.GetAccessProtocol())
		}
		if sc.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING {
			// An ending cut short before its Stop was acknowledged
			// (RS-12): resumed, not withdrawn; the final report was
			// lost with the process, so the Stop goes from the
			// baseline at once (ADR 0033 point 5).
			p.addStop(rec.GetKey(), &stopping{sc: sc, deadline: now})
			return nil
		}
		p.sessions[rec.GetKey()] = &session{sc: sc, key: sc.GetSubscriberKey(), circuit: sc.GetCircuit(), entityType: entityTypeOf(fe, sc, rec.GetKey()), timeoutAt: at(sc.GetSessionTimeoutAt()), acct: p.newClocks(sc, now)}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	// The replay filled the index directly; the load is recounted on
	// its first read (place.go).
	p.load.valid = false
	p.recordGroups()
	for _, key := range inFlight {
		if err := p.terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			p.sample.Error("withdrawing an interrupted admission failed", "key", key, "err", err)
			continue
		}
		withdrawn++
	}
	// A context whose entity the desired state lacks is withdrawn, not
	// finished: the crash fell between the record and the Apply, or
	// the server dropped the entity (R-174) and the ending never
	// converged, and the two are indistinguishable here. Withdrawal is
	// right in both: the client holds a lease the next renewal NAKs
	// and re-establishes cleanly (cp-admission-pipeline.md: resume if
	// the exchange is still live, withdraw otherwise). Entity makes a
	// re-assert from the record possible; it is not taken (ADR 0032).
	for id, s := range p.sessions {
		if p.store.HasEntity(s.entityType, id) {
			continue
		}
		if err := p.terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			p.sample.Error("withdrawing a session without an entity failed", "key", s.key, "err", err)
			continue
		}
		p.sample.Warn("session without an entity withdrawn", "key", s.key)
		withdrawn++
	}
	// A session whose key no frame of its subscriber finds any more: one
	// an earlier release stored on a circuit that matches any inner tag,
	// which no user plane ever forwarded for, or one of a circuit whose
	// tag changed while the CP was down (ADR 0129 point 7).
	for _, key := range p.movedKeys(p.view()) {
		if err := p.terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			p.sample.Error("withdrawing a session kept under another key failed", "key", key, "err", err)
			continue
		}
		p.sample.Warn("session withdrawn, its circuit names its subscribers another way now", "key", key)
		withdrawn++
	}
	p.resumeAccounting()
	reasserted := p.restoreNatMappings()
	for _, s := range p.sessions {
		if probe := RequestProbes[s.sc.GetAccessProtocol()]; probe != nil {
			p.log.Info("request probe", append([]any{"key", s.key}, probe(s.sc)...)...)
		}
	}
	p.log.Info("sessions restored", "count", len(p.sessions), "withdrawn", withdrawn, "stops_pending", len(p.stopping), "nat_mappings_reasserted", reasserted)
	return len(p.sessions), withdrawn, nil
}

// lockKey takes the process mutex for the key, then the shard's lock.
func (p *Pipeline) lockKey(key string) (func(), error) {
	p.mu.Lock()
	l, ok := p.keys[key]
	if !ok {
		l = &sync.Mutex{}
		p.keys[key] = l
	}
	p.mu.Unlock()
	l.Lock()
	release, err := p.locker.Lock(context.Background(), key)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	return func() {
		release()
		l.Unlock()
	}, nil
}

// subscriberKey: the circuit plus the client identity. Never the UP
// (rule 5, DH4-28): a renewal that arrives at the other member of the
// group after a switchover must find the same binding. Without a
// matched circuit the raw arrival tuple stands in, in port names and
// tags, which are the same on every member. On a circuit that matches
// any inner tag the C-VLAN joins the key: one MAC on two lines is two
// subscribers (ADR 0129 point 1, line.go).
func subscriberKey(t Trigger, clientIdentity string) string {
	if t.ACID != "" {
		return lineCircuitKey(t) + "/" + clientIdentity
	}
	if h := t.Circuit.GetHandover(); h != nil {
		// The composed arrival (ADR 0028): parent plus tags.
		key := h.GetPort() + h.GetPseudowireHeadend() + h.GetVxlanTerminator()
		for _, tag := range h.GetTags() {
			key += fmt.Sprintf(".%d", tag.GetVid())
		}
		return key + "/" + clientIdentity
	}
	if vlan := t.Circuit.GetVlan(); vlan != nil {
		return fmt.Sprintf("%s.%d.%d/%s", vlan.GetPort(),
			vlan.GetOuterVlan(), vlan.GetInnerVlan(), clientIdentity)
	}
	if vx := t.Circuit.GetVxlan(); vx != nil {
		return fmt.Sprintf("vni%d.%d.%d/%s", vx.GetVni(),
			vx.GetOuterVlan(), vx.GetInnerVlan(), clientIdentity)
	}
	return "/" + clientIdentity
}

// arrivalTags: the outer and inner tag ids of the arrival, in whichever
// shape the UP reported them (ADR 0028: the composed arrival lists its
// tags outermost first; the legacy kinds name them). Zero is no tag.
func arrivalTags(ref *cpriv1.CircuitRef) (outer, inner uint32) {
	if h := ref.GetHandover(); h != nil {
		tags := h.GetTags()
		if len(tags) > 0 {
			outer = tags[0].GetVid()
		}
		if len(tags) > 1 {
			inner = tags[1].GetVid()
		}
		return outer, inner
	}
	if vlan := ref.GetVlan(); vlan != nil {
		return vlan.GetOuterVlan(), vlan.GetInnerVlan()
	}
	if vx := ref.GetVxlan(); vx != nil {
		return vx.GetOuterVlan(), vx.GetInnerVlan()
	}
	return 0, 0
}

// SessionID derives the entity id from the subscriber key, so the same
// subscriber on every member of its group is the same entity (rule 5);
// the lease record names its session by it (ADR 0031).
func SessionID(key string) string {
	return "sess-" + sessionIDChars.Replace(key)
}

// sessionIDChars is made once: a replacer builds its tables on first
// use, about 9 KB, and one made a call cost that for every row of a
// subscribers read and every punt (osvbng #785: a quarter of what a
// read of 50,000 sessions allocated filling its tree).
var sessionIDChars = strings.NewReplacer(":", "", "/", "-")

func at(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}
