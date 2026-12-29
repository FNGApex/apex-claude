---
name: apex-init
description: "Adopt or refresh Apex in a repo for one of the two supported multi-ACP frontend integrations: T3 Code (t3) or ApexCode (apexcode). Inspects the repo, discovers available models for tiers.md, installs the airtight per-repo protocol and starter skills, writes .apex/config.json, runs apex doctor and safe Git hygiene checks, or migrates an older repo layout. Use once per repo on /apex-init or when refreshing templates."
metadata:
  kind: skill
---

# apex-init

A single-use session. Inspect, route to one outcome, finish. `<root>` is the main checkout (`apex where` prints it;
`dirname "$(git rev-parse --path-format=absolute --git-common-dir)"` gives it before any Apex file exists).

Templates live in this skill's `templates/` directory:
- `templates/t3/` — **T3 Code** multi-ACP integration
- `templates/apexcode/` — **ApexCode** multi-ACP integration
- Shared base files in `templates/`: `CLAUDE-section.md` (`@AGENTS.md` Claude ACP backend bridge), `git.md`, `LIVE.md`,
  `shared-LIVE.md`, `worker-SKILL.md`.

| Placeholder | Value | Example |
|---|---|---|
| `{{repo}}` | `<root>`'s directory name | `shop` |
| `{{role}}` | the Orchestrator's `## Role` body | `Runs this repo's work through stateless workers.` |
| `{{...}}` in `git.md` / `tiers.md` | the row's value; text inside is a hint | |

## 1. Inspect

Collect these facts read-only before changing anything:

| Fact | How |
|---|---|
| Layout | `apex where --json`: `layout` (`apex` or `legacy`), `state`, `skills`, `workers`, `live`, `git`, `tiers`, `config` |
| Static config | `apex config show --json` and `apex config check --json`; if corrupt (exit `4`), stop and report |
| Active frontend integration | Detect which multi-ACP frontend hosts this repo: **T3 Code (`t3`)** when `orchestrator_capabilities` / `delegate_task` tools are active or `project.workflow == "t3"`, or **ApexCode (`apexcode`)** when `launch_thread` / `spawn_subagent` / `delegate_worker` tools are active or `project.workflow == "apexcode"`. Ask the operator if unclear |
| Orchestrator & per-repo skills | `<skills>/orchestrator/SKILL.md` and `<skills>/{orchestrator-protocol,worker-protocol,sign-off,git-discipline}/SKILL.md` |
| Available models | Discover models and effort/reasoning options from `orchestrator_capabilities` (T3 Code) or ApexCode's model repository (`models.json` / `get_app_state`) to map **Dev Model** (`medium`–`high`), **Review Model** (`medium` always), and capability tiers (`fast`, `standard`, `deep`, `audit`, `security`); confirm uncertain mappings with the operator |
| Template & schema drift | `diff -q` `<skills>/{orchestrator-protocol,worker-protocol,sign-off,git-discipline}/SKILL.md` and starter skills (`implement`, `review`, `research`, `debug`, `draft`) against `templates/<integration>/`; check `<state>/tiers.md` for Dev Model, Review Model, effort guidance, and quota safety |
| Pipeline health | Run `apex doctor --json` to inspect Git loose objects, `gc.auto`, `fetch.writeCommitGraph`, `core.untrackedCache`, MIDX/commit-graph, disk headroom, and any Tier-3 anti-patterns (such as `core.fsmonitor=true` on Windows) |
| Legacy / foreign files | Check for legacy `.claude/ledger/`, `.claude/skills/`, foreign ledgers/handoffs, or old pre-split protocol files |

## 2. Route

| State found | Outcome |
|---|---|
| `apex list --status all --agent orchestrator` exits non-zero (other than not-found on blank slate) | Stop; report exit code and error without writing |
| No Apex Orchestrator and no foreign/legacy state | **3. Blank slate** (`t3` or `apexcode`) |
| Foreign ledgers/handoffs/role cards or legacy `.claude/` layout | **4. Migrate** (approve plan first) |
| Orchestrator exists and template / `tiers.md` / integration drift detected (or operator requests refresh/switch) | **6. Refresh** drifted files, then **7. Commit** |
| All checks in section 5 hold | **5. Conformant** (report and change nothing) |

Before the first write, record `git -C <root> status --porcelain` so pre-existing operator edits stay untouched.

## 3. Blank slate (`t3` or `apexcode`)

**Strict anti-leakage rule:** Copy ONLY from `templates/t3/` (for T3 Code) or `templates/apexcode/` (for ApexCode),
plus shared base templates (`git.md`, `LIVE.md`, `shared-LIVE.md`, `CLAUDE-section.md`). Never mix T3 Code tool names
into an ApexCode repo or ApexCode MCP tool names into a T3 Code repo.

Resolve `<state>`, `<skills>`, and `<workers>` from `apex where --json` (honoring any existing static config).

1. Pick starter worker skills from `templates/<integration>/starters/`: `implement`, `review`, `research`, `debug`,
   `draft` (all five unless the operator names fewer; skip any colliding existing skill name and report it).
2. Write the per-repo Orchestrator and airtight protocol skills:

   | Path | From |
   |---|---|
   | `<skills>/orchestrator/SKILL.md` | `templates/<integration>/orchestrator-SKILL.md` |
   | `<skills>/orchestrator-protocol/SKILL.md` | `templates/<integration>/orchestrator-protocol/SKILL.md` |
   | `<skills>/worker-protocol/SKILL.md` | `templates/<integration>/worker-protocol/SKILL.md` |
   | `<skills>/sign-off/SKILL.md` | `templates/<integration>/sign-off/SKILL.md` |
   | `<skills>/git-discipline/SKILL.md` | `templates/<integration>/git-discipline/SKILL.md` |
   | `<skills>/{swarm-orchestrator,feature-orchestrator,merge-resolver,hardware-watchdog,swarm-worker}/SKILL.md` | `templates/apexcode/<role>/SKILL.md` (**ApexCode only**; opt-in Swarm Mode role skills) |
   | `<state>/orchestrator/.gitignore` | `*` |
   | `<state>/orchestrator/LIVE.md` | `templates/LIVE.md` (`{{Agent}}` = `Orchestrator`) |
   | `<state>/orchestrator/skills/` | empty directory |
   | `<state>/ledger/orchestrator/concurrent` | empty file |
   | `<workers>/.gitignore` | `*` |
   | `<skills>/<starter>/SKILL.md` | `templates/<integration>/starters/<starter>/SKILL.md` |

3. Shared setup:
   - **`AGENTS.md`:** create or replace `## Apex Agents` from `templates/<integration>/AGENTS-section.md`.
   - **`CLAUDE.md`:** create from `templates/CLAUDE-section.md` (holding `@AGENTS.md`) or prepend `@AGENTS.md` so Claude
     ACP sessions hosted inside T3 Code / ApexCode load `AGENTS.md`.
   - **`<state>/LIVE.md`:** create from `templates/shared-LIVE.md` if missing.
   - **`<state>/git.md`:** infer rows from `git log -50`, `git branch -a`, `git remote -v`, and PR template; ask only
     about unknown rows.
   - **`<state>/tiers.md`:** populate `templates/<integration>/tiers.md` from discovered models/options (Dev Model at
     `medium`–`high`, Review Model always `medium`, capability tiers, effort & quota safety notes); confirm with operator.
   - **Static config (`.apex/config.json`):** run `apex config init --workflow <t3|apexcode>` (preserving any existing
     config) and offer repo-specific pipeline settings where useful:
     - `orchestration.mode` (opt-in `"swarm"` vs default `"direct"`; pair with `metadata.swarm: true` on the
       orchestrator skill when enabling ApexCode Swarm Mode, plus optional `maxParallelFeatures`,
       `maxWorkersPerFeature`, `watchdog`, and `quotaRouting`)
     - `worktrees.integrationRefs` (e.g. `["origin/main"]` or multi-branch `["origin/dev", "origin/main"]`)
     - `worktrees.protectedBranches` and `worktrees.ignoredAllowlist` (e.g. Unity `Library/`, build caches)
     - `worktrees.sparseProfiles` (for asset-heavy / game repos, e.g. `code-only` excluding `!/art/**/*.png`, `!/art/**/*.blend`)
     - `leases.pools` (repo-specific pools like `gpu_blender`, `unity`, `game` alongside default `gpu`, `cpu_heavy`, `build_exclusive`, `runtime_exclusive`)
     - `checks.protectedPaths` and `checks.routing` (inner-loop path-scoped checks vs merge-gate checks)
   - **Host machine config (`machine.json`, optional):** if the host has a dedicated scratch NVMe drive, offer configuring
     `scratchDir` and cache env vars in `os.UserConfigDir()/apex/machine.json` (keeping `enableUvCacheScratch: false`
     when worktrees and scratch are on different NTFS volumes so `uv` hard-links stay intact).
   - **`.gitattributes`:** add `/.apex/** text eol=lf` if missing.
   - **Safe Git defaults & `apex doctor`:** review `apex doctor` output with the operator; offer applying safe local Git
     settings (`git config --local fetch.writeCommitGraph true`, `git config --local checkout.workers 4`,
     `git config --local gc.auto 0` paired with `apex doctor` / `apex repo maintain`, and
     `git config --local core.untrackedCache true` only if `git update-index --test-untracked-cache` passes). Flag any
     Tier-3 anti-pattern (`core.fsmonitor=true` on Windows, partial clone, background GC) immediately. Never automate
     antivirus/Defender exclusions.
