# Orchestration Workflow (T3 Code & ApexCode)

Apex ships one stateful orchestration workflow across **two** airtight multi-ACP frontend integrations: **T3 Code
(`t3`)** and **ApexCode (`apexcode`)**. One stateful Master Orchestrator owns the ledger, handoff, and notes. It routes
work items to stateless, skill-based workers running in isolated worktrees. On ApexCode, orchestrators may also
permanently opt into **Persistent Cross-ACP Swarm Mode** (`metadata.swarm: true` or `.apex/config.json`
`orchestration.mode: "swarm"` — see [swarm-orchestration.md](swarm-orchestration.md)) backed by the standalone
`apex-swarmd` daemon, quota-aware cross-provider routing, and sign-off self-reflection cycles. The shared state contract
(ledger, handoff, notes, git discipline, sign off) is in [agents.md](agents.md).

## Fixed Opinions

- **One stateful Master Orchestrator.** Only the Orchestrator writes the ledger, handoff, and notes. It plans nothing
  outside the ledger: the plan is a ledger item.
- **Many stateless workers.** A worker receives a brief, works in its own worktree, verifies with `apex precommit` and
  the brief's Verify command, commits there, and reports. It writes no `.apex/` state.
- **Skill-based workers.** Worker behavior comes from assigned worker skills (`domain/name` supported), not hardcoded
  personas.
- **Two airtight multi-ACP integrations (`t3` and `apexcode` only).** Every repo chooses `t3` or `apexcode` via
  `/apex-init`, which copies an airtight per-repo protocol pack (`orchestrator-protocol`, `worker-protocol`, `sign-off`,
  `git-discipline`) and five starter skills (`implement`, `review`, `research`, `debug`, `draft`) into
  `<root>/.agents/skills/`. Neither pack leaks the other frontend's MCP tools.
- **Subagent- and worker-first delegation with Builder-Verifier review.** Read-only exploration and review go to
  read-only subagents; code edits go to isolated worktree workers. Non-trivial changes require an independent read-only
  review before merge. Flat orchestration only (no nested subagents).
- **Staggered worktree launches & sparse checkouts.** On NTFS/Windows and large asset repos, launching 7 full checkouts
  at once adds +11–13 s linearly per concurrent checkout. Launch at most **2–3 concurrent worktrees** at a time (or use
  `apex worker spawn --sparse <profile>` with `--no-checkout` + `sparse-checkout set --no-cone --stdin` before
  checkout).
- **Safe 6-gate worktree lifecycle.** Never delete worktrees with `git worktree remove --force` or `rm -rf`, and never
  assume `git worktree remove` protects git-ignored build/asset artifacts. Use `apex worker audit` / `apex worker reap`
  (dry-run default, fail-closed Gate 1 on active frontend threads, non-allowlisted ignored-artifact guard, pushed remote
  ancestry check, age threshold, and verified-empty orphan dir removal).
- **Hardware resource leasing.** Heavy GPU, 3D/asset, editor, game-server, or heavy-compile commands run through
  `apex lease run --pool <p>` with FIFO queueing, adaptive TTL-extending heartbeats, OS JobObject/pgid tree kill on
  overrun, and optional dual-drive scratch injection.
- **Deterministic CLI core.** `apex` owns ledger transitions (LF-safe `log`/`set`/`show`/`ledger fix-eol`), `--no-optional-locks`
  read-only git probes, parallel `worker list`, 6-gate `worker audit`/`reap`, `lease`, staged-index `precommit`,
  `doctor` / quiet-window `repo maintain`, warmup-aware `bench`, and `skill` discovery.
- **Proactive execution within local boundaries.** Local code work, research, builds, tests, worker dispatch, and ledger
  upkeep are granted by default. Ask the operator only for gated actions (leaving the machine, external/irreversible
  changes, git actions restricted by `git.md`) or real tradeoffs.

## Roles

| Role | State | Does | Defined by |
|---|---|---|---|
| Orchestrator | stateful: ledger, handoff, notes | picks items, routes skills, launches/adopts/verifies workers, settles threads, merges per policy | `.agents/skills/orchestrator/SKILL.md` + `orchestrator-protocol` |
| Stateless Worker | none | runs one brief in its worktree, gates with `apex precommit`, verifies, commits, reports | the brief + `worker-protocol` + assigned worker skills |
| Worker Skill | none | reusable procedure (`metadata.kind: worker-skill`) | `.agents/skills/<name>/SKILL.md` or `<domain>/<name>/SKILL.md` |
| Operator | decides | starts sessions, grants rules/pushes/PRs, says "sign off" | the human |

```mermaid
flowchart LR
  op[Operator] --> orc[Orchestrator]
  orc --- st[(ledger + handoff + notes)]
  orc -- apex skill search/show --> sk[(.agents/skills)]
  orc -- delegate / spawn (max 2-3 burst) --> w1[Worker 1 in worktree]
  orc -- delegate / spawn --> w2[Worker 2 in worktree]
  w1 -- apex precommit + report --> orc
  w2 -- apex precommit + report --> orc
  orc -- read-only review + merge --> base[base branch]
  orc -- settle thread + 6-gate audit/reap --> clean[clean disk]
```

