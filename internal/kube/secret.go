// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kube

import (
	"context"
	"net/http"
	"net/url"
)

// Secret is the part of a core/v1 Secret the configuration store
// reads and writes (ADR 0050 point 2). Data values are base64 on the
// wire, which []byte is in encoding/json.
type Secret struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   Meta              `json:"metadata"`
	Type       string            `json:"type,omitempty"`
	Data       map[string][]byte `json:"data,omitempty"`
}

// SecretList is one page of a list.
type SecretList struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []Secret `json:"items"`
}

func (c *Client) secretsPath() string { return c.namespaced("/api/v1", "secrets") }

// CreateSecret creates s in the namespace.
func (c *Client) CreateSecret(s *Secret) error {
	s.APIVersion, s.Kind = "v1", "Secret"
	return c.do(context.Background(), http.MethodPost, c.secretsPath(), "application/json", s, nil)
}

// GetSecret reads one Secret by name; IsNotFound when there is none.
func (c *Client) GetSecret(name string) (*Secret, error) {
	var s Secret
	if err := c.do(context.Background(), http.MethodGet, c.secretsPath()+"/"+url.PathEscape(name), "", nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// PatchSecretData replaces the named data keys with a JSON merge
// patch (RFC 7386), leaving metadata and other keys alone.
func (c *Client) PatchSecretData(name string, data map[string][]byte) error {
	return c.do(context.Background(), http.MethodPatch, c.secretsPath()+"/"+url.PathEscape(name), "application/merge-patch+json",
		map[string]any{"data": data}, nil)
}

// DeleteSecret deletes one Secret by name.
func (c *Client) DeleteSecret(name string) error {
	return c.do(context.Background(), http.MethodDelete, c.secretsPath()+"/"+url.PathEscape(name), "", nil, nil)
}

// ListSecrets returns every Secret matching the label selector, a
// page at a time: a page of fifty generations near the size limit is
// tens of MiB in one response, so the pages are kept small.
func (c *Client) ListSecrets(selector string) ([]Secret, error) {
	var all []Secret
	cont := ""
	for {
		q := url.Values{"labelSelector": {selector}, "limit": {"10"}}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page SecretList
		if err := c.do(context.Background(), http.MethodGet, c.secretsPath()+"?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Metadata.Continue == "" {
			return all, nil
		}
		cont = page.Metadata.Continue
	}
}
