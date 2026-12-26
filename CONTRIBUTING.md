# Contributing to osvbng

Issues and pull requests are welcome: bugs with a way to reproduce
them, interop reports against real CPE or RADIUS servers, and features
that start from a problem an operator has.

## How work is tracked

Every piece of work is an issue before it is a change, and the issues
are the roadmap.

- **Milestones say what is coming.** An issue in the milestone of a
  release (`1.2.0`) is confirmed for it. `later` holds what is wanted
  and not scheduled: a candidate, not a promise. An issue in no
  milestone has not been decided. The [roadmap](https://docs.osvbng.v6n.io/project/roadmap/)
  is those milestones.
- **The project board says what is happening, and in what order.**
  [The board](https://github.com/orgs/veesix-networks/projects/6) has Inbox (looked at, not yet agreed), Ready (agreed,
  anyone may take it), In progress, Blocked and Done. A new issue
  joins it when a maintainer gives it a `kind:` label; until then it
  is in the issue list and nowhere else. Its Roadmap
  view lists each release's issues in the order they are meant to be
  done. The next one is the top Ready issue of the earliest open
  release; take that one unless a maintainer has agreed another with
  you on its issue. Taking an issue moves it to In progress and
  changes nobody else's place. The maintainers set the order; if you
  think it is wrong, say so on the issue.
- **Start from an issue.** Open one from a template, or take the top
  Ready one and say so in a comment. A proposal from outside becomes
  Ready when a maintainer has agreed the problem and given it a
  milestone; until then it is a conversation, and a pull request for
  it may be asked to wait.
- **Write on the issue as you go.** One comment when you start, one
  when you are blocked (on what, and what you tried), one when you
  stop without finishing (where it stands, what is on the branch).
  The pull request closes the issue. Whoever picks the work up next,
  a person or a session, reads the issue and nothing else.
- **What you find on the way is a new issue**, not a
  second change in the same pull request. The exception is a defect
  in what you are building: that is fixed where it is found.
- **The tracker is reviewed every week.** On Mondays at 22:00 GMT the
  maintainers go through it: every new issue gets a milestone or is
  closed with the reason, the order inside the release in hand is
  checked, an issue In progress or Blocked with no word in a week is
  chased, and what `later` no longer needs is closed. The proposal
  they decide on is an issue titled `Review, <date>`, so you can read
  what was proposed and what was decided. For now it is a meeting of
  the maintainers at veesix ::networks; if the project comes to be
  led by more people, it becomes theirs. A new issue that affects the
  release in hand does not wait for Monday: say so in it.

A protocol or stack feature needs a research note before code (rule
11 in [CLAUDE.md](CLAUDE.md), ADR 0024): the specification read and
cited by section, every MUST and SHOULD in a ledger, the options
chosen and why. Architecture decisions are recorded as ADRs in
[context/](context/README.md). The rules in CLAUDE.md apply to every
change, whoever or whatever writes it.

## If you use an LLM

Using an LLM to help with a contribution is welcome, and it is always
said. The rule is the same for an outside contributor and for the
maintainers.

- **Say so.** Every pull request has an "LLM use" section and every
  issue form has the same question; the gate refuses a pull request
  without its answer. A comment posted by an agent says that it is
  one and on whose behalf.
- **You are the author.** You understand the problem being solved,
  not only the patch. You decided the approach: the model's first
  answer is a proposal, and the choice between ways of doing it is
  yours and is in the description.
- **You can explain the change.** Nobody is asked to recite the code
  line by line: reading a language is not the hard part any more. A
  reviewer may ask what problem a part solves, why this approach and
  not another, and what you asked the model for. The goal, the
  decisions and the direction you gave are yours to know; "the model
  wrote it" is not an answer to why. A change whose contributor
  cannot say why it is built the way it is waits until they can.
- **You ran it.** The proof in the pull request is what you ran and
  saw, not what the model said would happen.
- **Nothing reads as filler.** No generated boilerplate, no summary
  of the diff in place of a reason, no attribution trailers in commit
  messages: the section in the pull request is where it is said.

## The test environment you have

The maintainers test on their own hosts: a dev box that runs every lab
suite before a release and hardware hosts with ConnectX-5 and X520 NICs
([context/design/test-hosts.md](context/design/test-hosts.md)). You
have no access to them, and you do not need it to contribute.

CLAUDE.md mentions `osvbng-internal`. It is a private repository of
veesix ::networks holding the addresses and logins of those hosts,
notes about them, and research that cannot be published. You are
expected not to have it. Nothing is planned or decided there: the
queue is the milestones and the board, the handover is the issue, and
every decision and design is in [context/](context/README.md). You
can do work of the same standard without it:

- `make ci` runs what the pull request gate runs: lint, protobuf drift,
  build, unit tests, dead code, the design memory checks. Run it
  before you push. It needs Go (the version in `go.mod`); `make tools`
  installs the pinned buf, protoc plugins and dead-code tools. The
  unit tests keep their temporary directories in memory where the
  host has `/dev/shm`, so run them through `make test`: a bare
  `go test ./...` puts every package's journals and mirrors on your
  disk at once, takes four times as long, and tests with short
  deadlines can then fail for the disk's reasons.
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

- One problem per pull request, the problem stated first, and the
  issue it closes named.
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

## Release notes

The changelog has two parts, and only one of them writes itself.

- **The record** is `CHANGELOG.md`. release-please writes it from the
  pull request titles, every `feat`, `fix`, `perf` and `revert`, so a
  title says what an operator gets.
- **The notes** are `release-notes/<version>.md`, what an operator reads
  on the docs site's Changelog page in place of the record. A person
  answers for them; the `/release-notes` skill writes the first draft
  from the pull requests.

How a line is written:

- One change, one line, at most fifteen words, no full stop, readable in
  two or three seconds.
- What the operator can now do, or what no longer goes wrong. Not how it
  works inside: no queue, timer or library they never see.
- "A failed port moves its subscribers at once, however many are
  online", not "two topics hold the newest event of each subject".
- What must be acted on comes first, under `### Before you update`:
  `Action:` for something to do, `Changed:` for a default that moved.
  Nothing there is left out for length.
- Then `### What is new`: at most twelve lines, the change that matters
  most to an operator's day first. No other headings.
- The test of a line: would an operator who never uses that feature still
  know why it matters? If not, it is written again or left out.
- What does not fit, and what nobody running osvbng can notice, is left
  out. The record has it.

Detail goes in the docs page of the feature, and a line may link there.
`make notes-check` holds the form, and a release cycle does not start
for a version without notes.

## Working with an agent

CLAUDE.md and the skills under `.claude/skills` are the same rules and
rituals the maintainers' sessions follow, so an agent reads what a
person would. An agent starts where a person does: from the board,
the issue, its comments and the design memory. What a session did is
written on the issue, so nothing it learned is private to the
maintainers but the addresses of their test hosts. "If you use an
LLM" above applies to every change an agent helps with.

To read the board's order from the command line an agent needs `gh`
to hold the `read:project` scope (`gh auth refresh -h github.com -s
read:project`), though the board is public. Without it, look at the
board in a browser and tell the agent the issue, or let it list the
milestone's issues and ask on the issue whether that one is next.
The private `osvbng-internal` that CLAUDE.md mentions is not yours to
find: an agent that goes looking for it has misread the guidance.

## Licence

osvbng is under the GNU Affero General Public License v3.0 or later
([LICENSE](LICENSE)); osvbng-vpp is under Apache-2.0. Contributions are
accepted under the licence of the repository they go to.
