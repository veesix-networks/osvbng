// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
	"layeh.com/radius/rfc6911"
	"layeh.com/radius/vendors/microsoft"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The Access-Accept onto the AuthResult (research/radius.md, "What the
// Access-Accept carries onto the AuthResult, and precedence"): a table
// from attribute to field, read by type and never by position (rfc2865
// sec 5), the RADIUS values sitting where the local user's leaves do.
// An Accept with no attributes is a plain accept.

// The veesix ::networks vendor attributes under the private enterprise
// number (research/radius.md Decisions 3): Veesix-Service-Profile (1),
// read ahead of Filter-Id (rfc2865 5.11), and Veesix-Upstream-Rate (2)
// and Veesix-Downstream-Rate (3), 32-bit integers in kbit/s that
// override the rate of the named profile's policer in that direction
// for the session (ADR 0060 point 7). The kbps-to-bps conversion
// happens once, in the reader (research/qos.md option 7, QOS-28: v0
// handed bps to a kbps API for months); the core and the contract
// speak bits per second.
const (
	veesixVendorID       = 66471
	veesixServiceProfile = 1
	veesixUpstreamRate   = 2
	veesixDownstreamRate = 3
	// Veesix-Nat-Pool (ADR 0062 point 10): a string naming a configured
	// CGNAT pool over the service profile's, in an Accept and a CoA.
	veesixNatPool = 4
	// Veesix-L2GW-Handoff-Group (string), -SVLAN and -CVLAN (integers):
	// where a wholesale line leaves, in an Accept, and the resolved
	// values in accounting (ADR 0091 point 5, L2GW-4, L2GW-7).
	veesixL2gwHandoffGroup = 5
	veesixL2gwSvlan        = 6
	veesixL2gwCvlan        = 7
	// Veesix-BFD (ADR 0109 point 5): an integer, 0 for off and 1 for
	// on, over the service profile's bfd enabled leaf for the session,
	// in an Accept and a CoA.
	veesixBfd = 8
	// Veesix-Network-Instance (string, ADR 0124 points 2 and 3): the
	// instance the session is routed in, which its pool must be in; in
	// a Disconnect or a CoA it identifies, beside the address.
	veesixNetworkInstance = 9
	// Veesix-Upstream-Policer, -Downstream-Policer and
	// -Downstream-Scheduler (strings, ADR 0124 point 4): a configured
	// policer per direction or a scheduler profile downstream, over the
	// service profile's, in an Accept and a CoA.
	veesixUpstreamPolicer     = 10
	veesixDownstreamPolicer   = 11
	veesixDownstreamScheduler = 12
	kbps                      = 1000
)

// The attribute types the reader handles; anything else in an Accept
// is counted and skipped (rfc2865 sec 5: a client MAY ignore
// attributes of unknown type; the deferred sets are unknown to this
// step).
var acceptKnown = map[radius.Type]bool{
	rfc2865.ServiceType_Type: true, rfc2865.FramedProtocol_Type: true, rfc2865.FramedIPAddress_Type: true,
	rfc2865.FramedIPNetmask_Type: true, rfc2865.FramedRoute_Type: true, rfc2865.FilterID_Type: true,
	rfc2865.SessionTimeout_Type: true, rfc2865.IdleTimeout_Type: true, rfc2865.Class_Type: true,
	rfc2865.UserName_Type: true, rfc2865.ReplyMessage_Type: true, rfc2865.VendorSpecific_Type: true,
	rfc2865.ProxyState_Type: true, rfc2869.FramedPool_Type: true, rfc2869.AcctInterimInterval_Type: true,
	rfc2869.MessageAuthenticator_Type: true,
	// The IPv6 set (RAD-72 to RAD-74; ADR 0040 point 7).
	rfc3162.FramedIPv6Prefix_Type: true, rfc3162.FramedIPv6Pool_Type: true, rfc3162.FramedInterfaceID_Type: true, rfc4818.DelegatedIPv6Prefix_Type: true,
	rfc3162.FramedIPv6Route_Type:   true,
	rfc6911.FramedIPv6Address_Type: true, rfc6911.DNSServerIPv6Address_Type: true,
	rfc6911.DelegatedIPv6PrefixPool_Type: true, rfc6911.StatefulIPv6AddressPool_Type: true,
}

// addressAttribute is what rfc2809 9 calls the address assignment
// attributes, which an Accept with a usable tunnel set has ignored
// (L2TP-RAD-51): the addresses, their pools, their routes, the
// interface identifier and the IPv6 DNS servers. The IPv4 DNS pair is
// a Microsoft VSA and is cleared after the table reads it.
var addressAttribute = map[radius.Type]bool{
	rfc2865.FramedIPAddress_Type: true, rfc2865.FramedIPNetmask_Type: true, rfc2865.FramedRoute_Type: true,
	rfc2869.FramedPool_Type: true, rfc3162.FramedIPv6Prefix_Type: true, rfc3162.FramedIPv6Pool_Type: true,
	rfc3162.FramedInterfaceID_Type: true, rfc3162.FramedIPv6Route_Type: true, rfc4818.DelegatedIPv6Prefix_Type: true,
	rfc6911.FramedIPv6Address_Type: true, rfc6911.DNSServerIPv6Address_Type: true, rfc6911.DelegatedIPv6PrefixPool_Type: true,
	rfc6911.StatefulIPv6AddressPool_Type: true,
}

// names is what the reader checks a selection against: the pools of
// every kind and the service profiles of the running configuration.
type names struct {
	pools, pools6, pdPools, profiles map[string]bool
	// natPools are the nat module's pools (ADR 0062 point 10).
	natPools map[string]bool
	// The network instances, and the qos module's policers and
	// scheduler profiles (ADR 0124).
	instances, policers, schedulers map[string]bool
}

// readAccept fills the AuthResult from the Accept, or reports why the
// Accept is treated as a reject: a Service-Type other than Framed or a
// Framed-Protocol other than PPP (rfc2865 1.1, 5.6: an unsupported
// service MUST be treated as an Access-Reject), a pool or a service
// profile the configuration lacks (rule 8a: refused by name).
//
// requestAuth is the Request Authenticator of the Access-Request the
// Accept answers, which Tunnel-Password is hidden with (rfc2868 3.5).
// inUse is the Tunnel-Type of the tunnel a terminated session arrived
// through, zero for any other session.
func (pr *Provider) readAccept(p *radius.Packet, s *server, n names, requestAuth []byte, inUse uint32) (pipeline.AuthResult, error) {
	var res pipeline.AuthResult
	var secret []byte
	if s != nil {
		secret = s.secret
	}
	if inUse != 0 {
		// A tunnel terminator (rfc2868 3.1; ADR 0074 point 4 as amended
		// 2026-12-06): an Accept whose Tunnel-Types include the protocol
		// in use authorises the session, typically by echoing the hint
		// the Access-Request sent, and its tunnel attributes are
		// ignored; one whose every Tunnel-Type is another protocol
		// SHOULD be treated as a reject. Nothing is handed off here, so
		// the addresses stay the Accept's.
		if raw, present := decodeTunnels(p, secret, requestAuth, pr.drop); present {
			if !slices.ContainsFunc(raw, func(r *rawSet) bool { return r.hasType && r.set.Type == inUse }) {
				return res, fmt.Errorf("no Tunnel-Type of the accept is the protocol in use, %d (rfc2868 3.1)", inUse)
			}
			pr.drop("tunnel attributes ignored on a tunnel terminator")
			kept := &radius.Packet{Code: p.Code, Identifier: p.Identifier, Authenticator: p.Authenticator, Secret: p.Secret}
			for _, avp := range p.Attributes {
				if !tunnelAttribute[avp.Type] {
					kept.Attributes = append(kept.Attributes, avp)
				}
			}
			p = kept
		}
	}
	tunnels, present := pr.readTunnels(p, secret, requestAuth)
	if present && len(tunnels) == 0 {
		// ADR 0074 point 4, past rfc2868 3.1's MUST (which covers only an
		// Accept whose every Tunnel-Type is unsupported): an Accept that
		// asks for a tunnel and names none this CP can use is no
		// subscriber to terminate here.
		return res, fmt.Errorf("the accept carries tunnel attributes and no usable tunnel set (ADR 0074 point 4)")
	}
	if len(tunnels) > 0 {
		// rfc2809 9 (L2TP-RAD-51): with a tunnel the NAS MUST ignore the
		// address assignment attributes, which the tunnel server answers
		// for; they are taken out before the table below reads anything,
		// so a pool this CP lacks is ignored too, never a refusal.
		kept := &radius.Packet{Code: p.Code, Identifier: p.Identifier, Authenticator: p.Authenticator, Secret: p.Secret}
		for _, avp := range p.Attributes {
			if addressAttribute[avp.Type] {
				pr.drop("address attribute ignored with a tunnel set")
				continue
			}
			kept.Attributes = append(kept.Attributes, avp)
		}
		p = kept
		res.Tunnels = tunnels
	}
	for _, avp := range p.Attributes {
		if !acceptKnown[avp.Type] && !tunnelAttribute[avp.Type] {
			// The server's unknown-attributes leaf (rfc2865 sec 5); a
			// reader without a server (the tests) counts nowhere.
			if s != nil {
				s.count("unknown-attributes")
			}
			pr.log.Debug("accept attribute skipped", "type", int(avp.Type))
		}
	}
	if st, err := rfc2865.ServiceType_Lookup(p); err == nil && st != rfc2865.ServiceType_Value_FramedUser {
		return res, fmt.Errorf("unsupported Service-Type %d in the accept (rfc2865 5.6)", st)
	}
	if fp, err := rfc2865.FramedProtocol_Lookup(p); err == nil && fp != rfc2865.FramedProtocol_Value_PPP {
		return res, fmt.Errorf("unsupported Framed-Protocol %d in the accept (rfc2865 5.7)", fp)
	}
	// Framed-IP-Address (5.8): 0xFFFFFFFE (the NAS selects) and
	// 0xFFFFFFFF (the user selects) both mean the allocator decides
	// from the pool; any other value is the static address.
	if ip, err := rfc2865.FramedIPAddress_Lookup(p); err == nil {
		switch ip4 := ip.To4(); {
		case ip4 == nil: // covskip: a 4 octet attribute always converts
		case ip4.Equal(net.IPv4(255, 255, 255, 254)), ip4.Equal(net.IPv4bcast):
		default:
			res.IPv4Address = ip4
		}
	}
	if mask, err := rfc2865.FramedIPNetmask_Lookup(p); err == nil {
		if res.IPv4Address == nil {
			pr.drop("framed-ip-netmask without an address ignored")
		} else {
			res.IPv4Netmask = net.IPMask(mask.To4())
		}
	}
	if pool, err := rfc2869.FramedPool_LookupString(p); err == nil {
		if !n.pools[pool] {
			return res, fmt.Errorf("Framed-Pool %q names no configured pool (rfc2869 5.18)", pool)
		}
		res.IPv4Pool = pool
	}
	routes, _ := rfc2865.FramedRoute_GetStrings(p)
	for _, r := range routes {
		prefix, tag, err := framedRoute(r)
		if err != nil {
			pr.drop("framed-route not parseable")
			pr.sample.Warn("framed-route skipped", "text", r, "err", err)
			continue
		}
		res.FramedRoutes = append(res.FramedRoutes, prefix)
		res.SetFramedRouteTag(prefix, tag)
	}
	routes6, _ := rfc3162.FramedIPv6Route_GetStrings(p)
	for _, r := range routes6 {
		prefix, tag, err := framedRoute6(r)
		if err != nil {
			pr.drop("framed-ipv6-route not parseable")
			pr.sample.Warn("framed-ipv6-route skipped", "text", r, "err", err)
			continue
		}
		res.FramedRoutes = append(res.FramedRoutes, prefix)
		res.SetFramedRouteTag(prefix, tag)
	}
	vsa := veesixAttributes(p)
	if profile, ok := vsa[veesixServiceProfile]; ok {
		if fid, err := rfc2865.FilterID_LookupString(p); err == nil && fid != string(profile) {
			pr.drop("filter-id shadowed by veesix-service-profile")
		}
		if !n.profiles[string(profile)] {
			return res, fmt.Errorf("Veesix-Service-Profile %q names no configured service profile", profile)
		}
		res.ServiceProfile = string(profile)
	} else if fid, err := rfc2865.FilterID_LookupString(p); err == nil {
		if !n.profiles[fid] {
			return res, fmt.Errorf("Filter-Id %q names no configured service profile (rfc2865 5.11)", fid)
		}
		res.ServiceProfile = fid
	}
	// Veesix-Nat-Pool (ADR 0062 point 10): a pool the running
	// configuration lacks is an Accept treated as a reject, as a
	// profile the configuration lacks is (rule 8a).
	// A handed-off session gets no L3 service and a pool it would not
	// use is never a refusal (ADR 0079 point 14).
	if _, ok := vsa[veesixNatPool]; ok && len(res.Tunnels) > 0 {
		pr.drop("veesix-nat-pool ignored with a tunnel set")
	} else if pool, ok := vsa[veesixNatPool]; ok {
		if !n.natPools[string(pool)] {
			return res, fmt.Errorf("Veesix-Nat-Pool %q names no configured pool", pool)
		}
		res.NatPool = string(pool)
	}
	// The instance and the QoS policy (ADR 0124 points 2 and 4): a name
	// the configuration lacks is an Accept treated as a reject (rule
	// 8a), as a pool's is; a handed-off session gets no L3 service, so
	// with a tunnel set they are ignored and counted (ADR 0079 point 14,
	// as for the NAT pool).
	for _, a := range []struct {
		sub   byte
		name  string
		known map[string]bool
		dst   *string
	}{
		{veesixNetworkInstance, "Veesix-Network-Instance", n.instances, &res.NetworkInstance},
		{veesixUpstreamPolicer, "Veesix-Upstream-Policer", n.policers, &res.UpstreamPolicer},
		{veesixDownstreamPolicer, "Veesix-Downstream-Policer", n.policers, &res.DownstreamPolicer},
		{veesixDownstreamScheduler, "Veesix-Downstream-Scheduler", n.schedulers, &res.DownstreamScheduler},
	} {
		body, ok := vsa[a.sub]
		switch {
		case !ok:
		case len(res.Tunnels) > 0:
			pr.drop(strings.ToLower(a.name) + " ignored with a tunnel set")
		case !a.known[string(body)]:
			return res, fmt.Errorf("%s %q names nothing configured", a.name, body)
		default:
			*a.dst = string(body)
		}
	}
	if t, err := rfc2865.SessionTimeout_Lookup(p); err == nil {
		res.SessionTimeout = uint32(t)
	}
	if t, err := rfc2865.IdleTimeout_Lookup(p); err == nil {
		res.IdleTimeout = uint32(t)
	}
	// Acct-Interim-Interval MUST NOT be below 60 (rfc2869 5.16): a
	// lower value is floored with a counter, never sent back as is.
	if iv, err := rfc2869.AcctInterimInterval_Lookup(p); err == nil {
		if iv < 60 {
			pr.drop("acct-interim-interval floored at 60")
			iv = 60
		}
		res.AcctInterimInterval = uint32(iv)
	}
	// The standard set has no IPv4 DNS attribute; the Microsoft pair
	// (rfc2548 2.7.6, 2.7.7) is what servers send, primary first.
	if dns, err := microsoft.MSPrimaryDNSServer_Lookup(p); err == nil {
		res.DNS = append(res.DNS, dns.To4())
	}
	if dns, err := microsoft.MSSecondaryDNSServer_Lookup(p); err == nil {
		res.DNS = append(res.DNS, dns.To4())
	}
	if len(res.Tunnels) > 0 && res.DNS != nil {
		pr.drop("address attribute ignored with a tunnel set")
		res.DNS = nil
	}
	if err := readIPv6(p, n, &res, pr.drop); err != nil {
		return res, err
	}
	// The rate VSAs (ADR 0060 point 7): a four-octet integer in kbit/s,
	// converted to bits per second here and nowhere else; any other
	// length is not a rate and is counted, never guessed.
	for _, r := range []struct {
		sub  byte
		dst  *uint64
		name string
	}{{veesixUpstreamRate, &res.UpstreamRateBps, "veesix-upstream-rate"}, {veesixDownstreamRate, &res.DownstreamRateBps, "veesix-downstream-rate"}} {
		body, ok := vsa[r.sub]
		if !ok {
			continue
		}
		if len(body) != 4 {
			pr.drop(r.name + " is not a 32 bit integer")
			continue
		}
		*r.dst = uint64(binary.BigEndian.Uint32(body)) * kbps
	}
	// Veesix-BFD (ADR 0109 point 5): a four-octet integer, 0 or 1. Any
	// other length or value is not an answer and is counted, never
	// guessed, as a malformed rate is: the profile's leaf then applies.
	if body, ok := vsa[veesixBfd]; ok {
		if on, ok := bfdValue(body); ok {
			res.Bfd = &on
		} else {
			pr.drop("veesix-bfd is not the integer 0 or 1")
		}
	}
	// The L2GW attributes (ADR 0091 point 5): where a wholesale line
	// leaves. The group is a name the l2gw frontend resolves (and
	// refuses when unknown, L2GW-4); a VLAN is a four-octet integer in
	// 1 to 4094 (TR-459 R-138), and anything else is an answer that
	// cannot be used, refused rather than guessed (rule 8a).
	if g, ok := vsa[veesixL2gwHandoffGroup]; ok {
		res.L2gwHandoffGroup = string(g)
	}
	for _, v := range []struct {
		sub  byte
		dst  *uint32
		name string
	}{{veesixL2gwSvlan, &res.L2gwSvlan, "Veesix-L2GW-SVLAN"}, {veesixL2gwCvlan, &res.L2gwCvlan, "Veesix-L2GW-CVLAN"}} {
		body, ok := vsa[v.sub]
		if !ok {
			continue
		}
		if len(body) != 4 {
			return res, fmt.Errorf("%s is not a 32 bit integer", v.name)
		}
		if vid := binary.BigEndian.Uint32(body); vid >= 1 && vid <= 4094 {
			*v.dst = vid
		} else {
			return res, fmt.Errorf("%s %d is not a VLAN id", v.name, vid)
		}
	}
	res.Class, _ = rfc2865.Class_Gets(p)
	if name, err := rfc2865.UserName_LookupString(p); err == nil {
		res.AccountingUsername = name
	}
	return res, nil
}

// readIPv6 is the IPv6 arm of the table (RAD-72 to RAD-74; ADR 0040
// point 7; research/pppoe.md PP-107 to PP-109; design/pppoe-and-
// radius.md "The RADIUS reader"): Framed-IPv6-Address (rfc6911 3.1) is
// the static IA_NA address, as is a Framed-IPv6-Prefix of length 128
// (rfc3162 2.3), while a shorter Framed-IPv6-Prefix is the static SLAAC
// prefix (rfc6911 2.1: Framed-IPv6-Prefix is for addresses assigned by
// SLAAC; a frontend that advertises no prefix counts it and applies
// nothing); Framed-Interface-Id (rfc3162 2.2) is the identifier IPv6CP
// suggests to a peer; Delegated-IPv6-Prefix (rfc4818 3) is the static
// delegated prefix; Stateful-IPv6-Address-Pool (rfc6911 3.6) names the
// IPv6 pool; Framed-IPv6-Pool names the SLAAC pool (rfc6911 2.4: the
// prefix pools used in SLAAC; rfc3162 2.6), a pd-pool of length 64;
// Delegated-IPv6-Prefix-Pool (rfc6911 3.5) names the PD pool;
// DNS-Server-IPv6-Address (rfc6911 3.2) in the order received. A pool
// the configuration lacks is a reject by name (rule 8a).
func readIPv6(p *radius.Packet, n names, res *pipeline.AuthResult, count func(string)) error {
	if ip, err := rfc6911.FramedIPv6Address_Lookup(p); err == nil && ip != nil && !ip.IsUnspecified() {
		res.IPv6Address = ip.To16()
	}
	prefixes, _ := rfc3162.FramedIPv6Prefix_Gets(p)
	for _, pfx := range prefixes {
		if ones, _ := pfx.Mask.Size(); ones == 128 {
			if res.IPv6Address == nil {
				res.IPv6Address = pfx.IP.To16()
			} else if !res.IPv6Address.Equal(pfx.IP) {
				count("framed-ipv6-prefix /128 shadowed by framed-ipv6-address")
			}
			continue
		}
		if res.SLAACPrefix != nil {
			count("framed-ipv6-prefix beyond the first ignored")
			continue
		}
		ones, _ := pfx.Mask.Size()
		res.SLAACPrefix = &net.IPNet{IP: pfx.IP.To16().Mask(net.CIDRMask(ones, 128)), Mask: net.CIDRMask(ones, 128)}
	}
	if id, err := rfc3162.FramedInterfaceID_Lookup(p); err == nil && len(id) == 8 {
		res.InterfaceID = append([]byte(nil), id...)
	}
	if pfx, err := rfc4818.DelegatedIPv6Prefix_Lookup(p); err == nil && pfx != nil {
		ones, _ := pfx.Mask.Size()
		res.DelegatedPrefix = &net.IPNet{IP: pfx.IP.To16().Mask(net.CIDRMask(ones, 128)), Mask: net.CIDRMask(ones, 128)}
	}
	if pool, err := rfc6911.StatefulIPv6AddressPool_LookupString(p); err == nil {
		if !n.pools6[pool] {
			return fmt.Errorf("Stateful-IPv6-Address-Pool %q names no configured ipv6-pool (rfc6911 3.6)", pool)
		}
		res.IPv6Pool = pool
	}
	if pool, err := rfc3162.FramedIPv6Pool_LookupString(p); err == nil {
		if !n.pdPools[pool] {
			return fmt.Errorf("Framed-IPv6-Pool %q names no configured pd-pool to serve as the SLAAC pool (rfc6911 2.4)", pool)
		}
		res.SLAACPool = pool
	}
	if pool, err := rfc6911.DelegatedIPv6PrefixPool_LookupString(p); err == nil {
		if !n.pdPools[pool] {
			return fmt.Errorf("Delegated-IPv6-Prefix-Pool %q names no configured pd-pool (rfc6911 3.5)", pool)
		}
		res.PDPool = pool
	}
	servers, _ := rfc6911.DNSServerIPv6Address_Gets(p)
	for _, s := range servers {
		if s != nil {
			res.DNS6 = append(res.DNS6, s.To16())
		}
	}
	return nil
}

// bfdValue reads Veesix-BFD's body (ADR 0109 point 5): four octets
// (rfc2865 5: an integer is 32 bits), 0 for off and 1 for on; false
// for anything else.
func bfdValue(body []byte) (on, ok bool) {
	if len(body) != 4 {
		return false, false
	}
	switch binary.BigEndian.Uint32(body) {
	case 0:
		return false, true
	case 1:
		return true, true
	}
	return false, false
}

// veesixAttributes reads vendor 66471's sub-attributes from the
// Vendor-Specific attributes (rfc2865 5.26: several sub-attributes MAY
// share one), the first of each sub-type by its body.
func veesixAttributes(p *radius.Packet) map[byte][]byte {
	out := map[byte][]byte{}
	for _, avp := range p.Attributes {
		if avp.Type != rfc2865.VendorSpecific_Type {
			continue
		}
		vendor, vsa, err := radius.VendorSpecific(avp.Attribute)
		if err != nil || vendor != veesixVendorID {
			continue
		}
		for len(vsa) >= 3 {
			typ, length := vsa[0], int(vsa[1])
			if length < 3 || length > len(vsa) {
				break
			}
			if _, seen := out[typ]; !seen {
				out[typ] = vsa[2:length]
			}
			vsa = vsa[length:]
		}
	}
	return out
}

// framedRoute parses rfc2865 5.22's text, "prefix[/len] gateway
// metric...", to the prefix the entity carries and the route's tag: the
// session is the next hop whether the gateway is 0.0.0.0 (SHOULD mean
// the user's address) or the user's address itself, and the metrics are
// read by framedMetrics. An omitted length is the classful default the
// section names.
func framedRoute(text string) (string, uint32, error) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return "", 0, fmt.Errorf("want prefix and gateway")
	}
	addr, lenText, hasLen := strings.Cut(fields[0], "/")
	ip := net.ParseIP(addr)
	ip4 := ip.To4()
	if ip4 == nil {
		return "", 0, fmt.Errorf("prefix %q is not an ipv4 address", addr)
	}
	if net.ParseIP(fields[1]).To4() == nil {
		return "", 0, fmt.Errorf("gateway %q is not an ipv4 address", fields[1])
	}
	bits := classfulBits(ip4)
	if hasLen {
		n, err := strconv.Atoi(lenText)
		if err != nil || n < 0 || n > 32 {
			return "", 0, fmt.Errorf("prefix length %q", lenText)
		}
		bits = n
	}
	tag, err := framedMetrics(fields[2:])
	if err != nil {
		return "", 0, err
	}
	return (&net.IPNet{IP: ip4.Mask(net.CIDRMask(bits, 32)), Mask: net.CIDRMask(bits, 32)}).String(), tag, nil
}

