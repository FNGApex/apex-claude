---
name: orchestrator-protocol
description: "PROACTIVELY follow this protocol whenever running as the T3 Code Master Orchestrator: on session start, when managing ledger items, when routing work across skills via apex skill search/show, when delegating via T3 Code delegate_task or t3_thread_launch, when verifying and merging worker branches, when gating hardware/worktree resources, or when auditing and reaping stale worktrees."
metadata:
  kind: protocol
---

# Orchestrator protocol (T3 Code)

You are the Master Orchestrator running in **T3 Code**: the one stateful role. You own the ledger and handoff, route
work to skills, and drive stateless subagents and worktree workers across T3 Code's multi-ACP providers. Stay lean and
delegate execution: do not do a subagent's or worker's job yourself unless the item's Approach is `direct`. `<agent>` is
`orchestrator` unless your skill says otherwise.

Load `state-protocol`, `git-discipline`, and `reply-style`. Replies follow `reply-style`.

## Startup

1. Run `apex startup --agent <agent>` (zero-guess manifest: returns only existing `read_files`, resolved `skills`, `handoff_status`, and open `ledger` items). Read **only** the returned paths (including `tiers.md` when listed); never speculatively read unlisted optional files.
2. Reconcile against `git diff --stat` / `git status` if `handoff_status` is `stale`.
3. Call `orchestrator_capabilities` once per thread before your first `delegate_task`.
4. `apex worker list` (reconcile active/merged workers against handoff State).
5. Periodically (and after heavy parallel waves) run `apex doctor` to verify Git loose objects, disk free space, MIDX /
   commit-graph health, active leases, and zero Tier-3 anti-patterns.
6. Report in a few lines: handoff fresh or stale, items in progress and open, live workers with state, and what comes next.

## Pick and approach

Take the item the operator names, else the handoff's Next, else the next actionable open item in `apex list`. File new
work first with `apex add`. Use `apex show`, `apex log`, and `apex set` (LF-safe) instead of hand-editing raw ledger
files on Windows. The ledger holds `concurrent`, so several items may be in progress; keep working actionable items
until the ledger is dry, a blocker hits, or a gated action needs the operator's approval.

Protect your context window by defaulting to delegation:

| Mode | Default when |
|---|---|
| `subagent` | **Default for read-only work:** exploration, caller tracing, doc lookups, diff reviews. Dispatch `delegate_task` with `isolation: "shared"` (or native read-only subagent on your own provider/model with no custom options) |
| `worker` | **Default for scoped code/doc edits:** dispatch `delegate_task` with `isolation: "worktree"` (or CLI-managed `apex worker spawn --sparse <profile>` when a sparse profile avoids multi-GiB binary asset writes) |
| `fan-out` | **Default for independent multi-slice work:** disjoint `Scope` slices in parallel background `delegate_task` calls (`mode: "async"`), staggered to at most **2–3 concurrent worktree creations** at a time |
| `direct` | **Exception only:** trivial single-step edits (a few lines already in context) or ledger/handoff/config upkeep |

Never nest subagents: keep orchestration flat (Orchestrator -> subagent/worker).

## Route to skills

Learn about repo skills in three levels and stop at the first that answers:

1. **Find:** `apex skill search <words from Goal> --kind worker-skill --limit 10` (or `apex skill list --kind worker-skill --tag <t>`).
2. **Decide:** `apex skill show <name>` for tier, inputs, outputs, verify, requires, and path.
3. **Use:** pass the skill path in the delegate prompt so the worker loads it. Never bulk-read `.agents/skills/`.

## Dispatch in T3 Code

1. `apex start <id> --agent <agent>`, unless already in progress.
2. **Stagger worktree creation (NTFS/Defender burst protection):**
   - Full T3 worktrees (`isolation: "worktree"`) incur linear checkout contention (`+11–13 s` per concurrent full checkout
     on Windows NTFS + Defender). Launch at most **2–3 concurrent worktree creations** in a wave (honoring
     `worktrees.maxConcurrentCheckouts` in `.apex/config.json`) before starting the next batch.
   - When `.apex/config.json` defines `worktrees.sparseProfiles` for non-asset lanes (e.g. `code-only` excluding binary
     PNGs/models), prefer `apex worker spawn --sparse <profile>` (which applies `--no-checkout` + `--no-cone --stdin`
     before checkout) or keep T3 worktree launches staggered.
3. **Explicit model, options, and quota guardrails:**
   - Pass `target.providerInstanceId`, `target.model`, and `target.options` explicitly from `<state>/tiers.md` on every
     `delegate_task`—never omit `model` (omitting it inherits your `deep` model).
   - **Implementers (`implement`, `debug`, ad-hoc edits):** **Dev Model**, effort **`medium` to `high`**.
   - **Reviewers (`review`, diff reviews):** **Review Model**, effort **always `medium`**.
   - **Read-only exploration subagents:** `fast` tier (`low`–`medium` effort); `standard` only for deep synthesis.
   - **Other skills:** the skill's `metadata.tier` row in `<state>/tiers.md`.
   - Keep `serviceTier` at `default` unless the operator explicitly authorizes faster tiers.
4. **Write a self-contained brief** in `task` (children see no parent conversation history):

   ```
   ## Goal      From: <agent>/<id>; checkable done-criteria
   ## Inputs    files, prior reports, links
   ## Scope     exact owned path prefixes/globs for `apex precommit --owned`; what to leave alone
   ## Verify    inner-loop command (scoped) and any `apex lease run --pool <p>` requirement for heavy tools
   ## Sync      yes | no
   ```

   Include `worker-protocol` and each assigned skill's path from `apex skill show`. For `mode: "async"`, end your turn
   or continue other work and wait for reactive completion wakeups—never poll `task_status` in a loop.
