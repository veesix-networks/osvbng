// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"sync"

	"github.com/veesix-networks/osvbng/internal/kube"
)

// Kubernetes keeps each generation as one Secret in the CP's namespace
// (ADR 0050 point 2, design/cp-config-and-reconcile.md "Persistence";
// HLM-5, HLM-6, HLM-8). One object per generation because ADR 0019's
// one object holding the history exceeds the API's 1.5 MiB request
// limit long before a production tree does; a Secret because the tree
// carries osvbng:sensitive leaves (RADIUS shared secrets) and Secrets
// are what k3s and RKE2 encrypt at rest. The Role the chart renders
// grants create, get, list, patch and delete on secrets in this
// namespace and nothing else (HLM-9); a refusal from a missing verb
// reaches the commit as the API's Forbidden.
//
// The config component is the only writer. A later CP replica (ADR
// 0019 failover, #276) loads the same Secrets, which is what carries
// configuration across a CP failover.
type Kubernetes struct {
	log      *slog.Logger
	api      *kube.Client
	instance string
	retain   int

	mu sync.Mutex
	// numbers are the generations the store holds, ascending, learned
	// at Load and kept by Save, so pruning deletes by name without
	// listing (a list carries every tree, tens of MiB at the limit).
	numbers []uint64
}

// Secret shape. The type keeps the generations apart from any other
// Secret in the namespace under kubectl; the label is what Load lists.
const (
	generationSecretType = "veesix.net/config-generation"
	instanceLabel        = "osvbng.veesix.net/config-instance"
	recordKey            = "record"
	// maxGenerationBytes is the API server's limit on a Secret's data
	// (1 MiB). The store refuses before the API does so the operator's
	// commit fails naming the size, not with a 422 about a field.
	maxGenerationBytes = 1 << 20
)

// instanceName is an RFC 1123 label short enough that
// "<instance>-gen-<20 digits>" stays a valid label too, and a valid
// label value.
var instanceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,36}[a-z0-9])?$`)

// NewKubernetes opens the store in the pod's own namespace as its
// service account.
func NewKubernetes(log *slog.Logger, instance string, retain int) (*Kubernetes, error) {
	api, err := kube.InCluster(kube.ServiceAccountDir)
	if err != nil {
		return nil, err
	}
	return newKubernetes(log, api, instance, retain)
}

func newKubernetes(log *slog.Logger, api *kube.Client, instance string, retain int) (*Kubernetes, error) {
	if !instanceName.MatchString(instance) {
		return nil, fmt.Errorf("config instance %q: lowercase letters, digits and hyphens, at most 38, starting and ending alphanumeric", instance)
	}
	if retain < 1 {
		retain = 1
	}
	return &Kubernetes{log: log, api: api, instance: instance, retain: retain}, nil
}

func (k *Kubernetes) name(number uint64) string {
	return k.instance + "-gen-" + strconv.FormatUint(number, 10)
}

func encodeRecord(r Record) ([]byte, error) {
	js, err := json.Marshal(r)
	if err != nil { // covskip: a Record is plain data that always marshals
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(js)
	zw.Close()
	if buf.Len() > maxGenerationBytes {
		return nil, fmt.Errorf("generation %d is %d bytes gzipped, over the %d byte limit of one Secret (ADR 0050 point 2)",
			r.Number, buf.Len(), maxGenerationBytes)
	}
	return buf.Bytes(), nil
}

func decodeRecord(s *kube.Secret) (Record, error) {
	var r Record
	zr, err := gzip.NewReader(bytes.NewReader(s.Data[recordKey]))
	if err != nil {
		return r, fmt.Errorf("secret %s: %w", s.Metadata.Name, err)
	}
	js, err := io.ReadAll(zr)
	if err != nil {
		return r, fmt.Errorf("secret %s: %w", s.Metadata.Name, err)
	}
	if err := json.Unmarshal(js, &r); err != nil {
		return r, fmt.Errorf("secret %s: %w", s.Metadata.Name, err)
	}
	return r, nil
}

// Save creates the generation's Secret, then prunes the oldest beyond
// the retention. The generation is durable once the create returns,
// so a failed prune does not fail the commit: the Secret it could not
// delete stays in numbers and the next Save tries again.
func (k *Kubernetes) Save(r Record) error {
	data, err := encodeRecord(r)
	if err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	err = k.api.CreateSecret(&kube.Secret{
		Metadata: kube.Meta{Name: k.name(r.Number), Labels: map[string]string{instanceLabel: k.instance}},
		Type:     generationSecretType,
		Data:     map[string][]byte{recordKey: data},
	})
	if err != nil {
		return err
	}
	k.numbers = append(k.numbers, r.Number)
	for len(k.numbers) > k.retain {
		if err := k.api.DeleteSecret(k.name(k.numbers[0])); err != nil && !kube.IsNotFound(err) {
			k.log.Warn("config generation not pruned, retrying at the next commit",
				"secret", k.name(k.numbers[0]), "err", err)
			break
		}
		k.numbers = k.numbers[1:]
	}
	return nil
}

// Confirm clears the unconfirmed flag inside the record with a merge
// patch of its data. A generation already pruned has nothing to
// confirm, as with File.
func (k *Kubernetes) Confirm(number uint64) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, err := k.api.GetSecret(k.name(number))
	if kube.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	r, err := decodeRecord(s)
	if err != nil {
		return err
	}
	r.Unconfirmed = false
	data, err := encodeRecord(r)
	if err != nil { // covskip: the record fit when it was saved and confirming only clears a flag
		return err
	}
	return k.api.PatchSecretData(s.Metadata.Name, map[string][]byte{recordKey: data})
}

// Load lists the instance's Secrets and returns their records in
// ascending generation order (the API lists by name, which does not
// sort numerically).
func (k *Kubernetes) Load() ([]Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	items, err := k.api.ListSecrets(instanceLabel + "=" + k.instance)
	if err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(items))
	for i := range items {
		if items[i].Type != generationSecretType {
			continue
		}
		r, err := decodeRecord(&items[i])
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Number < records[j].Number })
	k.numbers = k.numbers[:0]
	for _, r := range records {
		k.numbers = append(k.numbers, r.Number)
	}
	return records, nil
}