// framedRoute6 parses rfc3162 2.5's text, the same shape for IPv6
// (FR-5): "prefix/len gateway metric...", the unspecified gateway in
// any of its forms or the user's own address both rendering the session
// as the next hop, the metrics read by framedMetrics. The section names
// no default for an omitted length, so a prefix without one is
// unparsable rather than given a length the spec does not state (rule
// 8a).
func framedRoute6(text string) (string, uint32, error) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return "", 0, fmt.Errorf("want prefix and gateway")
	}
	if !strings.Contains(fields[0], "/") {
		return "", 0, fmt.Errorf("prefix %q has no length (rfc3162 2.5 names no default)", fields[0])
	}
	pfx, err := netip.ParsePrefix(fields[0])
	if err != nil || !pfx.Addr().Is6() || pfx.Addr().Is4In6() {
		return "", 0, fmt.Errorf("prefix %q is not an ipv6 prefix", fields[0])
	}
	if gw, err := netip.ParseAddr(fields[1]); err != nil || !gw.Is6() || gw.Is4In6() {
		return "", 0, fmt.Errorf("gateway %q is not an ipv6 address", fields[1])
	}
	tag, err := framedMetrics(fields[2:])
	if err != nil {
		return "", 0, err
	}
	return pfx.Masked().String(), tag, nil
}