4. Verify:
   - `apex list --status all --agent orchestrator` exits 0;
   - `apex skill check` exits 0;
   - `apex worker list` exits 0;
   - `apex config check` exits 0;
   - `apex doctor` reports zero critical anti-patterns;
   - zero cross-leakage between `t3` and `apexcode` tool names in `<skills>/` and `AGENTS.md`.
5. Commit per section 7 and report how to start: `/orchestrator`.

## 4. Migrate

Move foreign ledgers/handoffs/role cards or a legacy `.claude/` layout into `.apex/` + `.agents/skills/` using one of
the two supported integrations (`t3` or `apexcode`). Show a complete migration plan and wait for operator approval
before writing or deleting anything:

1. Map old items into `.apex/ledger/orchestrator/` using `apex add`, `apex set`, `apex start`, and `apex close` (all
   LF-safe).
2. Move/merge shared notes into `.apex/LIVE.md`, private notes/rules/reminders into `.apex/orchestrator/`.
3. Install the chosen `templates/<integration>/` protocol skills, starters, `tiers.md`, `git.md`, `AGENTS.md`, `CLAUDE.md`,
   `.apex/config.json`, and `.gitattributes` as in section 3.
4. Verify item counts (`apex list --status all --agent orchestrator`), `apex skill check`, `apex config check`, and
   `apex doctor`, then delete replaced old files only after operator confirmation.

