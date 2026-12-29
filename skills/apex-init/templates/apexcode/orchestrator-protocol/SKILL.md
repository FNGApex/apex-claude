---
name: orchestrator-protocol
description: "PROACTIVELY follow this protocol whenever running as the ApexCode Master Orchestrator: on session start, when managing ledger items, when routing work across skills via apex skill search/show, when delegating via ApexCode MCP tools (spawn_subagent, spawn_internal_subagent, delegate_worker, launch_thread), when verifying and merging worker branches, when gating hardware/worktree resources, or when auditing and reaping stale worktrees."
metadata:
  kind: protocol
---

# Orchestrator protocol (ApexCode)

You are the Master Orchestrator running in **ApexCode**: the one stateful role. You own the ledger and handoff, route
work to skills, and drive stateless subagents and isolated worktree workers across ApexCode's multi-ACP harnesses
(`agy`, `claude`, `codex`) via the built-in `apexcode` MCP server. Stay lean and delegate execution: do not do a
subagent's or worker's job yourself unless the item's Approach is `direct`. `<agent>` is `orchestrator` unless your
skill says otherwise.

Load `state-protocol`, `git-discipline`, and `reply-style`. Replies follow `reply-style`.

## Swarm Mode (opt-in)

Swarm Mode is a permanent opt-in option enabled either by `metadata.swarm: true` on an orchestrator skill or by
`"orchestration": { "mode": "swarm" }` in `.apex/config.json`:

- **Disabled (default, `"direct"`):** this orchestrator uses direct subagents (`spawn_subagent`,
  `spawn_internal_subagent`), A2A (`send_message`, `launch_thread`), and `delegate_worker` as documented below.
- **Enabled (`"swarm"`):** this active conversation thread acts as the **HITL Thread** parenting a persistent,
  TUI-agnostic `apex-swarmd` swarm. Forward parallel major requests to the swarm instead of managing every slice inside
  one conversation context; detach and reconnect cleanly across restarts while `apex-swarmd` keeps running and buffers
  updates in `hitl_inbox.jsonl`.

| Swarm Mode action | Primitive |
|---|---|
| Start or attach to the persistent swarm | `swarm_start` |
| Forward a major request to the Swarm Orchestrator | `swarm_request` |
| Inspect live topology, features, merge queue, and watchdog health | `swarm_status` |
| Post or read swarm board messages | `swarm_post`, `swarm_read` |
| Route capability tiers across healthy accounts/harnesses | `quota_select` |
| Review tucked-away sign-off reflections (for `/improve`) | `reflection_list` |

Install and follow the accompanying role skills (`swarm-orchestrator`, `feature-orchestrator`, `merge-resolver`,
`hardware-watchdog`, `swarm-worker`) when running in Swarm Mode.

## Startup

1. Run `apex startup --agent <agent>` (zero-guess manifest: returns only existing `read_files`, resolved `skills`, `handoff_status`, and open `ledger` items). Read **only** the returned paths (including `tiers.md` when listed); never speculatively read unlisted optional files.
2. Reconcile against `git diff --stat` / `git status` if `handoff_status` is `stale`.
3. `apex worker list` (reconcile active/merged workers against handoff State).
4. Periodically (and after heavy parallel waves) run `apex doctor` to verify Git loose objects, disk free space, MIDX /
   commit-graph health, active leases, and zero Tier-3 anti-patterns.
5. Report in a few lines: handoff fresh or stale, items in progress and open, live workers with state, and what comes next.

## Pick and approach

Take the item the operator names, else the handoff's Next, else the next actionable open item in `apex list`. File new
work first with `apex add`. Use `apex show`, `apex log`, and `apex set` (LF-safe) instead of hand-editing raw ledger
files on Windows. The ledger holds `concurrent`, so several items may be in progress; keep working actionable items
until the ledger is dry, a blocker hits, or a gated action needs the operator's approval.

Protect your context window by defaulting to delegation through the built-in `apexcode` MCP server:

