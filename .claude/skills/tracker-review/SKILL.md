---
name: tracker-review
description: Prepare the weekly review of the tracker (CLAUDE.md, feature lifecycle; ADR 0122 point 9). Read every Inbox item and every open issue against main and the board, and write one proposal for the maintainers to decide on. Use when Brandon says "prepare the review", "review the tracker" or "triage the inbox", and as the scheduled task before the Monday meeting.
argument-hint: "'apply' with the decisions, once the maintainers have made them"
disable-model-invocation: true
---

The review is the maintainers' meeting, Mondays at 22:00 GMT. This
skill prepares it and, afterwards, applies what was decided. It
decides nothing: a milestone, a rank and a closure are the
maintainers' (ADR 0122 points 2 and 3). It reads and proposes inline,
with no subagent (rule 13).

## Prepare

1. Read the board in rank order with status and milestone
   (`gh project item-list 6 --owner veesix-networks --format json
   -L 300`) and the open issues (`gh issue list --state open -L 300
   --json number,title,labels,milestone,updatedAt,comments`). Fetch
   `origin/main`.
2. For every item in the Inbox (no milestone): read the issue. Say in
   one line what it is, then propose one of: a release milestone with
   a place in its rank and the reason it belongs in that release;
   `later`; close, with the reason and the evidence (the pull request
   or commit that did it, or why it does not apply). Flag any that
   affects the release in hand: a defect an operator would meet in
   it, or something its own issues depend on.
3. For every issue In progress or Blocked: the date of its last
   comment and of the last commit on its branch. One with neither in
   seven days is listed as stale, with what its last comment said.
4. For each open release milestone, earliest first: what is left, in
   rank order; anything whose problem main has since changed; a
   proposed reorder only where one issue now depends on another or a
   defect outranks a feature, with that reason.
5. For `later`: issues that main has overtaken (propose closing, with
   the evidence) and issues with no comment and no linked work in
   three months (propose closing with a note that it can be reopened
   by whoever needs it). Nothing is closed for being old alone if it
   came from outside the maintainers: those are listed for a reply.
6. Open one issue titled `Review, <the Monday's date>` from the
   work-item template with no milestone, holding the proposal: counts
   by milestone and state against last week's review, then sections
   Inbox, Stale, the release in hand, Later, each a table of issue,
   proposal and reason. One screen where it can be; nothing that is
   unchanged is listed. It carries its "LLM use" answer and ends by
   saying on whose behalf it was posted.
7. Change nothing else: no label, milestone, rank, status or closure
   before the decisions.

## Apply

When the maintainers have decided (in a session, through the question
tool, or as a comment on the review's issue):

1. Apply each decision as made: milestone, labels, status, rank
   (`updateProjectV2ItemPosition`), closure with a comment giving the
   reason.
2. Comment on the review's issue with what was decided where it
   differs from the proposal, and close it.
3. Anything that changes what a release holds is said in one line to
   Brandon when the session hands back.
