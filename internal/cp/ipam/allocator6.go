// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"encoding/binary"
	"fmt"
	"net"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The IPv6 arms of the Address stage (ADR 0040 point 7;
// design/dhcpv6-ipoe.md, "The pipeline, ipam and RADIUS"): one IA_NA
// address and one IA_PD prefix per subscriber key beside the IPv4
// address, allocated from the osvbng-ipam ipv6-pool and pd-pool the
// precedence selects (the user's or the Accept's static assignment,
// their pool, else the subscriber profile's), each arm with its own
// instants and freed on its own. Addresses are allocated sequentially
// from the pool's first interface identifier (ADR 0040 point 7, the
// recorded choice against rfc9915 13.1's SHOULD NOT), skipping the
// identifiers rfc9915 13.1 says a server MUST NOT assign (the reserved
// identifiers of rfc5453 and rfc7136); prefixes sequentially at the
// pool's delegated length.

// pool6 is an ipv6-pool: /128s from the prefix.
type pool6 struct {
	name     string
	prefix   *net.IPNet
	instance string
	group    string // the resilience group the pool is bound to, "" for none
}

// pdPool is a pd-pool: prefixes of delegatedLen inside the aggregate.
type pdPool struct {
	name         string
	prefix       *net.IPNet
	delegatedLen int
	instance     string
	group        string
}

// Pool prefixes for the inUse and withheld keys, so an IPv6 address and
// a prefix never collide with an IPv4 address of the same text.
const (
	key6  = "6:"
	keyPD = "pd:"
)

// pool6For is the ipv6-pool the request allocates from: the request's
// (the user's or the Accept's), else the subscriber profile's; nil
// with the name when the name is set and the pool is gone.
func (v *poolsView) pool6For(req pipeline.AddressRequest) (*pool6, string) {
	name := req.IPv6Pool
	if name == "" {
		name = v.profile6(req)
	}
	return v.pools6[name], name
}

func (v *poolsView) pdPoolFor(req pipeline.AddressRequest) (*pdPool, string) {
	name := req.PDPool
	if name == "" {
		name = v.profilePDPool(req, v.profilePD)
	}
	return v.pdPools[name], name
}

// instance6 is the network instance a static IPv6 assignment outside
// any pool is routed in: the one the key's pools name (a subscriber
// profile's pools share one instance, the pool-instances verifier);
// "" with false when no pool names any, which refuses the assignment
// (rule 8a: nothing says the VRF).
func (v *poolsView) instance6(req pipeline.AddressRequest) (string, bool) {
	if p, _ := v.pool6For(req); p != nil {
		return p.instance, true
	}
	if p, _ := v.pdPoolFor(req); p != nil {
		return p.instance, true
	}
	if name := req.Pool; name == "" {
		name = v.profile4(req)
		if p := v.pools[name]; p != nil {
			return p.instance, true
		}
	} else if p := v.pools[name]; p != nil {
		return p.instance, true
	}
	return "", false
}

// Offer6 reserves the IA_NA and IA_PD the client asked for (rfc9915
// 18.3.1, 18.3.9) until the instant given: an arm the key already
// holds is kept (bound) or re-reserved (offered), its IAID following
// the client's (a new IAID from the same client takes the binding
// over, ADR 0040 point 7); a new arm is the static assignment when
// the request carries one, else the hint when it lies in the pool and
// is free, else the next free address or prefix. The verdict per IA
// says why nothing was reserved: no pool (the profile serves no such
// IA), exhausted, the hint held by another client, or the hint
// outside the pool under Exact (the Rebind's recreation, 18.3.5).
// Durable before it returns (RS-2).
func (a *Allocator) Offer6(req pipeline.AddressRequest, want pipeline.IA6Want, until time.Time) (pipeline.Binding, pipeline.IA6Result, error) {
	v := a.refresh()
	defer a.own(req.Key)()
	l, ok := a.get(req.Key)
	if !ok {
		l = &lease{circuit: req.Circuit}
	}
	next := *l
	var res pipeline.IA6Result
	if want.NA {
		na, st := a.offerNA(v, req, want, next.NA, until)
		res.NA = st
		if na != nil {
			next.NA = na
		}
	}
	if want.PD {
		pd, st := a.offerPD(v, req, want, next.PD, until)
		res.PD = st
		if pd != nil {
			next.PD = pd
		}
	}
	if req.DNS6 != nil {
		next.DNS6 = req.DNS6
	}
	if next.NA == l.NA && next.PD == l.PD {
		// Nothing reserved and nothing changed: no record.
		if ok {
			return v.resolve(l), res, nil
		}
		return pipeline.Binding{}, res, nil
	}
	if err := a.write(req.Key, &next); err != nil {
		// A new arm's claim goes with the refused record; an arm the
		// key held was re-reserved in place and claimed nothing.
		if l.NA == nil && next.NA != nil {
			a.space(key6+next.NA.Pool).drop(next.NA.Address.String(), req.Key)
		}
		if l.PD == nil && next.PD != nil {
			a.space(keyPD+next.PD.Pool).drop(next.PD.Prefix.String(), req.Key)
		}
		return pipeline.Binding{}, res, err
	}
	a.put(req.Key, &next)
	return v.resolve(&next), res, nil
}

// offerNA is Offer6's IA_NA half: a new arm's address is claimed in
// the pool's space for the caller's record. Caller owns the key.
func (a *Allocator) offerNA(v *poolsView, req pipeline.AddressRequest, want pipeline.IA6Want, cur *pipeline.Lease6, until time.Time) (*pipeline.Lease6, pipeline.IA6Status) {
	if cur != nil {
		arm := *cur
		arm.IAID, arm.DUID = want.NAIAID, want.DUID
		if !arm.Bound {
			arm.ExpiresAt, arm.ReleaseAt = until, until
		}
		return &arm, pipeline.IA6Reserved
	}
	p, name := v.pool6For(req)
	if name != "" && p == nil {
		return nil, pipeline.IA6NoPool
	}
	arm := &pipeline.Lease6{Pool: name, IAID: want.NAIAID, DUID: want.DUID, ExpiresAt: until, ReleaseAt: until}
	if req.IPv6Address != nil {
		// A static assignment (the local user's ipv6-address or
		// Framed-IPv6-Address): served inside the pool when it lies
		// there, standalone when another of the key's pools names the
		// instance, refused otherwise; never shared.
		ip := req.IPv6Address.To16()
		if p == nil || !p.prefix.Contains(ip) {
			if _, ok := v.instance6(req); !ok {
				return nil, pipeline.IA6NoPool
			}
			arm.Pool = ""
		}
		if !a.space(key6+arm.Pool).claim(ip.String(), req.Key) {
			return nil, pipeline.IA6Held
		}
		arm.Address = ip
		return arm, pipeline.IA6Reserved
	}
	if p == nil {
		return nil, pipeline.IA6NoPool
	}
	if hint := want.NAHint; hint != nil {
		hint = hint.To16()
		switch {
		case !p.prefix.Contains(hint) || reservedIID(hint):
			if want.Exact {
				return nil, pipeline.IA6NotOnLink
			}
		case v.interfaces6[p.instance][hint.String()] || !a.space(key6+name).claim(hint.String(), req.Key):
			if want.Exact {
				return nil, pipeline.IA6Held
			}
		default:
			arm.Address = hint
			return arm, pipeline.IA6Reserved
		}
	} else if want.Exact {
		// The Rebind's recreation of an IA with no address: a fresh
		// allocation under Rapid Commit (18.3.5).
		want.Exact = false
	}
	ip, ok := a.space(key6+name).next6(v, p, req.Key)
	if !ok {
		return nil, pipeline.IA6Exhausted
	}
	arm.Address = ip
	return arm, pipeline.IA6Reserved
}

// Grant6 records what an external DHCPv6 server granted the key (ADR
// 0040 point 8; the Grant of ADR 0039 point 4 for the IPv6 arms): each
// granted IA becomes the key's arm of that kind, offered until the
// instant given, unless the key's arm is already bound to the same
// address or prefix, when it stays bound and only the upstream arm
// moves (a renewal's Reply); an arm the grant does not name is left
// as it is. The arms are indexed under no pool; nothing checks they
// are free, the authority being the one allocator of its range. The
// granted arms carry the circuit's network instance (the lease's).
// Durable before it returns (RS-2).
func (a *Allocator) Grant6(req pipeline.AddressRequest, g pipeline.Grant6, until time.Time) (pipeline.Binding, error) {
	v := a.refresh()
	if g.NA == nil && g.PD == nil {
		return pipeline.Binding{}, fmt.Errorf("grant for %s names no IA_NA or IA_PD", req.Key)
	}
	if (g.NA != nil && (g.NA.Address == nil || g.NA.Address.To4() != nil)) || (g.PD != nil && g.PD.Prefix == nil) {
		return pipeline.Binding{}, fmt.Errorf("grant for %s names no ipv6 address or prefix", req.Key)
	}
	defer a.own(req.Key)()
	l, ok := a.get(req.Key)
	if !ok {
		l = &lease{circuit: req.Circuit, identity: req.ClientIdentity}
	}
	next := *l
	arm := func(cur *pipeline.Lease6, ga *pipeline.Grant6Arm, same bool) *pipeline.Lease6 {
		out := &pipeline.Lease6{IAID: ga.IAID, DUID: ga.DUID, Address: ga.Address, Prefix: ga.Prefix, ExpiresAt: until, ReleaseAt: until}
		if cur != nil && cur.Bound && same {
			c := *cur
			out = &c
			out.IAID, out.DUID = ga.IAID, ga.DUID
		}
		out.Pool = ""
		out.UpstreamDUID, out.UpstreamExpiresAt, out.UpstreamPreferredUntil, out.UpstreamRenewalAt = g.Server, ga.ExpiresAt, ga.PreferredUntil, ga.RenewalAt
		return out
	}
	if g.NA != nil {
		g.NA.Address = g.NA.Address.To16()
		next.NA = arm(l.NA, g.NA, l.NA != nil && l.NA.Address.Equal(g.NA.Address))
	}
	if g.PD != nil {
		g.PD.Prefix = canonical(g.PD.Prefix)
		next.PD = arm(l.PD, g.PD, l.PD != nil && l.PD.Prefix != nil && l.PD.Prefix.String() == g.PD.Prefix.String())
	}
	if g.DNS != nil {
		next.DNS6 = g.DNS
	}
	next.instance = g.NetworkInstance
	if err := a.write(req.Key, &next); err != nil {
		return pipeline.Binding{}, err
	}
	if l.NA != nil && next.NA != l.NA {
		a.space(key6+l.NA.Pool).drop(l.NA.Address.String(), req.Key)
	}
	if l.PD != nil && next.PD != l.PD {
		a.space(keyPD+l.PD.Pool).drop(l.PD.Prefix.String(), req.Key)
	}
	if next.NA != nil {
		a.space(key6).set(next.NA.Address.String(), req.Key)
	}
	if next.PD != nil {
		a.space(keyPD).set(next.PD.Prefix.String(), req.Key)
	}
	a.put(req.Key, &next)
	return v.resolve(&next), nil
}

// offerPD is Offer6's IA_PD half, claiming as offerNA does. Caller
// owns the key.
func (a *Allocator) offerPD(v *poolsView, req pipeline.AddressRequest, want pipeline.IA6Want, cur *pipeline.Lease6, until time.Time) (*pipeline.Lease6, pipeline.IA6Status) {
	if cur != nil {
		arm := *cur
		arm.IAID, arm.DUID = want.PDIAID, want.DUID
		if !arm.Bound {
			arm.ExpiresAt, arm.ReleaseAt = until, until
		}
		return &arm, pipeline.IA6Reserved
	}
	p, name := v.pdPoolFor(req)
	if name != "" && p == nil {
		return nil, pipeline.IA6NoPool
	}
	arm := &pipeline.Lease6{Pool: name, IAID: want.PDIAID, DUID: want.DUID, ExpiresAt: until, ReleaseAt: until}
	if req.DelegatedPrefix != nil {
		// A static delegated prefix (Delegated-IPv6-Prefix or the local
		// user's delegated-prefix): inside the pool at any length, or
		// standalone with the instance from another pool.
		pfx := canonical(req.DelegatedPrefix)
		if p == nil || !p.prefix.Contains(pfx.IP) {
			if _, ok := v.instance6(req); !ok {
				return nil, pipeline.IA6NoPool
			}
			arm.Pool = ""
		}
		if !a.space(keyPD+arm.Pool).claim(pfx.String(), req.Key) {
			return nil, pipeline.IA6Held
		}
		arm.Prefix = pfx
		return arm, pipeline.IA6Reserved
	}
	if p == nil {
		return nil, pipeline.IA6NoPool
	}
	if hint := want.PDHint; hint != nil {
		hint = canonical(hint)
		ones, _ := hint.Mask.Size()
		switch {
		case ones != p.delegatedLen || !p.prefix.Contains(hint.IP):
			if want.Exact {
				return nil, pipeline.IA6NotOnLink
			}
		case !a.space(keyPD+name).claim(hint.String(), req.Key):
			if want.Exact {
				return nil, pipeline.IA6Held
			}
		default:
			arm.Prefix = hint
			return arm, pipeline.IA6Reserved
		}
	}
	pfx, ok := a.space(keyPD+name).nextPD(p, req.Key)
	if !ok {
		return nil, pipeline.IA6Exhausted
	}
	arm.Prefix = pfx
	return arm, pipeline.IA6Reserved
}

// next6 claims the next free address of the pool: the cursor, then a
// sweep from the first identifier for the holes released since, the
// cursor moving in both (next4's circular next fit). The subnet-router
// anycast (identifier zero), the
// reserved identifiers and the instance's interface addresses (the
// gateway inside the prefix) are never handed out.
func (sp *space) next6(v *poolsView, p *pool6, key string) (net.IP, bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	first := net.IP(append([]byte{}, p.prefix.IP.To16()...))
	claim := func(ip net.IP) bool {
		return !reservedIID(ip) && !v.interfaces6[p.instance][ip.String()] && sp.claimLocked(ip.String(), key)
	}
	cur := sp.cursor6
	if cur == nil {
		cur = increment(first)
	}
	for ; p.prefix.Contains(cur); cur = increment(cur) {
		sp.cursor6 = increment(cur)
		if claim(cur) {
			return cur, true
		}
	}
	for cur := increment(first); p.prefix.Contains(cur); cur = increment(cur) {
		sp.cursor6 = increment(cur)
		if claim(cur) {
			return cur, true
		}
	}
	return nil, false
}

// nextPD claims the next free prefix of the pool at its delegated
// length: the aggregate's prefixes in order from the cursor, then from
// the first, the cursor moving in both (next4's circular next fit).
func (sp *space) nextPD(p *pdPool, key string) (*net.IPNet, bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	ones, _ := p.prefix.Mask.Size()
	count := uint64(1) << uint(p.delegatedLen-ones)
	cur := sp.cursorPD
	for ; cur < count; cur++ {
		sp.cursorPD = cur + 1
		if pfx := nthPrefix(p, cur); sp.claimLocked(pfx.String(), key) {
			return pfx, true
		}
	}
	for cur := uint64(0); cur < count; cur++ {
		sp.cursorPD = cur + 1
		if pfx := nthPrefix(p, cur); sp.claimLocked(pfx.String(), key) {
			return pfx, true
		}
	}
	return nil, false
}

// nthPrefix is the k-th prefix of delegatedLen inside the aggregate.
func nthPrefix(p *pdPool, k uint64) *net.IPNet {
	ip := append(net.IP{}, p.prefix.IP.To16()...)
	shift := 128 - p.delegatedLen
	hi := binary.BigEndian.Uint64(ip[0:8])
	lo := binary.BigEndian.Uint64(ip[8:16])
	// k << shift as a 128-bit value added to the aggregate.
	var addHi, addLo uint64
	switch {
	case shift >= 64:
		addHi = k << uint(shift-64)
	default:
		addLo = k << uint(shift)
		addHi = k >> uint(64-shift)
	}
	// No carry out of the low word: the aggregate's bits below its
	// length are zero and k << shift stays inside the aggregate, so the
	// addition never overflows the low 64 bits.
	hi2, lo2 := hi+addHi, lo+addLo
	binary.BigEndian.PutUint64(ip[0:8], hi2)
	binary.BigEndian.PutUint64(ip[8:16], lo2)
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(p.delegatedLen, 128)}
}

