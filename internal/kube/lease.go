// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kube

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Lease is a coordination.k8s.io/v1 Lease, the shard's leader-election
// lock (ADR 0055 point 1; research/specs/kubernetes/lease-api.md
// LeaseSpec). It holds no subscriber data and is not an IP lease: those
// stay journal records (ADR 0031).
type Lease struct {
	APIVersion string    `json:"apiVersion,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Metadata   Meta      `json:"metadata"`
	Spec       LeaseSpec `json:"spec"`
}

// LeaseSpec is every field of the reference's LeaderElectionRecord
// (client-go-leaderelection.md resourcelock), as the API serializes
// them: the pointers are the API's optional fields, absent when nil.
type LeaseSpec struct {
	// HolderIdentity is the replica that holds the Lease; empty when
	// the holder stepped down and any candidate may acquire.
	HolderIdentity *string `json:"holderIdentity,omitempty"`
	// LeaseDurationSeconds is how long a candidate waits after the
	// last observed change before it may acquire.
	LeaseDurationSeconds *int32 `json:"leaseDurationSeconds,omitempty"`
	// AcquireTime and RenewTime are read for change only, never for
	// their value: they are the holder's clock, not ours (the package
	// doc of client-go's leaderelection).
	AcquireTime *MicroTime `json:"acquireTime,omitempty"`
	RenewTime   *MicroTime `json:"renewTime,omitempty"`
	// LeaseTransitions counts the changes of holder; it is the shard's
	// term (ADR 0055 point 4).
	LeaseTransitions *int32 `json:"leaseTransitions,omitempty"`
}

// MicroTime is meta/v1 MicroTime on the wire: RFC 3339 with
// microseconds, UTC.
type MicroTime struct{ time.Time }

const microTimeLayout = "2006-01-02T15:04:05.000000Z07:00"

func (t MicroTime) MarshalJSON() ([]byte, error) {
	return []byte(`"` + t.UTC().Format(microTimeLayout) + `"`), nil
}

func (t *MicroTime) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	parsed, err := time.Parse(`"`+microTimeLayout+`"`, string(b))
	if err != nil {
		return err
	}
	t.Time = parsed
	return nil
}

func (c *Client) leasesPath() string { return c.namespaced("/apis/coordination.k8s.io/v1", "leases") }

// GetLease reads the Lease by name; IsNotFound when there is none.
func (c *Client) GetLease(ctx context.Context, name string) (*Lease, error) {
	var l Lease
	if err := c.do(ctx, http.MethodGet, c.leasesPath()+"/"+url.PathEscape(name), "", nil, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// CreateLease creates l and returns it as stored, resourceVersion
// included; IsConflict when the name exists.
func (c *Client) CreateLease(ctx context.Context, l *Lease) (*Lease, error) {
	l.APIVersion, l.Kind = "coordination.k8s.io/v1", "Lease"
	var out Lease
	if err := c.do(ctx, http.MethodPost, c.leasesPath(), "application/json", l, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateLease replaces the Lease with l, which carries the
// resourceVersion it was read at: IsConflict when another writer
// moved it since, which is what makes the renew optimistic and the
// acquisition safe against a concurrent candidate.
func (c *Client) UpdateLease(ctx context.Context, l *Lease) (*Lease, error) {
	l.APIVersion, l.Kind = "coordination.k8s.io/v1", "Lease"
	var out Lease
	if err := c.do(ctx, http.MethodPut, c.leasesPath()+"/"+url.PathEscape(l.Metadata.Name), "application/json", l, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
