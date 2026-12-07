#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The throwaway certificates of the gNMI TLS suites (tests/26-gnmi-tls,
# tests/27-cli-config; research/gnmi-listener.md Exit), made for one
# run and never committed (.gitignore): a lab CA, the CP's server
# certificate for the name osvbng-cp and the addresses given, a client
# certificate the CA signed, and another CA with its own client
# certificate for the refusals (an untrusted CA at the client, a
# certificate the listener's bundle does not cover).
#
#   lab-certs.sh <dir> <cp address>...

set -euo pipefail

dir=$1
shift
rm -rf "$dir"
mkdir -p "$dir"
san="DNS:osvbng-cp"
for ip in "$@"; do san="$san,IP:$ip"; done

ca() { # name
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj "/CN=$1" -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,digitalSignature" \
    -keyout "$dir/$1.key" -out "$dir/$1.pem" 2>/dev/null
}

leaf() { # name ca extension
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=$1" -addext "$3" -keyout "$dir/$1.key" -out "$dir/$1.csr" 2>/dev/null
  openssl x509 -req -in "$dir/$1.csr" -CA "$dir/$2.pem" -CAkey "$dir/$2.key" -CAcreateserial \
    -days 1 -copy_extensions copy -out "$dir/$1.pem" 2>/dev/null
  rm -f "$dir/$1.csr"
}

ca ca
ca other-ca
leaf server ca "subjectAltName=$san"
leaf client ca "extendedKeyUsage=clientAuth"
leaf other-client other-ca "extendedKeyUsage=clientAuth"
# The CP container and gnmic's read them through a bind mount as
# whatever user the image runs; a lab key is not a secret.
chmod 644 "$dir"/*.key
