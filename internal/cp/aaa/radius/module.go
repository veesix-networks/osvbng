// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package radius is the aaa component's RADIUS provider
// (research/radius.md, ADR 0033, context/design/pppoe-and-radius.md):
// the server groups, the policy's RADIUS selections, the service
// profile's interim override and the session's accounting state, as
// the module here; the provider itself (the codec confined to this
// package, our transport with ordered failover and dead time, the
// Authenticator registration under the RADIUS identity, the Accounting
// interface the core calls) lands with the provider issue. This is the
// one package that may import layeh.com/radius (ADR 0033 point 1;
// internal/arch).
//
// Resilience contract (rule 10): nothing here is per UP; a server
// group applies on every member identically, the requests leave the
// CP, and the accounting lifecycle is the core's session-context
// record, folded across members by ADR 0033 point 7, never a member's
// state.
package radius

import (
	_ "embed"
	"fmt"

	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-radius.yang
var radiusYANG string

// Module is the radius YANG module as loaded into the schema: the
// RADIUS provider identity, the server groups under aaa, the policy's
// radius container, the service profile's acct-interim-interval and
// the session's accounting block, all by augment (ADR 0030, YM-20).
var Module = config.Module{Name: "osvbng-radius", YANG: radiusYANG}

// Registration is what main hands the config component. No reconciler:
// a group is read when a request is sent and a policy at admission.
func Registration() config.Registration {
	return config.Registration{
		Component:   "radius",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"radius-policy": verifyPolicies},
		Classifiers: []config.Classifier{classify},
	}
}

// The running tree's policies with their radius container, as plain
// JSON decodes them (identityrefs as bare names, defaults
// materialised). The provider leaf is the aaa module's; the verifier
// reads it to know which of the radius leaves must or must not be set.
type policiesConfig struct {
	Policy []struct {
		Config struct {
			Name                   string `json:"name"`
			AuthenticationProvider string `json:"authentication-provider"`
		} `json:"config"`
		Radius struct {
			Config struct {
				AuthenticationGroup string `json:"authentication-group"`
				AccountingGroup     string `json:"accounting-group"`
				Password            string `json:"password"`
				NasPortIDFormat     string `json:"nas-port-id-format"`
				NasPortType         uint32 `json:"nas-port-type"`
				TunnelLinkRecords   bool   `json:"tunnel-link-records"`
			} `json:"config"`
		} `json:"radius"`
	} `json:"policy"`
}

var policiesPath = config.MustParsePath("/subscriber-management/aaa/policies")

func decode(t *config.Tree) (policiesConfig, error) {
	var cfg policiesConfig
	err := t.Decode(policiesPath, &cfg)
	return cfg, err
}

// verifyPolicies (osvbng:validate "radius-policy"): a RADIUS policy
// names the group that answers it, and a group is named only where
// something reads it; ACCEPT_ALL never accounts (rfc2866 5.6: a user
// delivered service without authentication SHOULD NOT generate
// accounting records); the password and NAS-Port-Id templates expand
// to known variables only (the username-format rule, with $circuit$
// for NAS-Port-Id: the operator's circuit id, rule 5).
func verifyPolicies(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Policy {
		name, provider, r := p.Config.Name, p.Config.AuthenticationProvider, p.Radius.Config
		switch {
		case provider == "RADIUS" && r.AuthenticationGroup == "":
			return fmt.Errorf("aaa policy %s: authentication-provider RADIUS needs radius/authentication-group", name)
		case provider != "RADIUS" && r.AuthenticationGroup != "":
			return fmt.Errorf("aaa policy %s: radius/authentication-group %s is read only under authentication-provider RADIUS, not %s", name, r.AuthenticationGroup, provider)
		case provider == "ACCEPT_ALL" && r.AccountingGroup != "":
			return fmt.Errorf("aaa policy %s: radius/accounting-group with ACCEPT_ALL is refused, an unauthenticated user generates no accounting records (rfc2866 5.6)", name)
		}
		if r.Password != "" {
			if err := aaa.CheckFormat(r.Password); err != nil {
				return fmt.Errorf("aaa policy %s: radius/password %w", name, err)
			}
		}
		if err := aaa.CheckFormat(r.NasPortIDFormat, "circuit"); err != nil {
			return fmt.Errorf("aaa policy %s: radius/nas-port-id-format %w", name, err)
		}
	}
	return nil
}

// dasConfig is the dynamic authorization container as plain JSON
// decodes it, defaults materialised. No verifier: an enabled server
// without a listen-address binds the unspecified address (ADR 0056),
// and the server-group leafref is the schema's.
type dasConfig struct {
	Config struct {
		Enabled               bool   `json:"enabled"`
		ListenAddress         string `json:"listen-address"`
		BindInterface         string `json:"bind-interface"`
		Port                  uint16 `json:"port"`
		ReplayWindow          uint32 `json:"replay-window"`
		RequireEventTimestamp bool   `json:"require-event-timestamp"`
	} `json:"config"`
	Clients struct {
		Client []dasClientConfig `json:"client"`
	} `json:"clients"`
}

type dasClientConfig struct {
	Config struct {
		Address                     string `json:"address"`
		SecretKey                   string `json:"secret-key"`
		ServerGroup                 string `json:"server-group"`
		RequireMessageAuthenticator bool   `json:"require-message-authenticator"`
	} `json:"config"`
}

// classify: a server's secret, address, ports or schedule change is
// hitless for sessions (the next request uses it, in-flight requests
// finish on the old socket); a policy's selections and the interim
// interval are captured at admission and never re-read; nothing here
// touches an entity (research/radius.md, the osvbng-radius module).
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
