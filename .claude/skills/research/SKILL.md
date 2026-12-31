---
name: research
description: Write the research note a protocol or stack feature needs before code (rule 11, ADR 0024) from primary sources, as a background agent, into context/research/. Use when Brandon asks for a topic researched, a spec or vendor behaviour pinned down, a v0 implementation audited, or reading legwork delegated.
argument-hint: "<topic or question> [issue number]"
disable-model-invocation: true
---

Adapted from Matt Pocock's research skill (github.com/mattpocock/skills,
MIT). The house already decides where research lives and what it
contains: `context/research/<topic>.md` from
`context/research/0000-research-note-template.md` (question, sources
read, the requirement ledger with stable ids, the options the spec
leaves open and the choice, v0's behaviour and audited defects, the
oracles and real equipment, the rule 9 and rule 10 answers, the exit).
A research note is reviewed before code; `make ledger-check` keeps the
ledger honest.

This skill starts an agent, so it runs only when Brandon invokes it
or says to (rule 13). A session that needs a note and was not asked
for an agent writes it inline, to the same brief.

Spin up a background agent to do the reading, so the session keeps
working while it reads. Its brief:

1. The question, in one sentence, and the issue it serves (open one
   from the research template if none exists; `ready` once the note
   is the next thing to do).
2. Primary sources only, followed back to the owner of each claim:
   the spec text in `context/research/specs/` (fetch it there first;
   never from memory, rule 3), the study-only reference repos under
   `refs/` (`scripts/fetch-refs.sh`, index and license firewall in
   `context/research/reference-repos.md`), v0 on this repository's `v0`
   branch with `git log --follow v0 --` for provenance on every file
   read, the oracles
   (bngblaster, the lab suites, real equipment captures), first-party
   vendor documentation. A secondary write-up is a pointer to a
   primary source, never a citation.
3. Every MUST and SHOULD into the ledger with a stable id, the
   section it comes from, status `open`, and the evidence column
   empty; the design doc maps ids to code and tests later.
4. The note written from the template, each claim cited by section
   or file, the existing notes' wrap and style kept (plain ASCII, no
   emoji, short declarative sentences).
5. Saved as `context/research/<topic>.md`, an index row added to
   `context/README.md`, `make check` run in the submodule.

Do not block on the agent: it reports when the note is drafted. Then
read the note as a reviewer before it is offered to Brandon: every
option left open by the spec has a chosen answer with its reason, or
is named as a decision for him; every ledger row has a source; the
rule 9 and rule 10 sections answer the questions, not restate them.
Land it as a PR to osvbng-context, then the pin bump here, before any
code that depends on it.
