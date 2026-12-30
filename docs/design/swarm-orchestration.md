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
- One daemon serves a state directory. It takes an exclusive lock on the directory when it starts and holds it until it
  has closed. A second daemon exits nonzero with an error and leaves `swarmd.json` and `swarmd.token` as they are.
- On shutdown the daemon removes `swarmd.json` before it releases the directory, and only if the file still carries its
  own PID and token.
- Swarm state lives at `<stateDir>/swarms/<swarmId>/` using an Antigravity-inspired file layout (`swarm.json`, `members.json`, `plan.json`, `board.jsonl`, `features.json`, `merge_queue.json`, `watchdog.json`, `hitl_inbox.jsonl`).
- If the TUI closes, crashes, or hot-swaps, `apex-swarmd` keeps every ACP agent running and buffers HITL updates until any TUI or CLI (`apex swarm`) reconnects.
- Native swarm support for **Claude Code (`ultracode` / `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS`)**, **Codex** and **Antigravity (`agy`)** is removed. `/swarm` routes only to the persistent cross-ACP `apex-swarmd`, on every harness.

## Host-Owned Swarms and Host ACP Sessions

The host's `apex-swarmd` owns the swarm state, worktrees and ACP agent processes. Agents keep running when a TUI
or CLI disconnects. Host ACP sessions run on the host and stream events and pending permission requests to clients.

The shared types, store and client are in `internal/swarm`, the daemon in `app/internal/swarmd` and
`app/cmd/apex-swarmd`, and the CLI in `apex swarm`.

### Networking and Security Boundary

The daemon listens on loopback by default (`local`). Its flags select the other setups:

| Flag | Effect |
|---|---|
| `--listen <addr>` | Listen address; default `127.0.0.1:0`. |
| `--lan` | `lan`: listen on `0.0.0.0:48910`, or on `--port`. Without a token flag, keep the token in `<stateDir>/swarmd.token`. |
| `--port <port>` | Listen port. |
| `--advertise-url <url>` | URL given to clients. For `tunnel`, keep the loopback listener, run the tunnel yourself and advertise its URL. |
| `--token-file <path>`, `--token <token>` | Set the bearer token. Prefer the file: arguments are visible to other processes. |
| `--allow-public` | Also accept public peer addresses on `/rpc` and `/events`. The bearer token is still required. |
| `--auto-sleep <duration>` | Default idle time before a swarm sleeps; `0`, the default, is off. |
| `--print-pairing` | Print the URL and token for pairing a client. |
| `--repo <absolute path>` | Approve a Git working tree for bundle push and fetch. Repeat for each repository. The first path is the default. |

Without `--repo`, the daemon refuses all bundle transfers. For example, start it with
`apex-swarmd --repo /srv/project --repo /srv/tools` to approve both repositories. Git metadata, including the
common Git directory, must reside inside the approved working tree. At startup the daemon warns and skips missing
or invalid repositories. If the first path is invalid there is no default. Restart after mounting or fixing the path.
Live swarms still make their repositories visible to `repo.info` without granting transfer access.
The daemon admits at most two concurrent transfers and 16 attempts per rolling minute across all approved repositories.

- `/mcp` accepts only loopback connections from agents on the host, each with its member token.
- `/rpc` and `/events` require a bearer token. Without `--allow-public` they accept only loopback, RFC 1918,
  CGNAT/Tailscale (`100.64.0.0/10`), IPv6 ULA and link-local addresses.
- Plain HTTP exposes the token in transit. Use HTTPS or an encrypted tunnel on untrusted networks.

`swarmd.token` is created once, readable only by its owner, and reused by later `--lan` starts. An empty file, as a
crash could leave, is replaced; any other invalid content stops the start.

`apex swarm` accepts `--host <url>` and `--token <token>` before or after the verb. The flags override
`APEX_SWARM_URL` and `APEX_SWARM_TOKEN`. A remote host requires a token. Prefer the environment variable to keep
the token out of command arguments. Remote commands skip local daemon discovery and local storage, even on failure.

