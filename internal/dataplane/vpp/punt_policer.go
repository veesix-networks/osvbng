// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// policerProtocols maps a PuntPolicer's protocol to bng_punt's plugin
// numbering. Wider than puntFromContract: the node-wide policers also
// bound the L2TP control and the LNS's PPP control, which are never a
// circuit's punt protocols (the tunnel implies them).
var policerProtocols = map[upv1.PuntProtocol]uint8{
	upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4:          protoDHCPv4,
	upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6:          protoDHCPv6,
	upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_DISCOVERY: protoPPPoEDiscovery,
	upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION:   protoPPPoESession,
	upv1.PuntProtocol_PUNT_PROTOCOL_L2TP:            protoL2TP,
	upv1.PuntProtocol_PUNT_PROTOCOL_ANY_TRIGGER:     protoL2GWTrigger,
	upv1.PuntProtocol_PUNT_PROTOCOL_PPP:             protoPPP,
	upv1.PuntProtocol_PUNT_PROTOCOL_ND_RS:           protoNDRS,
}

// applyPuntPolicer sets one protocol's node-wide punt rate (contract
// v0.19): one call, the same for a first apply and a changed one, and an
// unchanged re-assert costs only that call (rule 12, the plugin's
// configure is idempotent). A protocol this dataplane does not police is
// refused, never guessed.
func (d *Driver) applyPuntPolicer(id string, p *upv1.PuntPolicer) error {
	proto, ok := policerProtocols[p.GetProtocol()]
	if !ok {
		return fmt.Errorf("punt_policer %s: protocol %v has no policer here", id, p.GetProtocol())
	}
	if p.GetRatePps() < 0 {
		return fmt.Errorf("punt_policer %s: rate %g is negative", id, p.GetRatePps())
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return api.PuntPolicerConfigure(ctx, proto, p.GetRatePps(), p.GetBurst())
}

// deletePuntPolicer gives the protocol its default back (a negative rate,
// bng_punt_policer_configure). The id is the protocol's name, so a
// delete needs no record of what was applied; one for a protocol never
// set restores what it already has.
func (d *Driver) deletePuntPolicer(id string) error {
	v, ok := upv1.PuntProtocol_value["PUNT_PROTOCOL_"+id]
	if !ok {
		return fmt.Errorf("punt_policer %s: not a punt protocol", id)
	}
	proto, ok := policerProtocols[upv1.PuntProtocol(v)]
	if !ok {
		return fmt.Errorf("punt_policer %s: no policer here", id)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return api.PuntPolicerConfigure(ctx, proto, -1, 0)
}