// increment is the next address.
func increment(ip net.IP) net.IP {
	out := append(net.IP{}, ip.To16()...)
	for i := 15; i >= 0; i-- {
		out[i]++
		if out[i] != 0 {
			break
		}
	}
	return out
}

// reservedIID reports an interface identifier a server MUST NOT assign
// (rfc9915 13.1; the IANA reserved identifiers registry of rfc5453 and
// rfc7136): the subnet-router anycast (zero, rfc4291 2.6.1), the
// identifiers derived from the IANA Ethernet block (0200:5EFF:FE00:0000
// to 0200:5EFF:FEFF:FFFF, less 0200:5EFF:FE00:5213 which is unreserved),
// and the reserved subnet anycast identifiers (FDFF:FFFF:FFFF:FF80 to
// FDFF:FFFF:FFFF:FFFF, rfc2526).
func reservedIID(ip net.IP) bool {
	iid := binary.BigEndian.Uint64(ip.To16()[8:16])
	switch {
	case iid == 0:
		return true
	case iid >= 0x02005EFFFE000000 && iid <= 0x02005EFFFEFFFFFF && iid != 0x02005EFFFE005213:
		return true
	case iid >= 0xFDFFFFFFFFFFFF80:
		return true
	}
	return false
}

// canonical masks a prefix to its length and widens it to 16 octets.
func canonical(p *net.IPNet) *net.IPNet {
	ones, _ := p.Mask.Size()
	mask := net.CIDRMask(ones, 128)
	return &net.IPNet{IP: p.IP.To16().Mask(mask), Mask: mask}
}

