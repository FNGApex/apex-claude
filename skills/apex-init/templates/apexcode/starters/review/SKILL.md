---
name: review
description: "PROACTIVELY use to review a worker branch or diff read-only for correctness, safety, scope creep, and needless code, returning ranked findings without modifying files."
metadata:
  kind: worker-skill
  tier: deep
  tags: "review, audit, diff, correctness, quality"
  inputs: "branch or diff range, goal and scope of the change, verify command"
  outputs: "ranked findings in the completion report; no edits or commits"
  verify: "every finding cites file:line and was confirmed against the code"
---

# Review

Run inside a read-only subagent following `worker-protocol` (dispatched on the **Review Model** at **`medium`** effort—
always `medium`). Change no file and make no commit.

1. Read the change (`git --no-optional-locks log --oneline <base>..HEAD` and `diff <base>...HEAD`, or the patch
   provided in the brief).
2. Read connected callers, tests, and config—never review a diff in isolation.
3. Check in order:
   - **Analyze AGAINST scope creep:** does the diff stay strictly inside the brief's Goal and Scope? Flag any
     unrequested refactor, drive-by cleanup, extra abstraction, or unrelated edit as an `issue`. Never suggest scope
     creep yourself (note genuine out-of-scope concerns strictly as non-blocking follow-ups, never required fixes).
   - **Goal & correctness:** does it meet the Goal across edge cases, concurrency, error paths, and trust boundaries?
   - **Verification & hygiene:** check CRLF/index hygiene, hardware lease usage on heavy tools, and that new non-trivial
     logic is tested without dead code.
4. Run the brief's Verify command (read-only) and record its exact result.
5. **Multimodal / iterative review loops:** when judging multiple visual/audio/3D candidates, review a randomized blind
   batch in one pass rather than serial single-tweak blocking waits.
6. Drop every unconfirmed finding.

Report each finding under Notes, most severe first: severity (`issue`, `ask`, `nit`), `file:line`, what is wrong, the
breaking input/case, and the smallest fix. No findings: say so.