## Layout

```text
<root>/
  AGENTS.md                               framing every session reads first
  CLAUDE.md                               thin @AGENTS.md framing bridge for Claude ACP sessions
  .agents/skills/<name>/SKILL.md          Orchestrator, protocol pack, and worker skills
  .agents/skills/<domain>/<name>/SKILL.md optional domain grouping (domain/name)
  .apex/
    config.json                           workflow (t3|apexcode), worktrees, leases, checks, doctor, env
    LIVE.md                               shared repo notes
    git.md                                commit, push, and worker merge conventions
    tiers.md                              capability tiers, Dev/Review models, effort/quota guardrails
    orchestrator/                         private folder (git-ignored): LIVE.md, RULES.md, skills/*.md
    ledger/orchestrator/NNN.md            ledger items (LF-only)
    ledger/orchestrator/handoff.md        handoff
    ledger/orchestrator/concurrent        marker allowing multiple in-progress items
    workers/                              git-ignored: <id>.json manifests, optional <id>/ worktrees
```

`<root>` is always the main checkout, even when invoked from a worktree. Never derive paths by hand: `apex where` prints
them.

## Integration Primitives

Protocol skills inside each repo use only that repo's chosen integration's primitives:

| Primitive | T3 Code (`t3`) | ApexCode (`apexcode`) |
|---|---|---|
| Framing file | `AGENTS.md` (+ `CLAUDE.md` `@AGENTS.md` bridge for Claude ACP) | `AGENTS.md` (+ `CLAUDE.md` `@AGENTS.md` bridge for Claude ACP) |
| Model discovery | `orchestrator_capabilities` (once per thread) | ApexCode Model Repository / `tiers.md` |
| Isolated write worker | `delegate_task` (`isolation: "worktree"`, explicit `target.model` + `target.options`, max 2–3 concurrent launches) + optional `apex worker adopt` | `delegate_worker` / `spawn_subagent` (or `apex worker spawn --sparse <profile>`) + `worker_status` |
| Read-only subagent | `delegate_task` (`role: "research"` or `"review"`, explicit `target.model`) | `spawn_subagent` / `spawn_internal_subagent` |
| Background wakeup | `delegate_task` (`mode: "async"`); reactive wakeup, never poll `task_status` | reactive completion via `worker_status` / session wakeup |
| Top-level peer thread | `t3_thread_launch`, `t3_thread_send`, `t3_thread_list`, `t3_thread_read` | `launch_thread`, `list_sessions`, `send_message` |
| Thread settle / archive | `t3_thread_organize(action: "settle")` immediately after merging/finishing | archive/stop finished thread promptly |
| Gate-1 active thread input for `worker audit`/`reap` | `t3_thread_list(settled:false)` -> `t3_thread_read(threadId)` for each unsettled thread's `branch` & `worktreePath` -> `--active-threads-file` / `--active-branch` / `--active-path` | `list_sessions` -> active branches/paths -> `--active-threads-file` / `--active-branch` / `--active-path` |
| Worktree deletion note | Settling/deleting a T3 thread keeps its git worktree on disk; always follow settle with 6-gate `apex worker audit`/`reap` | Follow thread archival with 6-gate `apex worker audit`/`reap` |
| File display | absolute file links | `open_file` + absolute file links |

## Pipeline Hardening Primitives

### 1. Safe 6-Gate Worktree Audit & Reaper (`apex worker audit` / `reap`)
Every worktree must pass all 6 gates before `apex worker reap --apply` touches it (dry-run is the default; any unknown or
error fails closed; never runs `--force` or `rm -rf`; branches are preserved):
1. **Active frontend thread gate:** Not owned by any unsettled/active thread (`--active-threads-file`, `--active-branch`,
   `--active-path`; fails closed if none provided).
2. **Live process & lease gate:** No running OS process has CWD/cmdline inside the worktree, and no active `apex lease`
   references it.
3. **Protected / unlocked gate:** Not locked, not main/current checkout, not on `main`/`master` or repo
   `worktrees.protectedBranches`.
4. **Clean + ignored-artifact gate:** Single `git --no-optional-locks status --porcelain=v1 -z --ignored=matching -uall`
   probe confirms zero tracked/untracked edits and zero non-allowlisted ignored files (protecting `.unity3d`/asset
   outputs against Git 2.51 silent deletion).
5. **Pushed-ancestry gate:** `HEAD` is an ancestor of at least one configured remote integration ref
   (`worktrees.integrationRefs`, e.g. `origin/main`, `origin/master`, `origin/0.2-test`). Local-only refs do not count.
