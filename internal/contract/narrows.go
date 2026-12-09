// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

import (
	"slices"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Narrows reports whether next is the session prev with addresses
// given up and nothing else changed: each address of next is prev's or
// empty, its framed routes are among prev's, and every other field is
// equal. Such a change claims nothing in a dataplane that another
// session's deletion could have freed, which is what lets the CP send
// it in one batch with session deletions queued before it (the agent
// applies a batch's upserts first; cp.applyQueue.next). False for
// anything that is not a session with addressing, and when in doubt.
func Narrows(prev, next *upv1.Entity) bool {
	if sessionAddressing(prev) == nil || sessionAddressing(next) == nil {
		return false
	}
	p, n := proto.Clone(prev).(*upv1.Entity), proto.Clone(next).(*upv1.Entity)
	pa, na := sessionAddressing(p), sessionAddressing(n)
	for _, f := range [][2]*string{
		{&pa.Ipv4Address, &na.Ipv4Address},
		{&pa.Ipv6Address, &na.Ipv6Address},
		{&pa.DelegatedPrefix, &na.DelegatedPrefix},
		{&pa.Ipv6NextHop, &na.Ipv6NextHop},
		{&pa.SlaacPrefix, &na.SlaacPrefix},
	} {
		if *f[1] != "" && *f[1] != *f[0] {
			return false
		}
		*f[0], *f[1] = "", ""
	}
	for _, r := range na.GetFramedRoutes() {
		if !slices.Contains(pa.GetFramedRoutes(), r) {
			return false
		}
	}
	pa.FramedRoutes, na.FramedRoutes = nil, nil
	return proto.Equal(p, n)
}

// sessionAddressing is the addressing of a session entity that has
// one, nil for every other entity.
func sessionAddressing(e *upv1.Entity) *upv1.SubscriberAddressing {
	switch k := e.GetKind().(type) {
	case *upv1.Entity_IpoeSession:
		return k.IpoeSession.GetAddressing()
	case *upv1.Entity_PppoeSession:
		return k.PppoeSession.GetAddressing()
	case *upv1.Entity_L2TpSession:
		return k.L2TpSession.GetAddressing()
	}
	return nil
}