## 5. Conformant

A repo is conformant when:
- `apex list --status all --agent orchestrator` exits 0;
- `apex skill check` and `apex config check` exit 0;
- `<root>/AGENTS.md` has `## Apex Agents` and `<root>/CLAUDE.md` imports `@AGENTS.md`;
- `<state>/{LIVE.md,git.md,tiers.md}` exist and `tiers.md` includes Dev Model, Review Model, effort and quota guidance;
- `<state>/orchestrator/.gitignore`, `<state>/ledger/orchestrator/concurrent`, and `<workers>/.gitignore` exist;
- per-repo protocol skills match `templates/<integration>/` (`diff -q` exits 0) with zero cross-leakage;
- `.gitattributes` holds `/.apex/** text eol=lf`;
- `apex doctor` reports zero critical anti-patterns.

## 6. Refresh drifted files

Updates an adopted repo whose per-repo protocol skills, starter skills, or `<state>/tiers.md` have drifted behind the
installed `templates/<integration>/` pack (or switches between `t3` and `apexcode` when the operator explicitly asks).
Never overwrite user-owned `orchestrator/SKILL.md` or custom domain worker skills without approval:

1. Report drifted files grouped by category (protocol skills, starter skills, `tiers.md`, `AGENTS.md`, `.apex/config.json`).
2. Overwrite drifted protocol skills (`orchestrator-protocol`, `worker-protocol`, `sign-off`, `git-discipline`) from
   `templates/<integration>/` (and for `apexcode` repos, refresh the optional swarm role skills:
   `swarm-orchestrator`, `feature-orchestrator`, `merge-resolver`, `hardware-watchdog`, `swarm-worker`).
3. For drifted starter skills (`implement`, `review`, `research`, `debug`, `draft`), show the diff and ask whether to
   overwrite or merge repo customizations.
4. Upgrade `<state>/tiers.md` preserving existing model selections while adding any missing effort/quota sections, and
   ensure `.apex/config.json` sets `"workflow": "<integration>"`.
5. Run `apex skill check`, `apex config check`, and `apex doctor`, then commit per section 7.

## 7. Commit

After operator approval, load `git-discipline`, stage created/updated/deleted paths explicitly (excluding pre-existing
operator edits), run `apex precommit`, and commit. Rewrite handoff frontmatter (`checkout`, `branch`, `head`) after
committing so freshness checks pass.
