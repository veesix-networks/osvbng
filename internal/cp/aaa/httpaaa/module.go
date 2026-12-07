// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package httpaaa is the aaa component's HTTP provider (ADR 0054,
// research/http-aaa.md, context/design/http-aaa.md): the HTTP identity
// of the Authenticate stage and the second accounting sender, speaking
// the fixed versioned JSON documents of the design doc over https to
// an endpoint the policy names. The module here holds the endpoints
// list, the policy's http container and the endpoint's state; the
// provider (provider.go, transport.go, document.go, reply.go) sends and
// reads, and the accounting lifecycle stays the core's (ADR 0033 point
// 3), reached through the aaa Service's dispatcher (ADR 0054 point 4).
//
// Resilience contract (rule 10): nothing here is per UP; an endpoint
// applies on every member identically, the requests leave the CP, and
// the accounting record is the core's session context, folded across
// members by ADR 0033 point 7. A switchover sends no request.
package httpaaa

import (
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"fmt"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-http-aaa.yang
var httpYANG string

// Module is the module as loaded into the schema: the HTTP provider
// identity, the endpoints under aaa/http, the policy's http container
// and the endpoint's state, all by augment (ADR 0030, YM-20).
var Module = config.Module{Name: "osvbng-http-aaa", YANG: httpYANG}

// Registration is what main hands the config component. No reconciler:
// an endpoint is read when a request is sent and a policy at admission.
func Registration() config.Registration {
	return config.Registration{
		Component:   "http-aaa",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"http-policy": verifyPolicies, "http-endpoint": verifyEndpoints},
		Classifiers: []config.Classifier{classify},
	}
}

// The running tree's policies with their http and radius containers,
// as plain JSON decodes them (identityrefs as bare names). The radius
// container is read for the one-accounting-selection rule.
type policiesConfig struct {
	Policy []struct {
		Config struct {
			Name                   string `json:"name"`
			AuthenticationProvider string `json:"authentication-provider"`
		} `json:"config"`
		HTTP struct {
			Config struct {
				AuthenticationEndpoint string `json:"authentication-endpoint"`
				AccountingEndpoint     string `json:"accounting-endpoint"`
			} `json:"config"`
		} `json:"http"`
		Radius struct {
			Config struct {
				AccountingGroup string `json:"accounting-group"`
			} `json:"config"`
		} `json:"radius"`
	} `json:"policy"`
}

// endpointsConfig is the endpoints list as plain JSON decodes it,
// defaults materialised.
type endpointsConfig struct {
	Endpoint []struct {
		Config endpointConfig `json:"config"`
	} `json:"endpoint"`
}

// endpointConfig is one endpoint's config container.
type endpointConfig struct {
	Name          string `json:"name"`
	URL           string `json:"url"`
	NasIdentifier string `json:"nas-identifier"`
	Timeout       uint32 `json:"timeout"`
	DeadTime      uint32 `json:"dead-time"`
	SourceAddress string `json:"source-address"`
	BindInterface string `json:"bind-interface"`
	// The credentials and the trust are leaves beside the rest (YM-11:
	// a config container holds leaves only).
	AuthenticationMethod string `json:"authentication-method"`
	Username             string `json:"username"`
	Password             string `json:"password"`
	Token                string `json:"token"`
	CACertificate        string `json:"ca-certificate"`
	ClientCertificate    string `json:"client-certificate"`
	ClientKey            string `json:"client-key"`
}

var (
	policiesPath  = config.MustParsePath("/subscriber-management/aaa/policies")
	endpointsPath = config.MustParsePath("/subscriber-management/aaa/http/endpoints")
)