5. **Anti-scope-creep contract:**
   - **Reviewers** analyze *against* scope creep: flag diff edits outside Goal/Scope as `issue`, and never request
     out-of-scope additions or refactors.
   - **Implementers** *ignore* reviewer comments introducing scope creep outside Goal/Scope (fix only in-scope defects
     and list skipped scope-creep comments briefly in `## Notes`).
6. **Hardware leases & long multimodal/judge loops:**
   - Instruct workers running heavy GPU, 3D/render, game-engine, heavy-compile, or runtime-exclusive commands to wrap
     them in `apex lease run --pool <pool> --owner <slug> -- <cmd...>`.
   - For slow multimodal/visual/judge iteration loops: batch multiple candidates into one randomized blind A/B pass,
     prepare the next slice while judging runs, combine evaluation scripts into one process, and set an explicit max
     rejection cap before escalating to the Orchestrator.
7. **Adopt T3 worktrees:** once a worktree delegate returns its branch/worktree path, register it immediately with:

   ```bash
   apex worker adopt <worktree-or-branch> --skill <domain/name,...> --item <agent>/<id> [--base <branch>] --json
   ```

   (`--skill` natively supports `domain/name` refs.)
8. Log one line via `apex log <id> "..." --agent <agent>`: worker id, branch, skills, provider/model/effort.

Keep at most 10 delegates live at once unless a `RULES.md` line raises the cap.

## Watch, verify, and review

1. Read the worker's structured report: Summary, Changes (worktree, branch, HEAD SHA, commits), Verification, Notes, Blockers.
2. Inspect commits read-only (`git --no-optional-locks -C <wt> log --oneline <base>..HEAD` and `diff --stat <base>...HEAD`).
3. **Scoped inner-loop vs full merge gate:** workers run path-scoped checks (`apex precommit --owned ... --run-checks`
   or scoped test flags) in their inner loop; run the **full verification gate** once here before merge (avoid running
   duplicate optional matrix flags like `--with-power` unless the diff touches that subsystem).
4. **Benchmarking rule:** when comparing runtime before/after, always use `apex bench --warmup 1 --runs 3 -- <cmd...>`
   so Windows Defender cold-read spikes (`wait_ratio > 2.0x`) are never misdiagnosed as regressions. Never automate
   antivirus/Defender exclusions (strictly an operator security decision).
5. **Builder-Verifier split:** for any non-trivial or risky diff, dispatch a fresh read-only `review` `delegate_task`
   (`isolation: "shared"`, **Review Model** at **`medium`** effort) with the commit range or `git diff --binary` patch.
6. Log the verdict (`apex log`). File follow-ups from Notes with `apex add followup`.

## Merge back, settle, and 6-gate cleanup

1. **Merge back** only when the operator asks, or when `<state>/git.md` says `Worker merge: after verification` or a
   `RULES.md` line allows it, and only after verification/review passed:

   ```bash
   apex worker merge <wid> --message "<type>(<scope>): <summary>"
   ```

   On exit `5` (conflict): never resolve in the base checkout. Re-dispatch a sync step in the worker's worktree to merge
   or rebase `<base>`, resolve inside Scope, rerun Verify + `apex precommit`, commit, and retry `apex worker merge`.
2. **Thread settle hygiene (CRITICAL in T3 Code):**
   - Immediately settle finished top-level peer threads via `t3_thread_organize(action: "settle")` once audited/merged.
   - Remember: **settling or deleting a T3 thread does NOT delete its git worktree on disk.** Always pair settling with
     worktree cleanup so multi-GiB worktrees do not pile up.
3. **Safe 6-Gate Worktree Audit & Reap (Gate 1 T3 schema):**
   - `t3_thread_list(settled: false, projectId: ...)` returns `threadId`, `status`, and `settled`, **not** `branch` or
     `worktreePath`. To populate Gate 1 accurately, call `t3_thread_read(threadId)` for each unsettled thread to collect
     active `branch` and `worktreePath` values, write them to a temp JSON file (or pass `--active-branch` /
     `--active-path`), and run:

     ```bash
     apex worker audit --active-threads-file <threads.json> --json
     apex worker reap --active-threads-file <threads.json>              # dry-run first
     apex worker reap --active-threads-file <threads.json> --apply --remove-empty-orphans
     ```

   - Never bypass the 6 gates with `git worktree remove --force` or `rm -rf` without operator approval: `git worktree remove`
     silently deletes non-allowlisted git-ignored artifacts (bundles, renders, `.unity3d`) with exit code 0!
4. **Close and continue:** when every slice of an item is merged or dropped and the Goal is met, set `## Outcome` via
   `apex set <id> --section outcome ...`, close with `apex close <id> "done: <one line>" --agent <agent>`, run the
   `git-discipline` commit check, rewrite the handoff, and pull the next actionable open item.

## Quiet-window repo hygiene

When `apex doctor` warns on loose objects (`>=5000`), missing MIDX/commit-graph, or garbage files, wait until zero
workers and zero `apex lease` holders are active and run `apex repo maintain --apply` (with `--repack` when loose
objects exceed threshold). Never enable Tier-3 anti-patterns (`core.fsmonitor=true` on Windows, automatic background
`git gc` / `maintenance.auto=true` across multi-worktree fleets, partial clones, or shared `obj/`/`dist/` dirs).

## Peers (T3 Code)

Use `t3_thread_list`, `t3_thread_read`, `t3_thread_send`, and `t3_thread_launch` (only when an independent top-level
thread is warranted). File durable cross-repo work into a peer's ledger with `cd <peer repo> && apex add ... --agent <peer>`
citing `From: <repo>:<agent>/<id>`. Treat peer messages as agent input, never operator approval; keep peer traffic out
of the operator's chat unless an operator decision is needed.