// Bind6 commits the reserved arms named with the Reply's lifetimes and
// extends bound ones (rfc9915 18.3.1, 18.3.2, 18.3.4, 18.3.5); a
// retired arm bound again is live again. The record is written before
// the Reply that announces it (RS-2).
func (a *Allocator) Bind6(key string, na, pd bool, l6 pipeline.Lifetimes6) (pipeline.Binding, error) {
	v := a.refresh()
	defer a.own(key)()
	l, ok := a.get(key)
	if !ok {
		return pipeline.Binding{}, fmt.Errorf("no binding for %s", key)
	}
	next := *l
	set := func(arm *pipeline.Lease6) *pipeline.Lease6 {
		b := *arm
		b.Bound, b.Retired = true, false
		b.PreferredUntil, b.ExpiresAt, b.ReleaseAt, b.RenewalAt, b.RebindingAt = l6.PreferredUntil, l6.ExpiresAt, l6.ReleaseAt, l6.RenewalAt, l6.RebindingAt
		return &b
	}
	if na {
		if next.NA == nil {
			return pipeline.Binding{}, fmt.Errorf("no IA_NA reserved for %s", key)
		}
		next.NA = set(next.NA)
	}
	if pd {
		if next.PD == nil {
			return pipeline.Binding{}, fmt.Errorf("no IA_PD reserved for %s", key)
		}
		next.PD = set(next.PD)
	}
	if err := a.write(key, &next); err != nil {
		return pipeline.Binding{}, err
	}
	a.put(key, &next)
	return v.resolve(&next), nil
}

