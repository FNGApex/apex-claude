# Persistent Cross-ACP Swarm Orchestration

ApexCode's Swarm Mode is an opt-in, persistent, TUI-agnostic multi-ACP orchestration architecture built on isolated Git
worktrees, hardware resource gating, quota-aware cross-provider tier routing, and sign-off self-reflection cycles.

Not all orchestrators swarm out this way: Swarm Mode is a permanent opt-in option on an orchestrator skill
(`metadata.swarm: true` or `.apex/config.json` `orchestration.mode: "swarm"`). Orchestrators without it continue using
direct subagents and A2A between threads.

## Role Topology

```mermaid
flowchart TB
  op[Operator] --> hitl["HITL Thread (Active Conversation Owner)"]
  hitl <-->|reconnectable RPC + HITL inbox| so["Swarm Orchestrator (HA)"]
  so --> wd["Hardware Watchdog (HA: Go Daemon Core + On-Demand Agent)"]
  so --> mr["Repo Merge Resolver (1 per repo, Sequential DevOps, Subagents OK)"]
  so --> fo1["Feature Orchestrator A (MA, Mainline Comb)"]
  so --> fo2["Feature Orchestrator B (MA, Mainline Comb)"]
  fo1 --> w1["Swarm Worker (Worktree, No Subagents)"]
  fo1 --> w2["Swarm Worker (Worktree, No Subagents)"]
  fo2 --> w3["Swarm Worker (Worktree, No Subagents)"]
  fo1 <-->|PR submit + DevOps approve/reject| mr
  fo2 <-->|PR submit + DevOps approve/reject| mr
```

### Roles & Strict Capabilities

| Role | Availability | Scope | Subagents | Responsibility |
|---|---|---|---|---|
| **HITL Thread** | Active TUI session | Human conversation | Yes (non-swarm) | Owns operator context, escalations, approvals, and user-facing updates. Parents the swarm interaction; detaches/re-attaches cleanly across TUI restarts. |
| **Swarm Orchestrator** | High (HA) | Whole swarm | Yes | Manages swarm lifecycle (expands/shrinks dynamically; never auto-concludes). Spawns/retires Feature Orchestrators, ensures 1 Merge Resolver per repo + 1 Hardware Watchdog, completes the post-merge handshake, and reports back to HITL what was built. |
| **Feature Orchestrator** | Medium (MA) | One major request (mainline comb `swarm/<feature-id>`) | Yes (read-only) | Owns one parallel feature request. Dispatches & accepts patches from Swarm Workers on isolated git worktrees, submits completed feature branch to the repo's Merge Resolver, handles rejections or closes its task on approval, writes sign-off reflection, and reports back to the Swarm Orchestrator. |
| **Repo Merge Resolver** | Sequential per repo | One repository | Yes | DevOps engineer, **not** a SWE. Receives sequential PR/branch tasks from Feature Orchestrators, trusts SWE/review approvals & rejections, runs precommit/build/test/conflict/integration gates into the repo target branch, uses subagents for CI/conflict diagnostics, and reports approve/reject back to the Feature Orchestrator. |
| **Hardware Watchdog** | High (HA) | Host + leases | No | Practically a binary: deterministic Go core inside `apex-swarmd` continuously polls CPU, RAM, disk headroom, and `apex lease` pressure and enforces spawn/checkout backpressure at zero token cost. An on-demand HA Watchdog agent wakes only to write or approve hardware-intensive tooling/wrappers requested by the swarm; never does general dev work. |
| **Swarm Worker** | Ephemeral | One scoped worktree slice | **Forbidden** | Pure implementation agent on an isolated git worktree (`swarm/<feature-id>--<worker>`). Server-side MCP policy blocks all subagent/spawn/swarm-management tools. |

### Feature Handshake Lifecycle

1. Operator sends 2–4 parallel major requests to the **HITL Thread**.
2. **HITL Thread** forwards requests to the **Swarm Orchestrator** inside `apex-swarmd`.
3. **Swarm Orchestrator** spawns a **Feature Orchestrator** per major request (new mainline comb) and ensures each targeted repo has a **Merge Resolver** plus the **Hardware Watchdog**.
4. **Feature Orchestrator** dispatches **Swarm Workers** (git worktrees, quota-routed by capability tier, gated by Hardware Watchdog) and integrates/verifies worker patches onto its feature branch.
5. **Feature Orchestrator** submits the feature branch to the repo's **Merge Resolver**.
6. **Merge Resolver** sequentially validates and merges (or rejects with DevOps diagnostics) and reports its verdict directly back to the **Feature Orchestrator**.
7. On approval, the **Feature Orchestrator** closes its task, writes its sign-off self-reflection, and reports completion to the **Swarm Orchestrator**.
8. **Swarm Orchestrator** completes the handshake and delivers a concise summary of what was built to the **HITL Thread** (queued in `hitl_inbox.jsonl` if the TUI is currently disconnected).

## Persistent TUI-Agnostic Helper Binary (`apex-swarmd`)

