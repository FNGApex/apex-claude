---
name: sign-off
description: "End a stateful T3 Code Orchestrator session cleanly. Logs or closes in-progress ledger items (LF-safe), updates notes, settles finished T3 threads, runs 6-gate worktree audit/prune, runs apex doctor and lease checks, writes the handoff, commits state changes, and reports unpushed commits. Use on /sign-off or when the operator says 'sign off'."
metadata:
  kind: protocol
---

# Sign off (T3 Code)

The operator's notice that the session ends. Run the eight steps in order. Load `state-protocol`; paths come from
`apex where --agent <agent>`. Every stateful `apex` call passes `--agent <agent>`.

## 1. In-progress items

Run `apex list --status in-progress --agent <agent>`. None: skip to step 2.

| Item state | Action |
|---|---|
| Goal met and reviewed | `apex set <id> --section outcome "<result>" --agent <agent>`, `apex close <id> "done: <one line>" --agent <agent>`, run the `git-discipline` commit check |
| Not done | `apex log <id> "stopped at <where>; next: <what>" --agent <agent>`; leave in progress |

## 2. Notes

Update notes per `state-protocol`: state facts in `<private>/LIVE.md`, traps/reminders in `<private>/skills/*.md`,
operator rules in `<private>/RULES.md`, shared repo facts in `<state>/LIVE.md`. Delete stale notes.

## 3. Settle T3 threads & 6-gate worktree audit

1. **Settle finished threads:** call `t3_thread_list(settled: false, projectId: ...)` and settle any completed top-level
   threads this session finished via `t3_thread_organize(action: "settle")`.
2. **Collect Gate 1 active threads:** for every remaining unsettled thread, call `t3_thread_read(threadId)` to gather
   its active `branch` and `worktreePath` (remember: `t3_thread_list` omits `branch` and `worktreePath`).
3. **Audit tracked workers and all worktrees:**
   - Run `apex worker list` (prune clean merged workers via `apex worker prune`).
   - Run `apex worker audit --active-threads-file <threads.json>` (or `--active-branch` / `--active-path` /
     `--no-active-threads-confirmed`).
   - Report any `active` worker with `ahead > 0`, `dirty > 0`, or non-allowlisted ignored files (`>1 MiB` called out
     explicitly); ask the operator before removing unmerged or dirty work.
   - For safe `candidate_reap` worktrees (all 6 gates passed), show the dry-run summary or run
     `apex worker reap --active-threads-file <threads.json> --apply --remove-empty-orphans` on operator approval/policy
     (remember: settling a T3 thread does NOT delete its worktree on disk).

## 4. Pipeline health & active leases

1. Run `apex lease status` (and `apex lease reap` if stale entries exist). Report any lingering live leases or paused pools.
2. Run `apex doctor`. Report any `critical` or `warn` findings (loose objects approaching 5,000/6,000, low disk free,
   missing MIDX/commit-graph, worktree sprawl, or Tier-3 anti-patterns). Only run `apex repo maintain --apply` when zero
   workers and zero leases are active.

## 5. Handoff

Overwrite `<handoff>` in `state-protocol` format (LF line endings; verify with `apex ledger fix-eol --agent <agent>` if
unsure). Fill `checkout`, `branch`, and full `head` SHA from the checkout worked in. State names in-progress items,
uncommitted work outside `<state>`, active workers/unsettled threads, and any open `apex doctor` alerts.

## 6. Clean up what the session started

Clean only scratch files, dev servers, watchers, and background tasks this session started. Never delete unmerged
worktrees or files that predate the session.

## 7. Commit the state directory

Commit the session's state-directory changes in `<root>` per `git-discipline`: on operator approval, or automatically
when `<state>/git.md` allows it. Stage only state-directory paths changed by this session (`apex precommit` passes).

## 8. Unpushed commits

For each non-worker checkout this session committed in:

```bash
git --no-optional-locks log --oneline HEAD --not --remotes
git --no-optional-locks rev-parse --abbrev-ref @{u}
```

Report branch, upstream (or "no upstream"), and commits. Temporary `apex/*` worker branches are never pushed or reported.
Push only on operator direction.
