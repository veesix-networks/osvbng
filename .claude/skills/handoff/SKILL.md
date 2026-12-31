---
name: handoff
description: End a session the way CLAUDE.md requires. Write the stopping comment on the session's issue, move the issue on the board, and for a maintainer bring the private environment notes up to date. Use when Brandon says "hand off", "handoff", "wrap up the session" or "write the handover".
argument-hint: "The issue the session worked on, if it is not obvious from the branch"
disable-model-invocation: true
---

Adapted from Matt Pocock's handoff skill (github.com/mattpocock/skills,
MIT). The handover is the issue (ADR 0122): its body says the problem,
its comments say what happened, and the next session reads them and
nothing else. There is no handover file and no queue file; the queue
is the milestones.

Before writing, every other matter of the session is closed: the
implementation PR merged with green CI and the issue's own cases
green on the standing lab (ADR 0063), the lab down and the worktree
removed, the design memory PR merged and its pin bumped. A comment
that lists unfinished work is a "still open" list, which this project
does not allow; the one exception is a deliberate blocker stated with
what was tried.

Decisions are never handed over (Brandon, 2026-10-18). Every choice
the session made in Brandon's place and every question it would have
left "waiting on Brandon" is put to him first, with the
AskUserQuestion tool, each with a recommendation, and answered before
this skill runs; what he decides is built or recorded in the same
session (a follow-up PR when the code changes).

## Steps

1. Name the session's issue. A session that had none opens one now
   from the work-item template, saying what was done and why it had
   no issue, and says so to Brandon.
2. Write the stopping comment on it, one screen:
   - what merged: the PR numbers, the ledger ids closed, the cases
     and suites that ran, with their results;
   - what is left, if the issue stays open, and why;
   - what the next session must know that the code and the design
     memory do not say: a tool's quirk, a test rig trap, a gate that
     fails on an uncommitted file;
   - the LLM line: what an LLM did in the session and on whose
     behalf the comment is posted.
   Reference artifacts by URL or repository path; never repeat their
   content. No secrets, no addresses, no absolute local paths: the
   tracker is public.
3. Anything found on the way that is not this issue's is its own
   issue with no milestone; a maintainer's session gives it its
   `kind:` and `area:` labels, which put it in the Inbox. Name them in
   the comment.
   A defect in what the session built is not one of these: it was
   fixed before this skill ran.
4. Set the issue's state: closed by its PR, or `status: blocked` with
   the blocker in the comment, or left open for the next session.
   The card follows in the same turn, since closing an issue does not
   move it: Done, Blocked or Ready, moved by a maintainer's session,
   which then reads the board back. A contributor's session never
   moves a card; its comment says where the issue stands and a
   maintainer moves it.
5. A maintainer only: if the session learned something about the
   test environment that cannot be public (a node, an address, a
   credential's location), put it in `../osvbng-internal` and push
   to its main. Nothing else goes there.
6. Hand back short: what is done, what is blocked, the one action
   that is Brandon's, then the next issue's number. Stop.