Local commands use the store directly when no daemon is listening. Legacy commands can also use the store when
an older daemon lacks the requested method. A listening daemon retains control of all `sleep`, `wake` and `lock` writes.

### Installing Harnesses on a Paired Host

In **Swarm Hosts**, select the paired host. Under **Harnesses & Accounts**, choose **Install** for the harness.
Accounts require a managed install even if the CLI is on `PATH`. Claude requires the managed SDK. Once the list
refreshes, choose **Add Account** if needed, then **Sign In**.

The host continues the install if ApexCode disconnects. After reconnecting, use **Check Again** to see the current
status. If the install failed, resolve any reported prerequisites on the host and choose **Retry**.

Shutting down `apex-swarmd` cancels active installs. On Linux and macOS, the daemon terminates each installer's
process group. A helper that detaches with `setsid` leaves that group and can outlive daemon shutdown.

On Linux with systemd, run `systemctl show apex-swarmd -p KillMode` and confirm the output is
`KillMode=control-group`. With this setting, systemd terminates remaining processes in the service's cgroup,
including detached helpers still in that cgroup, when the service stops. Cancelling a single install does not
trigger this cleanup. This safeguard does not apply on macOS or when the daemon runs outside systemd.

**Account environment.** On paired hosts, `apex-swarmd` now applies only the variables that `SetAccountAPIKey`
saves for that harness in the account's `env.json`. Other entries no longer take effect. The daemon logs ignored
names without their values and leaves the file unchanged. Desktop handling of `env.json` is unchanged.

| Harness | Accepted variables |
|---|---|
| Antigravity (`agy`) | `ANTIGRAVITY_API_KEY`, `GEMINI_API_KEY` (same key) |
| Claude | `ANTHROPIC_API_KEY` |
| Codex | `OPENAI_API_KEY` |
| Grok | `XAI_API_KEY` |
| Vibe | `MISTRAL_API_KEY`, `VIBE_AUTH_MECHANISM` (set to `api_key` so the key takes precedence over a Mistral sign-in) |

If the daemon refuses the file, the account shows a permissions warning. Use a regular file owned by the
daemon user (on Unix, prefer mode `0600`). Avoid links and restrict write access to the file and its parent
directories before retrying.

**Claude account removal.** When the desktop shares the host's harness data, a daemon install
marker blocks sign-in for the affected harness. While `harnesses/bin/.claude-installing` exists, you can still
remove a Claude account on the desktop or a paired host. ApexCode warns that it skipped provider logout.
Sign out with Claude directly. On paired hosts, `harness.account.remove` reports success with
`providerLogoutSkipped: true` in this case. Older daemons omit the flag.

### Events

`/events` streams changes as server-sent events. A client that reads too slowly loses messages: after dropping one, the
daemon sends a `resync` event and closes the stream. A client that reconnects with `Last-Event-ID` also gets `resync`,
because missed events are not replayed. On `resync`, reload the state over `/rpc`.

`host.session.snapshot` returns a capped page: the newest events after `sinceSeq` that fit, with very large fields
shortened. `truncated` says that older events in the range were left out. To page back, pass `beforeSeq` set to the
`seq` of the first event returned.

### Exclusive Attachment Locks

One client at a time holds the attachment lock in `lock.json`. The lease expires after 60 seconds by default
(`--ttl` accepts 10 to 600 seconds). Clients can renew it with heartbeats. The CLI sends no automatic heartbeats.

The lock guards client requests. The host agent and member tools keep working while a client holds it.

- The `lockId` is the holder's proof. Only the acquire and heartbeat responses show it; status, lists, snapshots and
  events name the holder without it.
- While a lease is live, acquiring again needs the same client and its `lockId`, even from the client that holds it.
  `--force` takes over instead, with a new `lockId` and a higher fencing token.
