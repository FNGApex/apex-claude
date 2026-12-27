---
name: debug
description: "PROACTIVELY use when investigating a bug, test failure, crash, or performance regression. Enforces root-cause reproduction, boundary isolation, falsifiable hypothesis testing, and warmup/CPU-aware profiling before editing."
metadata:
  kind: worker-skill
  tier: standard
  tags: "debug, bug, failure, crash, root-cause, troubleshoot, perf"
  inputs: "symptom or failing command, scope paths, verify command"
  outputs: "root-cause diagnosis and (for write workers) regression test plus minimal verified fix"
  verify: "failure reproduced before fix, regression test passes after fix, apex precommit and Verify pass"
  requires: "git-discipline"
---

# Debug

Run inside a read-only subagent (diagnosis) or isolated worker (diagnosis + fix) following `worker-protocol` (**Dev
Model** at `medium`–`high` effort for write fixes).

1. **Reproduce first.** Run the failing command (wrapped in `apex lease run` if it uses heavy GPU/CPU/runtime tools)
   and capture the exact error, stack trace, or wrong output. If it cannot be reproduced, report what you tried as a
   Blocker—never guess.
2. **Isolate performance vs I/O/AV noise:** for timing regressions, run `apex bench --warmup 1 --runs 3 -- <cmd...>`
   and compare `median_cpu_ms` against `median_ms` (`wait_ratio > 2.0x` flags Defender/I/O wait rather than CPU code
   regression).
3. **Isolate the boundary.** Trace callers and `git --no-optional-locks log` to find the exact `file:line` where actual
   behavior diverges from expected behavior.
4. **Hypothesize before editing.** Test one falsifiable hypothesis at a time; never shotgun-edit multiple files.
5. **Escalate on repeated failure.** After two failed targeted attempts, stop patching symptoms and report the
   architectural root cause as a Blocker.
6. **Fix and lock in (write workers only):** add a focused regression test, apply the smallest root-cause fix inside
   Scope, rerun Verify, pass `apex precommit --owned <scope...>`, and commit cleanly by explicit path.

Report Summary: root cause in one sentence and whether fixed or diagnosed-only. Notes: reproduction command, exact
failure boundary (`file:line`), and related fragile areas.
