# Contributing to osvbng

Issues and pull requests are welcome: bugs with a way to reproduce
them, interop reports against real CPE or RADIUS servers, and features
that start from a problem an operator has.

## How work starts

Open an issue from a template first. A protocol or stack feature needs
a research note before code (rule 11 in [CLAUDE.md](CLAUDE.md), ADR
0024): the specification read and cited by section, every MUST and
SHOULD in a ledger, the options chosen and why. Architecture decisions
are recorded as ADRs in [context/](context/README.md). The rules in
CLAUDE.md apply to every change, whoever or whatever writes it.

## The test environment you have

The maintainers test on their own hosts: a dev box that runs every lab
suite before a release and hardware hosts with ConnectX-5 and X520 NICs
([context/design/test-hosts.md](context/design/test-hosts.md)). You
have no access to them, and you do not need it to contribute:

- `make ci` runs what the pull request gate runs: lint, protobuf drift,
  build, unit tests, dead code, the design memory checks. Run it
  before you push. It needs Go (the version in `go.mod`); `make tools`
  installs the pinned buf, protoc plugins and dead-code tools.
- `make up` starts the compose rig (`deploy/compose/`): a control plane
  and a mock user plane talking over the SCi, for control plane work
  without a dataplane.
- The lab suites (`tests/<nn>-<name>/`, Robot Framework over
  containerlab) run on any Linux host with Docker, containerlab and
  2 MiB hugepages: `make vpp-build` builds VPP and the plugins in a
  container, `tests/build-images.sh` builds the images, and `make lab
  suite=01-ipoe-punt` runs one suite. `make lab-up`, `lab-sync` and
  `lab-case` keep a lab standing while you iterate (CLAUDE.md, Build
  and CI).
- Suites that need real NICs (`tests/23-hw-x520`, `tests/44-hw-mlx5`)
  run only on the maintainers' hosts, when a maintainer labels a pull
  request `hw`. The pull request gate also runs on the maintainers'
  runners, so a first pull request waits for a maintainer to approve
  its workflows.

The VPP plugins live in [osvbng-vpp](https://github.com/veesix-networks/osvbng-vpp),
consumed here as the `vpp/` submodule; plugin changes are pull requests
there, under Apache-2.0.

## Pull requests

- One problem per pull request, the problem stated first.
- Conventional Commits for the title: `fix(pppoe): ...`, `feat(cgnat):
  ...`; lowercase, imperative, no trailing period. The pull request is
  squash-merged with its title as the commit.
- Every commit is signed off (`git commit -s`), certifying the
  [Developer Certificate of Origin](https://developercertificate.org/);
  the gate fails a commit without it. You keep your copyright.
- New files carry the three-line AGPL header (CLAUDE.md, Licensing).
- Protocol code cites the section of the standard each branch
  implements; packet path code is measured (rule 4).
- Name the suites you ran and their result in the pull request.

## Working with an agent

CLAUDE.md and the skills under `.claude/skills` are the same rules and
rituals the maintainers' sessions follow, so an agent reads what a
person would. A maintainer's session also reads a private handover
that you will not have; start from the issue and the design memory
instead.

## Licence

osvbng is under the GNU Affero General Public License v3.0 or later
([LICENSE](LICENSE)); osvbng-vpp is under Apache-2.0. Contributions are
accepted under the licence of the repository they go to.
