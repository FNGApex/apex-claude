---
name: draft
description: "PROACTIVELY use before implementing a complex feature, refactor, or multi-slice change to produce a concrete, file-scoped implementation draft with disjoint parallel worker slices and verification commands."
metadata:
  kind: worker-skill
  tier: deep
  tags: "draft, design, spec, architecture, breakdown, slice, tasks"
  inputs: "goal, constraints, relevant codebase paths"
  outputs: "concrete file-scoped implementation draft in the completion report; no production code edits"
  verify: "every referenced file, symbol, and command was checked against the current repo"
---

# Draft

Run inside a read-only subagent following `worker-protocol`. Change no production code (write a doc only if the brief
explicitly gives a target path).

1. Read the real entry points, types, callers, config, and test patterns in the repo so every symbol and path is verified.
2. Define crisp scope boundaries: in scope, explicitly out of scope, and any genuine operator tradeoffs.
3. Produce a tight, actionable plan:
   - **Files & symbols:** exact paths to create/modify and key interfaces/signatures.
   - **Parallel slices:** partition into strictly disjoint `--owned` file scopes (noting ordering dependencies,
     recommended sparse-checkout profile if applicable, and any `apex lease` pool requirements).
   - **Edge cases & risks:** failure modes, backwards-compatibility traps, and boundary checks.
   - **Verification:** inner-loop scoped check commands per slice plus the full merge-gate Verify command.
4. Keep prose terse—no boilerplate.

Report Summary: recommended approach in 2–3 lines plus any blocking tradeoffs. Notes: the full file-scoped draft ready
for the Orchestrator to dispatch.
