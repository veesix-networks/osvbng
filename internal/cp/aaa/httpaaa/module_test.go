// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// entry is one endpoint entry e1 with the leaves given, over a
// syntactically valid https url (nothing dials it).
func entry(extra string) string {
	return `{"config": {"name": "e1", "url": "https://aaa.example:8443/v1", "nas-identifier": "cp1"` + extra + `}}`
}

// policy is policy p under the provider with the http container from
// httpCfg and the radius container from radiusCfg (JSON members),
// beside endpoint e1 and RADIUS group g1.
func policy(provider, httpCfg, radiusCfg string) string {
	return `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [` + entry("") + `]}},
	  "radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123"}}]}}]}},
	  "policies": {"policy": [{"config": {"name": "p", "authentication-provider": "` + provider + `", "username-format": "$mac-address$"}, "http": {"config": {` + httpCfg + `}}, "radius": {"config": {` + radiusCfg + `}}}]}}}}`
}

// An HTTP policy names the endpoint that answers it, by leafref to an
// endpoint that exists; another provider names none (rule 8a: a
// selection nothing reads is told at commit); ACCEPT_ALL never
// accounts (rfc2866 5.6); a session is accounted to one place (ADR
// 0054 point 4), while LOCAL or RADIUS authentication with HTTP
// accounting and the reverse are expressible (radius.md Decisions 7).
func TestAnHttpPolicyNamesItsEndpoint(t *testing.T) {
	for _, c := range []struct {
		provider, httpCfg, radiusCfg string
		want                         string
	}{
		{"HTTP", `"authentication-endpoint": "e1"`, "", ""},
		{"HTTP", "", "", "needs http/authentication-endpoint"},
		{"HTTP", `"authentication-endpoint": "nope"`, "", "nope"},
		{"LOCAL", `"authentication-endpoint": "e1"`, "", "read only under authentication-provider HTTP"},
		{"LOCAL", `"accounting-endpoint": "e1"`, "", ""},
		{"RADIUS", `"accounting-endpoint": "e1"`, `"authentication-group": "g1"`, ""},
		{"HTTP", `"authentication-endpoint": "e1"`, `"accounting-group": "g1"`, ""},
		{"ACCEPT_ALL", `"accounting-endpoint": "e1"`, "", "ACCEPT_ALL is refused"},
		{"LOCAL", `"accounting-endpoint": "e1"`, `"accounting-group": "g1"`, "accounted to one place"},
	} {
		err := commit(t, start(t), policy(c.provider, c.httpCfg, c.radiusCfg))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s %s %s: refused: %v", c.provider, c.httpCfg, c.radiusCfg, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s %s %s: err %v, want %q", c.provider, c.httpCfg, c.radiusCfg, err, c.want)
		}
	}
}

