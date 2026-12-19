# Contributing

Issues and pull requests are welcome: bugs with a way to reproduce
them, interop reports against real CPE and RADIUS servers, and
features that start from a problem an operator has. The rules every
change follows, whoever writes it, are in the repository's
[CONTRIBUTING.md](https://github.com/veesix-networks/osvbng/blob/main/CONTRIBUTING.md)
and [CLAUDE.md](https://github.com/veesix-networks/osvbng/blob/main/CLAUDE.md).
This page is the short version.

## The repositories

| Repository | What it holds | Licence |
| --- | --- | --- |
| [osvbng](https://github.com/veesix-networks/osvbng) | The control plane, the user plane agent, the CLI, the charts, the lab suites | AGPL-3.0-or-later |
| [osvbng-vpp](https://github.com/veesix-networks/osvbng-vpp) | The VPP plugins and the VPP build, the `vpp/` submodule | Apache-2.0 |
| [osvbng-context](https://github.com/veesix-networks/osvbng-context) | Decisions (ADRs), design documents, research notes, the `context/` submodule | - |

Contributions are accepted under the licence of the repository they
go to. You keep your copyright.

## How work is tracked

Every piece of work is an issue before it is a change. An issue in a
release's milestone is confirmed for that release; `later` holds
candidates; the [roadmap](roadmap.md) is those milestones. The
[project board](https://github.com/orgs/veesix-networks/projects/6) says where each issue stands and, in its Roadmap
view, the order a release's issues are meant to be done in: the next
one is the top Ready issue of the earliest open release. Nothing is
planned anywhere else: the maintainers keep a private repository for
their test hosts' addresses and for research they cannot publish, and
you need nothing in it. Start from an issue, say on it when you start, when you are blocked and when you
stop, and let the pull request close it. What you find on the way is
a new issue, not a second change in the same pull request.

A protocol feature needs a research note before code: the standard
read and cited by section, every MUST and SHOULD in a ledger, the
options chosen and why. Architecture decisions are recorded as ADRs in
[context/](https://github.com/veesix-networks/osvbng/tree/main/context).

## If you use an LLM

It is welcome, and it is always said, by outside contributors and
maintainers alike. Every pull request and issue has an "LLM use"
answer. You are the author: you understand the problem and the goal,
the decisions are yours, including what you asked the model for, and
the proof is what you ran. Nobody is asked to recite the code line by
line; a reviewer may ask why it is built the way it is, and a change
whose contributor cannot say waits until they can.

## Building and testing on your own host

- `make ci` runs what the pull request gate runs. It needs the Go
  version in `go.mod`; `make tools` installs the pinned buf, protoc
  plugins and dead-code tools.
- `make up` starts the compose rig: a control plane and a mock user
  plane, for control plane work without a dataplane.
- The lab suites run on any Linux host with Docker, containerlab and
  2 MiB hugepages:

        make vpp-build                  # VPP and the plugins, in a container
        tests/build-images.sh           # the images the suites run
        make lab suite=01-ipoe-punt     # one suite

  While iterating, keep a lab standing: `make lab-up suite=<name>`
  once, then `make lab-sync` after each change and
  `make lab-case suite=<name> case=<glob>` for the case that proves
  it. `make lab-down suite=<name>` removes it.
- The hardware suites run only on the maintainers' hosts, when a
  maintainer labels a pull request `hw`.

See [Testing](testing.md) for what each suite proves.

## Pull requests

- One problem per pull request, the problem stated first, then the
  change, then how it was verified and what was not.
- The title is a Conventional Commit, lowercase, imperative, no
  trailing period: `fix(pppoe): ...`, `feat(cgnat): ...`. The pull
  request is squash-merged with its title as the commit, and the
  title is the changelog line: `feat`, `fix`, `perf` and `revert`
  reach the changelog, other types do not.
- Every commit is signed off (`git commit -s`), certifying the
  [Developer Certificate of Origin](https://developercertificate.org/).
  The gate fails a commit without it.
- New files carry the three-line AGPL header.
- Protocol code cites the section of the standard each branch
  implements. Packet path code is measured.
- Name the suites and cases you ran and their result.

The gate runs on the maintainers' runners, so a first pull request
waits for a maintainer to approve its workflows.
