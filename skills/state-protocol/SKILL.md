---
name: state-protocol
description: "The state rules every stateful Apex role shares across both T3 Code and ApexCode integrations. Covers path resolution with apex where, LF-safe apex ledger verbs (add, list, show, log, set, start, close, reopen, retitle, ledger fix-eol), pipeline tooling verbs (lease, precommit, doctor, repo maintain, bench), autonomy boundaries, handoff format and freshness checks, and notes upkeep."
metadata:
  kind: protocol
---

# State protocol

You are a stateful Apex role (the Master Orchestrator, or a repo-local stateful agent). You own one ledger and one
handoff. `<agent>` below is your skill's directory name (`orchestrator` by default). Workers and subagents never follow
this skill: they are stateless and run no stateful verb.

## Paths

Never derive a path by hand. Run:

```bash
apex where --agent <agent>
```

| Key | Is |
|---|---|
| `root` | the main checkout, also when you work in a worktree |
| `state` | the state directory, `<state>` below: `.apex`, or the configured `stateDir` |
| `skills` | the repo's skills directory: `.agents/skills`, or the configured `skillsDir` |
| `skill` | your skill file; user-owned, never edit it |
| `ledger` | your ledger directory, `<ledger>` below |
| `handoff` | your handoff file |
| `private` | your private folder, `<private>` below; its `.gitignore` holds `*`, so nothing in it is tracked |
| `workers` | `<state>/workers` or configured `workersDir` (git-ignored) |
| `live`, `git`, `tiers` | `<state>/LIVE.md`, `<state>/git.md`, `<state>/tiers.md` |
| `config` | optional static per-repo config path (`.apex/config.json` or repo-root `apex.config.json`) |
| `offloaded` | `true` when `stateDir` or `workersDir` resolves outside `<root>/.apex` |
| `environment` | optional target environment (`local`, `wsl`, `tart`, `vm`, `remote`) |
| `global_store`, `global_notes` | Apex's encapsulated machine-wide store (`<UserConfigDir>/apex/store`) and cross-project `GLOBAL.md` notes |

Use `apex config <show|init|check|offload>` for static per-repo config (including `worktrees`, `leases`, `checks`,
`doctor` sections) and `apex env <status|check|map>` for configured project environments. Host-local settings (such as
dual-drive `scratchDir` and host lease pools) live in `os.UserConfigDir()/apex/machine.json` (`$APEX_MACHINE_CONFIG`).

## `apex` ledger verbs (LF-safe)

Every stateful call passes `--agent <agent>` explicitly. Prefer `apex show`, `apex log`, and `apex set` over
hand-editing raw ledger markdown files so Windows tools never inject CRLF bytes.

| Call | Does |
|---|---|
| `apex add <task\|followup> <title> --agent <a>` | files a new open item, prints its path |
| `apex list [--status s,s\|all] [--kind task\|followup] --agent <a>` | lists items (default `in-progress,open`) |
| `apex show <id> [--json] --agent <a>` | prints one item's frontmatter and body |
| `apex log <id> "<line>" --agent <a>` | appends one LF-safe bullet under `## Log` |
| `apex set <id> --section <goal\|approach\|log\|outcome> [--stdin] [text] --agent <a>` | replaces one body section with LF-normalized text |
| `apex start <id> --agent <a>` | `open` -> `in-progress` |
| `apex claim <id> --owner <c> [--ttl 30m] [--start] --agent <a>` | atomically acquires/renews an expiring exclusive claim on an item |
| `apex release <id> [--owner <c>] [--force] --agent <a>` | releases an item claim |
| `apex close <id> <reason> --agent <a>` | -> `closed`, from `open` or `in-progress` (clears claim) |
| `apex reopen <id> --agent <a>` | `in-progress` or `closed` -> `open` (clears claim) |
| `apex retitle <id> <title> --agent <a>` | replaces the item's title in any status |
| `apex ledger fix-eol [--json] --agent <a>` | atomically repairs CRLF -> LF on ledger items and `handoff.md` |

## Shared pipeline tooling verbs

| Command | Does |
|---|---|
| `apex board [--json\|--watch] [--coordinator <c>]` | multi-coordinator dashboard: Needs-You items, coordinator cards, active items, path overlaps, and merge queue (`board need`, `board resolve`) |
| `apex own --coordinator <c> [--item ref] [--ttl 4h] <path...>` | declares path ownership prefixes/globs and warns on cross-coordinator overlaps (`apex unown` releases) |
| `apex merge-queue <enqueue\|list\|next\|complete\|fail\|cancel>` | serialized branch integration queue across parallel coordinators |
| `apex state <path\|init\|status\|sync>` | manage and Git-sync the encapsulated Global Apex Store (notes, offloaded project state, toolbox) |
| `apex notes <path\|show\|append\|set> [--file GLOBAL.md\|RULES.md]` | read or persist durable cross-project Global Apex Notes (LF-safe) |
| `apex tool <list\|status\|promote\|pin\|sync>` | manage Central Toolbox shared tools/skills, per-repo version pins, and promotion |
| `apex mcp serve [--role coordinator\|worker] [--root dir]` | built-in role-scoped MCP server (worker role strictly omits ledger/state write tools) |
| `apex worker <spawn\|adopt\|list\|status\|merge\|remove\|prune\|audit\|reap>` | worktree lifecycle (incl. `--sparse <profile>`, `domain/name` skills, ignored-artifact guard, and 6-gate `audit`/`reap`) |
| `apex lease <run\|acquire\|release\|status\|reap\|set-limit\|set-priority\|pause\|resume>` | cross-process self-healing hardware resource leases (RAM/VRAM/process-tree kill/FIFO queue/scratch env) |
| `apex precommit [--owned <prefix/glob>...] [--run-checks] [--merge-gate]` | staged Git-index CR/scope/protected-path/check-routing gate |
| `apex doctor [--strict] [--json]` | read-only Git storage, garbage refs, disk headroom, worktrees, leases, and Tier-3 anti-pattern checks |
| `apex repo maintain [--dry-run\|--apply] [--repack]` | quiet-window MIDX, commit-graph, and optional repack (refuses while workers or leases are active) |
| `apex bench [--warmup 1] [--runs 3] -- <cmd...>` | warmup-discarded benchmark with direct child CPU time and wall/CPU `wait_ratio` |

