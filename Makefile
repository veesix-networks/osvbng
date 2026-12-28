# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

GOBIN := $(shell go env GOPATH)/bin
export PATH := $(PATH):$(GOBIN)

# up/ is a real directory in this tree (the VPP plugin sources), so the
# compose targets must be phony or make calls them up to date.
.PHONY: build test dead-check cover-check cover-update cover-unit up down rig-check proto proto-lint proto-breaking proto-drift adr-check arch-check runner-check pin-check fmt-check helm-check helm-package helm-push ci tools binapi vpp-build vpp-dev vpp-perf frr-build lablab-up lab-sync lab-case lab-down lab-all release-cycle

build:
	go build ./...

# The tests' temporary directories are in memory where the host has
# /dev/shm (osvbng #970). 48 test files open a real journal, mirror or
# lease voter under t.TempDir(), which sync on every write as they do
# in production, and every package runs at once: on a real disk a
# lease round of three small syncs took 0.8 to 1.5 s in a full run
# (osvbng #782) and tests with millisecond deadlines measured the
# host. A sync there returns at once, so no unit test proves anything
# about power loss; none did, and what a restart finds is the lab
# suites' to prove. The compiler's own work stays on disk (GOTMPDIR).
# The directory's name is short on purpose: the dataplane tests bind
# unix sockets under t.TempDir(), whose path holds the test's name,
# and a socket's path is 107 octets at most. Under a name twelve
# octets longer two of them could not bind.
# Every test runs every time (-count=1). Go's test cache keys on the
# files and the environment variables a test read, not on the machine:
# a lab runner served internal/dataplane/vpp's pass from before its
# CPU set changed, 56 of 61 packages cached in one gate run, and a
# test that read the host had been failing there unseen.
test:
	@if [ -d /dev/shm ] && [ -w /dev/shm ]; then \
		dir=$$(mktemp -d /dev/shm/ot.XXXXXX) && trap 'rm -rf "$$dir"' EXIT && \
		GOTMPDIR="$${GOTMPDIR:-$${TMPDIR:-/tmp}}" TMPDIR="$$dir" go test -count=1 ./...; \
	else \
		go test -count=1 ./...; \
	fi

# Dead code never merges (ADR 0027): deadcode plus staticcheck U1000,
# zero findings. Both pinned in `tools`.
dead-check:
	./scripts/check-dead.sh

# The coverage ratchet (ADR 0027): the unit suite instrumented over the
# whole tree, lab profiles from .cover/lab/ merged when present, every
# package checked against coverage-baseline.txt, which only moves up.
# cover-update rewrites the baseline from the run and refuses to lower it.
# Not in `ci` since ADR 0063: lab.yml on the lab runner checks
# both columns after every suite and opens the bump as a PR.
cover-check:
	./scripts/cover.sh

cover-update:
	./scripts/cover.sh update

# The unit column alone, which needs no lab: the pull request gate's
# (osvbng #1007). It runs the unit suite itself, so `ci` has it in
# place of `test`.
cover-unit:
	./scripts/cover.sh unit

up:
	docker compose -f deploy/compose/docker-compose.yml up -d --build

down:
	docker compose -f deploy/compose/docker-compose.yml down -v

# Phase 1 step 2 exit on the running rig: config over gnmic, target
# check, convergence, placement and the disruptive refusal
# (deploy/compose/check.sh).
rig-check:
	./deploy/compose/check.sh

proto:
	buf generate

proto-lint:
	buf lint api/proto

# Breaking-change gate for the contract: compares against main. ADVISORY
# (leading dash, non-fatal) while the contract is a v0 draft; the
# contract v1.0 freeze ADR removes the dash and makes it strict.
proto-breaking:
	-buf breaking api/proto --against '.git#branch=origin/main,subdir=api/proto'

# Generated code must match the protos that are checked in.
proto-drift: proto
	git diff --exit-code gen

adr-check:
	./scripts/check-adr-index.sh

# Requirement ledgers in research and design docs must be well formed
# and every done row must name a test that exists (ADR 0024).
ledger-check:
	./scripts/check-ledger.sh

# The release notes an operator reads (CONTRIBUTING.md, Release notes):
# one short line a change.
notes-check:
	./scripts/check-release-notes.sh

# -count=1 is load-bearing: the boundary test's real input is `go list`
# over the whole tree, which the test cache cannot see, so a cached
# pass would mask a new violation.
arch-check:
	go test -count=1 ./internal/arch/

# The Helm charts (ADR 0050): lint, render, the promised refusals and a
# package, with the helm binary .github/workflows/ci.yml pins.
helm-check:
	./scripts/check-helm.sh

# Both charts as OCI artifacts (ADR 0008): packaged into dist/charts,
# then pushed with `make helm-push registry=oci://<host>/<path>` after
# `helm registry login` (HELM_PUSH_FLAGS=--plain-http for a registry
# without TLS, a local mirror).
helm-package:
	helm package -d dist/charts deploy/helm/osvbng-cp deploy/helm/osvbng-up