// framedMetrics reads the metrics of a Framed-Route or
// Framed-IPv6-Route. rfc2865 5.22 and rfc3162 2.5 say only "one or more
// metrics", numbers in the sections' own examples ("1 2 -1 3 400"); the
// reading adds the Cisco convention equipment this BNG replaces is
// configured for (research/framed-route.md FR-14, ADR 0118 point 5):
// "tag N" is the route tag, once. Every number is a metric, the first
// the administrative distance in that convention; none is used, since
// the UP forwards the prefix through the session's own route whatever
// the routing stack holds (FR-15), so any number is accepted as it was
// before. A token that is neither is refused with the reason, never
// guessed at (rule 8a); the caller skips the route (FR-3).
func framedMetrics(fields []string) (uint32, error) {
	var tag uint32
	sawTag := false
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "tag" {
			if sawTag || i+1 == len(fields) {
				return 0, fmt.Errorf("metrics %q: tag repeated or without a value", strings.Join(fields, " "))
			}
			n, err := strconv.ParseUint(fields[i+1], 10, 32)
			if err != nil {
				return 0, fmt.Errorf("metrics %q: tag %q is not a number", strings.Join(fields, " "), fields[i+1])
			}
			tag, sawTag = uint32(n), true
			i++
			continue
		}
		if _, err := strconv.ParseInt(f, 10, 64); err != nil {
			return 0, fmt.Errorf("metrics %q: %q is neither a metric nor a tag", strings.Join(fields, " "), f)
		}
	}
	return tag, nil
}

// classfulBits is rfc2865 5.22's default length: 8 for a class A
// prefix, 16 for B, 24 for C.
func classfulBits(ip net.IP) int {
	switch {
	case ip[0] < 128:
		return 8
	case ip[0] < 192:
		return 16
	}
	return 24
}
