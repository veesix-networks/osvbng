// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// wholeReplies lifts gRPC's 4 MiB limit on a message received. A Get
// of a list is one message with every entry in it: `show subscribers`
// is about 870 octets a subscriber, so the default refused it past
// some 4,800 of them, and 65,000 are 56 MiB. The bound left is
// gRPC's own, 2 GiB.
var wholeReplies = grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32))

// Conn is how the CLI reaches the CP's gNMI listener, which also
// serves the mi service (ADR 0019).
type Conn struct {
	Addr       string
	CA         string // PEM file the server's certificate is verified against
	ServerName string // overrides the name checked in the certificate
	TokenFile  string // the bearer token, read from a file so it never shows in a process list
	User       string // the username sent alone, for a connection a client certificate authenticates (GL-6)
	Cert, Key  string // the client certificate and its key, PEM files (GL-19)
}

// Dial mirrors the CP's own rule (internal/cp/gnmi ListenerCredentials,
// gNMI 3.1, CFG-6): plaintext only to a loopback address with no CA
// given, which is the CP's -gnmi-insecure-loopback listener and needs
// no credentials; TLS everywhere else, against the CA file or the
// system roots. A token, a username or a client certificate never
// travels in plaintext.
func (c Conn) Dial() (*grpc.ClientConn, error) {
	host, _, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return nil, fmt.Errorf("address %q: %w", c.Addr, err)
	}
	plain := c.CA == "" && isLoopback(host)
	if plain {
		switch {
		case c.TokenFile != "":
			return nil, errors.New("a token needs TLS: give -ca, the loopback dev listener takes no credentials")
		case c.User != "":
			return nil, errors.New("a username needs TLS: give -ca, the loopback dev listener takes no credentials")
		case c.Cert != "" || c.Key != "":
			return nil, errors.New("a client certificate needs TLS: give -ca")
		}
		return grpc.NewClient(c.Addr, wholeReplies, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	cfg := &tls.Config{ServerName: c.ServerName, MinVersion: tls.VersionTLS12}
	if c.CA != "" {
		pem, err := os.ReadFile(c.CA)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no PEM certificate", c.CA)
		}
	}
	if c.Cert != "" || c.Key != "" {
		if c.Cert == "" || c.Key == "" {
			return nil, errors.New("a client certificate needs both -cert and -key")
		}
		pair, err := tls.LoadX509KeyPair(c.Cert, c.Key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	opts := []grpc.DialOption{wholeReplies, grpc.WithTransportCredentials(credentials.NewTLS(cfg))}
	if c.TokenFile != "" && c.User != "" {
		return nil, errors.New("one credential: -token-file or -user")
	}
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, err
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return nil, fmt.Errorf("%s is empty", c.TokenFile)
		}
		opts = append(opts, grpc.WithPerRPCCredentials(bearer(tok)))
	}
	if c.User != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(username(c.User)))
	}
	return grpc.NewClient(c.Addr, opts...)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// bearer is the token as the CP's StaticAuth reads it: the
// authorization metadata key, "Bearer " prefixed.
type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

func (bearer) RequireTransportSecurity() bool { return true }

// username is gNMI 3.1's username-only metadata: authorized by the CP
// when the connection presented a client certificate it verified.
type username string

func (u username) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"username": string(u)}, nil
}

func (username) RequireTransportSecurity() bool { return true }