6. **Age gate:** `min(commit_age, wt_root_mtime, gitdir/index_mtime, gitdir/HEAD_mtime) >= threshold` (default `72h`).

Also audits dedicated worktree parent folders (including `~/.t3/worktrees/<repo>` when `workflow == "t3"` and configured
`worktrees.parentDirs`) for verified-empty non-symlink orphan directories and removes them with non-recursive `os.Remove`.

### 2. Sparse-Checkout Worktrees & Burst Cap
- Define profiles under `.apex/config.json` `worktrees.sparseProfiles` (e.g. `code-only` excluding `!/art/**/*.png` and
  `!/art/**/*.blend`).
- `apex worker spawn --sparse <profile>` creates via `git worktree add --no-checkout` -> `git sparse-checkout set --no-cone --stdin`
  -> `git checkout <branch>`, avoiding full-tree disk writes and preventing Git Bash `/*` rewriting or shared
  `core.sparseCheckout` corruption.
- Cap concurrent worktree checkouts at `worktrees.maxConcurrentCheckouts` (default `2`–`3`).

### 3. Hardware Resource Leases & Dual-Drive Scratch (`apex lease`)
- Host defaults in `<UserConfigDir>/apex/machine.json` (`scratchDir`, `scratchEnv`, `pools`); repo overrides in
  `.apex/config.json` `leases.pools`; dynamic runtime overrides in `<leaseStateDir>/lease-overrides.json`.
- State lives in a non-roaming local directory (`%LOCALAPPDATA%\apex\leases` on Windows, `$XDG_STATE_HOME/apex/leases` on
  Linux) so Roaming profiles never sync locks.
- `apex lease run` checks slot capacity under lock before probing GPU VRAM outside the lock, uses FIFO waiter tickets
  with tiered polling (top-N 250–500 ms, tail 2–4 s) and write-only-on-change atomic renames with Defender retry backoff,
  records `pid_start_time` to defeat PID reuse, extends TTL via adaptive heartbeat, and attaches children to a Windows
  Job Object (`KILL_ON_JOB_CLOSE`) / Unix process group for clean teardown.
- `UV_CACHE_DIR` stays opt-in because `uv` hard-links `.venv` files only when cache and worktree share one NTFS volume.

### 4. Staged Git-Index Precommit Gate (`apex precommit`)
- Inspects staged blobs directly from the Git index (handling unborn HEAD safely), rejects introduced CR (`0x0d`) bytes on
  new or LF-only text files, enforces `--owned` scope prefixes/globs and `checks.protectedPaths`, and outputs
  `checks.routing` decisions so inner-loop asset-only edits can skip unrelated heavy test suites while keeping full checks
  at the merge gate.

### 5. Repo Health, Quiet-Window Maintenance & Benchmarks (`apex doctor`, `repo maintain`, `bench`)
- `apex doctor` checks loose objects (`warn >= 5000`, `critical >= 6000`), `gc.auto`, pack count, MIDX, commit-graph,
  `0 B` garbage refs (capturing git stderr), disk headroom, worktree count, active leases, and actively warns on rejected
  Tier-3 anti-patterns: Windows `core.fsmonitor=true` with worktrees, background auto-GC during multi-worktree waves,
  partial clone (`--filter=blob:none`) on local worktree fleets, shared intermediate build dirs, and WindowsApps Python
  stubs.
- `apex repo maintain --apply` runs quiet-window `multi-pack-index write --verify`, `commit-graph write --reachable`, and
  conditional repack only when zero active workers and zero active leases exist.
- `apex bench --warmup 1 --runs 3 -- <cmd...>` discards cold Defender/cache run 1 and reports child `user+kernel` CPU vs
  wall time (`wait_ratio > 2.0x` flags Defender/I/O contention). Antivirus exclusions are never automated.

## Capability Tiers & Validation Discipline

- Roles and skills name a capability tier (`fast`, `standard`, `deep`, `audit`, `security`) or workflow role (**Dev
  Model**, **Review Model**), never a model name.
- Always pass explicit model/provider/effort on delegate calls — never omit `model` to inherit `deep`.
- **Validation discipline:** Fail fast on compile/syntax before slow selfchecks; use scoped inner-loop checks when safe
  and run the full verification gate once at merge; batch-judge long review/multimodal loops with explicit iteration caps;
  avoid duplicate heavy matrix runs.

## Sign Off

Before ending a session, `sign-off`:
1. Logs/closes in-progress items using LF-safe `apex log`/`set`/`close`.
2. Updates private notes and `<state>/LIVE.md`.
3. Settles finished frontend threads and runs `apex worker list` + 6-gate `apex worker audit` (asking before discarding
   any unmerged work, pruning clean merged worktrees).
4. Runs `apex doctor` to surface loose-object, disk-headroom, or anti-pattern alerts.
5. Writes `<ledger>/handoff.md` (with fresh `checkout`, `branch`, and full `head` SHA).
6. Commits state updates per `git-discipline` and reports unpushed non-worker commits.
