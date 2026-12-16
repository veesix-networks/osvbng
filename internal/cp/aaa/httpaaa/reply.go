// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The reply onto the AuthResult (design/http-aaa.md; ADR 0054 point
// 1): a fixed document read by name, typed, the same precedence as the
// RADIUS reader's (the values sit where the local user's leaves do). A
// field that does not parse or names what the configuration lacks
// refuses the admission by name (rule 8a, HTA-28); an unknown field is
// counted and skipped (HTA-16's stance from rfc2865 sec 5), so a
// server may run ahead of the CP.

// maxReplyBytes bounds what the reader takes of a reply (rfc8259 9: a
// parser may set limits; HTA-18). The largest document the contract
// can produce is a few kilobytes.
const maxReplyBytes = 64 << 10

// reply is the document; pointers where absence must be told from the
// zero value.
type reply struct {
	Version             *int     `json:"version"`
	Accept              *bool    `json:"accept"`
	Reason              string   `json:"reason"`
	ServiceProfile      string   `json:"service_profile"`
	IPv4Address         string   `json:"ipv4_address"`
	IPv4Netmask         string   `json:"ipv4_netmask"`
	IPv4Pool            string   `json:"ipv4_pool"`
	DNSServers          []string `json:"dns_servers"`
	SessionTimeout      uint32   `json:"session_timeout"`
	IdleTimeout         uint32   `json:"idle_timeout"`
	AcctInterimInterval uint32   `json:"acct_interim_interval"`
	Class               [][]byte `json:"class"`
	AccountingUsername  string   `json:"accounting_username"`
	FramedRoutes        []string `json:"framed_routes"`
	IPv6Address         string   `json:"ipv6_address"`
	IPv6Pool            string   `json:"ipv6_pool"`
	DelegatedPrefix     string   `json:"delegated_prefix"`
	PDPool              string   `json:"pd_pool"`
	IPv6DNSServers      []string `json:"ipv6_dns_servers"`
	SLAACPrefix         string   `json:"slaac_prefix"`
	SLAACPool           string   `json:"slaac_pool"`
	InterfaceID         string   `json:"interface_id"`
	// RADIUS's Veesix-BFD (ADR 0109 point 5): false turns the session's
	// BFD off and true on, over the service profile's leaf; absent, the
	// profile's leaf applies.
	Bfd *bool `json:"bfd"`
}

// replyKnown is the contract's field set; anything else is counted.
var replyKnown = map[string]bool{
	"version": true, "accept": true, "reason": true, "service_profile": true, "ipv4_address": true, "ipv4_netmask": true,
	"ipv4_pool": true, "dns_servers": true, "session_timeout": true, "idle_timeout": true, "acct_interim_interval": true,
	"class": true, "accounting_username": true, "framed_routes": true, "ipv6_address": true, "ipv6_pool": true,
	"delegated_prefix": true, "pd_pool": true, "ipv6_dns_servers": true, "slaac_prefix": true, "slaac_pool": true, "interface_id": true, "bfd": true,
}

// names is what the reader checks a selection against: the pools of
// every kind and the service profiles of the running configuration.
type names struct {
	pools, pools6, pdPools, profiles map[string]bool
}

// errRejected is a reply with accept false: the server's verdict, not
// a failure of the exchange.
var errRejected = errors.New("rejected")

