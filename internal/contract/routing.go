// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package contract

// RoutingClass is the routing intent of ADR 0038 point 3: the entities
// a UP's routing driver renders into its stack rather than the
// dataplane driver programming into the forwarding plane. The agent
// dispatches on it; the Srg is not in it, because the group belongs to
// the dataplane and only its prefixes reach the routing driver.
var RoutingClass = map[string]bool{
	"routing_instance": true,
	"bgp_peer_group":   true,
	"bgp_neighbor":     true,
	"prefix_set":       true,
	"community_set":    true,
	"as_path_set":      true,
	"route_policy":     true,
	"static_route":     true,
	"ospf_instance":    true,
	"ospf6_instance":   true,
	"isis_instance":    true,
	"ldp_instance":     true,
}

// IsRoutingClass reports whether an entity type is routing intent.
func IsRoutingClass(typeName string) bool { return RoutingClass[typeName] }
