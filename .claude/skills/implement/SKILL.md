---
name: implement
description: Implement one issue end to end the way CLAUDE.md requires, from its research note and design doc through make ci, the lab suites, the PR gate and the squash merge. Use when Brandon says "implement" or "build" with an issue number, or "do the next issue".
argument-hint: "<issue number or 'next'>"
disable-model-invocation: true
---

Adapted from Matt Pocock's implement skill (github.com/mattpocock/skills,
MIT). The house's version of "tdd at pre-agreed seams" is the coverage
ratchet (every new branch needs a test, no covskip for a reachable
branch) and the ledger (a done row names the test that proves it); the
house's typecheck is `go build ./...`; the merge gate is `make ci`
plus the issue's own cases on the standing lab (ADR 0063); every
suite and the coverage ratchet are the release cycle's.

## Steps

1. Fetch the issue (`gh issue view --comments`); `next` means the
   top Ready item of the earliest open release milestone by the
   board's rank (`gh project item-list 6 --owner veesix-networks
   --format json`, which needs the `read:project` scope; CLAUDE.md
   says what to do without it); a maintainer's session moves it to
   In progress. The private osvbng-internal is not read to find the
   work. State its title
   and the one-sentence problem before anything else, and comment on
   it that the session has started. If no issue exists, open one
   from the feature or work-item template first; one issue per
   session (ADR 0122).
2. Read, in order: the issue and its comments, the research note
   and the ledger rows the issue closes, the ADRs and design doc
   sections it cites, the packages it names, and v0's counterpart
   with its provenance. A protocol feature with no research note
   stops here: write the note inline first, from
   `context/research/0000-research-note-template.md` (rule 11). The
   `research` skill starts an agent, so it is Brandon's to invoke,
   never this skill's (rule 13).
3. Open `.worktrees/<slug>` from `origin/main` with the submodules
   initialised. Never edit the main checkout.
4. Ask the rule 9 and rule 10 questions of the design before writing
   code; a no is a design gap to fix (an ADR or a design doc change,
   PR to osvbng-context) before the feature, never after. A gap in
   operational policy is Brandon's or an ADR's, and the code refuses
   the case until it is decided (rule 8a).
5. Build in small verified steps: write the branch and its test
   together, citing the spec section the branch implements; `go
   build ./...` and the package's tests after every step; `make ci`
   before the first push. Source changes go through the edit tools,
   file by file (rule 8b). Fix any defect found on the way in this
   PR when it is in scope, in an immediate follow-up PR when not;
   never an issue instead of a fix.
6. Commit regenerated bindings before `make ci` (`proto-drift` diffs
   against the index). Every new branch arrives with its test; the
   baseline is the release cycle's to bump (ADR 0063), never this PR's.
7. Verify against reality in the development cycle (ADR 0063): the
   suite the issue's exit names as a standing lab (`make vpp-build`
   and `tests/build-images.sh` once, then `make lab-case suite=
   case=`, which deploys it), then per change `make lab-sync` (and
   `make vpp-dev` with `SYNC_ARGS=--plugins` for a plugin) and `make
   lab-case suite= case=` for
   the case that proves it, in the background, read from the logs. A
   change on a shared path (the pipeline core, the driver, the agent,
   the shared keyword files) also runs the suite most likely to break.
   No suite is rerun for coverage and no hardware perf is run per PR;
   a plugin PR names the budget rows it touches for the release.
8. Call the Skill tool with `code-review` on the branch; fix what it
   finds.
9. Push, open the PR with the problem first, the spec sections per
   branch, the ledger ids closed, the rule 10 answer and the cases
   run with their log; wait for the PR gate (ci.yml); squash merge
   with the PR title; confirm the issue closed. Closing does not move
   the card: a maintainer's session moves it to Done in the same turn
   and reads the board back. Then `make lab-down suite=` and remove
   the worktree.
10. Update the design memory (the design doc's ledger mapping, the
    research note's rows to `done` with their tests) by PR to
    osvbng-context and bump the pin, then call the Skill tool with
    `handoff`.
