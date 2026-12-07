// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"embed"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/*.yang
var yangFS embed.FS

// The modules the frontend implements as published (config.Module.
// Standard) and its own. ietf-netconf and ietf-netconf-with-defaults
// define protocol operations, not data nodes; they are loaded so
// osvbng-netconf's augments of commit and edit-config resolve and so
// get-schema can hand their text out, and the loader drops their rpc
// nodes before any data check (ADR 0061 point 10). The publication
// modules (ADR 0061 point 12): ietf-netconf-notifications (rfc6470),
// ietf-subscribed-notifications (rfc8639), ietf-yang-push (rfc8641)
// and ietf-yang-patch (rfc8072), their rpcs and notifications served
// by subscribe.go and their data nodes (/streams, /subscriptions) by
// monitoring.go, with osvbng-netconf's deviations of what is not served.
// notifications and nc-notifications are the IETF's YANG transcription
// of rfc5277's two XSD schemas (create-subscription and the
// notification element; the netconf/streams tree of 3.4 and the two
// replay notifications): listed and served because a client that
// implements rfc5277 looks for them, and libnetconf2 (netopeer2-cli)
// crashes when the hello says :notification and the library lists
// neither (its fallback adds them to an unzeroed array).
var standardModules = []string{
	"ietf-datastores",
	"ietf-netconf",
	"ietf-netconf-with-defaults",
	"ietf-netconf-monitoring",
	"ietf-yang-library",
	"notifications",
	"nc-notifications",
	"ietf-netconf-notifications",
	"ietf-subscribed-notifications",
	"ietf-yang-push",
	"ietf-yang-patch",
}

// The modules loaded for what the standard ones import from them and
// for get-schema, with no data node in the tree (config.Module.
// ImportOnly): the two type libraries, and the five
// ietf-subscribed-notifications and ietf-yang-push pull in
// (ietf-restconf for the yang-data extension, ietf-netconf-acm for
// one extension statement, ietf-interfaces and ietf-network-instance
// for two feature-gated leaves, ietf-ip and ietf-yang-schema-mount
// because ietf-network-instance imports them). Nothing of theirs is
// served, and ietf-network-instance's top-level node would collide
// with osvbng's own network-instances.
var importOnlyModules = []string{
	"ietf-yang-types",
	"ietf-inet-types",
	"ietf-restconf",
	"ietf-netconf-acm",
	"ietf-interfaces",
	"ietf-ip",
	"ietf-yang-schema-mount",
	"ietf-network-instance",
}

// ModuleName is the frontend's own module.
const ModuleName = "osvbng-netconf"

// Modules lists the modules the netconf component registers, in load
// order: the import-only ones, the standard ones, then osvbng-netconf,
// which deviates and augments some of them.
func Modules() []config.Module {
	mods := make([]config.Module, 0, len(importOnlyModules)+len(standardModules)+1)
	for _, name := range importOnlyModules {
		mods = append(mods, config.Module{Name: name, YANG: text(name), Standard: true, ImportOnly: true})
	}
	for _, name := range standardModules {
		mods = append(mods, config.Module{Name: name, YANG: text(name), Standard: true})
	}
	return append(mods, config.Module{Name: ModuleName, YANG: text(ModuleName)})
}

func text(name string) string {
	b, err := yangFS.ReadFile("yang/" + name + ".yang")
	if err != nil { // covskip: the files are embedded at build; a missing one fails every test that loads the modules
		panic(err)
	}
	return string(b)
}

// Registration is what main hands the config component: the modules
// and the features they enable. The frontend's state providers are
// added once the component exists (Server.StateProviders), as the
// pipeline's are; nothing here reconciles, so the component converges
// on every generation with nothing to apply.
func Registration() config.Registration {
	var features []string
	for _, f := range moduleFeatures {
		features = append(features, f...)
	}
	return config.Registration{Component: "netconf", Modules: Modules(), Features: features}
}

// moduleFeatures are the YANG features this server enables per module,
// advertised on the module's capability URI and in the YANG library
// (rfc7950 5.6.4, rfc8639 2.9): ietf-netconf's five (rfc6241 8.2 to
// 8.6); ietf-subscribed-notifications' encode-xml (rfc8640 4 MUST) and
// subtree, not xpath (NC-37), configured, replay, dscp, qos,
// encode-json, interface-designation or supports-vrf
// (research/netconf.md "Addendum", the choices); ietf-yang-push's
// on-change.
var moduleFeatures = map[string][]string{
	"ietf-netconf":                  {"writable-running", "candidate", "confirmed-commit", "rollback-on-error", "validate"},
	"ietf-subscribed-notifications": {"encode-xml", "subtree"},
	"ietf-yang-push":                {"on-change"},
}

// deviations names, per deviated module, the module that deviates it:
// osvbng-netconf removes ietf-netconf-monitoring's partial-lock case,
// ietf-subscribed-notifications' filters and the by-reference and
// anydata filter nodes of its subscriptions, and makes the
// subscriptions operational state; ietf-yang-push's by-reference and
// anydata filter nodes go the same way.
var deviations = map[string][]string{
	"ietf-netconf-monitoring":       {ModuleName},
	"ietf-subscribed-notifications": {ModuleName},
	"ietf-yang-push":                {ModuleName},
}
