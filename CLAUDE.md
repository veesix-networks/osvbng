# osvbng - working notes for Claude

**osvbng** (ADR 0085, ADR 0092): open source
disaggregated BNG platform following TR-459 control and user plane
separation (CUPS), free for anyone to run, with optional paid support.
The control plane (CP) and the user planes (UP) are ordinary programs:
they run together on one box, as a pair of boxes, or apart, on bare
metal, in containers or under Kubernetes (ADR 0086). A UP is a thin agent
colocated with a dataplane, VPP first, eventually hardware. Services
are unbundled: BNG subscriber management, CGNAT, L2 gateway and future services
are peer plugins over a shared attachment-circuit model, so someone can deploy
standalone CGNAT without carrying BNG subscriber state.

osvbng v0 (the `v0` branch of this repository) is the reference
implementation and test oracle. This code is a deliberate rewrite, not a
fork: code is ported module by module after a provenance check (see
Licensing below), and v0's robot/containerlab suites remain the
behavioral yardstick.

osvbng is the properly architected successor to osvbng v0, the
community effort that proved an open-source BNG could work. It was
built privately and published with a fresh history at v1.0.0, v0
moving to its branch (ADR 0085, ADR 0094). References like "vbng #634"
name issues and pull requests of the private repositories it was
written in. vBNG is the name of the supported offering and appears
nowhere in the tree.

**A session starts at the board and the issue, whoever it works for**
(ADR 0122). Read, in this order: the project board for which issue is
next, the issue and its comments, the design memory it cites. Those
are the handover, and they are public. Write on the issue when the
session starts, when it is blocked and when it stops.

**`../osvbng-internal` is veesix ::networks' own, and nothing is
driven from it** (Brandon, 2026-12-19, after the first session run
from the board read the private notes in full before it looked at the
board). It is a private repository of the maintainers at veesix
::networks: the addresses and logins of their test environment
(`test-hosts.md`), notes on that environment (`rig-notes.md`), and
research that cannot be published. It holds no queue, no handover, no
design and no rule; osvbng does not depend on it, and a contributor
is expected not to have it and needs nothing in it to do work of the
same standard. A session that finds the directory beside the checkout
does not open it to find out what to do: it reads `test-hosts.md` and
`rig-notes.md` only when it is about to run a lab or a build on the
Veesix nodes, and then only the part it needs. A session that does
not find it is missing nothing: it proves changes with `make ci`, the
compose rig and the lab suites on its own Linux host (CONTRIBUTING.md).

## Foundational rules (Brandon, 2026-08-08; these outrank preference)

1. **Never over-engineer.** No speculative abstraction, no architecture
   for its own sake, no flexibility nobody asked for. Always prefer the
   simple design over the complicated one; complexity must buy its way
   in with a concrete, current need. When two designs both work, ship
   the one with less machinery.
2. **Always know the problem being solved.** Every feature, fix and
   refactor exists to solve a stated problem. If you cannot say in one
   sentence what breaks or who is blocked without this change, stop and
   find out before writing code. PRs and ADRs lead with the problem,
   not the mechanism.
3. **Never deviate from a standard, and never write protocol code
   from memory.** This covers TR-459 AND every protocol RFC (DHCP,
   PPPoE, L2TP, RADIUS, ...). The spec text lives in
   `context/research/specs/` (fetch it there BEFORE writing the
   handler; rfc2131/2132/3046 arrived 2026-08-09 after the first DHCP
   pass was written from memory and got the NAK addressing rule and
   RENEWING unicast wrong). Every behavioral branch in protocol code
   cites the section it implements. Where the standard offers options,
   we choose one and record it; where we extend beyond it, the
   extension is documented and capability-advertised. Contradicting
   required behavior never merges.
4. **Hot-path code must ALWAYS be performant.** Anything on the packet
   path is held to `context/research/vpp-dataplane-performance.md`:
   single-writer state ownership, no locks, per-worker counters, branch
   hints, cache-conscious layout, measured Clocks/Packet on release
   builds. There is no "make it fast later" for the dataplane; slow hot
   -path code does not merge.
