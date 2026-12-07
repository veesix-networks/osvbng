// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import "github.com/veesix-networks/osvbng/internal/cp/pipeline"

// ignoreSLAAC counts an admitting message (a Discover, a Request, a
// Solicit) whose AAA result names a SLAAC prefix or pool
// (Framed-IPv6-Prefix below /128, Framed-IPv6-Pool, the local user's
// slaac leaves; rfc6911 2.1 and 2.4). Those name a PPP
// link's advertisement (ADR 0041 amendment point 1, PP-108, PP-109);
// an IPoE circuit advertises no prefix (ADR 0041 point 3), so the
// session goes on without it and the operator sees the count and the
// line, never a value silently honoured as something else (rule 8a).
func (f *Frontend) ignoreSLAAC(acID, key string, adm *pipeline.Admission) {
	if adm == nil || (adm.AuthResult.SLAACPrefix == nil && adm.AuthResult.SLAACPool == "") {
		return
	}
	f.drop("slaac from aaa ignored: an ipoe circuit advertises no prefix")
	f.sample.Warn("slaac prefix from aaa ignored on an ipoe circuit", "ac", acID, "key", key,
		"prefix", adm.AuthResult.SLAACPrefix, "pool", adm.AuthResult.SLAACPool)
}
