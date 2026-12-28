# Capability tiers (ApexCode)

Read by the Orchestrator before every `spawn_subagent`, `spawn_internal_subagent`, `delegate_worker`, or `launch_thread`
call. Roles and worker skills ask for a capability tier or workflow role; this file maps each one to a concrete
ApexCode ACP `harness` (`agy`, `claude`, `codex`), `model`, and `effort` discovered from ApexCode's model repository
(`models.json` / **Settings -> Models**).

**Never omit `model` or `effort` on a delegate call** (omitting them inherits the Orchestrator's `deep` model and burns
top-tier quota). `none` means no model is configured for that tier: a role requiring it stops and reports.

> [!IMPORTANT]
> **PLAY WITH EFFORT SETTINGS & PROTECT QUOTA.** Model choice alone is only half the lever—effort/reasoning level
> directly controls latency, token burn, quota consumption, and over-thinking. Do not leave every subagent on
> `high`/`max` unless the task demands it.
>
> - **Reviewers always run on `medium` effort.** Higher effort makes reviewers nitpick and invent scope creep; `medium`
>   keeps reviews sharp, grounded, and fast.
> - **Implementers run on `medium` to `high` effort.** Use `medium` for routine scoped edits and `high` for complex
>   logic, tricky concurrency, or hard debugging.
> - **Read-only search / exploration subagents run on `fast` at `low` or `medium` effort.**
> - **Quota safety:** Keep scarce weekly quota models reserved strictly for the roles mapped to them below (for example
>   visual/fidelity certification or `audit`).

## Workflow role models

| Role | Effort | ApexCode (`harness/model`) | `effort` param | When to use |
|---|---|---|---|---|
| **Dev Model** (implementer) | `medium`–`high` | {{dev harness/model}} | `medium` or `high` | scoped implementation, bug fixes, refactors (`medium` routine, `high` complex) |
| **Review Model** (reviewer) | `medium` (always) | {{review harness/model}} | `medium` | independent read-only diff review; always `medium` effort |

## Capability tiers

| Tier | Effort | ApexCode (`harness/model`) | `effort` param | When to use |
|---|---|---|---|---|
| `fast` | `low`–`medium` | {{fast harness/model}} | `low` or `medium` | quick searches, lookups, mechanical edits, formatting |
| `standard` | `medium`–`high` | {{standard harness/model}} | `medium` or `high` | most implementation, research, and debugging work |
| `deep` | `medium`–`high` | {{deep harness/model}} | `medium` or `high` | architecture, complex planning/drafting, hard debugging, judging |
| `audit` | `medium` | {{audit harness/model}} | `medium` | independent second-opinion check (prefer a different ACP harness from `deep`) |
| `security` | `medium`–`high` | {{security harness/model or none}} | `medium` or `high` | dedicated security review; stops when `none` |

## Usage notes

{{ApexCode ACP model notes discovered at init: enabled harnesses (`agy`, `claude`, `codex`), account IDs if multi-account, exact model IDs, effort values, and quota guardrails.}}