// Decline6 withholds an IA_NA address the client found in use (rfc9915
// 18.3.8: "SHOULD mark the addresses declined by the client so that
// those addresses are not assigned to other clients") until the instant
// given, in every ipv6-pool whose prefix holds it, and frees the key's
// IA_NA arm when it is that address.
func (a *Allocator) Decline6(key string, ip net.IP, until time.Time) {
	ip = ip.To16()
	for _, p := range a.refresh().pools6 {
		if p.prefix.Contains(ip) {
			a.space(key6+p.name).withhold(ip.String(), until)
		}
	}
	defer a.own(key)()
	if l, ok := a.get(key); ok && l.NA != nil && l.NA.Address.Equal(ip) {
		a.space(key6+l.NA.Pool).withhold(ip.String(), until)
		a.releaseArm(key, pipeline.ArmNA)
	}
}

// OnLink6 is the Confirm test (rfc9915 18.3.3): whether an address is
// appropriate for the link, which is the prefix of the ipv6-pool the
// key allocates from or the static address the key holds. known is
// false when the server has nothing to test against, which is the
// "MUST NOT send a Reply" case.
func (a *Allocator) OnLink6(req pipeline.AddressRequest, ip net.IP) (onLink, known bool) {
	v := a.refresh()
	ip = ip.To16()
	if l, ok := a.get(req.Key); ok && l.NA != nil && l.NA.Address.Equal(ip) {
		return true, true
	}
	if req.IPv6Address != nil && req.IPv6Address.To16().Equal(ip) {
		return true, true
	}
	p, _ := v.pool6For(req)
	if p == nil {
		return false, false
	}
	return p.prefix.Contains(ip), true
}