// The credentials match the method (rfc7617 2, rfc6750 2.1; HTA-9,
// HTA-11, HTA-22): BASIC needs both halves without a colon in the
// user-id or a control character in either, BEARER a b64token, NONE
// nothing; the client pair goes together and parses; a CA parses as
// certificates.
func TestEndpointCredentialsAreVerified(t *testing.T) {
	caPEM, certPEM, keyPEM, _ := selfSigned(t)
	_, otherCert, _, _ := selfSigned(t)
	for _, c := range []struct {
		extra, want string
	}{
		{``, ""},
		{`, "authentication-method": "BASIC", "username": "svc", "password": "pw"`, ""},
		{`, "authentication-method": "BASIC", "username": "svc"`, "needs username and password"},
		{`, "authentication-method": "BASIC", "username": "svc", "password": "pw", "token": "t"`, "token is read only"},
		{`, "authentication-method": "BASIC", "username": "a:b", "password": "pw"`, "username"},
		{`, "authentication-method": "BASIC", "username": "svc", "password": "p\u0001w"`, "password"},
		{`, "authentication-method": "BEARER", "token": "abc.DEF-_~+/="`, ""},
		{`, "authentication-method": "BEARER"`, "needs token"},
		{`, "authentication-method": "BEARER", "token": "t", "username": "svc"`, "read only under authentication-method BASIC"},
		{`, "authentication-method": "BEARER", "token": "has space"`, "token"},
		{`, "token": "t"`, "not NONE"},
		{`, "ca-certificate": ` + jsonEscape(caPEM), ""},
		{`, "ca-certificate": ` + jsonEscape(keyPEM), "where a CERTIFICATE is expected"},
		{`, "ca-certificate": ` + jsonEscape("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), "certificate 1"},
		{`, "ca-certificate": ` + jsonEscape("-----BEGIN CERTIFICATE-----x-----END CERTIFICATE-----\n"), "no CERTIFICATE block"},
		{`, "ca-certificate": "not pem"`, "ca-certificate"},
		{`, "client-certificate": ` + jsonEscape(certPEM) + `, "client-key": ` + jsonEscape(keyPEM), ""},
		{`, "client-certificate": ` + jsonEscape(certPEM), "both or neither"},
		{`, "client-key": ` + jsonEscape(keyPEM), "both or neither"},
		{`, "client-certificate": ` + jsonEscape(otherCert) + `, "client-key": ` + jsonEscape(keyPEM), "client-certificate with client-key"},
	} {
		err := commit(t, start(t), `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [`+entry(c.extra)+`]}}}}}`)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.extra, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err %v, want %q", c.extra, err, c.want)
		}
	}
}

// https only (rfc6750 5.3 MUST, rfc7617 4; HTA-10, HTA-12; ADR 0054
// point 2): the url's pattern admits a scheme, a host, a port and a
// path, no query or fragment or trailing slash, and refuses plain
// http at commit.
func TestOnlyHttpsIsAdmitted(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://aaa.example":             true,
		"https://aaa.example:8443/v1/aaa": true,
		"https://10.0.0.5:8443":           true,
		"https://[2001:db8::5]:8443/v1":   true,
		"http://aaa.example/v1":           false,
		"https://aaa.example/v1/":         false,
		"https://aaa.example/v1?x=1":      false,
		"https://aaa.example/v1#f":        false,
		"ftp://aaa.example":               false,
		"https://":                        false,
		"aaa.example":                     false,
	} {
		js := `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [{"config": {"name": "e1", "url": "` + url + `", "nas-identifier": "cp1"}}]}}}}}`
		if err := commit(t, start(t), js); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", url, err, ok)
		}
	}
}

// Every default is the note's value: 5 s for the exchange, the RADIUS
// group's 30 s dead time, NONE; the url and the NAS identity are
// mandatory, the timeout at least 1, the device name shaped as the
// typedef says; an endpoint change is hitless.
func TestDefaultsRangesAndImpactAreTheSpecs(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [`+entry("")+`]}}}}}`); err != nil {
		t.Fatal(err)
	}
	var cfg endpointsConfig
	tree, _ := ds.Running()
	if err := tree.Decode(endpointsPath, &cfg); err != nil {
		t.Fatal(err)
	}
	e := cfg.Endpoint[0].Config
	if e.Timeout != 5 || e.DeadTime != 30 || e.AuthenticationMethod != "NONE" || e.URL != "https://aaa.example:8443/v1" {
		t.Fatalf("defaults %+v", e)
	}
	for _, extra := range []string{`, "timeout": 0`, `, "bind-interface": "a234567890123456"`, `, "bind-interface": "mgmt/0"`, `, "nas-identifier": ""`} {
		if err := commit(t, start(t), `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [`+entry(extra)+`]}}}}}`); err == nil {
			t.Errorf("%s: accepted", extra)
		}
	}
	for _, js := range []string{
		`{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [{"config": {"name": "e1", "nas-identifier": "cp1"}}]}}}}}`,
		`{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [{"config": {"name": "e1", "url": "https://aaa.example"}}]}}}}}`,
	} {
		if err := commit(t, start(t), js); err == nil {
			t.Errorf("%s: accepted without a mandatory leaf", js)
		}
	}
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"http": {"endpoints": {"endpoint": [`+entry(`, "timeout": 2, "bind-interface": "mgmt", "source-address": "10.0.0.1"`)+`]}}}}}`); err != nil {
		t.Fatalf("endpoint change not hitless: %v", err)
	}
	if impact, _ := classify(config.Change{}); impact != config.Hitless {
		t.Fatalf("impact %v", impact)
	}
}