- A change carrying a `lockId` that matches no live lease is refused, even when the swarm is unlocked. A change without
  one is allowed when the swarm is unlocked.
- Release is idempotent: releasing an unlocked or expired lock succeeds, whatever `lockId` it carries.
- A damaged `lock.json` leaves the swarm listed with a `lockError` and no `lock`. Changes are refused, and the swarm
  neither sleeps nor wakes, until `lock --acquire --force` or `lock --release --force` repairs it.

| Command | Effect |
|---|---|
| `apex swarm lock <swarmId>` | Show the holder. |
| `apex swarm lock <swarmId> --acquire` | Claim the lock and print its `lockId`. |
| `apex swarm lock <swarmId> --acquire --lock <lockId>` | Renew your own lease. |
| `apex swarm lock <swarmId> --acquire --force` | Take the lock over. |
| `apex swarm lock <swarmId> --release --lock <lockId>` | Release it; `--force` releases any holder's lock. |

While a lease is live, `request`, `archive`, `conclude`, `sleep` and `wake` need `--lock <lockId>`, with or without a
daemon. They exit 3 when the lock refuses them or the swarm's state does not allow the change, and 1 when what they
name does not exist.

### Sleep and Wake

A live swarm can be `awake`, `sleeping` or `waking`. `apex swarm sleep <swarmId>` marks surviving members as
`stopped` and preserves worktrees, board posts and HITL messages. `apex swarm wake <swarmId>` returns stopped
members to `waiting`, and resumes those the sleep interrupted in a turn or with prompts pending. Killed members stay
killed.

`apex swarm status` and `apex swarm list` show the power state and lock holder. `apex swarm host-info` describes
the host serving the request.

**Auto-sleep** puts an awake swarm to sleep once it has been idle for its timeout. Requests, board posts, member turns,
host session starts, prompts and turns, feature transitions and waking count as activity; reading does not. These block
it whatever the idle time: a working member, a member that is starting or in a turn, a feature that is neither
completed nor failed, and a host session that is starting, in a turn, being configured or waiting for a permission
answer. An attachment lock does not block it.

A swarm inherits the daemon's `--auto-sleep` until it is given its own setting with `swarm.autosleep.set`: a positive
`afterSec` sets its timeout, and `0` turns auto-sleep off for it, whatever the daemon's default.

### Turns and Restarts

A turn that produces no log or usage event for 15 minutes is cancelled. A member never has two turns at once; prompts
that arrive during a turn wait for the next one.

After a daemon restart, a `working` member is `waiting` again, a `waking` swarm is `awake` and a sleeping swarm stays
asleep. The host session resumes when it is next needed (a prompt, a wake or a completion report), unless it was
explicitly put to sleep or stopped.

### Fleet Host Selection and Auto Placement (Phase 2)

- **Deterministic host selection:** `SwarmService.SelectFleetHost` and the read-only `fleet_select_host` MCP tool (same
  top-level/orchestrator visibility as `fleet_telemetry`) rank local and paired hosts from live telemetry and fleet
  preferences for `linux_dev`, `cpu_heavy`, `ram_heavy`, `gpu_cuda`, `general`, and `windows_only` workloads without
  creating swarms or reserving slots.
- **Auto fleet placement:** Passing `hostPolicy: "auto"` (and optional `workloadClass`) to `CreateSwarm`,
  `CreateSwarmOnHost("auto", ...)`, or `swarm_start` routes creation across eligible hosts; omitting `hostPolicy` stays
  strictly local. When a local repository path is supplied, reachable remote hosts are verified in parallel via
  `repo.info` against their configured `DefaultRepoPath` (never sending local paths remotely) and rejected unless they
  share a git root commit. Placement metadata reports remote/local HEAD commits and states that local commits are not
  pushed or bundled automatically.
