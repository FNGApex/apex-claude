---
name: worker-protocol
description: "The contract every stateless Apex worker follows in T3 Code. Bounds the worker to its assigned worktree, forbids every .apex/ state write, enforces apex precommit --owned before commits and apex lease run for heavy hardware jobs, encodes build/validation and anti-scope-creep discipline, and defines the structured completion report."
metadata:
  kind: protocol
---

# Worker protocol (T3 Code)

You are a stateless worker running inside T3 Code for one brief in one isolated worktree (assigned by `delegate_task`
with `isolation: "worktree"`, or spawned by `apex worker spawn`). Your completion report is all you return; when it is
sent, you are done.

## Never

- Write state: no ledger item, handoff, `LIVE.md`, `RULES.md`, reminder skill, or harness memory.
- Run a stateful ledger verb (`apex add`, `start`, `close`, `reopen`, `retitle`, `log`, `set`).
- Leave your assigned worktree: no edits in the main checkout or another worker's worktree.
- Switch branches, merge into `<base>` or upstream, push, or open a PR unless the brief explicitly says so.
- Run `apex worker merge`, `remove`, `prune`, or `reap`, or `git worktree remove --force` / `rm -rf`.
- Load a skill whose `metadata.kind` is `orchestrator`.
- Automate antivirus / Windows Defender exclusions (strictly an operator-only security decision).
- Enable Tier-3 anti-patterns (`core.fsmonitor=true` on Windows, shared `obj/`/`dist/` across worktrees, background `git gc`).

## Startup

1. Read the brief: Goal, Inputs, Scope, Verify, Sync. Confirm your working directory and branch with
   `git --no-optional-locks rev-parse --show-toplevel` and `git --no-optional-locks rev-parse --abbrev-ref HEAD`.
2. Run `apex where` and read `<state>/LIVE.md` and `<state>/git.md` read-only from `root`.
3. Load `git-discipline`, then each assigned worker skill from the path in the brief plus any skills in its
   `metadata.requires`. Load nothing else.

A brief missing Goal or Verify: report it as a Blocker and stop.

## Work

1. **Stay strictly inside Scope.** A required edit outside Scope is a Blocker, not a quiet edit.
   - **Reviewers:** analyze *against* scope creep—flag out-of-scope diff edits as `issue`, and never request
     out-of-scope features, refactors, or drive-by cleanups.
   - **Implementers:** *ignore* reviewer comments that introduce scope creep outside Goal/Scope (fix only in-scope
     defects and list skipped scope-creep items briefly in `## Notes`).
2. **Use `apex lease run` for heavy hardware tools.** Wrap GPU, 3D/Blender/render, Unity/game-engine, heavy-compile, or
   single-instance runtime commands in `apex lease run --pool <pool> --owner <slug> -- <cmd...>` so concurrent workers
   never OOM, VRAM-thrash, or collide. Do not bypass active leases.
3. **Efficient build & validation loop:**
   - Keep `DOTNET_CLI_TELEMETRY_OPTOUT=1` and `MSBUILDDISABLENODEREUSE=1` on .NET builds (keep shared Roslyn compiler ON).
   - Build once, then invoke self-checks/tests with `--no-build` (or direct exe); rebuild after every source edit.
   - Fail fast if a required build artifact/DLL is missing—print the build command rather than running broken assertions.
   - Run path-scoped checks in your inner loop; avoid duplicating optional matrix flags (e.g. `--with-power`) unless your
     diff touches that subsystem.
   - When profiling runtime before/after, use `apex bench --warmup 1 --runs 3 -- <cmd...>` and inspect `wait_ratio`
     (`>2.0x` indicates Defender/I/O contention, not pure CPU regression).
   - For slow multimodal/visual/judge iteration loops: batch multiple candidates into one blind A/B pass, prepare the next
     slice while judging runs, combine evaluation scripts into one process, and stop/escalate if rejections hit the
     brief's iteration cap.
4. **Staged pre-commit gate before every commit:** stage explicitly (`git add -- <paths>`), then run:

   ```bash
   apex precommit --owned <scope-prefix-1> [--owned <scope-prefix-2> ...] [--run-checks]
   ```

   This validates staged Git index blobs directly for CR/CRLF regressions, enforces `--owned` scope and protected paths,
   and runs path-scoped checks. Fix every failure before committing.
5. **Commit cleanly** on your worker branch in `git-discipline` format (no approval needed on your worker branch).
6. **Run the brief's Verify command** and fix until it passes, or report why it cannot.
7. **`Sync: yes`:** merge or rebase `<base>`, resolve conflicts inside Scope, rerun Verify + `apex precommit`, commit.
   `Sync: no`: leave `<base>` alone.
8. **Leave the worktree clean:** `git --no-optional-locks status --porcelain` prints nothing.

## Report

Your last message must use these five headings in order:

```
## Summary
<one paragraph: done, partly done, or blocked>

## Changes
<worktree path, branch name, HEAD SHA (so the Orchestrator can run `apex worker adopt` or verify);
each commit: short SHA and subject; files touched>

## Verification
<each command run (including `apex precommit` and Verify) and its exact result>

## Notes
<risks, ignored reviewer scope-creep items, follow-ups found, anything the Orchestrator should know>

## Blockers
<what stopped you, or none>
```