- Swarms are hosted by the standalone detached daemon `apex-swarmd` (`app/cmd/apex-swarmd`), independent of ApexCode's CEF GUI.
- Connection metadata lives at `<stateDir>/swarmd.json` (`0600`, loopback URL + Bearer token + PID + version).
- Swarm state lives at `<stateDir>/swarms/<swarmId>/` using an Antigravity-inspired file layout (`swarm.json`, `members.json`, `plan.json`, `board.jsonl`, `features.json`, `merge_queue.json`, `watchdog.json`, `hitl_inbox.jsonl`).
- If the TUI closes, crashes, or hot-swaps, `apex-swarmd` keeps every ACP agent running and buffers HITL updates until any TUI or CLI (`apex swarm`) reconnects.
- Native swarm support for **Claude Code (`ultracode` / `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS`)** and **Codex** is removed; **Antigravity (`agy`)** native swarm support remains intact alongside ApexCode's default cross-ACP swarm daemon.

## Host-Owned Swarms and Host ACP Sessions

A swarm belongs to the host that stores it. That host's `apex-swarmd` owns the swarm state, worktrees and ACP agent
processes; a TUI or CLI on the same or another machine is an attached client, and detaching it stops nothing. Host ACP
sessions follow the same rule: the host runs the session and streams its events and pending permissions to clients,
which share the wire types in `internal/swarm/types.go`.

Wave 1 delivers the shared types, store, client and CLI. The daemon side below (listening beyond loopback, peer
filtering, serving the new RPC methods and running host ACP sessions) is the contract for the following waves, not
something `apex-swarmd` does yet.

### Networking and Security Boundary

Network mode is `local` (loopback, the default), `lan` (private network) or `tunnel` (reached through an operator-run
tunnel).

- `/mcp` is loopback-only: agents are always on the host.
- `/rpc` and `/events` require the bearer token and accept only loopback or private-range peers: RFC 1918, CGNAT /
  Tailscale `100.64.0.0/10`, IPv6 ULA and link-local. A private address alone grants nothing.
- The transport may be plain HTTP. Use it beyond loopback only on a trusted network, or through a tunnel or proxy that
  encrypts it.

`apex swarm` takes `--host <url>` and `--token <token>` before or after the verb, falling back to `APEX_SWARM_URL` and
`APEX_SWARM_TOKEN`. Prefer the environment variable for the token, which keeps it out of process listings and shell
history. With a host set, the CLI never reads local daemon metadata or swarm state and never falls back to them, even
when the remote call fails. The token is never printed.

Without a host, a local daemon's errors (a held lock included) are final. The CLI reads or writes the store directly
when no daemon is listening, or when the daemon predates a legacy verb's RPC method. `sleep`, `wake` and `lock` never
write beneath a running daemon.

### Exclusive Attachment Locks

One client at a time holds a swarm's attachment lock (`lock.json`). It expires after its TTL (10 to 600 seconds,
default 60) unless its holder heartbeats it. `--force` takes over a held lock and increments the fencing token, so the
previous holder can be told apart from the new one.

`apex swarm lock <swarmId>` shows the lock; `--acquire`, `--release --lock <lockId>` and `--force` change it. The CLI
does not heartbeat, so a lock it acquires lapses after its TTL.

### Sleep and Wake

A swarm is `awake`, `sleeping` or `waking`. `apex swarm sleep` marks members that were not killed as `stopped` and keeps
all state, worktrees, board posts and HITL messages; `apex swarm wake` returns those members to `waiting`. Sleeping is
not concluding. `apex swarm status` and `list` show the power state and the lock holder, and `apex swarm host-info`
describes the host serving the request.

## Per-ACP Usage-Limit Tracking (5h & Weekly)

Shared package `internal/quota` tracks live usage and rate-limit headroom per `(harness, accountId, modelFamily)` across both `apex-swarmd` and the ApexCode TUI while keeping every ACP provider strictly isolated (no cross-provider pooling or automatic cross-provider failover):

- **Per-provider capability tiers:** Each ACP maps capability tiers within its own models only (Claude: `fast` → Haiku, `standard` → Sonnet, `deep` → Opus, `audit`/`security` → Fable; Antigravity: `fast` → Helium Low, `standard` → Helium High, `deep` → Neon High, `audit`/`security` → Carbon; Codex: `fast`/`standard`/`deep` → Codex).
- **Live 5h & weekly probes:** Antigravity (`agy usage --json` 5h/weekly remaining fractions), Claude OAuth (`/api/oauth/usage` via `.credentials.json` or macOS Keychain fallback), Codex OAuth (`$CODEX_HOME/auth.json` 5h/weekly windows), ACP `usage_update` token/cost accumulation, `429` cooldown windows, and optional per-account soft caps.
- **Same-provider selection & TUI visibility:** `SelectForTier` scores eligible accounts/models strictly within one provider by remaining headroom (`0.0`–`1.0`). ApexCode surfaces live 5-hour and weekly limits per ACP in a configurable bottom-right **Usage** box inside the Threads sidebar (`UIPrefs.usageDisplay`) and under **Settings → Models**.

## Sign-Off Self-Reflection Ledger & Improvement Cycles

- Whenever a Worker finishes, a Feature Orchestrator closes a feature, or an operator explicitly concludes/checkpoints a swarm, every signing-off agent writes an extensive structured reflection to `<state>/reflections/` (LF-only Markdown + YAML frontmatter; completely separate from the active work ledger).
- Reflections capture: **Summary**, **Went Right**, **Went Wrong**, **Inconsistencies**, **Tooling Proposals**, and **Evidence**.
- Reflections remain tucked away (`status: pending`) until the operator invokes an **Improvement Cycle** (`/improve` / `improve-cycle` skill + `apex reflect list|show|consume|stats`), which analyzes accumulated reflections across features, audits repo tooling/skills/configs for inconsistencies, implements improvements, and marks processed reflections `consumed`.
