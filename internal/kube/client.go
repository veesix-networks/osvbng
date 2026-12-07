// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package kube is the CP's minimal Kubernetes API client (ADR 0050
// point 3; client-go is about forty modules for the handful of calls
// the CP makes): the Secret calls of the configuration store and the
// Lease calls of the shard's leader election (ADR 0055 point 1). It
// authenticates as the pod's service account the way
// research/specs/kubernetes/access-api-from-pod.md describes: the API
// server from KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT_HTTPS,
// the bearer token, CA bundle and namespace from the mounted service
// account directory. The token is read on every request because a
// projected token rotates under the running pod; a cached one stops
// working within the hour.
//
// The same client runs outside a cluster wherever those two variables
// and a directory holding ca.crt, namespace and token are given, which
// is how the lab points a containerlab CP at its k3s node.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client is one service account's view of one namespace.
type Client struct {
	base      string
	namespace string
	tokenFile string
	http      *http.Client
}

// ServiceAccountDir is where the kubelet mounts the service account; a
// variable only so the tests can point it at their own files.
var ServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// InCluster builds the client from the pod's environment and the
// service account mount at dir, failing by name when the CP is not in
// a pod.
func InCluster(dir string) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = os.Getenv("KUBERNETES_SERVICE_PORT")
	}
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are unset: the kubernetes API is reachable only from a pod or with both set")
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("service account CA %s holds no certificate", filepath.Join(dir, "ca.crt"))
	}
	ns, err := os.ReadFile(filepath.Join(dir, "namespace"))
	if err != nil {
		return nil, fmt.Errorf("service account namespace: %w", err)
	}
	tokenFile := filepath.Join(dir, "token")
	if _, err := os.Stat(tokenFile); err != nil {
		return nil, fmt.Errorf("service account token: %w", err)
	}
	return &Client{
		base:      "https://" + net.JoinHostPort(host, port),
		namespace: strings.TrimSpace(string(ns)),
		tokenFile: tokenFile,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// Namespace is the service account's namespace, where every call lands.
func (c *Client) Namespace() string { return c.namespace }

// Meta is the part of an object's metadata the CP reads and writes.
// ResourceVersion rides an update so a concurrent writer conflicts
// (the Lease's optimistic renew, ADR 0055 point 1); the API ignores it
// on a create.
type Meta struct {
	Name            string            `json:"name"`
	Labels          map[string]string `json:"labels,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
}

// Error is a non-2xx answer, carrying the Status object's reason and
// message so a refusal (Forbidden from a missing Role, Invalid from an
// oversized Secret, Conflict from a stale resourceVersion) reaches the
// operator as the API said it.
type Error struct {
	Method, Path string
	Code         int
	Reason       string
	Message      string
}

func (e *Error) Error() string {
	return fmt.Sprintf("kubernetes %s %s: %d %s: %s", e.Method, e.Path, e.Code, e.Reason, e.Message)
}

func code(err error) int {
	var ke *Error
	if errors.As(err, &ke) {
		return ke.Code
	}
	return 0
}

// IsNotFound is the API's 404: the object does not exist.
func IsNotFound(err error) bool { return code(err) == http.StatusNotFound }

// IsConflict is the API's 409: an update carried a resourceVersion the
// object has moved past, or a create named an object that exists.
func IsConflict(err error) bool { return code(err) == http.StatusConflict }

func (c *Client) do(ctx context.Context, method, path, contentType string, body any, out any) error {
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fmt.Errorf("service account token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil { // covskip: the bodies are this package's own plain structs
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		ke := &Error{Method: method, Path: path, Code: resp.StatusCode, Reason: http.StatusText(resp.StatusCode)}
		var st struct{ Reason, Message string }
		if json.Unmarshal(data, &st) == nil && st.Message != "" {
			ke.Reason, ke.Message = st.Reason, st.Message
		}
		return ke
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (c *Client) namespaced(group, resource string) string {
	return group + "/namespaces/" + url.PathEscape(c.namespace) + "/" + resource
}
