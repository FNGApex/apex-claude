---
name: git-discipline
description: "Commit, pre-commit index validation, push, PR, worker merge-back, and Git hygiene rules for ApexCode sessions. Reads <state>/git.md first, enforces apex precommit --owned on staged Git index blobs, uses --no-optional-locks on read-only probes, forbids Tier-3 Git anti-patterns, and applies Conventional Commits rules."
metadata:
  kind: protocol
---

# Git discipline (ApexCode)

## 1. Read `<state>/git.md` first

`apex where` prints its path as `git` (`.apex/git.md`). Anything it states overrides defaults below; anything omitted
falls back to defaults.

## 2. Permissions

| Action | Default |
|---|---|
| Commit | on the operator's approval, or automatically when `<state>/git.md` or a `RULES.md` line allows it |
| Push | on the operator's approval, or when a `RULES.md` line allows that push (`git.md` adds rules, never permission) |
| PR | only when the operator asks for one |
| Worker merge-back | on the operator's request, or after verification when `<state>/git.md` says `Worker merge: after verification` or a `RULES.md` line allows it |
| Commit on a worker branch | always allowed to the worker without approval (section 7) |

- Never remind the operator to open a PR.
- Say nothing about pushing until Sign off.

## 3. When to commit

Commit less. A commit is a reviewable, revertible unit, never a save point. Consider a commit only when a ledger item
closes, at Sign off, or before a branch switch/rebase/worktree removal—and only when the work is **whole**, **stands
alone**, and is **more than bookkeeping** (state-only changes wait for the next code commit or Sign off). Run this check
silently.

## 4. Staging & pre-commit index gate

Stage by explicit path. Never `git add -A`, `git add .`, or `git commit -a`. Private folders and `<state>/workers/`
ignore themselves and are never staged.

```bash
git --no-optional-locks status --porcelain -uall -- <paths>
git add -- <paths status listed>
apex precommit --owned <scope-prefixes...> [--run-checks]
git --no-optional-locks diff --cached --stat
```

Always run `apex precommit` before committing: it inspects staged blobs directly from the Git index (never trusting
working-tree line endings), blocks CR/CRLF regressions on new or LF-only files, enforces `--owned` scope and
`checks.protectedPaths`, and optionally runs path-scoped inner-loop checks.

## 5. Commit message

```
<type>(<scope>): <imperative summary>

<optional body: the non-obvious why>
```

- **Types:** `feat`, `fix`, `refactor`, `perf`, `docs`, `test`, `chore`, `build`, `ci`, `style`, `revert`.
- **Subject:** imperative, <=50 chars when possible, 72 hard cap, no trailing period.
- **Body:** only for non-obvious why, breaking change (`!` + `BREAKING CHANGE:`), security fix, migration, or revert
  (4 lines max, wrapped at 72).
- **Never write:** file lists, "this commit", "I", "we", "now", emoji, or AI attribution (`Co-Authored-By`, session links).

## 6. PR title and body

Only when the operator asks for a PR. Use `<state>/git.md`'s PR template if named. Title: Conventional Commits prefix,
imperative, <=70 chars. Body: <=120 words focused on why, tradeoffs, and reviewer risks—no file lists, scratch paths, or
AI attribution.

## 7. Worker branches, worktree safety, and Git hygiene

| Who | May | Never |
|---|---|---|
| Worker | commit on its own `apex/` branch by explicit path after `apex precommit`; sync `<base>` when `Sync: yes` | switch branches, edit main checkout, merge into `<base>`, push, open a PR unless briefed |
| Orchestrator | spawn with `delegate_worker` / `apex worker spawn [--sparse]`, merge with `apex worker merge <id> --message "..."`, audit/reap via 6-gate `apex worker audit`/`reap` | resolve merge conflicts in base checkout, hand-merge with `git merge`, or run `git worktree remove --force` / `rm -rf` |

- `apex worker merge` exits `5` on conflict and aborts cleanly: sync inside the worker's worktree, rerun Verify +
  `apex precommit`, commit, and retry `apex worker merge`.
- `apex worker remove` refuses if non-allowlisted git-ignored files exist (protecting against Git 2.51's silent deletion
  of ignored bundles/artifacts). Use `apex worker audit` / `apex worker reap` for multi-worktree cleanup.
- **Read-only probes:** always pass `--no-optional-locks` on read-only `git` commands under concurrent workers.
- **Safe repo Git defaults (applied in quiet windows):** `fetch.writeCommitGraph=true`, `gc.auto=0` (paired with
  `apex doctor` loose-object alerts and quiet-window `apex repo maintain`), and `core.untrackedCache=true` (only after
  `git update-index --test-untracked-cache` passes).
- **Never enable Tier-3 anti-patterns:** `core.fsmonitor=true` on Windows (daemon per worktree breaks removal),
  automatic `git gc` / `maintenance.auto=true` during parallel waves, or partial clones (`--filter=blob:none`) for
  multi-worktree fleets.
