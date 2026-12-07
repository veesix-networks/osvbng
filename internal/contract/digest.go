// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"crypto/sha256"
	"sort"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Digests computes the ADR 0010 audit digest per entity type: sha256
// over the entities of that type sorted by id, each as its id, a NUL
// and its deterministic protobuf encoding. CP and UP call this same
// function over their own view, so a disagreement is state, never
// encoding (research/up-intended-state.md, UPS-16). Types are returned
// in name order.
func Digests(entities []*upv1.Entity, gen uint64) []*upv1.Digest {
	byType := map[string][]*upv1.Entity{}
	ids := map[*upv1.Entity]string{}
	for _, e := range entities {
		typeName, id, err := EntityKey(e)
		if err != nil {
			continue
		}
		byType[typeName] = append(byType[typeName], e)
		ids[e] = id
	}
	types := make([]string, 0, len(byType))
	for t := range byType {
		types = append(types, t)
	}
	sort.Strings(types)
	opts := proto.MarshalOptions{Deterministic: true}
	out := make([]*upv1.Digest, 0, len(types))
	for _, t := range types {
		list := byType[t]
		sort.Slice(list, func(i, j int) bool { return ids[list[i]] < ids[list[j]] })
		h := sha256.New()
		for _, e := range list {
			h.Write([]byte(ids[e]))
			h.Write([]byte{0})
			b, _ := opts.Marshal(e)
			h.Write(b)
		}
		out = append(out, &upv1.Digest{
			EntityType:  t,
			Generation:  &upv1.Generation{Value: gen},
			Sha256:      h.Sum(nil),
			EntityCount: uint64(len(list)),
		})
	}
	return out
}

// CompareDigests reports the entity types on which two digest sets
// disagree: a type present on one side only, a different count, or a
// different hash. Empty means the views match.
func CompareDigests(a, b []*upv1.Digest) []string {
	index := func(ds []*upv1.Digest) map[string]*upv1.Digest {
		m := make(map[string]*upv1.Digest, len(ds))
		for _, d := range ds {
			m[d.GetEntityType()] = d
		}
		return m
	}
	am, bm := index(a), index(b)
	seen := map[string]bool{}
	var bad []string
	for t, da := range am {
		seen[t] = true
		db, ok := bm[t]
		if !ok || da.GetEntityCount() != db.GetEntityCount() || string(da.GetSha256()) != string(db.GetSha256()) {
			bad = append(bad, t)
		}
	}
	for t := range bm {
		if !seen[t] {
			bad = append(bad, t)
		}
	}
	sort.Strings(bad)
	return bad
}