helm-push: helm-package
	@test -n "$(registry)" || { echo "usage: make helm-push registry=oci://<host>/<path>" >&2; exit 1; }
	for chart in dist/charts/*.tgz; do helm push $(HELM_PUSH_FLAGS) "$$chart" "$(registry)" || exit 1; done

ci: runner-check pin-check fmt-check proto-lint proto-breaking proto-drift build cover-unit dead-check arch-check adr-check ledger-check notes-check helm-check

# Every tracked Go file is gofmt clean, the generated ones included
# (vbng #526). The offending files are printed; `gofmt -w` on them is
# the fix.
fmt-check:
	@out=$$(gofmt -l $$(git ls-files '*.go')); test -z "$$out" || { echo "$$out"; echo "fmt-check: not gofmt clean" >&2; exit 1; }

# No job on a GitHub-hosted runner (CLAUDE.md, Build and CI; ADR 0053
# amendment of 2026-11-27): every runs-on names a self-hosted runner.
# The offending lines are printed.
runner-check:
	@! grep -n 'runs-on:' .github/workflows/*.yml | grep -v 'self-hosted' || { echo "runner-check: a job is not on a self-hosted runner" >&2; exit 1; }

# A submodule pin is origin/main's or a descendant of it: a pin moved
# back takes merged work out of the build with nothing in the diff to
# say so (scripts/check-pins.sh).
pin-check:
	./scripts/check-pins.sh

# The dead-code pins are mirrored in .github/workflows/ci.yml (prebuilt
# staticcheck, cached deadcode); bump both together.
tools:
	go install github.com/bufbuild/buf/cmd/buf@v1.72.0
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
	go install go.fd.io/govpp/cmd/binapi-generator@v0.13.0
	go install golang.org/x/tools/cmd/deadcode@v0.52.0
	go install honnef.co/go/tools/cmd/staticcheck@v0.8.2

# Regenerates gen/vppapi from the build container's own VPP (ADR 0013).
# Not in `ci`: checking it would mean building VPP in CI.
binapi:
	./scripts/gen-binapi.sh

# The dataplane is the vpp/ submodule (osvbng-vpp, ADR 0025): the build
# pipeline, the patch queue and the perf rig live there and these
# targets delegate. Artifacts land in vpp/dist.
# Each holds the host while it runs (scripts/host-claim.sh): the build
# volumes are named and shared by every checkout on a box, and the perf
# rig takes the NIC and the cores a lab uses.
vpp-build:
	./scripts/host-claim.sh run vpp-build -- $(MAKE) -C vpp vpp-build

vpp-dev:
	./scripts/host-claim.sh run vpp-dev -- $(MAKE) -C vpp vpp-dev

# The perf rig drives this tree's agent as the ring drainer.
vpp-perf:
	./scripts/host-claim.sh run vpp-perf -- env OSVBNG_SRC=$(CURDIR) $(MAKE) -C vpp vpp-perf

# The routing stack is the frr/ submodule (osvbng-frr, ADR 0117): FRR's
# own packaging at the pinned release with osvbng's options and patch
# queue. Artifacts land in frr/dist, which the UP image and the host
# packages install in place of the FRR project's package.
frr-build:
	./scripts/host-claim.sh run frr-build -- $(MAKE) -C frr frr-build

# Lab suites (Robot Framework, testing-strategy layer 3; local only,
# never the PR gate): make lab suite=03-srg-switchover
lab:
	./tests/rf-run.sh ./tests/$(suite) $(ROBOT_ARGS)

# The development cycle (ADR 0063): lab-case runs the cases a glob names
# (Robot's --test) on the standing lab, deploying it first when none
# stands, in seconds; lab-up runs every case but the slow ones, in
# minutes, for a change that needs the state a whole suite makes;
# lab-sync puts what changed of the host-built binaries into the
# running containers (SYNC_ARGS=--plugins adds the dev build's
# plugins); lab-down destroys the topology and its bridges. Edit,
# lab-sync, lab-case: seconds.
lab-up:
	./tests/rf-run.sh ./tests/$(suite) --keep --exclude slow $(ROBOT_ARGS)

lab-sync:
	./scripts/lab-sync.sh $(SYNC_ARGS)

lab-case:
	@test -n "$(case)" || { echo "usage: make lab-case suite=<nn-name> case=<glob>" >&2; exit 1; }
	./tests/rf-run.sh ./tests/$(suite) --keep --test "$(case)" $(ROBOT_ARGS)

lab-down:
	./scripts/lab-down.sh ./tests/$(suite)

# The release cycle's suites (ADR 0063 point 5): every suite under
# tests/ but the ones the hardware hosts own, in order, every one run
# whatever the others did; lab.yml calls this after the images.
# SKIP names suites to leave out (space separated).
lab-all:
	./scripts/lab-all.sh $(SKIP)

# Starts the release cycle on the Release PR's branch, or on ref=<ref>:
# every suite on the lab runner, each NIC's own and the acceptance
# suite on the installed pair, whose results gate the release
# (scripts/release-cycle.sh).
release-cycle:
	./scripts/release-cycle.sh $(ref)