// readReply decodes the body into the AuthResult. The error is
// errRejected for accept false (its message the server's reason) and
// names the field otherwise.
func (pr *Provider) readReply(body []byte, n names) (pipeline.AuthResult, error) {
	var res pipeline.AuthResult
	// rfc8259 8.1: no BOM is sent on a network, one MAY be ignored.
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return res, fmt.Errorf("reply is not a JSON object: %w", err)
	}
	for k := range raw {
		if !replyKnown[k] {
			pr.drop("unknown reply field ignored")
			pr.log.Debug("http reply field ignored", "field", k)
		}
	}
	var r reply
	if err := json.Unmarshal(body, &r); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return res, fmt.Errorf("reply field %s is not a %s", typeErr.Field, typeErr.Type)
		}
		return res, fmt.Errorf("reply: %w", err)
	}
	if r.Version == nil || *r.Version != contractVersion {
		return res, fmt.Errorf("reply version is not %d", contractVersion)
	}
	if r.Accept == nil {
		return res, fmt.Errorf("reply has no accept field")
	}
	if !*r.Accept {
		return res, fmt.Errorf("%w: %s", errRejected, r.Reason)
	}
	if r.ServiceProfile != "" {
		if !n.profiles[r.ServiceProfile] {
			return res, fmt.Errorf("service_profile %q names no configured service profile", r.ServiceProfile)
		}
		res.ServiceProfile = r.ServiceProfile
	}
	if r.IPv4Address != "" {
		ip := net.ParseIP(r.IPv4Address).To4()
		if ip == nil {
			return res, fmt.Errorf("ipv4_address %q is not an IPv4 address", r.IPv4Address)
		}
		res.IPv4Address = ip
	}
	if r.IPv4Netmask != "" {
		if res.IPv4Address == nil {
			pr.drop("ipv4_netmask without an address ignored")
		} else {
			mask := net.ParseIP(r.IPv4Netmask).To4()
			if mask == nil {
				return res, fmt.Errorf("ipv4_netmask %q is not an IPv4 mask", r.IPv4Netmask)
			}
			res.IPv4Netmask = net.IPMask(mask)
		}
	}
	if r.IPv4Pool != "" {
		if !n.pools[r.IPv4Pool] {
			return res, fmt.Errorf("ipv4_pool %q names no configured pool", r.IPv4Pool)
		}
		res.IPv4Pool = r.IPv4Pool
	}
	for _, d := range r.DNSServers {
		ip := net.ParseIP(d).To4()
		if ip == nil {
			return res, fmt.Errorf("dns_servers %q is not an IPv4 address", d)
		}
		res.DNS = append(res.DNS, ip)
	}
	res.SessionTimeout, res.IdleTimeout = r.SessionTimeout, r.IdleTimeout
	// Never below 60 (rfc2869 5.16 as the RADIUS reader applies it):
	// floored with a counter, never sent back as is.
	if r.AcctInterimInterval != 0 && r.AcctInterimInterval < 60 {
		pr.drop("acct_interim_interval floored at 60")
		r.AcctInterimInterval = 60
	}
	res.AcctInterimInterval = r.AcctInterimInterval
	res.Class = r.Class
	res.AccountingUsername = r.AccountingUsername
	for _, route := range r.FramedRoutes {
		_, prefix, err := net.ParseCIDR(route)
		if err != nil {
			return res, fmt.Errorf("framed_routes %q is not a prefix", route)
		}
		res.FramedRoutes = append(res.FramedRoutes, prefix.String())
	}
	if r.IPv6Address != "" {
		ip := net.ParseIP(r.IPv6Address)
		if ip == nil || ip.To4() != nil {
			return res, fmt.Errorf("ipv6_address %q is not an IPv6 address", r.IPv6Address)
		}
		res.IPv6Address = ip.To16()
	}
	if r.IPv6Pool != "" {
		if !n.pools6[r.IPv6Pool] {
			return res, fmt.Errorf("ipv6_pool %q names no configured ipv6-pool", r.IPv6Pool)
		}
		res.IPv6Pool = r.IPv6Pool
	}
	if r.DelegatedPrefix != "" {
		prefix, err := prefix6(r.DelegatedPrefix)
		if err != nil {
			return res, fmt.Errorf("delegated_prefix %w", err)
		}
		res.DelegatedPrefix = prefix
	}
	if r.PDPool != "" {
		if !n.pdPools[r.PDPool] {
			return res, fmt.Errorf("pd_pool %q names no configured pd-pool", r.PDPool)
		}
		res.PDPool = r.PDPool
	}
	for _, d := range r.IPv6DNSServers {
		ip := net.ParseIP(d)
		if ip == nil || ip.To4() != nil {
			return res, fmt.Errorf("ipv6_dns_servers %q is not an IPv6 address", d)
		}
		res.DNS6 = append(res.DNS6, ip.To16())
	}
	if r.SLAACPrefix != "" {
		prefix, err := prefix6(r.SLAACPrefix)
		if err != nil {
			return res, fmt.Errorf("slaac_prefix %w", err)
		}
		res.SLAACPrefix = prefix
	}
	if r.SLAACPool != "" {
		if !n.pdPools[r.SLAACPool] {
			return res, fmt.Errorf("slaac_pool %q names no configured pd-pool", r.SLAACPool)
		}
		res.SLAACPool = r.SLAACPool
	}
	if r.InterfaceID != "" {
		id, err := hex.DecodeString(r.InterfaceID)
		if err != nil || len(id) != 8 {
			return res, fmt.Errorf("interface_id %q is not 16 hex digits", r.InterfaceID)
		}
		res.InterfaceID = id
	}
	res.Bfd = r.Bfd
	return res, nil
}

// prefix6 parses an IPv6 prefix, masked to its length as the RADIUS
// reader masks Delegated-IPv6-Prefix.
func prefix6(s string) (*net.IPNet, error) {
	ip, prefix, err := net.ParseCIDR(s)
	if err != nil || ip.To4() != nil {
		return nil, fmt.Errorf("%q is not an IPv6 prefix", s)
	}
	return prefix, nil
}
