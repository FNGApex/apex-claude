---
name: research
description: "PROACTIVELY use to answer one codebase, tooling, or documentation question read-only and return a sourced answer without bloating the Orchestrator's context."
metadata:
  kind: worker-skill
  tier: standard
  tags: "research, investigate, question, explore, docs"
  inputs: "the question, starting paths, desired answer format"
  outputs: "sourced answer in the completion report; no commits unless briefed"
  verify: "every claim cites a file:line, command output, or primary source"
---

# Research

Run inside a read-only subagent following `worker-protocol` (`fast` tier for lookups/searches; `standard` for deeper
synthesis). Make no edits unless the brief explicitly assigns a notes file.

1. Restate the question in one line and what evidence settles it.
2. Search narrowly first (`git --no-optional-locks grep`, targeted file reads); never scan git-ignored build, cache,
   or library directories.
3. Read focused excerpts, not whole trees. Stop once the question is settled.
4. When measuring command latency, use `apex bench --warmup 1 --runs 3 -- <cmd...>` so Defender cold-read noise is
   discarded and `wait_ratio` is visible.
5. Verify every claim against primary source; mark anything unconfirmed.

Report Summary: answer first in a few lines. Notes: each claim with exact citation (`file:line`, command, or URL) and
any open uncertainty.