- **Timeout safety and remote reachability:** Auto-placed remote creations carry a caller-chosen `swarmId`; ambiguous or
  timed-out responses probe `swarm.get(swarmId)` to recover an already-created swarm and never create a duplicate swarm
  locally. Remotely placed swarms remain reachable through `swarm_status`, `swarm_request`, `swarm_post`, `swarm_read`,
  and `swarm_conclude` without injecting local `cwd` on remote requests. Daemon branch-bundle RPCs (`repo.bundle.push` /
  `repo.bundle.fetch` into quarantine refs) remain shell/daemon-internal and are not exposed as MCP tools.

## Per-ACP Usage-Limit Tracking (5h & Weekly)

Shared package `internal/quota` tracks live usage and rate-limit headroom per `(harness, accountId, modelFamily)` across both `apex-swarmd` and the ApexCode TUI while keeping every ACP provider strictly isolated (no cross-provider pooling or automatic cross-provider failover):

- **Per-provider capability tiers:** Each ACP maps capability tiers within its own models only (Claude: `fast` → Haiku, `standard` → Sonnet, `deep` → Opus, `audit`/`security` → Fable; Antigravity: `fast` → Helium Low, `standard` → Helium High, `deep` → Neon High, `audit`/`security` → Carbon; Codex: `fast`/`standard`/`deep` → Codex).
- **Live 5h & weekly probes:** Antigravity (`agy usage --json` 5h/weekly remaining fractions), Claude OAuth (`/api/oauth/usage` via `.credentials.json` or macOS Keychain fallback), Codex OAuth (`$CODEX_HOME/auth.json` 5h/weekly windows), ACP `usage_update` token/cost accumulation, `429` cooldown windows, and optional per-account soft caps.
- **Same-provider selection & TUI visibility:** `SelectForTier` scores eligible accounts/models strictly within one provider by remaining headroom (`0.0`–`1.0`). ApexCode surfaces live 5-hour and weekly limits per ACP in a configurable bottom-right **Usage** box inside the Threads sidebar (`UIPrefs.usageDisplay`) and under **Settings → Models**.

## Sign-Off Self-Reflection Ledger & Improvement Cycles

- Whenever a Worker finishes, a Feature Orchestrator closes a feature, or an operator explicitly concludes/checkpoints a swarm, every signing-off agent writes an extensive structured reflection to `<state>/reflections/` (LF-only Markdown + YAML frontmatter; completely separate from the active work ledger).
- Reflections capture: **Summary**, **Went Right**, **Went Wrong**, **Inconsistencies**, **Tooling Proposals**, and **Evidence**.
- Reflections remain tucked away (`status: pending`) until the operator invokes an **Improvement Cycle** (`/improve` / `improve-cycle` skill + `apex reflect list|show|consume|stats`), which analyzes accumulated reflections across features, audits repo tooling/skills/configs for inconsistencies, implements improvements, and marks processed reflections `consumed`.

## Fleet Telemetry Advisories & Hardware Agent (Phase 3)

- **Deterministic advisories (`internal/swarm/fleet_alerts.go`):** `fleet_telemetry` evaluates local and paired host
  snapshots alongside host preferences to attach a deterministic `advisories` list (busy-vs-idle offload hints,
  CPU-bound GPU-candidate process hints, GPU spill hints, weak-vs-strong CPU hints, and host pressure/reachability).
  Missing readings remain unknown (never zero/idle), and advisories remain strictly advisory-only with no automatic
  routing.
- **ApexCode-only protocol skill (`skills/fleet-hardware-agent/SKILL.md`):** Registered only under `apexcode:` in
  `scripts/workflows.conf`. Runs as a single-instance persistent top-level watcher thread (`role: "fleet-hardware-agent"`)
  on non-blocking `schedule_task` with adaptive cadence, 2-cycle hysteresis on non-critical alerts, per-alert cooldowns,
  and atomic deduplicated alert state persisted under `<stateDir>/fleet_watcher_alerts.json`.
- **One-click Swarm Hosts launch bar:** **Swarm Hosts** exposes a launch bar to start or focus the Fleet Hardware Agent
  thread directly without manual setup.