// verifyPolicies (osvbng:validate "http-policy"): an HTTP policy names
// the endpoint that answers it and no other provider may name one
// (nothing would read it); ACCEPT_ALL never accounts (rfc2866 5.6);
// a policy names at most one accounting selection across the radius
// and http modules, so the dispatcher's order never decides (ADR 0054
// point 4).
func verifyPolicies(t *config.Tree) error {
	var cfg policiesConfig
	if err := t.Decode(policiesPath, &cfg); err != nil { // covskip: the path is the aaa module's own and the schema decodes it
		return err
	}
	for _, p := range cfg.Policy {
		name, provider, h := p.Config.Name, p.Config.AuthenticationProvider, p.HTTP.Config
		switch {
		case provider == "HTTP" && h.AuthenticationEndpoint == "":
			return fmt.Errorf("aaa policy %s: authentication-provider HTTP needs http/authentication-endpoint", name)
		case provider != "HTTP" && h.AuthenticationEndpoint != "":
			return fmt.Errorf("aaa policy %s: http/authentication-endpoint %s is read only under authentication-provider HTTP, not %s", name, h.AuthenticationEndpoint, provider)
		case provider == "ACCEPT_ALL" && h.AccountingEndpoint != "":
			return fmt.Errorf("aaa policy %s: http/accounting-endpoint with ACCEPT_ALL is refused, an unauthenticated user generates no accounting records (rfc2866 5.6)", name)
		case h.AccountingEndpoint != "" && p.Radius.Config.AccountingGroup != "":
			return fmt.Errorf("aaa policy %s: http/accounting-endpoint %s beside radius/accounting-group %s is refused, a session is accounted to one place (ADR 0054 point 4)", name, h.AccountingEndpoint, p.Radius.Config.AccountingGroup)
		}
	}
	return nil
}

// verifyEndpoints (osvbng:validate "http-endpoint"): the credentials
// match the method (rfc7617 2 needs both halves, rfc6750 2.1 the
// token, NONE carries none, since nothing would read it); the client
// pair is both or neither and parses as a key pair; a CA parses as at
// least one certificate. Parsed here so a mismatched key is refused by
// name at commit, not at the first admission (ADR 0054 point 2).
func verifyEndpoints(t *config.Tree) error {
	var cfg endpointsConfig
	if err := t.Decode(endpointsPath, &cfg); err != nil { // covskip: the path is the module's own and the schema decodes it
		return err
	}
	for _, e := range cfg.Endpoint {
		c := e.Config
		switch c.AuthenticationMethod {
		case "BASIC":
			if c.Username == "" || c.Password == "" {
				return fmt.Errorf("http endpoint %s: authentication-method BASIC needs username and password (rfc7617 2)", c.Name)
			}
			if c.Token != "" {
				return fmt.Errorf("http endpoint %s: token is read only under authentication-method BEARER", c.Name)
			}
		case "BEARER":
			if c.Token == "" {
				return fmt.Errorf("http endpoint %s: authentication-method BEARER needs token (rfc6750 2.1)", c.Name)
			}
			if c.Username != "" || c.Password != "" {
				return fmt.Errorf("http endpoint %s: username and password are read only under authentication-method BASIC", c.Name)
			}
		default:
			if c.Username != "" || c.Password != "" || c.Token != "" {
				return fmt.Errorf("http endpoint %s: credentials are read only under authentication-method BASIC or BEARER, not NONE", c.Name)
			}
		}
		if _, err := trust(c.CACertificate); err != nil {
			return fmt.Errorf("http endpoint %s: ca-certificate: %w", c.Name, err)
		}
		if _, err := clientPair(c.ClientCertificate, c.ClientKey); err != nil {
			return fmt.Errorf("http endpoint %s: %w", c.Name, err)
		}
	}
	return nil
}

// trust parses the CA leaf into a pool; nil for an unset leaf, which
// means the image's roots.
func trust(pemText string) (*x509.CertPool, error) {
	if pemText == "" {
		return nil, nil
	}
	pool := x509.NewCertPool()
	rest := []byte(pemText)
	n := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("a %s block where a CERTIFICATE is expected", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate %d: %w", n+1, err)
		}
		pool.AddCert(cert)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("no CERTIFICATE block")
	}
	return pool, nil
}

// clientPair parses the client certificate and key (rfc8446 4.4.2.3):
// both or neither.
func clientPair(certText, keyText string) ([]tls.Certificate, error) {
	switch {
	case certText == "" && keyText == "":
		return nil, nil
	case certText == "" || keyText == "":
		return nil, fmt.Errorf("client-certificate and client-key go together, both or neither")
	}
	cert, err := tls.X509KeyPair([]byte(certText), []byte(keyText))
	if err != nil {
		return nil, fmt.Errorf("client-certificate with client-key: %w", err)
	}
	return []tls.Certificate{cert}, nil
}

// classify: an endpoint's url, credentials, trust or binding change is
// hitless for sessions (the next request opens a new transport,
// in-flight requests finish on the old); a policy's selections are
// captured at admission and never re-read; nothing here touches an
// entity.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
