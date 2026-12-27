# Capability tiers (T3 Code)

Read by the Orchestrator before every `delegate_task` or `t3_thread_launch` call. Roles and worker skills ask for a
capability tier or workflow role; this file maps each one to a concrete T3 Code `providerInstanceId`, `model`, and
`options` from `orchestrator_capabilities`.

**Never omit `target.model` or `target.options` on a delegate call** (omitting them inherits the Orchestrator's `deep`
model and burns top-tier quota). `none` means no model is configured for that tier: a role requiring it stops and
reports.

> [!IMPORTANT]
> **PLAY WITH EFFORT SETTINGS & PROTECT QUOTA.** Model choice alone is only half the lever—effort/reasoning level
> directly controls latency, token burn, quota consumption, and over-thinking. Do not leave every subagent on
> `high`/`max` or priority/fast service tiers unless the operator explicitly overrides them.
>
> - **Reviewers always run on `medium` effort.** Higher effort makes reviewers nitpick and invent scope creep; `medium`
>   keeps reviews sharp, grounded, and fast.
> - **Implementers run on `medium` to `high` effort.** Use `medium` for routine scoped edits and `high` for complex
>   logic, tricky concurrency, or hard debugging.
> - **Read-only search / exploration subagents run on `fast` at `low` or `medium` effort.**
> - **Quota safety:** Keep `serviceTier` at `default` unless the operator opts into faster tiers; reserve scarce weekly
>   quota models strictly for the roles mapped to them below (for example visual/fidelity certification or `audit`).

## Workflow role models

| Role | Effort | T3 Code (`providerInstanceId/model`) | `target.options` | When to use |
|---|---|---|---|---|
| **Dev Model** (implementer) | `medium`–`high` | {{dev provider/model}} | {{e.g. `{"effort":"medium"}` or `{"reasoningEffort":"medium"}`}} | scoped implementation, bug fixes, refactors (`medium` routine, `high` complex) |
| **Review Model** (reviewer) | `medium` (always) | {{review provider/model}} | {{e.g. `{"effort":"medium"}`}} | independent read-only diff review; always `medium` effort |

## Capability tiers

| Tier | Effort | T3 Code (`providerInstanceId/model`) | `target.options` | When to use |
|---|---|---|---|---|
| `fast` | `low`–`medium` | {{fast provider/model}} | {{low/medium options}} | quick searches, lookups, mechanical edits, formatting |
| `standard` | `medium`–`high` | {{standard provider/model}} | {{medium/high options}} | most implementation, research, and debugging work |
| `deep` | `medium`–`high` | {{deep provider/model}} | {{medium/high options}} | architecture, complex planning/drafting, hard debugging, judging |
| `audit` | `medium` | {{audit provider/model}} | {{medium options}} | independent second-opinion check (prefer a different provider from `deep`) |
| `security` | `medium`–`high` | {{security provider/model or none}} | {{options or none}} | dedicated security review; stops when `none` |

## Usage notes

{{T3 Code provider notes discovered via `orchestrator_capabilities` at init: exact `providerInstanceId` values, valid `options` keys per provider, quota guardrails, and rate-limit guidance.}}
