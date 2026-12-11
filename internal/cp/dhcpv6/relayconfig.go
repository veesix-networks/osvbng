// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/template"
)

// The relay leaves of a profile whose sessions are PPP links
// (osvbng-ppp's ipv6-config; ADR 0106 point 1): decoded, verified and
// rendered here once for the pppoe and the l2tp profile, which share
// the grouping. Each leaf means what the IPoE leaf of its name means
// (ADR 0040 points 8 and 10).

// RelayLeaves is the grouping's relay half as the running tree decodes
// it, defaults materialised.
type RelayLeaves struct {
	Mode               string   `json:"mode"`
	Server             []string `json:"dhcpv6-server"`
	TransactionTimeout uint32   `json:"transaction-timeout"`
	RemoteID           string   `json:"remote-id"`
	SubscriberID       string   `json:"subscriber-id"`
	// Unset is the leaf's default, true (rfc9915 19.1.1's SHOULD).
	ClientLinkLayerAddress *bool  `json:"client-link-layer-address"`
	ClientLease            uint32 `json:"client-lease"`
}

// Relaying reports whether the mode forwards upstream.
func (c RelayLeaves) Relaying() bool { return c.Mode == ModeRelay || c.Mode == ModeProxy }

// relayVariables is what a Remote-ID or Subscriber-ID format may name,
// the IPoE leaves' set: portable names only (rule 5).
var relayVariables = map[string]bool{"circuit": true, "port": true, "svlan": true, "cvlan": true, "mac-address": true}

// VerifyRelay holds the mode to its companions (PPR-11): a RELAY or
// PROXY profile names at least one server and a SERVER profile none or
// any other relay leaf; client-lease is present under PROXY and absent
// otherwise; the formats name the portable variables only. name is the
// profile for the message.
func VerifyRelay(name string, c RelayLeaves) error {
	switch {
	case c.Relaying() && len(c.Server) == 0:
		return fmt.Errorf("%s: ipv6 mode %s needs at least one dhcpv6-server (ADR 0106 point 1)", name, c.Mode)
	case !c.Relaying() && len(c.Server) > 0:
		return fmt.Errorf("%s: ipv6 mode SERVER names dhcpv6 servers it never relays to", name)
	case !c.Relaying() && (c.RemoteID != "" || c.SubscriberID != ""):
		return fmt.Errorf("%s: remote-id and subscriber-id apply to ipv6 mode RELAY and PROXY only", name)
	case c.Mode == ModeProxy && c.ClientLease == 0:
		return fmt.Errorf("%s: ipv6 mode PROXY needs client-lease (ADR 0040 point 10)", name)
	case c.Mode != ModeProxy && c.ClientLease != 0:
		return fmt.Errorf("%s: client-lease applies to ipv6 mode PROXY only", name)
	}
	for _, f := range []string{c.RemoteID, c.SubscriberID} {
		if err := template.Check(f, func(v string) bool { return relayVariables[v] }); err != nil {
			return fmt.Errorf("%s: relay option format %q: %w", name, f, err)
		}
	}
	return nil
}

// Apply puts the relay half on a Delivery: the upstream servers, the
// transaction's life, whether option 79 is added, the proxy's client
// lease. Nothing under SERVER.
func (c RelayLeaves) Apply(d *Delivery) {
	if !c.Relaying() {
		return
	}
	for _, s := range c.Server {
		d.Servers = append(d.Servers, net.ParseIP(s)) // vt:ipv6-address admits only what ParseIP parses
	}
	d.TransactionTimeout = time.Duration(c.TransactionTimeout) * time.Second
	d.ClientLinkLayer = c.ClientLinkLayerAddress == nil || *c.ClientLinkLayerAddress
	d.ClientLease = c.ClientLease
}

// RelayVars is one session's values for the format variables. A value
// the session does not have (the MAC of an LNS session, a tag the
// arrival did not carry) is empty and renders nothing.
type RelayVars struct {
	Circuit, Port, MAC string
	SVLAN, CVLAN       uint32
}

// RenderRelay expands a verified format under the shared separator
// rule (template.Expand): the opaque value a server matches exactly
// (rfc4649 3, rfc4580 2).
func RenderRelay(format string, v RelayVars) string {
	if format == "" {
		return ""
	}
	tag := func(n uint32) string {
		if n == 0 {
			return ""
		}
		return strconv.FormatUint(uint64(n), 10)
	}
	return template.Expand(format, func(name string) string {
		switch name {
		case "circuit":
			return v.Circuit
		case "port":
			return v.Port
		case "svlan":
			return tag(v.SVLAN)
		case "cvlan":
			return tag(v.CVLAN)
		case "mac-address":
			return v.MAC
		}
		return "" // covskip: VerifyRelay admits relayVariables only
	})
}
