#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Reads FreeRADIUS's accounting detail file out of its container and
# answers one question about it (the Robot keywords Radius Detail Count,
# Max and Last call it). The detail module writes one Accounting-Request
# per blank-line separated record, one `Attribute = value` per line.
#
#   radius-detail.sh <container> <glob> count <fixed string>
#   radius-detail.sh <container> <glob> max <attribute>
#   radius-detail.sh <container> <glob> last <Acct-Status-Type> <attribute>
#   radius-detail.sh <container> <glob> last-for <Acct-Session-Id> <Acct-Status-Type> <attribute>
#   radius-detail.sh <container> <glob> records

set -euo pipefail
container=$1 glob=$2 op=$3; shift 3
detail=$(docker exec "$container" sh -c "cat $glob 2>/dev/null" || true)
case "$op" in
  count) printf '%s\n' "$detail" | grep -cF -- "$1" || true ;;
  max)   printf '%s\n' "$detail" | awk -v a="$1 = " 'index($0, a) == 2 {n = $NF + 0; if (n > m) m = n} END {print m + 0}' ;;
  last)  printf '%s\n' "$detail" | awk -v s="Acct-Status-Type = $1" -v a="$2 = " '
           BEGIN {RS = ""}
           index($0, s) {n = split($0, l, "\n"); for (i = 1; i <= n; i++) if (index(l[i], a) == 2) v = l[i]}
           END {sub(/^[ \t]*[^=]*= /, "", v); print v}' ;;
  last-for) printf '%s\n' "$detail" | awk -v id="Acct-Session-Id = \"$1\"" -v s="Acct-Status-Type = $2" -v a="$3 = " '
           BEGIN {RS = ""}
           index($0, s) && index($0, id) {n = split($0, l, "\n"); for (i = 1; i <= n; i++) if (index(l[i], a) == 2) v = l[i]}
           END {sub(/^[ \t]*[^=]*= /, "", v); print v}' ;;
  # One JSON object per record, in the order the server wrote them,
  # with the attributes the accounting invariants read (the counters
  # with their Gigawords folded in, the Class, the cause, the server's
  # own receive Timestamp, and the NAS's Event-Timestamp as epoch
  # seconds, the instant the CP took the counters it sent); quotes
  # stripped, absent ones empty or 0.
  # mktime's UTC flag is gawk's alone; under TZ=UTC the one-argument
  # form gives the same epoch in gawk and in mawk (Debian's awk).
  records) printf '%s\n' "$detail" | TZ=UTC awk '
           BEGIN {RS = ""; split("Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec", m, " "); for (i in m) mon[m[i]] = i}
           {
             delete v; n = split($0, l, "\n")
             for (i = 1; i <= n; i++) {
               if (l[i] !~ /^[ \t]+[A-Za-z-]+ = /) continue
               k = l[i]; sub(/^[ \t]+/, "", k); sub(/ = .*/, "", k)
               x = l[i]; sub(/^[^=]*= /, "", x); gsub(/"/, "", x); v[k] = x
             }
             printf "{\"status\":\"%s\",\"id\":\"%s\",\"user\":\"%s\",\"class\":\"%s\",\"cause\":\"%s\",\"time\":%d,", v["Acct-Status-Type"], v["Acct-Session-Id"], v["User-Name"], v["Class"], v["Acct-Terminate-Cause"], v["Timestamp"] + 0
             printf "\"session_time\":%d,\"in_packets\":%d,\"out_packets\":%d,", v["Acct-Session-Time"] + 0, v["Acct-Input-Packets"] + 0, v["Acct-Output-Packets"] + 0
             # FreeRADIUS prints Event-Timestamp as "Nov  1 2026 08:29:41 UTC".
             split(v["Event-Timestamp"], e, /[ :]+/)
             event = (e[1] in mon) ? mktime(e[3] " " mon[e[1]] " " e[2] " " e[4] " " e[5] " " e[6]) : 0
             printf "\"event\":%d,", event
             printf "\"in_octets\":%.0f,\"out_octets\":%.0f}\n", v["Acct-Input-Gigawords"] * 4294967296 + v["Acct-Input-Octets"], v["Acct-Output-Gigawords"] * 4294967296 + v["Acct-Output-Octets"]
           }' ;;
  *) echo "radius-detail.sh: unknown op $op" >&2; exit 2 ;;
esac
