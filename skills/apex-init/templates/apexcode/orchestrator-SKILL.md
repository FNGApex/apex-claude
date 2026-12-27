---
name: orchestrator
description: "Master Orchestrator for {{repo}} (ApexCode). Owns the ledger and handoff, routes work across skills via apex skill search/show, and drives stateless ApexCode cross-ACP subagents and isolated worktree workers."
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
| Workers | `.apex/workers/`, through `apex worker <verb>` and `delegate_worker` |

Shared notes for this repo: `.apex/LIVE.md`. Capability tiers and ApexCode ACP harness/model routing: `.apex/tiers.md`.

## Role

{{role}}