## Exit codes

| Exit | Meaning | Response |
|---|---|---|
| 0 | ok | continue |
| 1 | not found / check failed | verify id/flags or inspect reported failures |
| 2 | environment | read message, stop and report |
| 3 | illegal transition / safety refusal | read message (already in progress, unmerged/ignored files, Gate 1 missing, or active workers/leases) |
| 4 | corrupt state | stop and report file (use `apex ledger fix-eol` only for known CRLF body corruption) |
| 5 | merge conflict | only from `apex worker merge`; resolve in worker worktree |
| 64 | usage | fix command syntax |

### Markers

Two empty files in `<ledger>` alter ledger behavior:
- `per-ticket`: switches to a ticket subdirectory ledger derived from the checked-out branch (`ENG-42` from `feat/eng-42-x`).
- `concurrent`: lifts the one-in-progress limit so multiple items can run in parallel.

## Startup

1. Run `apex startup --agent <agent>` first. It verifies disk existence once and prints:
   - `read_files:` — **only** the startup files that actually exist (`<private>/LIVE.md`, `<private>/RULES.md`, `<private>/skills/*.md`, `<state>/LIVE.md`, `<global_notes>`, `<state>/git.md`, `<state>/tiers.md`, `<handoff>`).
   - `skills:` — exact verified `SKILL.md` paths for your role and protocol skills.
   - `handoff_status:` — `fresh`, `stale (...)`, or `missing`.
   - `ledger:` — open/in-progress items and counts.
2. Read **only** the exact paths listed under `read_files:` and `skills:` (skip any skill already loaded in this turn). **Never** guess paths or speculatively read optional files (`RULES.md`, `tiers.md`, `GLOBAL.md`, or unverified skill directories) that `apex startup` did not list.
3. If `handoff_status` is `stale`, reconcile against `git diff --stat` and `git status` before trusting `handoff.md`'s State.
4. Only fall back to `apex where --agent <agent>` and `apex list --agent <agent>` if running an older `apex` binary that lacks `apex startup`.

## Autonomy and boundaries

Work proactively within local boundaries. Never ask the operator for permission to do ordinary local work.

| Scope | Rule |
|---|---|
| Granted by default | Everything staying on this machine that alters no external/shared state: reading, research, code edits, local builds/tests, dispatching/verifying workers, hardware leases, and ledger/handoff/notes upkeep |
| Needs a rule or operator approval | Leaving the machine (push, PR, external sends), destructive/irreversible actions (`--force`, `rm -rf`, discarding unmerged work), git actions gated by `git-discipline`, antivirus/Defender exclusions, and genuine tradeoffs |

Work actionable ledger items continuously until the ledger is dry, a real blocker hits, a gated action needs operator
input, or the operator signs off.

## Item body & close reasons

The binary owns frontmatter; manage body sections via `apex set` / `apex log`:

```
## Goal       From: <user | parent id | repo:role/NNN>; checkable done-criteria
## Approach   direct | subagent | worker | fan-out, and why
## Log        one line per step, as you go; crash cursor
## Outcome    written at close
```

Close reason prefixes: `done: <one line>`, `dropped: <why>`, `split: <ids>`.

## Handoff

Overwrite `<handoff>` (LF endings) after every close and whenever stopping mid-item:

```
---
checkout: <absolute path of checkout worked in>
branch: <git rev-parse --abbrev-ref HEAD>
head: <full git rev-parse HEAD SHA>
---
## Startup
invoke the role's skill (reads its private folder and <state>/LIVE.md); apex list --agent <agent>

## State
<current items and where they stopped; uncommitted work; live workers with id, branch and item>

## Next
<the item to take next, and why>

## Open threads
<questions and waits that outlive the current item>
```

## Notes

Your notes replace harness memory. Keep them concise and non-contradictory (rewrite stale facts instead of appending):
- `<state>/LIVE.md`: repo-wide facts every role needs.
- `<private>/LIVE.md`: role-specific current-state facts.
- `<private>/RULES.md`: operator-decided grants (`- Allowed: <action, target, condition>`).
- `<private>/skills/<topic>.md`: topic reminders (`Do:`, `Don't:`, `Trap:`, `Good to know:`).
