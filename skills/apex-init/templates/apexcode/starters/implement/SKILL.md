---
name: implement
description: "PROACTIVELY use when implementing one scoped code or doc change on an isolated worker branch: a feature, fix, or refactor verified by the brief's command and gated by apex precommit."
metadata:
  kind: worker-skill
  tier: standard
  tags: "code, implement, feature, fix, refactor, change"
  inputs: "goal, scope prefixes, verify command"
  outputs: "verified commits on the worker branch, structured completion report"
  verify: "apex precommit --owned and the brief's Verify command pass with a clean worktree"
  requires: "git-discipline"
---

# Implement

Run inside an isolated worker following `worker-protocol` (dispatched on the **Dev Model** at **`medium` to `high`**
effort).

1. Read the files the Goal touches plus callers, tests, and config they reach. Stay strictly inside the brief's Scope.
2. Reuse existing repo utilities before adding new code. Make the smallest clean change that meets the Goal.
3. **Ignore reviewer scope creep:** when addressing review findings, fix only defects strictly inside Goal and Scope.
   Ignore reviewer comments requesting out-of-scope refactors, unrequested features, or drive-by cleanups; list skipped
   items briefly in `## Notes`.
4. **Heavy tools & build hygiene:**
   - Wrap heavy GPU, 3D/render, game-engine, heavy-compile, or runtime-exclusive commands in
     `apex lease run --pool <pool> --owner <slug> -- <cmd...>`.
   - Build once before running self-checks (`--no-build` / direct exe for repeat checks; rebuild after source edits);
     fail fast if a required build output/DLL is missing.
   - Run path-scoped checks in the inner loop (leave full cross-repo suites to the Orchestrator's merge gate, and avoid
     duplicating optional matrix flags unless your diff touches that subsystem).
   - Benchmark performance changes with `apex bench --warmup 1 --runs 3 -- <cmd...>` and inspect `wait_ratio`.
5. Add or update focused test(s) for non-trivial logic. Fix root causes, never weaken assertions.
6. Stage by explicit path, run `apex precommit --owned <scope-prefixes...> [--run-checks]`, and commit in
   `git-discipline` format.
7. Confirm `git --no-optional-locks status --porcelain` prints nothing.

Report Notes: intentional omissions, risks a reviewer should verify, skipped scope-creep items, and follow-ups found.
