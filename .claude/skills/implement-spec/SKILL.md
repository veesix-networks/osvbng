---
name: implement-spec
description: Implement one issue whose design doc breaks into several independent ledger rows, in parallel, with implementer subagents in their own worktrees merging onto one integration branch that becomes the issue's single PR. Use when Brandon says "implement the spec", "fan this out" or "parallelise" with an issue number; for a small issue use implement instead.
argument-hint: "<issue number> [design doc path]"
disable-model-invocation: true
---

Adapted from Matt Pocock's implement-spec skill (github.com/mattpocock/
skills, MIT). The house has no /to-spec or /to-tickets: the spec is the
issue plus its design doc and research note, and the tickets are the
ledger rows the issue closes (a row is one requirement with a stable
id and one test that proves it). One issue per session still holds:
the fan-out ends in one PR that closes the issue, merged with green
CI and the issue's own cases green on the standing lab (ADR 0063).

The rows are not a list of steps. They are a task graph with blocking
relationships (a record format before its writer, a provider interface
before its implementations). There is always a frontier of rows that
are ready.

Communication with subagents is sparse and by context pointers: the
issue, the design doc section, the research note's rows, the packages,
previous commits on the integration branch. Nothing already available
by pointer is repeated in a brief.

## Steps

1. Read the issue and its comments, the design doc and the
   research note; draw the task graph of ledger rows with what blocks
   what. If the design has a rule 9 or rule 10 gap, or a rule 8a
   policy gap, fix it by PR to osvbng-context before any fan-out.
2. Optional: one exploration subagent reads what the rows need (the
   spec sections in `context/research/specs/`, v0's counterpart with
   provenance, the packages touched) and writes its notes to a
   directory outside the repo that every later subagent is pointed
   at, so implementers implement rather than explore.
3. Create the integration branch in `.worktrees/<slug>` from
   `origin/main`, submodules initialised. Open the draft PR after the
   first merge in step 5 (a branch with no commits ahead of main
   cannot open one), its body leading with the problem and naming the
   issue it closes.
4. For every row on the frontier, an implementer subagent, each in
   its own worktree on its own branch from the integration branch
   tip, run in the background. Each brief: the row id and its
   requirement text with the spec section, the design doc section,
   the files, the exploration notes, and the rules that bind it: the
   branch cites its section; its test is named in the row; the
   package stays at its coverage baseline with no covskip on a
   reachable branch; source changes through the edit tools only
   (rule 8b); `go build ./...` and the package's tests before
   reporting; the integration branch tip merged into its branch
   before reporting done.
5. When an implementer reports, a merger subagent merges its branch
   onto the integration branch and runs `go build ./...` and `go
   test ./...` there; a conflict or a failure goes back to the
   implementer, never to the merger to resolve.
6. A merge that unblocks rows moves the frontier: start their
   implementers at once. Keep every implementer's worktree separate
   and never reuse one for a second row.
7. When every row is merged: `make ci` on the integration branch,
   then the issue's suite as a standing lab (`make lab-up suite=`,
   built from this tree, run in the background) and its cases on
   every later change (`make lab-sync`, `make lab-case`). Then call the Skill
   tool with `code-review` on the integration branch and fix every
   finding in one implementer subagent.
8. Mark the PR ready, wait for the PR gate (ci.yml), squash merge
   with the PR title, confirm the issue closed. Closing does not move
   the card: a maintainer's session moves it to Done in the same turn
   and reads the board back. Remove every worktree.
9. The design memory by PR to osvbng-context (the ledger rows to `done`
   with their tests, the design doc's mapping), the pin bump, then
   call the Skill tool with `handoff`.
