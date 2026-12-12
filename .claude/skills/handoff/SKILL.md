---
name: handoff
description: End a maintainer's session the way CLAUDE.md requires. Rewrite handoff.md and todo.md in ../osvbng-internal for the next session, push them there, and paste the next session's prompt back. Use when Brandon says "hand off", "handoff", "wrap up the session" or "write the handover".
argument-hint: "What the next session will work on, if it is not the next item in todo.md"
disable-model-invocation: true
---

Adapted from Matt Pocock's handoff skill (github.com/mattpocock/skills,
MIT). The house already has the handover document: `handoff.md` in
the maintainers' private osvbng-internal repository, cloned at
`../osvbng-internal`, one screen, rewritten as the last change of
every session (CLAUDE.md, feature lifecycle; ADR 0095), with `todo.md`
beside it. This skill is that ritual, not a file in a temp directory.
Without that directory there is no handover to write: a contributor's
session ends with its pull request.

Before writing, every other matter of the session is closed: the
implementation PR merged with green CI and the issue's own cases
green on the standing lab (ADR 0063), the lab down and the worktree
removed, the design memory PR merged and its pin bumped. A handover that lists unfinished work is a
"still open" list, which this project does not allow; the one exception is
a deliberate blocker stated with what was tried.

Decisions are never handed over (Brandon, 2026-10-18). Every choice
the session made in Brandon's place and every question it would have
listed as "waiting on Brandon" is put to him first, with the
AskUserQuestion tool, each with a recommendation, and answered before
this skill runs; what he decides is built or recorded in the same
session (a follow-up PR when the code changes), and the handover's
"waiting on Brandon" section lists only what he deferred himself. A
session that cannot reach him ends without the prompt and says so.

## Steps

1. Read the current `../osvbng-internal/handoff.md` and `todo.md`; keep
   their section order exactly (state, waiting on Brandon, next
   issue, deferred on purpose, gotchas learned, session rhythm, the
   prompt for the next session).
2. Rewrite the state section from what merged this session: PR
   numbers, the issue closed, the ledger ids closed, the suites that
   ran. Reference artifacts by path or URL (the PRs, the design doc
   sections, the ADRs); never repeat their content.
3. Rewrite "waiting on Brandon": every decision that is his, each
   with the recommendation; drop what he has since decided.
4. Rewrite "next issue" from `todo.md`'s queue, or from the argument
   if Brandon named the next session's focus; it names the issue to
   open, the ledger ids it closes, what it reads and the suites that
   gate it.
5. Update "deferred on purpose": add what this session deferred with
   its reason, remove what landed.
6. Update "gotchas learned": add what cost time this session (a
   tool's quirk, a test harness trap, a gate that fails on an
   uncommitted file), keep the rest, drop what no longer applies.
7. Rewrite the prompt for the next session, verbatim-ready: the
   issue to open, what to read, the worktree rule, the gates, the
   handover PR and pin bump at the end. The next session starts with
   it unchanged.
   The prompt never asks for a whole suite, a repeated run, a
   scale wave or a measurement as a proof or as work: those are the
   release cycle's (CLAUDE.md, feature lifecycle point 6), and a
   session follows its prompt.
8. Update `todo.md`'s step entry (what landed with which PR, what is
   next) and the queue order.
9. Redact secrets and credentials even there; host details belong in
   its `test-hosts.md`, never in the public trees.
10. In `../osvbng-internal`: commit (signed off) and push to its main.
    A design memory change made this session is already merged in
    osvbng-context, its pin bumped here by PR.
11. Hand back short: what is done, what waits on Brandon with the
    recommendation, then the prompt pasted in a code block. Stop.
