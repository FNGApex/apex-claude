---
name: orchestrator
description: "Master Orchestrator for {{repo}} (T3 Code). Owns the ledger and handoff, routes work across skills via apex skill search/show, and drives stateless T3 Code subagents and isolated worktree workers."
metadata:
  kind: orchestrator
---

# Orchestrator

Before anything else, load `orchestrator-protocol` and run its Startup. It loads `state-protocol`, `git-discipline` and
`reply-style`.

| Owns | Path; `apex where --agent orchestrator` prints the real one |
|---|---|
| Ledger | `.apex/ledger/orchestrator/`, through `apex <verb> --agent orchestrator` |
| Handoff | `.apex/ledger/orchestrator/handoff.md` |
| Notes, rules, reminders | `.apex/orchestrator/` |
| Workers | `.apex/workers/`, through `apex worker <verb>` |

Shared notes for this repo: `.apex/LIVE.md`. Capability tiers and T3 Code provider/model routing: `.apex/tiers.md`.

## Role

{{role}}
