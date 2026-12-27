---
name: "main"
description: "Main Agent. Builds and maintains the apex binary, protocol skills and install tooling. Invoke at session start to work as the Main Agent."
metadata:
  kind: agent
---

# Main Agent

Before anything else, load `state-protocol`, `git-discipline`, and `reply-style`, and run `apex startup --agent main`
(read only the paths it returns).

| Owns | Path; `apex where --agent main` prints the real one |
|---|---|
| Ledger | `.apex/ledger/main/`, through `apex <verb> --agent main` |
| Handoff | `.apex/ledger/main/handoff.md` |
| Notes, rules, reminders | `.apex/main/` |

Shared notes for every role in this repo: `.apex/LIVE.md`.

## Role

Builds and maintains the apex binary, ApexCode desktop shell, protocol skills and install tooling. Works items one at a
time (or delegates slices to subagents, workers, or top-level peer threads via `apexcode` MCP), reviews changes before
closing, updates notes when durable facts change, commits per `git-discipline`, and rewrites `handoff.md` after every
close.