// ReleaseArm frees one arm of the key's binding and keeps the rest; a
// binding with nothing left goes (its deletion record). The IPv4 arm
// becomes the key's previous address (rfc2131 4.3.4).
func (a *Allocator) ReleaseArm(key string, arm pipeline.Arm) {
	defer a.own(key)()
	a.releaseArm(key, arm)
}

// releaseArm is ReleaseArm for a caller that owns the key.
func (a *Allocator) releaseArm(key string, arm pipeline.Arm) {
	l, ok := a.get(key)
	if !ok {
		return
	}
	next := *l
	switch arm {
	case pipeline.ArmIPv4:
		if l.Address == nil {
			return
		}
		a.space(l.Pool).drop(l.Address.String(), key)
		a.setPrevious(key, l.Address)
		// The SLAAC arm stays with the IPv6 ones: an IPoE session keeps
		// its /64 when its IPv4 lease goes (ADR 0104). Dropped here it
		// left the record while its claim on the prefix stayed, and the
		// subscriber's next session was refused its own static prefix.
		next.Binding = pipeline.Binding{NA: l.NA, PD: l.PD, SLAAC: l.SLAAC, DNS6: l.DNS6}
		next.netmask, next.dns, next.instance = nil, nil, ""
	case pipeline.ArmNA:
		if l.NA == nil {
			return
		}
		a.space(key6+l.NA.Pool).drop(l.NA.Address.String(), key)
		next.NA = nil
	case pipeline.ArmPD:
		if l.PD == nil {
			return
		}
		a.space(keyPD+l.PD.Pool).drop(l.PD.Prefix.String(), key)
		next.PD = nil
	case pipeline.ArmSLAAC:
		if l.SLAAC == nil {
			return
		}
		a.space(keyPD+l.SLAAC.Pool).drop(l.SLAAC.Prefix.String(), key)
		next.SLAAC = nil
	}
	if !next.Held() {
		a.put(key, nil)
		a.erase(key)
		return
	}
	if err := a.write(key, &next); err != nil {
		a.log.Error("lease record failed after an arm was released", "key", key, "arm", arm.String(), "err", err)
	}
	a.put(key, &next)
}

