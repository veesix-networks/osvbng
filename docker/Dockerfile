# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
# GOFLAGS=-cover builds the lab images (tests/build-images.sh) so a lab
# run writes coverage into GOCOVERDIR (ADR 0027); release builds leave
# it empty.
ARG GOFLAGS=
RUN CGO_ENABLED=0 GOFLAGS="${GOFLAGS}" go build -ldflags "-X main.version=${VERSION}" -o /out/osvbng-cp ./cmd/osvbng-cp \
 && CGO_ENABLED=0 GOFLAGS="${GOFLAGS}" go build -ldflags "-X main.version=${VERSION}" -o /out/osvbng-up ./cmd/osvbng-up \
 && CGO_ENABLED=0 GOFLAGS="${GOFLAGS}" go build -o /out/yangtree ./cmd/yangtree \
 && CGO_ENABLED=0 GOFLAGS="${GOFLAGS}" go build -o /out/osvbng ./cmd/osvbng

# Root variant for the dev rig; the Helm charts set runAsNonRoot+fsGroup properly.
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/osvbng-cp /usr/bin/osvbng-cp
COPY --from=build /out/osvbng-up /usr/bin/osvbng-up
# yangtree prints the CP's built-in modules as trees; no .yang file is
# on disk in this image, so the modules come from the binary.
COPY --from=build /out/yangtree /usr/bin/yangtree
# osvbng is the operator's CLI over this CP's gNMI listener (ADR 0044
# point 10); its schema is the same build's.
COPY --from=build /out/osvbng /usr/bin/osvbng
ENTRYPOINT ["/usr/bin/osvbng-cp"]