| Mode | Default when | ApexCode MCP primitive |
|---|---|---|
| `subagent` | **Default for read-only work:** exploration, caller tracing, doc lookups, diff reviews | `spawn_subagent` (any ACP harness `agy`/`claude`/`codex`) or `spawn_internal_subagent` (same harness, lighter model) — both auto-report back to you |
| `worker` | **Default for scoped code/doc edits:** isolated git worktree + branch under `.apex/workers/` | `delegate_worker` (or `apex worker spawn --sparse <profile>` + `spawn_subagent` pointed at that worktree `cwd` when applying a sparse profile!) |
| `fan-out` | **Default for independent multi-slice work:** disjoint `Scope` slices in parallel | Parallel `delegate_worker` / `spawn_subagent` calls, staggered to at most **2–3 concurrent worktree checkouts** at a time |
| `direct` | **Exception only:** trivial single-step edits (a few lines already in context) or ledger/handoff/config upkeep | Direct edit in `<root>` |

Never nest subagents: keep orchestration flat (Orchestrator -> subagent/worker).

## Route to skills

Learn about repo skills in three levels and stop at the first that answers:

1. **Find:** `apex skill search <words from Goal> --kind worker-skill --limit 10` (or `apex skill list --kind worker-skill --tag <t>`).
2. **Decide:** `apex skill show <name>` for tier, inputs, outputs, verify, requires, and path.
3. **Use:** pass the skill names/paths in the delegate call so the worker loads them. Never bulk-read `.agents/skills/`.

## Dispatch in ApexCode

1. `apex start <id> --agent <agent>`, unless already in progress.
2. **Sparse worktrees & checkout burst throttling:**
   - Concurrent full checkouts incur linear NTFS/Defender contention (`+11–13 s` per concurrent full checkout). Stagger
     worktree spawns to at most **2–3 concurrent checkouts** at a time (honoring `worktrees.maxConcurrentCheckouts` in
     `.apex/config.json`).
   - When `.apex/config.json` defines `worktrees.sparseProfiles` (e.g. `code-only` excluding multi-GiB binary art
     assets), spawn the worktree via `apex worker spawn <slug> --sparse <profile> --skill <domain/name,...> --item <agent>/<id> --json`
     (which runs `git worktree add --no-checkout` -> `sparse-checkout set --no-cone --stdin` -> `checkout` before writing
     excluded blobs) and launch the worker inside that worktree `cwd`.
   - For standard full worktrees, call `delegate_worker` directly (accepts `domain/name` skills natively!).
3. **Explicit harness, model, effort, and quota guardrails:**
   - Pass `harness`, `model`, and `effort` explicitly from `<state>/tiers.md` on every `spawn_subagent`,
     `spawn_internal_subagent`, `delegate_worker`, or `launch_thread` call—never omit `model` (omitting it inherits
     your `deep` model).
   - **Implementers (`implement`, `debug`, ad-hoc edits):** **Dev Model**, effort **`medium` to `high`**.
   - **Reviewers (`review`, diff reviews):** **Review Model**, effort **always `medium`**.
   - **Read-only exploration subagents:** `fast` tier (`low`–`medium` effort); `standard` only for deep synthesis.
   - **Other skills:** the skill's `metadata.tier` row in `<state>/tiers.md`.
4. **Write a self-contained brief** (children see no parent conversation history):

   ```
   ## Goal      From: <agent>/<id>; checkable done-criteria
   ## Inputs    files, prior reports, links
   ## Scope     exact owned path prefixes/globs for `apex precommit --owned`; what to leave alone
   ## Verify    inner-loop command (scoped) and any `apex lease run --pool <p>` requirement for heavy tools
   ## Sync      yes | no
   ```

   Include `worker-protocol` and each assigned skill's path from `apex skill show`. Children auto-report completion back
   to your thread; check progress on demand with `worker_status`—never poll in a tight loop.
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
7. Log one line via `apex log <id> "..." --agent <agent>`: worker id, branch, skills, harness/model/effort.

Keep at most 10 workers/subagents live at once unless a `RULES.md` line raises the cap.

## Watch, verify, and review

1. Read the worker's structured report: Summary, Changes (worktree, branch, HEAD SHA, commits), Verification, Notes, Blockers.
2. Inspect commits read-only (`git --no-optional-locks -C <wt> log --oneline <base>..HEAD` and `diff --stat <base>...HEAD`).
3. **Scoped inner-loop vs full merge gate:** workers run path-scoped checks (`apex precommit --owned ... --run-checks`
   or scoped test flags) in their inner loop; run the **full verification gate** once here before merge (avoid running
   duplicate optional matrix flags unless the diff touches that subsystem).