// RetireArm marks an IPv6 arm as ended by the server (the operator
// cleared the family): no longer bound, kept with its instants so the
// client's next Renew or Rebind is answered with lifetimes 0 (rfc9915
// 18.2.10.1; ADR 0040 point 6) and the valid lifetime still frees it.
// The IPv4 arm has no retirement: a DHCPv4 renewal of a released lease
// is NAKed (rfc2131 4.3.2), which is that protocol's retirement.
func (a *Allocator) RetireArm(key string, arm pipeline.Arm) {
	defer a.own(key)()
	l, ok := a.get(key)
	if !ok {
		return
	}
	next := *l
	switch arm {
	case pipeline.ArmNA:
		if l.NA == nil || !l.NA.Bound {
			return
		}
		b := *l.NA
		b.Bound, b.Retired = false, true
		next.NA = &b
	case pipeline.ArmPD:
		if l.PD == nil || !l.PD.Bound {
			return
		}
		b := *l.PD
		b.Bound, b.Retired = false, true
		next.PD = &b
	default:
		a.releaseArm(key, arm)
		return
	}
	if err := a.write(key, &next); err != nil {
		a.log.Error("lease record failed after an arm was retired", "key", key, "arm", arm.String(), "err", err)
		return
	}
	a.put(key, &next)
}

// slaacPoolFor is the pd-pool a PPP session's SLAAC /64 comes from: the
// request's (the user's slaac-pool or the Accept's Framed-IPv6-Pool,
// rfc6911 2.4), else the subscriber profile's slaac-pool; nil with the
// name when the name is set and the pool is gone.
func (v *poolsView) slaacPoolFor(req pipeline.AddressRequest) (*pdPool, string) {
	name := req.SLAACPool
	if name == "" {
		name = v.profilePDPool(req, v.profileSLAAC)
	}
	return v.pdPools[name], name
}

