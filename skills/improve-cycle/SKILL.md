---
name: improve-cycle
description: "Run an operator-triggered Improvement Cycle (/improve). Loads pending agent sign-off reflections, clusters recurring friction, inconsistencies, and tooling proposals across features, verifies each finding against the repo, implements or proposes upgrades to skills/scripts/config/precommit/tiers, and marks processed reflections consumed."
metadata:
  kind: skill
  tier: deep
  triggers: [improve, improve-cycle, improvement cycle, reflections, retrospective]
  tags: [improvement, reflections, tooling, hygiene]
---

# Improvement Cycle (`/improve`)

An **operator-triggered** session that turns accumulated sign-off self-reflections (kept tucked away under
`<state>/reflections/`, separate from the active work ledger) into concrete, verified repo improvements. Never run this
automatically mid-feature; run it when the operator invokes `/improve`.

## 1. Inspect pending reflections

1. Run `apex reflect stats` and note pending vs consumed counts, roles represented, and oldest/newest pending entry.
   If zero pending reflections exist, report that clearly and stop.
2. Pull the grouped digest and full pending list:
   ```bash
   apex reflect digest --status pending
   apex reflect list --status pending --json
   ```
3. Drill into individual entries with `apex reflect show <id>` whenever evidence, commit SHAs, or narrative notes need
   full context.

## 2. Cluster & prioritize

Group findings across features, swarms, and roles into themes:

- **Recurring friction (`Went Wrong`):** repeated failures, flaky tests, slow inner loops, lease contention, bad briefs.
- **Inconsistencies (`Inconsistencies`):** drift between docs, skills, `<state>/tiers.md`, `.apex/config.json`, CLI
  flags, and code.
- **Tooling proposals (`Tooling Proposals`):** missing precommit checks, helper scripts, `checks.routing` rules,
  `worktrees.sparseProfiles`, or `leases.pools` tuning.
- **Confirmed wins (`Went Right`):** patterns worth codifying into skills or templates.

Rank clusters by frequency x impact x safety to fix.

## 3. Verify every finding against the repo

Treat reflections as **hypotheses, not ground truth**. For each high-value cluster:

1. Read the cited files, scripts, skills, `.apex/config.json`, or `<state>/tiers.md` directly.
2. Confirm whether the issue still exists (drop findings already fixed or invalidated, noting why).
3. Check for unintended side effects or conflicts with repo conventions and `git.md` / `RULES.md`.

## 4. Implement or propose upgrades

Split verified items into two buckets:

| Bucket | Examples | Action |
|---|---|---|
| **Apply locally now** (safe, in-scope, reversible) | Stale skill instructions, missing `checks.routing` or `protectedPaths` hints, script ergonomics, LF/precommit checks, `<state>/tiers.md` notes | Edit cleanly, run relevant tests + `apex skill check` + `apex config check` + `apex precommit` |
| **Propose to operator** (structural, policy, security, or external) | Removing/renaming public APIs, changing security/sandbox policies, altering CI/remote settings, Defender exclusions, large refactors | Present crisp options, evidence, and trade-offs; wait for approval before touching |

Keep changes focused—avoid turning an improvement cycle into an unbounded rewrite.

## 5. Mark reflections consumed

Once every pending reflection reviewed in this cycle has been either addressed, proposed, or explicitly dismissed with
rationale, mark the batch consumed so future cycles never double-process it:

```bash
apex reflect consume --all --cycle "<YYYY-MM-DD> <short cycle label>"
```

(Or pass explicit `<id>...` instead of `--all` if the operator asked to process only one swarm or subset.)

## 6. Report

Summarize concisely:
- Reflections processed (pending -> consumed count, swarms/roles covered).
- Changes applied and verification results.
- Proposals awaiting operator decision.
- Dropped/stale findings (one line each with reason).
- Follow git-discipline before committing.