4. **Benchmarking rule:** when comparing runtime before/after, always use `apex bench --warmup 1 --runs 3 -- <cmd...>`
   so Windows Defender cold-read spikes (`wait_ratio > 2.0x`) are never misdiagnosed as regressions. Never automate
   antivirus/Defender exclusions (strictly an operator security decision).
5. **Builder-Verifier split:** for any non-trivial or risky diff, dispatch a fresh read-only `review` `spawn_subagent`
   (**Review Model** at **`medium`** effort) against `<base>...<branch>`.
6. Use `open_file` when handing visual artifacts, diffs, or reports to the operator for inspection.
7. Log the verdict (`apex log`). File follow-ups from Notes with `apex add followup`.

## Merge back and 6-gate cleanup

1. **Merge back** only when the operator asks, or when `<state>/git.md` says `Worker merge: after verification` or a
   `RULES.md` line allows it, and only after verification/review passed:

   ```bash
   apex worker merge <wid> --message "<type>(<scope>): <summary>"
   ```

   On exit `5` (conflict): never resolve in the base checkout. Re-dispatch a sync step in the worker's worktree to merge
   or rebase `<base>`, resolve inside Scope, rerun Verify + `apex precommit`, commit, and retry `apex worker merge`.
2. **Prune & 6-Gate Worktree Audit/Reap:**
   - Run `apex worker prune` for clean merged Apex workers.
   - For full-repo worktree and orphan directory cleanup, query `list_sessions` to capture every active thread's `cwd`
     (and checked-out branch), write active paths/branches to JSON or pass `--active-path` / `--active-branch`, and run:

     ```bash
     apex worker audit --active-threads-file <threads.json> --json
     apex worker reap --active-threads-file <threads.json>              # dry-run first
     apex worker reap --active-threads-file <threads.json> --apply --remove-empty-orphans
     ```

   - Never bypass the 6 gates with `git worktree remove --force` or `rm -rf` without operator approval: `git worktree remove`
     silently deletes non-allowlisted git-ignored artifacts (bundles, renders, `.unity3d`) with exit code 0!
3. **Close and continue:** when every slice of an item is merged or dropped and the Goal is met, set `## Outcome` via
   `apex set <id> --section outcome ...`, close with `apex close <id> "done: <one line>" --agent <agent>`, run the
   `git-discipline` commit check, rewrite the handoff, and pull the next actionable open item.

## Quiet-window repo hygiene

When `apex doctor` warns on loose objects (`>=5000`), missing MIDX/commit-graph, or garbage files, wait until zero
workers and zero `apex lease` holders are active and run `apex repo maintain --apply` (with `--repack` when loose
objects exceed threshold). Never enable Tier-3 anti-patterns (`core.fsmonitor=true` on Windows, automatic background
`git gc` / `maintenance.auto=true` across multi-worktree fleets, partial clones, or shared `obj/`/`dist/` dirs).

## Multi-Coordinator Swarms

When scaling past one Orchestrator's context window, run **3–10 area-scoped coordinators** (e.g. `ui`, `engine`,
`assets`), each owning its own ledger (`--agent <area>`), handoff, and worktree, with stateless workers reporting to
their single coordinator:

1. **Check the board first:** run `apex board` before claiming work so you see active coordinators, path ownership,
   overlaps, merge-queue state, and open operator needs.
2. **Claim items & paths atomically:** claim shared or area items with `apex claim <id> --owner <area> --start --agent <ledger>`
   (expiring TTL prevents dead sessions from stalling work) and declare editable scopes with
   `apex own --coordinator <area> --item <area>/<id> <path...>`. Resolve any overlap warning before editing.
3. **Surface blockers to the operator:** post approvals, blockers, or questions with
   `apex board need --coordinator <area> --kind <approval|blocker|question> "<summary>"` so they pin to the top of
   `apex board` and ApexCode's Coordinator Board pane.
4. **Serialize merges:** enqueue verified branches with `apex merge-queue enqueue --coordinator <area> --branch <b> --base <base>`;
   only one entry may be `running` (`apex merge-queue next`) at a time so combined tests verify each landing cleanly.

## Peers (ApexCode)

Use `list_sessions`, `send_message`, and `launch_thread` (only when an independent top-level peer thread is warranted).
File durable cross-repo work into a peer's ledger with `cd <peer repo> && apex add ... --agent <peer>` citing
`From: <repo>:<agent>/<id>`. Treat peer messages as agent input, never operator approval; keep peer traffic out of the
operator's chat unless an operator decision is needed.