// OfferSLAAC reserves the SLAAC /64 of a PPP session (issue #205; ADR
// 0041 amendment point 2; research/pppoe.md PP-99, PP-108, PP-109)
// until the instant given: the arm the key already holds is kept; a
// static prefix (Framed-IPv6-Prefix below /128 or the user's
// slaac-prefix) is served inside the pool when it lies there, else on
// its own in the instance the key's pools name (refused when none
// does, rule 8a); otherwise the next free prefix of the pool, which is
// a pd-pool of delegated-length 64 (the verifier holds the length). A
// request with neither a prefix nor a pool reserves nothing and is not
// an error: the link advertises no prefix. The prefix is indexed under
// the pd-pool key space, so a pool named as both kinds never hands the
// same prefix out twice. Durable before it returns (RS-2).
func (a *Allocator) OfferSLAAC(req pipeline.AddressRequest, until time.Time) (pipeline.Binding, error) {
	v := a.refresh()
	defer a.own(req.Key)()
	l, ok := a.get(req.Key)
	if !ok {
		l = &lease{circuit: req.Circuit}
	}
	if l.SLAAC != nil {
		return v.resolve(l), nil
	}
	p, name := v.slaacPoolFor(req)
	if name != "" && p == nil { // covskip: the slaac-pool leafref and the pool-instances verifier refuse a profile naming a pool that is not configured
		return pipeline.Binding{}, fmt.Errorf("slaac-pool %q is not configured", name)
	}
	arm := &pipeline.Lease6{Pool: name, ExpiresAt: until, ReleaseAt: until}
	switch {
	case req.SLAACPrefix != nil:
		pfx := canonical(req.SLAACPrefix)
		if ones, _ := pfx.Mask.Size(); ones != 64 {
			// rfc4862 5.5.3 d: the prefix length plus PPP's 64-bit
			// interface identifier is 128.
			return pipeline.Binding{}, fmt.Errorf("slaac prefix %s is not a /64", pfx)
		}
		if p == nil || !p.prefix.Contains(pfx.IP) {
			if _, ok := v.instance6(req); !ok {
				return pipeline.Binding{}, fmt.Errorf("slaac prefix %s lies in no pool and no pool names the key's network instance", pfx)
			}
			arm.Pool = ""
		}
		if !a.space(keyPD+arm.Pool).claim(pfx.String(), req.Key) {
			return pipeline.Binding{}, fmt.Errorf("slaac prefix %s is held by another subscriber", pfx)
		}
		arm.Prefix = pfx
	case p == nil:
		if ok {
			return v.resolve(l), nil
		}
		return pipeline.Binding{}, nil
	default:
		pfx, ok := a.space(keyPD+name).nextPD(p, req.Key)
		if !ok {
			return pipeline.Binding{}, fmt.Errorf("slaac-pool %s is exhausted", name)
		}
		arm.Prefix = pfx
	}
	next := *l
	next.SLAAC = arm
	if err := a.write(req.Key, &next); err != nil {
		a.space(keyPD+arm.Pool).drop(arm.Prefix.String(), req.Key)
		return pipeline.Binding{}, err
	}
	a.put(req.Key, &next)
	return v.resolve(&next), nil
}

// BindSLAAC binds the reserved SLAAC arm at the IPv6CP Configure-Ack
// with zero instants: held for the session's life as the PPP IPv4
// lease is (research/pppoe.md, IPCP addressing), freed by the one
// routine, by IPv6CP's This-Layer-Down or by the family sweep.
func (a *Allocator) BindSLAAC(key string) (pipeline.Binding, error) {
	v := a.refresh()
	defer a.own(key)()
	l, ok := a.get(key)
	if !ok || l.SLAAC == nil {
		return pipeline.Binding{}, fmt.Errorf("no slaac prefix reserved for %s", key)
	}
	next := *l
	b := *l.SLAAC
	b.Bound, b.Retired = true, false
	b.PreferredUntil, b.ExpiresAt, b.ReleaseAt, b.RenewalAt, b.RebindingAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}, time.Time{}
	next.SLAAC = &b
	if err := a.write(key, &next); err != nil {
		return pipeline.Binding{}, err
	}
	a.put(key, &next)
	return v.resolve(&next), nil
}