5. **Identity is NEVER node-local** (Brandon, 2026-08-09). Nothing that
   names a subscriber, circuit, port or session outside one UP may be a
   node-local handle: not sw_if_index, not a pool or vec index, not a
   VPP interface name (`TenGigabitEthernet0/1/0` differs per box too),
   not a PCI address. The CP-facing name is the operator-assigned role
   name (`DataplanePort.name`, e.g. "access0"); each UP maps that to its
   own local handle and keeps the mapping private. Apply the test before
   writing the field, not after: **if an SRG moved this subscriber to
   another UP right now, would this value still mean the same thing?**
   If no, it must not cross the SCi or CPRi, must not be persisted, and
   must not outlive a VPP restart in any cache. Where a dataplane hands
   us a local handle anyway (a punt descriptor's sw_if_index), the
   driver resolves it to the portable name at its own edge and DROPS
   what it cannot resolve, with a counter; it never guesses and never
   sends an empty identity. v0 leaked sw_if_index through every
   southbound signature and paid for it in HA. Detail and consequences:
   `context/design/up-contract.md`, "Port names are the HA-portable
   identity".
6. **Code lives with its domain; cmd/ is wiring only** (Brandon,
   2026-08-09, after parseDhcpPool landed in cmd/osvbng-cp/main.go). A
   main package contains flag declarations, construction and lifecycle
   glue, nothing else: anything that parses, validates, transforms or
   decides belongs to the package that owns the concept, where it has
   tests. Domain boundaries on the CP side are the admission pipeline
   design (cp-admission-pipeline.md): protocol frontends own protocol
   FSMs and wire formats, the pipeline core owns subscriber-generic
   logic (identity, AAA, IPAM, services, install, terminate), and
   the two never blur; the leakage test is that a new access protocol
   touches no core file. v0 kept these domains separate
   (aaa/dhcp/ipoe/ppp/pppoe) and it was right. Enforced mechanically
   where possible: internal/arch fails CI on substantial non-main
   functions in cmd packages.
7. **The CP is components on a bus, built for separation** (Brandon,
   2026-08-09). v0's base architecture is the structural reference:
   components with a managed lifecycle, providers behind interfaces,
   an event bus between components, a cache layer. osvbng carries it
   forward with the scale requirement stated up front: the bus
   abstraction must admit an external broker so components can be
   split into separate processes later without rework, and CP runtime
   state that must be shared across instances goes to Redis, not
   process memory. ADR 0016 and
   context/design/cp-component-architecture.md govern; new CP work
   lands as components in that shape, not as ad hoc wiring.
8. **No invented policy, no scripted source edits.** Two behaviors
   that caused real damage on 2026-08-09, banned by name: (a)
   inventing operational policy inline because the design has a gap
   (a hardcoded gateway MAC, then a made-up MAC derivation; the gap
   goes to Brandon or an ADR, the code refuses the case honestly
   until decided); (b) transforming Go source with python/sed/regex
   heredocs, which silently half-applies and hides diffs. Source
   changes go through the editing tools, file by file, reviewable.
   The one exception was the rename to osvbng (ADR 0092 point 4).
9. **No direction lock-in** (Brandon, 2026-10-16). v0 locked features
   to the first implementation that worked: one access protocol's
   assumptions in the core, VPP vocabulary in the southbound, one
   handover shape in the config tree, policy hardcoded where the
   design had a gap. Every later feature paid for it. Four questions
   are asked of every change before it merges: could a second access
   protocol (PPPoE, L2TP) be added without touching this code; could a
   second transport (VXLAN, pseudowire headend, SR-MPLS, tags inside
   any of them) be added without touching it; could a non-VPP UP
   implement it; is any policy hardcoded that an operator, RADIUS or a
   plugin should choose. The seams that make the answers yes are the
   pipeline frontend interface, the contract's transport and arrival
   oneofs with capability gating, the driver boundary, and rule 8a. A
   no on any question is a design gap to fix before the feature,
   never after. `context/design/phase1-ipoe-plan.md` applies this to
   every phase 1 step.
10. **Resilience is never a phase** (Brandon, 2026-10-16, ADR 0021).
   v0 built HA half way through for one protocol, then bolted it onto
   the rest, and never worked from the TR-459 model (section 4.4:
   subscriber groups, virtual MAC per group, requested state, backup
   strategy, UP independent action). Every feature carries its
   resilience behavior from its first commit: session entities are
   tagged with their SGRP and projected to every member UP, every
   component states what it projects, what changes on SGRP state
   change and what survives CP failover, and every step's exit test
   includes a hitless switchover on a two-UP group. The fifth
   question for every change: does this behave correctly with the
   group Backup here and Active elsewhere, across a switchover in
   both directions, with no protocol-specific HA path? There is no
   HA work package to schedule later, for IPoE, PPPoE, L2TP or
   anything else.

11. **Research before code** (Brandon, 2026-10-16, ADR 0024). v0's
   DHCP server and proxy went wrong because the research phase was
   short; PPPoE AC-Name and the PPP and HDLC framing differences
   between bngblaster and xl2tpd were learned on the rig. No protocol
   or stack feature starts without a research note from
   `context/research/0000-research-note-template.md`: the spec text
   read and cited by section, every MUST and SHOULD in a requirement
   ledger with a stable id, the options chosen and why, v0's
   implementation and its audited defects, how the oracles and real
   equipment behave, the rule 9 and rule 10 answers. The design doc
   maps every ledger id to code and test; `make ledger-check` fails
   the build on a done row without a real test. Building on the fly
   is what v0 did; it is banned here.

12. **The VPP side is idempotent, and a change is the fewest calls**
   (Brandon, 2026-10-31, after #304). Every plugin binapi add of what
   is already there succeeds and changes nothing, every delete of
   what is absent succeeds, and an add that names an existing object
   is its new shape in that one handler, never a delete and an add
   from the driver. The driver issues one call per change and none
   for an unchanged re-assert. A delete-then-add leaves a round trip
   where the object is absent and the workers act on it: bng_ipoe's
   filter dropped a DHCPv4 RELEASE in the gap of a family leaving,
   which held the session until its lease ran out. Each extra call is
   also a round trip the apply rate pays. New plugin messages and
   driver paths are designed this way from the first commit; the
   existing paths that are not are tracked (osvbng-vpp plugin guide,
   "Binapi is idempotent").

13. **No subagent unless Brandon asks for one in the session**
   (Brandon, 2026-12-13, after #649: a research agent and two
   implementers, about 1.46 million tokens, spawned on the session's
   own reading of "does not fit one context"; and 2026-12-05, after
   vbng #593: four readers and three builders, about two million
   tokens, for one branch in a decap, one small node and a function
   that mirrored 150 lines of the pppoe frontend). The session reads
   and builds inline, however large the issue: a feature that spans
   repositories is done one repository at a time, with a WIP commit
   between them. A session that judges an agent worth its cost says
   so in one line, with what the agent is for and roughly what it
   costs, and waits for his answer; it never spawns first. That
   covers every kind: a reader, an implementer, a reviewer, and the
   skills that start one (`/research`, `/implement-spec`), which are
   run only when he invokes them or says to. When he does ask: one
   agent per question that cannot be answered by a grep, never one
   per area by habit, never two over the same files, and a pattern
   recorded in a session handover is not a template for the next
   session.

14. **Find the root cause; never tune past a symptom** (Brandon,
   2026-12-18, after a session met a resilience group that moved by
   itself and an L2TP call that dropped on a restart, and answered
   with a hold timer for the first, a longer client timeout for the
   second and a settle sleep in the suite, when the cause was an LDP
   session reset nobody had looked for). A timer, a retry, a wider
   tolerance or a sleep is never the answer to behaviour that is not
   understood. When something is slow, flaps, or passes only some of
   the time, the session finds out why before it changes anything:
   the event that caused it, shown by timestamped evidence from the
   component that did it (the kernel's netlink events, FRR's own debug
   log, VPP's log and traces, the agent's and the CP's logs), followed
   down to the line of code or the protocol rule responsible. The
   change that follows removes that cause. A test that is unstable is
   a defect report about the product until it is proven to be the
   test's own; making it tolerant (a longer wait, a retry, a loosened
   assertion) never merges without the cause named in the same
   change. What is not yet understood is said in those words, never
   described as expected. Convergence is measured in milliseconds and
   every second in a recovery is accounted for by name: what comes
   next (TI-LFA, micro-loop avoidance) has no room for seconds nobody
   can explain.

15. **Timers are the operator's; the product never times failover or
   the subscriber dataplane with its own** (Brandon, 2026-12-18, said
   twice in one session before it was written down: a hold timer was
   proposed for a group that moved by itself, and after that was
   refused the same session left a 2 s wait it had itself put into
   every VPP restart, osvbng-vpp patch 0011 through linux-cp's
   `sync_attempt_delay_ms`, and offered the agent's relaunch backoff
   as an option to weigh). The only timers on a failover or recovery
   path are the protocol timers the operator configured (a hello and
   dead interval, a hold time, BFD). Everything the product does there
   is started by the event that makes it possible: a process exiting,
   an interface or a pair existing, a restore ending, a group
   changing state, a message arriving. No hold time, settle delay,
   backoff, debounce, grace period or poll interval of the product's
   own decides when a group moves, when a dataplane is relaunched,
   when routes are read or advertised, or when a subscriber forwards.
   Where an event is missing, the work is to get the event, never to
   wait a number chosen in code. A backoff belongs only where it
   protects something from a loop that is already failing (a process
   that dies again at once), it never delays a first attempt, and it
   is named in the design with what it protects. Lengthening or
   tuning a timer is never a fix, in the product or in a test. A
   change that adds a constant duration to one of these paths says so
   in its first line and does not merge without Brandon's word.

16. **No read ever stops the dataplane** (Brandon, 2026-12-25, mandatory,
   after an LNS's counters read was found to hold every worker: at 8
   million packets a second it lost 872,009 of them in ten seconds). Not
   for a counter, a show, a metric, an adoption or a support capture,
   not once in a dataplane's life, and not "for a moment". Counters are
   read from the dataplane's statistics memory or beside its workers. A
   VPP API message is answered with every worker held unless it is marked
   thread safe, so each read the driver makes is in
   `internal/dataplane/vpp/testdata/reads.txt`, which a unit test holds
   to the code and tests/01-ipoe-punt to the running VPP; osvbng-vpp's
   `make check` holds our plugins' reads to the same. The product never
   runs VPP's command line, whose commands hold the workers too. A read
   that cannot be made so is a design to change, never an exception, and
   a new dataplane driver answers the same question before it merges.

## Feature lifecycle (ADR 0024)

1. **Work is an issue before it is a change, and the issues are the
   roadmap** (Brandon, 2026-12-19, ADR 0122, after a session merged
   about thirty pull requests none of which had been on a list anyone
   could have pointed to, and he could no longer say what the next
   release held). A GitHub issue from one of the templates leads with
   the problem. Its milestone is its promise: a release's milestone
   (`1.2.0`) means confirmed for it, `later` a candidate, none
   undecided; only Brandon puts an issue in a release's milestone.
   The project board is its state: Inbox, Ready, In progress,
   Blocked, Done. **The board admits triaged issues only** (Brandon,
   2026-12-20, ADR 0122 point 3 as amended, #835, after #833 and #834
   never reached it): its auto-add workflow takes open issues with a
   `kind:` label, which only someone with triage access can apply,
   and puts them in Inbox; an issue without one is untriaged and off
   the board. The templates apply `feature`, `research` and
   `work-item`, never a `kind:` label, and that is what keeps the
   gate shut: never move a template onto a `kind:` label. `Ready`
   means anyone, a person or a session, may take it. **The board also holds the order** (Brandon, 2026-12-19):
   every item has a rank, shown by the board's Roadmap view grouped
   by milestone, and the next issue is the top Ready item of the
   earliest open release milestone (`gh project item-list 6 --owner
   veesix-networks --format json` returns the items in rank order
   with their status and milestone). The board is public, but `gh`
   reads a project only with the `read:project` scope: a session
   refused there asks its user to run `gh auth refresh -h github.com
   -s read:project`, and without it reads the milestone's open
   issues (`gh issue list --milestone 1.1.0`) and asks on the issue
   it means to take whether that one is next. A contributor's session
   never moves an item on the board; it comments on the issue and a
   maintainer moves it. Taking one moves it to In progress and leaves
   the rest where they are; finishing moves it to Done. **Closing an
   issue does not move its card** (Brandon, 2026-12-23, after #726 was
   closed by its pull request and sat In progress, and #585, finished
   and waiting only on the release, sat Blocked, on the day 1.1.0 was
   being tested): the session that merges the pull request moves the
   card in the same turn and reads the board back, and a session asked
   whether a release is ready reads the milestone's cards before it
   answers. Only Brandon
   reorders inside a release milestone: a session that thinks the
   order is wrong says so on the issue and takes the top one all the
   same. An issue is never a substitute for fixing a defect found in
   what is being built.
   **One issue per session** (Brandon, 2026-10-17, after a session
   that did five and compacted). A session takes one Ready issue and
   writes on it: a comment when it starts (what it will do, on which
   branch), a comment when it is blocked (on what, and what was
   tried), and a comment when it stops, finished or not (what is
   merged, what is on the branch, what the next person needs to
   know, the gotchas learned). The pull request closes the issue.
   Those comments are the handover: nothing a session learned about
   the work stays in a private file, and a session that cannot say
   where its issue stands in one comment has not finished stopping.
   **What is found on the way is a new issue in the Inbox (a
   maintainer's session gives it its `kind:` and `area:` labels, which
   put it there), never a second piece of work in the same
   session**, with two exceptions:
   a defect in what is being built is fixed where it is found, and
   what blocks the issue in hand is done first and said on the issue.
   Everything else waits for Brandon to give it a milestone. A session
   that finds itself about to start something with no issue stops and
   opens one.
   **The tracker is reviewed every Monday at 22:00 GMT** (Brandon,
   2026-12-20, ADR 0122 point 9, after the Inbox went from three to
   nine in the tracker's first day with nothing to empty it). The
   review is the maintainers' meeting, veesix ::networks' own for
   now. `/tracker-review` prepares it as an issue titled `Review,
   <date>`: a milestone or a closure proposed for every Inbox item,
   issues In progress or Blocked with no word in seven days, the
   release in hand against main, and what `later` no longer needs,
   three months untouched included. It decides nothing and changes
   nothing until the decisions are made, then applies them. A session
   that files an issue affecting the release in hand (a defect an
   operator would meet in it, or something its issues depend on) says
   so to Brandon in the same turn and in the issue; that one does not
   wait for Monday.
   **Decisions are asked, never handed over** (Brandon, 2026-10-18,
   after two sessions handed back a "waiting on Brandon" list with
   the next prompt): every choice made in his place and every open
   question is put to him with a recommendation and answered before
   the handover is written; what he decides lands in the same
   session, as a follow-up PR when the code changes.
   **After a compaction, continue; never wait** (Brandon, 2026-10-24,
   after a session stopped dead at "continue?" twice). A context
   compaction, automatic or `/compact`, is not a turn boundary and
   not a reason to ask anything. The first action after one is to
   re-read, in order: the handover (if you have one), the issue, the design
   doc section being implemented, the session's task list, and the
   working tree (`git status`, `git diff --stat`, the WIP commits on
   the branch, the latest lab log under `tests/out`). Then the
   in-progress step resumes exactly where it stopped, with no
   acknowledgement of the compaction and no recap. Guard against
   losing the thread before it happens: keep the task list current
   (one task per lifecycle step, the current one in progress), make
   a WIP commit before any long lab run, and write the one-line
   state of a failing run into the task list, not only into memory.
2. The research note (rule 11), reviewed before code.
3. ADRs for every architecture, protocol or stack decision, in the
   session that makes them.
4. The design doc at full depth with the ledger mapping.
5. The implementation PR citing spec sections per branch and naming
   the ledger ids it closes.
6. **The merge gate is the PR gate (ci.yml) plus the issue's own cases** (Brandon,
   2026-11-24, ADR 0063, after a day in which every source fix cost
   an image rebuild and a suite rerun). Two cycles, never mixed:
   - Development, per change, under five minutes: edit, `make
     lab-sync` (host-built binaries into the standing lab's
     containers), `make lab-case suite=<nn-name> case=<glob>` for the
     case that proves the change, `go test` of the package touched.
     The PR body names the cases run and the log. A PR on a shared
     path (the pipeline core, the driver, the agent, the shared
     keyword files) also runs and names the suite most likely to
     break. No suite rerun for coverage, no hardware perf per PR.
   - Release, before a release and never per PR or on a schedule
     (Brandon, 2026-12-09, after a nightly that was red for days for
     three unrelated reasons and told nobody anything): every suite,
     the full coverage column, each NIC's own suites, and
     tests/60-acceptance whole, slow cases included.
     `make release-cycle` starts it on the Release PR's branch
     (lab.yml on the lab runner, hw.yml on the nodes by NIC
     label, then hw.yml's `acceptance` leg on both nodes and its
     `load` leg last: each access protocol held steady under traffic
     for a patch release, tests/55-scale-mlx5 (50,000 subscribers of
     each protocol held on one box, #827), the limits and the soak as
     well for a minor or a major one, ADR 0116). The load leg holds osvbng to zero
     loss only where the platform carries the traffic with room and
     to no regression against testpmd and the last release; limits
     are reported, not gated, and what a customer's box carries is a
     hardware qualification outside the cycle (ADR 0125, #847,
     #849). Each run
     puts its result on the Release PR's last commit
     and the status `release-gate` is green when all five passed
     (scripts/release-gate.sh). main requires `release-gate` of every
     pull request: an ordinary one gets it at once, the Release PR
     only from the cycle, so a release cannot merge without it, and
     release.yml checks again before it publishes. `make
     release-cycle` merges main into the Release PR's branch first:
     release-please moves that branch only for a commit that reaches
     the changelog, so a test or ci fix would otherwise be missing
     from what the cycle runs. **A result is a record of what it ran,
     not of a commit** (ADR 0141, #1007, after the 1.2.0 cycle ran six
     times of eight hours, four of them for a fix to one suite): the
     product's digest and the suite's own files name it
     (`go run ./cmd/cycle units`), the records live on the branch
     `cycle-records`, and `make release-cycle` runs the units with no
     passing record. A commit to one suite's files voids that suite's
     record; a commit to the product voids every record, and the
     cycle is whole again. A failure in the cycle is fixed where it
     is found, in its own PR, before the release; never merge the
     Release PR with `--admin` past a gate that is not green.
   - **Releasing is Brandon's decision alone** (Brandon, 2026-12-12,
     after sessions kept starting, rerunning and gating work on a
     1.1.0 nobody had asked for). No session merges the Release PR,
     runs `make release-cycle`, dispatches lab.yml or hw.yml for
     a release, or writes a release into a handover or a prompt as a
     next step, unless Brandon asks for that in the session. Finished
     work merges to main as it is done and accumulates in the Release
     PR, so it goes out together in the release he calls; no merge
     is held back waiting for a release. This is the repo's answer to
     "released where the repo says so": the repo says only when he
     does.

## Design memory - context/ is the workflow, READ IT FIRST

`context/` is the osvbng-context submodule (ADR 0025), shared with
osvbng-vpp; run `git submodule update --init` in every clone and every
worktree before reading it. A design change is a PR in osvbng-context,
then a pin bump here. There is no external spec review; GitHub issues
are the intake (ADR 0024), not the spec. All design work follows this
pipeline:

1. **Research and ideas** land in `context/research/` (one markdown file per
   topic) or `context/ideas.md` (quick capture). Raw, exploratory, cheap.
2. **Decisions** are Architecture Decision Records in `context/decisions/`:
   one numbered file per significant or hard-to-reverse decision. Copy
   `0000-adr-template.md`. ADRs are append-only; a changed decision gets a NEW
   ADR and the old one is marked `Superseded by NNNN`.
3. **Design docs** in `context/design/` are living documents for things being
   built; they evolve with the implementation and cite the ADRs they satisfy.
4. `context/README.md` indexes everything. Every new ADR and design doc gets
   an index row in the same change that creates it.

When you make an architectural decision in a session, WRITE THE ADR in that
session. This is a standing instruction. Read the relevant ADRs before
changing architecture; do not relitigate accepted ADRs without writing a
superseding one.

## Licensing and provenance (ADR 0085)

osvbng is open source under AGPL-3.0-or-later. The product is free
software; what is paid is optional support, never the product. There is
no closed edition and no open-core split. Contributors keep their
copyright and certify each commit with a Signed-off-by line (the
Developer Certificate of Origin), which the PR gate checks
(scripts/dco-check.sh). **The PR title is the changelog**: `feat`,
`fix`, `perf` and `revert` reach it (Added, Fixed, Performance,
Reverted), every other type is hidden, so the type says whether an
operator needs to know (`pr-title.yml` checks the shape). Releases are
cut by release-please as v0's were (`.github/workflows/release-please.yml`):
each push to main updates the release PR and its changelog and tells
Discord. Wording is corrected in the release PR's CHANGELOG diff, never
on main; a merged title is corrected with `BEGIN_COMMIT_OVERRIDE` in its
PR body and a dispatch of release-please. Read the proposed version
before merging (`Release-As: X.Y.Z` in a commit footer corrects it).
A release is cut only when Brandon says so (feature lifecycle, point
6). The session he asks to cut one first lands `release-notes/<version>.md`
by a `docs` PR: one short line per change an operator can see, as
CONTRIBUTING.md's "Release notes" has it (`/release-notes` drafts them,
`make notes-check` holds the form, and `make release-cycle` refuses a
version without them, or with a card of its milestone that is not Done
on the board); the docs site's Changelog page shows those notes
in place of the generated entries (docs/hooks/changelog.py). Merging the release PR tags the version, announces it on
Discord and starts `.github/workflows/release.yml` (ADR 0093), which
publishes the images
`veesixnetworks/osvbng-cp` and `veesixnetworks/osvbng-up` on Docker Hub
and ghcr.io, the charts on ghcr.io as OCI artifacts, the `osvbng` CLI
binary on the GitHub release; `veesixnetworks/osvbng` is v0's. One box
without Kubernetes is the two images under a compose file (ADR 0088
point 4, `deploy/box`).

- New file headers, current year for new files:
  - Go/proto: `// Copyright 2026 The osvbng Authors`, then
    `// Licensed under the GNU Affero General Public License v3.0 or later.`
    and `// SPDX-License-Identifier: AGPL-3.0-or-later`.
  - Shell/YAML/Makefile/Dockerfile/conf: the same three lines with `#`.
  - JSON: skip (no comment syntax).
- v0 is GPL-3.0-or-later and its code may be ported whoever wrote it.
  When porting a v0 file, check `git log --follow` on it first: a file
  that carries an external contributor's work keeps its
  GPL-3.0-or-later header and that contributor's credit (GPLv3 section
  13 lets it sit in an AGPL work). The external contributions to v0 so
  far: Christopher Adigun (docker/Dockerfile dpdk line, #130), Saphal
  (scripts/dev/ QEMU dev environment, #251), kbu9999 (parent-interface
  promisc handling in pkg/southbound/vpp/interfaces.go, #301), nicko170
  (plugins/community/cgnat-http-exporter, #284), Tim Raphael (osvbng
  #426 and #434 across the QoS Go code, docs, suites 51 and 52 and
  tests/qos_checks.py; osvbng-vpp 83e99f4 across the osvbng_qos_sched
  plugin, cake_drr.h, cake_shaper.h and its tests/; osvbng-vpp 75a46a5,
  the session teardown reorder and `sup_sw_if_index` parenting in
  osvbng_pppoe.c).
- The VPP plugin suite lives in osvbng-vpp (Apache-2.0, so GPL plugin
  code is rewritten fresh there and never copied in) and is consumed
  as the `vpp/` submodule and its
  built artifact set (ADR 0025). osvbng carries no plugin source; plugin
  work is a PR in osvbng-vpp, written for a public reader, and the
  submodule pin moves afterwards. Plugins enter osvbng-vpp from its
  `v0` branch one at a time, only after passing the performance review
  bar and the plugin guide, rewritten where they do not; the `v0`
  branches of osvbng-vpp and osvbng-context are study references, never
  copied unreviewed.
- A v0 GPL header is kept only on a file that carries an external
  contributor's work; everything written here carries the AGPL lines.

## Deployment model (ADR 0086)

Anyone can run osvbng, and Kubernetes is one way to package it, not a
requirement. The shapes every design must serve:

- One box running the control plane and the user plane together: how
  most small ISPs will run it.
- A compact HA pair: two boxes, each running both.
- More sites as standalone instances, each with its own CP and UP.
- A centralised CP with UPs at the sites.

Consequences that bind every design:

- CP and UP are separate artifacts from day one, even when they share a
  box. SCi and CPRi always cross the gRPC boundary, localhost or WAN alike.
- Nothing in the CP or the UP may need Kubernetes to run. Where
  Kubernetes is the packaging (the Helm charts), target vanilla
  conformant APIs only; the reference single-node distro is k3s, RKE2
  the documented hardened alternative (CIS/FIPS). Never depend on
  anything distro-specific.
- UP survivability while the CP is unreachable is a first-class requirement,
  because a WAN will eventually sit between them.
- CP failover has two locks behind one surface (`replica.Leader`): a
  Kubernetes Lease (ADR 0055) and, without Kubernetes, the pair's
  lease from two of three voters (ADR 0090): `-lease pair` with the
  other CP and a witness, `osvbng-cp -lease-witness`, as voters, since
  two boxes cannot hold a quorum by themselves. tests/50-cp-pair and
  ACC-2 prove it; the UP side of the pair is a resilience group across
  the two UPs. A box and the witness lost together is the operator's
  `-lease none`.
- A host without containers is Debian 13 packages (ADR 0098,
  `deploy/deb`): systemd units for the CP and the UP, installed by
  `osvbng install` and updated in place from a signed bundle by
  `osvbng update plan`, `apply` and `rollback` (tests/56-host-packages,
  ACC-13). The VM image (ADR 0100, `deploy/image/build.sh`) is
  Debian's cloud image with a release's packages in it, one qcow2 for
  every role, and whoever boots it runs `osvbng install` there. Read
  `docs/deploy/` before saying what is or is not packaged.

## Conventions

- **Comments are durable context; write them purposefully.** This deliberately
  REVERSES v0's zero-comments rule (which still applies in the v0 repo).
  There is no issue tracker here, so comments are how a future session
  reconstructs intent at the point of use: why this approach, what invariant
  must hold, what the code cannot express, and which ADR or design doc
  governs (`see ADR 0003`, `see context/design/<doc>.md`). Never narrate what
  a line does; explain what it cannot say.
- **context/ references are allowed** in code, comments, commits and
  PRs: the design memory is published with the project.
- **LLM use is said, once, where the template asks** (Brandon,
  2026-12-19, ADR 0122). Every pull request's "LLM use" section and
  every issue form's question is answered truthfully, by the
  maintainers as by anyone: a pull request this session wrote says an
  LLM was used and for what. A comment an agent posts ends by saying
  it is one and on whose behalf. That is the only marker: commit
  messages carry no attribution trailer, and nothing reads as
  generated filler, since all of it is read in public. The contributor
  is the author: they understand the problem and the goal, the
  decisions and the direction given to the model are theirs, and they
  can say why the change is built the way it is; nobody is asked to
  recite it line by line (CONTRIBUTING.md, "If you use an LLM").
- **No emdashes, no endashes, no arrow symbols, no emoji** anywhere: docs,
  code, commits, UI copy. Plain ASCII, hyphens and commas.
- **The brand is "veesix ::networks"** (Brandon, 2026-10-16), exactly that
  styling, in everything outward: YANG organization statements, gNMI
  Capabilities, docs, UI and CLI copy, READMEs. The legal name "Veesix
  Networks Ltd." appears only where the law needs it, such as a support
  agreement; never in a file header.
- **Conventional Commits**, title only, no body, no attribution trailers,
  and signed off (`git commit -s`): the PR gate fails a commit without
  its author's Signed-off-by (scripts/dco-check.sh, ADR 0085 point 6).
  Types: feat, fix, docs, refactor, perf, test, ci, chore, build. Scopes are
  lowercase; description in imperative mood, no capital first letter, no
  period. PR title = squash-merge commit = changelog entry.
- **Branch from main before any edit** (`<type>/<short-description>`), never
  edit main directly. Every worktree initializes the submodules
  (`git submodule update --init`) before it is used.
- **Claude has standing permission (granted 2026-08-08) to commit, push,
  open PRs and merge them in this repo.** This differs from v0, where
  Brandon does all git operations. Still always work through the PR flow
  (branch, push, PR, squash merge with the PR title as the commit); announce
  what was merged. Brandon can revoke or scope this at any time. The
  Release PR is outside it: only Brandon decides when it merges.

## Build and CI

Go monorepo (ADR 0004), module `github.com/veesix-networks/osvbng`. Protos
live in `api/proto/osvbng/{up,cpri}/v1` (buf-canonical layout); generated Go
is COMMITTED under `gen/` so builds never require buf. Make targets:

- `make build` / `make test`: the Go tree (cmd/osvbng-cp, cmd/osvbng-up stubs).
  `make test` keeps the tests' temporary directories in memory
  (`/dev/shm`, #970): on a real disk every package's journals, mirrors
  and voters sync at once, a full run takes four times as long and a
  test with a millisecond deadline measures the host (#782). To repeat
  one test beside a loaded run, set `TMPDIR` to a short directory
  under `/dev/shm` yourself.
- `make proto`: regenerate `gen/` after editing protos; commit the result
  (CI fails on drift via `make proto-drift`).
- `make proto-lint` / `make proto-breaking`: buf lint and breaking-change
  gate against origin/main. Contract changes that fail `proto-breaking`
  need a deliberate major-version decision, not an override.
- `make adr-check`: `context/README.md` index in sync with
  `context/decisions/`; `make ledger-check`: requirement ledgers well
  formed (ADR 0024).
- `make vpp-build` / `vpp-dev` / `vpp-perf`: delegate to the `vpp/`
  submodule (osvbng-vpp, ADR 0025); artifacts in `vpp/dist`. `make
  binapi` regenerates the committed bindings from that build (ADR
  0013). Builds run on the build host, never in the PR gate.
- `make frr-build`: delegates to the `frr/` submodule (osvbng-frr, ADR
  0117, GPL-2.0-or-later): FRR's own packaging at the pinned release
  with the options of its `build/config.site` (realms on) and its patch
  queue; debs in `frr/dist`, which the UP image, the host packages and
  the VM image install in place of the FRR project's package. A change
  to FRR is a PR in osvbng-frr, then the pin moves here.
- `make ci`: everything CI runs (.github/workflows/ci.yml).
- `make pin-check`: a submodule pin is origin/main's or a descendant of
  it. A branch cut before a pin moved carries the old pin, and
  committing it moves the pin back: run `git submodule update --init`
  after every rebase, and never commit `context` or `vpp` in a change
  that is not about them.
- `make fmt-check`: every tracked Go file is gofmt clean, the
  generated ones included; `gofmt -w` on the files it prints.
- `make dead-check`: dead code never merges (ADR 0027): deadcode and
  staticcheck U1000, zero findings. Delete it, do not test it.
- `make cover-check` / `make cover-update`: the coverage ratchet (ADR
  0027, where it runs amended by ADR 0063). Per-package statement
  coverage against `coverage-baseline.txt`, which only moves up. The
  unit column is in `make ci` (`make cover-unit`, #1007), so a drop
  fails the pull request that makes it; lab.yml runs both columns
  with every suite's GOCOVERDIR profile under `.cover/lab/` and
  opens the bump from `cover-update` as a PR; a drop there fails
  that run and is a defect to find. A lab
  profile from a build older than a file it covers is refused, which
  there means a suite ran on the wrong binary. Exclude a
  block only with `// covskip: <reason>` for a branch no input can
  reach.
- `make lab-up suite=` / `lab-sync` / `lab-case suite= case=` /
  `lab-down suite=`: the development cycle (ADR 0063). lab-case
  deploys the suite's topology when none is standing (seconds), runs
  the cases its glob names with `tests/rf-run.sh --keep` (KEEP_LAB)
  and leaves the lab standing; lab-up runs every case but the `slow`
  ones the same way (minutes), for a change that needs the state a
  whole suite makes. lab-sync builds the binaries on the host and puts
  into the running containers only what changed since the last sync
  there (a CP change restarts the CP on its bound data, a UP change
  respawns the agent under a VPP that keeps forwarding) and returns
  once the CP has acknowledged the full sync of every UP that
  associated again: a few seconds. `make vpp-dev` then `make lab-sync
  SYNC_ARGS=--plugins` does the same for the plugins and restarts VPP;
  both refuse plugins built against another VPP core (the tag and the
  patch queue) than the one the image runs, which `make vpp-build` and
  `tests/build-images.sh` bring up to date. Image builds keep Go's
  build cache, so a rebuild after an edit is seconds. lab-down
  destroys the topology and its bridges. `make lab-all` is the
  release cycle's every-suite run.
- `go run ./cmd/yangtree [-dir d1,d2] [-model a.yang,b]`: print YANG
  modules as RFC 8340 trees (pyang -f tree shape, no Python). No -dir
  prints the modules built into osvbng-cp, which is what the CP image
  ships as /usr/bin/yangtree; -dir reads any modules on disk, ours or
  the OpenConfig and BBF corpus under context/research/specs/. -model
  selects by module or file name; omitted prints every module loaded.
- `make up` / `make down`: the compose software-integration rig
  (deploy/compose/: CP plus mock-UP associating over the SCi).
- `deploy/box/`: one box without Kubernetes (ADR 0088 point 4), the
  CP, Redis and one UP under Docker Compose, the UP on the host's
  network with its DPDK port named by PCI address
  (`OSVBNG_DPDK_PORTS=access0:0000:01:00.0`). Not the rig above: this is
  what an operator runs, and tests/49-box-compose proves it on a
  nic-cx5 node (a ConnectX port and a kernel interface);
  tests/62-hw-lag proves two X520 ports on vfio-pci under it, as one
  aggregated port (`nic-vfio.yml`).
- `make tools`: install buf, protoc plugins and the dead-code tools
  (pinned versions; generated code is byte-tied to the protoc plugins,
  so never bump casually).

**Lab suites are Robot Framework, always** (Brandon, 2026-10-17, after
three suites landed as bash scripts). v0's tests/ layout is the
reference: `tests/<nn>-<name>/<nn>-<name>.robot` beside its
containerlab topology and configs, shared keywords in
`tests/common.robot` (lab plumbing), `tests/osvbng.robot` (product
observations) and `tests/bngblaster.robot` (the subscriber oracle), run
with `make lab suite=<nn>-<name>` (tests/rf-run.sh, venv under
tests/.venv, logs under tests/out). A lab assertion is a Robot test
case with a name that states what it proves; a `run.sh` with
assertions in it never merges again. Shell is allowed only as a
keyword's implementation detail (tests/lib/*.sh, tests/lib-cover.sh).
A suite's setup and teardown are the deploy and the destroy plus
idempotent steps, so the suite runs on a standing lab (ADR 0063):
`Deploy Topology`, `Destroy Topology`, the coverage reset and harvest,
the bridge keywords and a teardown's `Stop BNG Blaster` honour
KEEP_LAB; a setup that does more asks `Lab Is Standing` and returns;
state a case needs is made by a case. A case whose wait is over
fifteen seconds by design (a lease's T1, a retention window, a timer
floor) carries `[Tags]    slow`.

**No job runs on a GitHub-hosted runner** (Brandon, 2026-11-27, ADR
0053's amendment, after the PR gate alone used about 1,600 of the
org's free minutes in a month). Every workflow in osvbng, osvbng-context
and osvbng-vpp names a self-hosted runner in `runs-on`; `ubuntu-latest`
or any other hosted label never merges (`make runner-check`). The PR
gate (ci.yml: lint, drift, build, unit tests, dead code, the DCO
sign-off, with cancel-in-progress and a hard timeout) runs on the lab
nodes' `vbng-ci` runners, registered per repository by osvbng-dut; a
runner takes one job at a time, so PRs of one repo queue, and the dev
box runs no CI (ADR 0107). Those runners run a pull request's own
Makefile and tests, a fork's included once its run is approved, so
they run as a user with no sudo and no docker, and nothing with a
write token or a secret runs on `vbng-ci`: a job like that which
needs no lab names `vbng-trusted` (release-please, a release's
gate). Approving a fork's run means its whole diff was read first. A pull request from someone without
write access waits for a maintainer's approval before any workflow
runs. Run `make ci` locally before pushing all the same. Heavy testing (robot/containerlab
suites, dataplane, the coverage ratchet, anything long-running) stays
off the PR gate, in lab.yml and the hardware legs. Never compile
tools from source in CI (prebuilt binaries only). The runners are
never org runners: the org's Default group admits public
repositories.

**Our own runners carry the release cycle** (ADR 0053, ADR 0063, ADR
0107, `context/design/test-hosts.md`: the nodes, NICs, cabling,
gotchas; their addresses are the maintainers', in osvbng-internal).
The lab is generic Debian 13 nodes deployed by Ansible from
veesix-networks/osvbng-dut, whose inventory says what each node
carries and which runners it holds. Runners are labelled by what a
node carries, not by its name: `vbng-lab` (every suite and the
ratchet in `.github/workflows/lab.yml`, which
runs only by dispatch: the release cycle on the Release PR's branch,
or named suites; and `release.yml` on a `v*` tag), `vbng-hw` with
`nic-x520`, `nic-cx5` or `nic-x710` (the NICs) and `numa2`.
`.github/workflows/hw.yml` runs each NIC's suites (`HW_SUITES_X520`,
`HW_SUITES_CX5`) on a PR labelled `hw` (only a writer can add it) and
by workflow_dispatch with a NIC and suites (`both` and `all` are the
release cycle's), one leg at a time, and its perf job (`make
vpp-perf` and the debug build with four workers) on a `v*` tag and by
dispatch; each run builds VPP and the images on its node from its
commit and destroys every lab afterwards, whatever the outcome. Its
`acceptance` job is tests/60-acceptance (m2-acceptance.md), the whole
suite on the node with the X520 with the other node as box B, after
the NIC legs and never beside one; alone it is a dispatch with
`acceptance` set and `suites` none, and every run of it sets
`release-cycle/acceptance` on its commit. Every
cable crosses the two nodes, so a hardware suite drives the peer node
too: it patches the far end of the suite's port back to this node and
moves its carrier, over `ssh peer` (tests/lib/peer.sh). A suite that
proves something only real NICs can joins the list of the NIC it
needs: tests/23-hw-x520 (the X520's PF and VFs, the Intel VF patch) is
the X520's and lab.yml skips it. A new node is a Debian 13
install, an entry in osvbng-dut's inventory and one playbook run.

**Load is tests/66-load-mlx5, by hand or as the release cycle's
last leg** (ADR 0112, ADR 0116, osvbng-context
design/load.md, docs/hardware/throughput.md). The box is deploy/box
on both ports of a node's ConnectX-5; the generator is TRex on the
peer node (`tests/lib/load/run.sh generator-up`), which brings IPoE
subscribers up through its own service (`trex_ipoe.py`). A figure is
believed only where the generator, the box's ports and the box's
graph agree (`merge.py`), and never without `tests/lib/load/node.sh
isolate` before the user plane starts: on a lab node the kernel's
periodic work lands on a polling worker's CPU and costs frames. The
rig turns Ethernet flow control off at both ends and refuses a run in
which a pause frame was sent or the generator's own port discarded a
frame: with pause on, a box past its limit slows the generator and
loses nothing, and every limit reads as the generator's. A ConnectX
port with pause off must hold its whole receive buffer: the card
cuts it to a thirteenth when pause is turned off and the port then
discards what the host had room for (`rx_discards_phy` with rx-miss
0), which the user plane undoes on its ports, the rig on the
generator's, and merge.py refuses a run without (ADR 0115's
amendment, #842; a worker or barrier stall loses in rx-miss instead,
which is how the two are told apart). The same discard comes
from anything else using the memory of the user plane's NUMA node
hard, a CI job or a build on the box node included: the suites hold
every other unit's memory to the other node for a run (`node.sh
memory-away`, #810, #844). When a load run loses frames, the
first step is a control: DPDK's testpmd in place of the user plane on
the same box and traffic (`/vpp-troubleshooting`, #847). On #810 the
largest loss was the generator's own cores bursting in step, which
testpmd lost to exactly as osvbng did. Never
read `show runtime` while a trial runs: it stops the workers. The
profiles are `tests/66-load-mlx5/specs/*.json`; each run writes
`result.json` and `report.html` under `tests/out/load/<profile>/`. Its
limits are TRex's to find; that each access protocol forwards under
load at all is tests/67-load-steady's (ADR 0116): BNG Blaster with
its DPDK I/O mode on the peer node (`tests/lib/load/blaster.sh`, the
image `veesixnetworks/bngblaster:<version>-dpdk`), a case a protocol,
a thousand subscribers under the mix for five minutes with no flow
losing a packet.

**One holder of a test host at a time** (Brandon, 2026-12-09, after a
day in which a build retagged the image under a running suite, a suite
removed the CP data of the lab beside it and a nightly lost four suites
waiting on another lab's address). A host has one of each thing a lab
or a build takes: the VPP build volumes, the image tags, the address
every lab's Redis binds, `/tmp/vbng-lab`, the NIC. `scripts/host-claim.sh`
is the lock: `make lab`, `lab-up`, `lab-case`, `lab-down`,
`vpp-build`, `vpp-dev`, `vpp-perf` and `tests/build-images.sh` take it
and are refused, with the holder's name, on a host another checkout
holds. A suite run holds the host while it runs; a lab left standing
holds it until `make lab-down`, so take a standing lab down when the
measurement is done. A workflow's job takes the host once for all its
steps and waits up to thirty minutes for it, then fails naming the
holder: nothing is destroyed to make room, and a job that failed that
way says why. `scripts/host-claim.sh show` says who holds a host. Never
remove the claim file by hand to get past it. A hardware suite also
holds the peer node while it patches the far end there, as a claim of
kind `peer` that the suite's reset gives back (tests/lib/peer.sh).

## The plan

The phased plan and endgoal matrix live in
`context/design/initial-plan-and-endgoal.md` (M0 walking skeleton, M1
dual-stack IPoE plus PPPoE online, M2 shippable for a greenfield small ISP,
M3 standalone CGNAT and wholesale/transports, M4 distribution). Repo layout
is ADR 0004 (monorepo).

**The queue is the milestones** (Brandon, 2026-12-19, ADR 0122). M2
is done: `context/design/m2-acceptance.md` is its definition as
fourteen cases run by one suite on an installed pair, all green since
2026-12-14, and 1.1.0 is its release. What comes next is whatever
issues the next release's milestone holds, in the rank the board
gives them (feature lifecycle, point 1), and nothing else: scale, packaging, more
transports and more protocol methods are candidates in `later` until
Brandon moves them. docs/project/roadmap.md says the same to an
operator. The rule M2 was run by still holds (Brandon, 2026-12-12,
after weeks of sessions moving between features with no proof that
the whole worked): a release is proven together, by the cycle, never
feature by feature.

osvbng was wound down on 2026-08-16 (ADR 0017) and reopened on 2026-10-16
(ADR 0018): the management plane is now M1-critical and lands before
protocol breadth. Configuration is a YANG datastore with transactional
commits realized by observed-state reconcilers (ADR 0019,
`context/design/cp-config-and-reconcile.md`); every new CP component
owns its YANG module, verifier and reconcilers from its first commit.

## Skills (.claude/skills, adapted from github.com/mattpocock/skills, MIT)

The session rituals above as invocable skills, each rewritten for this
repo's rules: `/grilling` stress-tests a plan or decision in rounds
before an ADR or design doc is written; `/research` writes the rule 11
note from primary sources as a background agent; `/implement <issue>`
runs one issue from its note to the squash merge; `/implement-spec
<issue>` fans an issue's ledger rows out to implementer subagents on
one integration branch; `/handoff` writes the stopping comment on the
session's issue (and, for a maintainer, what cannot be public into
osvbng-internal); `/tracker-review` prepares the weekly review of
the tracker and applies what the maintainers decide; `/release-notes`
drafts a release's notes, as an agent on a smaller model. `/vpp-troubleshooting`
is how to troubleshoot VPP on a user plane: how it is laid out, what
each tool shows and costs, which counter decides where to look, and
how to prove a cause (written after #810). A skill never relaxes a rule in this file:
`/research`, `/implement-spec` and `/release-notes` start agents, so a session runs
them only when Brandon invokes them or says to (rule 13), and writes
a research note inline otherwise.

## Open decisions queue (each needs an ADR before the related work starts)

- Broker choice at the first CP process split: NATS vs Redis Streams
  (ADR 0016)
