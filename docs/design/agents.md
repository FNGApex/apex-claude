# Shared State, Ledger, Handoff & Git Discipline

This document specifies the shared state contract for stateful Apex roles (the Master Orchestrator in every adopted
repo, plus any repo-local stateful agent). The orchestration workflow and the two supported multi-ACP frontend
integrations (`t3` and `apexcode`) are specified in [orchestration.md](orchestration.md).

The previous Apex lives in `example/` as a reference only.

## Fixed Opinions

- **No separate planning artifact.** The plan is a ledger item.
- **One ledger and one handoff per stateful role** (one per ticket in `per-ticket` mode).
- **Live notes replace harness memory.** A handoff's startup steps point at the role's `LIVE.md` and shared
  `<state>/LIVE.md`.
- **Paths come from `apex where`.** State lives in `.apex/` (or legacy `.claude/`), skills in `.agents/skills/`, framing
  in `AGENTS.md` (with a thin `CLAUDE.md` `@AGENTS.md` bridge for Claude ACP sessions). Each role's private folder
  ignores itself and stays in the main checkout.
- **LF-only state files.** Ledger files use strict LF endings; use `apex log`, `apex set`, `apex show`, and
  `apex ledger fix-eol` instead of text-mode edits that can inject CRLF on Windows.
- **Binary-light and deterministic.** Go owns ledger transitions, layout resolution, `--no-optional-locks` git probes,
  worktrees, hardware leases, precommit index checks, pipeline doctor/maintenance, warmup benchmarks, and skill indexing.
- **Model-neutral skills.** Roles ask for a capability tier, never a model name.
- **Reply style.** Follow `reply-style`: answer first, terse, ledger items cited by id, completion claims backed by the
  command that proved them.
- **Local autonomy.** Reading, research, code edits, local builds/tests, worker dispatch, and ledger upkeep need no
  operator approval. Ask only for gated actions (leaving the machine, external/irreversible changes, git actions
  restricted by `git.md`) or real tradeoffs. Keep pulling open actionable items until the ledger is dry or blocked.

## Resolving Paths

`apex where [--agent <a>] [--json]` prints every path below, so no skill derives one by hand.

| Key | `apex` layout | Legacy layout |
|---|---|---|
| `root` | main checkout | same |
| `state` | `.apex` | `.claude` (legacy) |
| `skills` | `.agents/skills` | `.claude/skills` (legacy) |
| `framing` | `AGENTS.md` | `CLAUDE.md` (legacy) |
| `workers` | `.apex/workers` (when present) | same |
| `live`, `git`, `tiers` | `<state>/LIVE.md`, `<state>/git.md`, `<state>/tiers.md` | same |
| `skill`, `ledger`, `handoff`, `private` (with `--agent`) | role skill file, ledger dir, handoff, private folder | same |

## Layout

```text
<root>/
  AGENTS.md                         framing
  CLAUDE.md                         thin @AGENTS.md framing bridge for Claude ACP sessions
  .agents/skills/<role>/SKILL.md    role skill, user-owned
  .apex/                            <state>
    config.json                     static per-repo config (workflow: t3|apexcode, worktrees, leases, checks, doctor, env)
    <role>/.gitignore               one line, *: private folder ignores itself
    <role>/LIVE.md                  live notes, role-owned; replaces harness memory
    <role>/RULES.md                 explicit operator grants ("Allowed: ...")
    <role>/skills/*.md              reminder skills: traps, do's and don'ts (plain markdown)
    LIVE.md                         shared notes true for every role in this repo
    git.md                          commit, push, worker merge, and PR conventions
    tiers.md                        capability tier to model/effort map
    ledger/<role>/NNN.md            one item per file, never deleted (LF-only)
    ledger/<role>/handoff.md        one file, overwritten at sign-off
    ledger/<role>/per-ticket        optional marker: one ledger per ticket/branch
    ledger/<role>/concurrent        optional marker: several items may be in progress
    ledger/<role>/<ticket>/         ticket ledger when per-ticket is set
    workers/                        git-ignored: worker manifests and optional worktrees
```

| Private file | Holds | Written by |
|---|---|---|
| `LIVE.md` | current-state facts that outlive one item | the role |
| `RULES.md` | explicit `Allowed:` grants from the operator | the role, only from operator words |
| `skills/<topic>.md` | traps, reminders, do's and don'ts (one topic per file) | the role |

## Mono, Per-Ticket, and Concurrent Ledgers

Only the operator (or `/apex-init` on the operator's word) creates or removes markers in `<ledger>/`:

- **Mono** (default): one ledger and handoff across all branches and worktrees.
- **Per-ticket** (`per-ticket`): routes verbs into `ledger/<role>/<ticket>/` derived from the branch ticket ID (or
  sanitized branch name); detached HEAD falls back to mono.
- **Concurrent** (`concurrent`): lifts the single in-progress limit so an Orchestrator can drive several items at once.

## Ledger Item

The binary owns the frontmatter; the model updates the body via LF-safe CLI verbs (`apex show`, `apex log`, `apex set`)
or LF-safe edits.

```text
---
id: 007
title: one line
kind: task | followup
status: open | in-progress | closed
created: 2026-09-30
closed: 2026-10-01
reason: one line
---
## Goal       From: <who asked>; what done means, checkable
## Approach   direct | subagent | worker | fan-out, and why
## Log        one line per step; crash cursor (append via `apex log`)
## Outcome    written at close (update via `apex set --section outcome`)
```

Every close reason starts with `done: `, `dropped: `, or `split: `. Lifecycle: `open -> in-progress -> closed`; `close`
also works from `open`; `reopen` returns either to `open`.

Every stateful `apex` verb requires `--agent <name>`. Workers and subagents never run stateful ledger verbs.

## Handoff

```text
---
checkout: <absolute path of the checkout worked in>
branch: <git rev-parse --abbrev-ref HEAD>
head: <git rev-parse HEAD>
---
## Startup     invoke the role's skill; read private folder and <state>/LIVE.md; run apex list --agent <role>
## State       current items and where they stopped, uncommitted work, live workers
## Next
## Open threads
```

The handoff is stale when the recorded checkout is missing, its branch differs, or tracked code outside `<state>` differs
from `head` (`git --no-optional-locks diff --quiet <head> HEAD -- . ':(exclude)<state>'` exits non-zero). A stale
handoff is still read and reconciled against current state.

## Git Discipline

`git-discipline` enforces Conventional Commits, terse subjects, no AI attribution, staged-index `apex precommit` checks
(CR guard + `--owned` scope), and per-repo rules from `<state>/git.md`:

| Action | Default |
|---|---|
| Commit | on the operator's approval, or automatically when `<state>/git.md` says `Commit: automatically` |
| Push | on the operator's approval only |
| PR | only when the operator asks |
| Worker merge-back | on the operator's request, or after verification when `<state>/git.md` or `RULES.md` grants it |

Workers commit freely on temporary worktree branches, run `apex precommit` before committing, and never push.

## Peer Messaging Between Threads

When two top-level threads collaborate across repos or tasks (using T3 Code's `t3_thread_send`/`t3_thread_read` or
ApexCode's `send_message`/`list_sessions`):
1. If idle (no item in progress), act on a peer's request and reply directly.
2. If an item is in progress, file the request in your ledger (`apex add ...`) and reply with the new item id.
3. Keep peer traffic out of the operator's chat: acknowledge in one line and reply to the peer; bring it to the
   operator only when an operator decision is needed.
