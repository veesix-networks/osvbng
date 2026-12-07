// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"fmt"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The fixed headers the MSS option excludes (rfc6691 sec 2; rfc9293
// 3.7.1): 20 octets of TCP and 20 of IPv4 or 40 of IPv6. The option
// counts data octets only and is not decreased for IP or TCP options,
// which the sender accounts for (research/pppoe.md PP-111).
const (
	mssIPv4Headers = 40
	mssIPv6Headers = 60
)

// mssConfig is the service profile's tcp-mss-clamp container as plain
// JSON renders it; an absent container is the defaults (enabled, both
// values derived).
type mssConfig struct {
	Enabled *bool  `json:"enabled"`
	IPv4MSS uint16 `json:"ipv4-mss"`
	IPv6MSS uint16 `json:"ipv6-mss"`
}

// mssPolicy is the profile's clamp as the install reads it: whether it
// runs and the explicit values that beat the derivation per family (0
// for derive).
type mssPolicy struct {
	enabled    bool
	ipv4, ipv6 uint16
}

func (c mssConfig) policy() mssPolicy {
	return mssPolicy{enabled: c.Enabled == nil || *c.Enabled, ipv4: c.IPv4MSS, ipv6: c.IPv6MSS}
}

// mssClamp is the entity's MssClamp (ADR 0043 point 4): nil when the
// profile disables it; otherwise each family's explicit value, else the
// link MTU less the fixed headers, else 0 for a family with neither (a
// LinkMTU of 0 from a protocol that negotiates none). The values are
// the same on every member because nothing here depends on the UP
// (rule 10); the UP derives nothing.
func mssClamp(pol mssPolicy, linkMTU uint32) *upv1.MssClamp {
	if !pol.enabled {
		return nil
	}
	c := &upv1.MssClamp{Enabled: true, Ipv4Mss: uint32(pol.ipv4), Ipv6Mss: uint32(pol.ipv6)}
	if c.Ipv4Mss == 0 && linkMTU > mssIPv4Headers {
		c.Ipv4Mss = linkMTU - mssIPv4Headers
	}
	if c.Ipv6Mss == 0 && linkMTU > mssIPv6Headers {
		c.Ipv6Mss = linkMTU - mssIPv6Headers
	}
	return c
}

// services is the entity's ServiceBundle: the stats push period (ADR
// 0033 point 6, ADR 0044 point 4), the MSS clamp (ADR 0043), the
// policers and the downstream scheduler with the AAA rate layer over
// them (ADR 0060, qos.go). The profile's stats-interval has a default,
// so the period is never zero and the bundle never nil; a profile the
// view does not know (a session restored under a profile since
// removed) pushes on the schema's default so its counters still show.
func services(sc *journalv1.SessionContext, sp serviceProfile, linkMTU uint32) *upv1.ServiceBundle {
	up, down := policers(sc, sp)
	return &upv1.ServiceBundle{StatsIntervalSeconds: pushInterval(sc, sp.statsInterval), MssClamp: mssClamp(sp.mss, linkMTU),
		UpstreamPolicer: up, DownstreamPolicer: down, DownstreamScheduler: scheduler(sc, sp)}
}

// verifyTCPMSSClamp (osvbng:validate "sm-tcp-mss-clamp"): an explicit
// value under enabled false is a contradiction the operator is told at
// commit, never a value silently ignored (the username-format stance:
// refuse, never guess). The ranges are the schema's.
func verifyTCPMSSClamp(t *config.Tree) error {
	var sm struct {
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				TcpMssClamp struct {
					Config mssConfig `json:"config"`
				} `json:"tcp-mss-clamp"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
	}
	// The module is compiled in and the path is its own; a decode
	// failure would be a schema the loader refused.
	_ = t.Decode(smPath, &sm)
	for _, s := range sm.ServiceProfiles.ServiceProfile {
		c := s.TcpMssClamp.Config
		if c.Enabled != nil && !*c.Enabled && (c.IPv4MSS != 0 || c.IPv6MSS != 0) {
			return fmt.Errorf("service profile %s: tcp-mss-clamp is disabled with an explicit ipv4-mss or ipv6-mss", s.Config.Name)
		}
	}
	return nil
}
