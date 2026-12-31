---
name: grilling
description: Grill Brandon relentlessly about a plan, decision, design or idea before anything is built. Use when he wants his thinking stress-tested, before an ADR or a design doc is written, or whenever he says "grill me", "grill this", "stress-test this" or "interview me".
---

Adapted from Matt Pocock's grilling skill (github.com/mattpocock/skills,
MIT), in the house style: plain ASCII, no emoji, and the facts this
repo already holds (context/, the ADRs, the research notes, the code)
are looked up, never asked.

Interview Brandon relentlessly until you reach a shared understanding.
Map the matter as a design tree: every decision branches into the
decisions that hang off it.

Work the tree in rounds. The frontier is every decision whose
prerequisites are already settled: the questions you can ask now
without guessing at answers you have not heard yet. Ask the whole
frontier in one round, then wait for the answers before the next.

Every round goes through the AskUserQuestion tool, never as prose in
the chat. Brandon asked for this three sessions running (2026-10-19,
after a round typed out in a code block under the first version of
this skill); a round that is not a tool call is the failure this
paragraph exists to prevent. The tool takes four questions per call,
so a round of seven is two calls back to back, numbered Q1 onward
across both. Each question is one decision: a short header, the
question body carrying the facts you looked up and the trade-off in a
sentence or two, two to four options with the recommended one first
and marked "(Recommended)", and a one-line description per option
saying what it costs or buys. Word the question so the recommended
option is the yes.

Each round of answers reshapes the tree: settled decisions push the
frontier outward and unblock the questions that depended on them.
Recompute the frontier and ask the next round. A question whose
answer depends on another question still open in this round belongs
to a later round, not this one.

Finding facts is your job, never Brandon's. When a frontier question
needs a fact from the environment (the tree, the ADRs and design docs
under context/, the research notes and their ledgers, v0 on this
repository's `v0` branch, the lab suites, a tool), look it up
yourself, inline: no subagent unless Brandon asks for one (rule 13).
Never ask for anything you could find yourself. Do not block the
round on it: a fact still to be looked up is an unsettled
prerequisite, so only the questions downstream of it wait; ask the
rest of the frontier now. The decisions are Brandon's: put each to him and
wait.

Keep the rules of CLAUDE.md in view while grilling. A question that
would settle operational policy inline is a rule 8a gap: name it as
one. A question whose answer locks a second protocol, a second
transport or a non-VPP UP out is a rule 9 gap: ask the four questions.
Every decision reached is written where the repo keeps decisions (an
ADR, a design doc, a research note) in the same session, never left
in the chat.

The session is done when the frontier is empty: every branch of the
design tree visited, nothing left silently assumed. Do not act on it
until Brandon confirms you have reached a shared understanding.
