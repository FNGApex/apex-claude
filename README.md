# apex

A deterministic CLI and airtight skill set for running coding agents on a repository across **two** supported multi-ACP
frontend integrations: **T3 Code (`t3`)** and **ApexCode (`apexcode`)**. The `apex` binary owns everything that must be
deterministic (ledger, workers, 6-gate worktree audit/reap, hardware leases, staged Git-index precommit gate, pipeline
doctor/maintenance, warmup-aware benchmarks, and skill index); everything else is plain markdown skills that every ACP
backend loads.

## Two Supported Integrations

No standalone single-harness integrations ship. Every adopted repository chooses one of two airtight multi-ACP frontend
integrations via `/apex-init`:

- **T3 Code (`t3`)** — Multi-ACP orchestration via T3 Code's MCP server (`orchestrator_capabilities`, `delegate_task`
  with `isolation: "worktree"`, `t3_thread_launch`, `t3_thread_send`, `t3_thread_list`, `t3_thread_read`,
  `t3_thread_organize`). Staggers concurrent worktree launches (2–3 max), settles finished top-level threads promptly,
  and feeds live unsettled thread paths/branches into `apex worker audit` / `reap` for Gate 1.
- **ApexCode (`apexcode`)** — Multi-ACP orchestration via ApexCode's built-in MCP broker (`launch_thread`,
  `spawn_subagent`, `spawn_internal_subagent`, `delegate_worker`, `worker_status`, `list_sessions`, `send_message`,
  `open_file`). Supports sparse checkouts (`apex worker spawn --sparse`), native session tracking, and hardware-leased
  heavy commands.

Both integrations share one stateful **Master Orchestrator** (`.apex/` ledger, handoff, live notes), stateless
skill-based workers in isolated worktrees, an independent Builder-Verifier review split before merge, and all pipeline
hardening tools built into `apex`.

The contracts are [docs/design/orchestration.md](docs/design/orchestration.md) (Orchestration workflow & two-integration
primitives), [docs/design/swarm-orchestration.md](docs/design/swarm-orchestration.md) (opt-in persistent cross-ACP Swarm
Mode, Hardware Watchdog, quota-aware tier routing, and sign-off reflections), and
[docs/design/agents.md](docs/design/agents.md) (shared state, ledger, handoff, and git discipline).

## ApexCode Desktop App

ApexCode (`app/`) is a native desktop shell (custom Go + CEF C-API host + Svelte 5 TUI frontend; zero Electron, zero
Wails) for running multiple coding agents side by side over the Agent Client Protocol (ACP):

- **Supported ACP backends, Model Repository & Usage Limits:** Antigravity (`agy`), Claude Code
  (`@anthropic-ai/claude-agent-sdk` with embedded Claude ACP bridge), and Codex (`@agentclientprotocol/codex-acp`),
  managed under **Settings → Models** with user-approved installs, isolated multi-account profiles, per-account live ACP
  model discovery (`models.json` from `availableModels` and `configOptions` with drift tracking), live **Per-ACP Usage
  Limits (5-hour & weekly)** (`usage_limits.json`, `UsageService`, live `agy usage --json`, Claude OAuth + Keychain, and
  Codex OAuth probes, 429 cooldowns, soft budgets, and a configurable bottom-right **Usage** footer in the Threads
  sidebar — keeping each provider strictly isolated with no cross-provider pooling), and per-ACP TUI defaults
  (**Settings → TUI → Per-ACP Settings**).
- **Screen, pane & media UX:** Ghostty-style topbar **Screen** strip (`Cmd+1`–`9`) where each Screen belongs to a single
  parent TUI thread (or Subagent), infinite recursive per-screen **child-window splitting** (`Cmd+D` / `Cmd+Shift+D`
  opening a `WindowPicker` for Swarm, File Browser, repeatable Agentic Browsers, Subagents, Diff, and Ledger, plus
  intra-screen drag-and-drop between panes — keeping all tool windows inherited by one parent TUI with no cross-TUI
  screen splits), phone-conversation chat alignment (outgoing user bubbles right-aligned, incoming assistant/A2A/Swarm
  bubbles left-aligned, capped at 75% width, with top-right timestamps on normal and steer messages plus editable
  mid-turn steers where `ArrowUp` pulls and removes queued/steered prompts before scrolling history, plus guarded
  composer auto-focus when tabbing back into the TUI unless a keybind-swallowing element is selected) with custom **A2A**
  and **Swarm** message bubbles (`MessageBubble.svelte` + `messages.ts`), top-tab bouncing left↔right working lights and
  a top-bar Swarm indicator beside subagents (`Pane.svelte`, `MainShell.svelte`), a single persistent drag-resizable
  left sidebar focused exclusively on project-grouped **Thread Selection**, a dedicated singleton native **Settings**
  window (`Cmd+,`,
  with arrow-key-navigable **General**, **TUI** Basic/Per-ACP, **Apex** [merged Ledger/Workers/Skills + Workspace
  management bridged back to main panes via `OpenMainPane`], **Models**, **Voice**, **Vault**, **MCP**, **Shortcuts &
  /**), 9 built-in themes (including **Midnight Black**
  monochrome UI with color reserved for syntax highlighting, plus Dark TUI, High Contrast, Tokyo Night, Gruvbox Dark,
  Nord, Catppuccin, Light TUI, and Solarized Light), client-side code syntax highlighting, native **chat file links &
  inline media** (clickable `file://` / path / `#L10-L20` links opening in a companion right-side pane, plus inline
  images, audio, video, and PDF previews), `Ctrl+Space` local `whisper.cpp` Push-to-Talk Voice Mode (with runtime
  bundle/helper preflight check before audio capture and a CEF child-launch circuit breaker that prevents runaway helper
  respawn loops if the app bundle is moved or deleted while running),
  built-in **File Browser** subtab (selectable from New Tab or `/files`, or opened by clicking chat links or via the
  built-in `open_file` MCP tool, with a responsive minified hover-unwrap file rail on narrow panes, line-range
  highlighting, and text/code, image, audio, video, and PDF previews), unified **Persistent Cross-ACP Swarm Mode**
  (`apex-swarmd` standalone detached daemon + `SwarmService`, 5-tier worktree topology: HITL Thread → HA Swarm
  Orchestrator → MA Feature Orchestrator combs + sequential per-repo DevOps Merge Resolver + deterministic/on-demand
  Hardware Watchdog + subagent-free Swarm Workers; elastic lifecycle that survives TUI disconnects and buffers HITL
  updates and auto-wakes the parent HITL agent thread via `deliverIncoming`; opt-in per orchestrator via
  `metadata.swarm: true` or `.apex/config.json` `orchestration.mode: "swarm"`) alongside native Google Antigravity
  **`/swarm`** support inside one unified `SwarmPane` (with persisted Swarm menu zoom, **Overview** with Watchdog
  telemetry / Feature Combs / Merge Queue / compact expandable HITL Inbox / Reflections, per-agent **Board** showing
  each message separately, **Members** + transcript viewer, and expanding radial Core-Hub **Graph** with free pan/zoom
  camera, auto-pruning of finished features, and progressive timeline replay), `/swarm [task | --apex
  <task> | board]` and `/improve [filter]` (sign-off self-reflection Improvement Cycles) in `ChatCanvas`, encrypted
  **Credential Vault** under
  **Settings → Vault** (`VaultPane`, `/vault`) with 4
  credential types (`secret` env-var injection with echo scrubbing, domain-checked `password` logins, RFC 6238
  `auth_code` TOTP codes that never expose seeds, and host-only `ssh_key` PEM credentials strictly excluded from MCP)
  exposed over a togglable internal + optional external `apexcode-vault`
  Streamable HTTP MCP server (**Settings → MCP**), secure **WSL, Tart, and SSH VM project environments** (`/env`,
  **Manage → Environment**) with live distro/VM discovery, Vault-backed scoped SSH key & password transport (ephemeral
  `0600` zero-wiped keyfiles/askpass, `ForwardAgent=no`, `IdentitiesOnly=yes`, `accept-new`/`strict`/`pinned` SHA256
  host key verification), fail-closed `:ro`-default explicit mount boundaries, opt-in loopback-only MCP reverse tunnels,
  transparent guest ACP/git/`@file` routing, **Host | Guest** File Browser scope toggle, sidebar/chat status badges,
  Start/Stop/Probe/Attach lifecycle controls, and bundled **OS Sandboxing & Remote Helper (`apex-remote`)** (cross-compiled
  static `darwin/arm64`, `linux/amd64`, `linux/arm64`, `windows/amd64` helper binaries bundled with SHA-256 `checksums.json`,
  macOS Seatbelt SBPL / Linux `bwrap` / Windows process-isolation sandboxes with `workspace`/`strict` & `allow`/`loopback`/`deny`
  network policies, 1-click SHA-256-verified remote bootstrap, authenticated framed JSON-RPC 2.0 over SSH/WSL stdio or TLS 1.3
  daemon, and strict MCP/Vault sandbox isolation), built-in native in-pane Chromium **Agentic Browser** (`BrowserPane`,
  New Tab → **Browser** or `/browser [url]`, real native Chromium embedded directly inside split panes via native macOS
  `NSView` subview hosting / CEF Views + in-process CDP with zero open TCP ports + 1-click native Chromium **DevTools** + Agent/Human
  mode + CAPTCHA/SSO handoff + 1-click blind Vault login/2FA autofill + collapsible DOM Refs/Network/Console, on-demand
  redacted Snapshot, and secret-scrubbed **Diagnostics** error log (`errors.jsonl`) & per-mode **Telemetry**
  (`telemetry.json`) drawer, backed by a pure-Go control plane with **`ChromiumCEFDriver`** plus optional external
  **Chromium CDP** and **Gecko BiDi** fallbacks, 5-layer zero-leak Vault defense, and togglable internal/external 12-tool
  `apexcode-browser` MCP under **Settings → MCP**), `@file`
  prompt autocomplete with ACP embedded resource blocks, full-width left-aligned inline TUI chat composer with red-highlighted `!` shell mode (running in the project's current working directory), mid-turn steer read receipts, 100-command prompt history (`↑`/`↓` + `↑` to edit queued commands), and in-place `/mode`/`/model`/`/effort` picker
  plus agent-advertised slash commands, full GFM Markdown chat rendering (tables, task lists, ordered/nested lists, H1–H6, callout alerts, strikethrough, horizontal rules, rich inline media & file chips), diff-rendering permission prompts, session cost/context telemetry, right-click
  context menus, external & detached windows (`Cmd+Shift+T` / `Cmd+Shift+O`), launcher prompt box with per-account
  provider/model/effort selectors and `/onboard` guided project onboarding wizard (existing/clone/new repos with static
  per-repo config, local vs offloaded state, and workflow/environment defaults), configurable default project and offload
  directories (**Settings → General**), project/state offloading and workspace relocation (move/copy/relink with active
  thread safety), native folder picker + git clone workspaces, persistent per-session projectless threads (hosted under the global ApexCode store), and full
  thread lifecycle controls (stop, compressed 6-month self-pruning archive/restore with full append-only transcript history & on-demand scroll-back rendering, permanent delete, and idle subprocess reaping).
- **macOS (Apple Silicon `darwin/arm64` only):**
  ```sh
  make app-package-darwin           # builds app/bin/ApexCode.app and app/bin/ApexCode-darwin-arm64.dmg
  scripts/install.sh --with-app     # installs apex CLI + ApexCode.app on Apple Silicon
  ```
- **Documentation:** See [IMPLEMENTATION.md](IMPLEMENTATION.md) for backend architecture and roadmap, and
  [docs/apexcode.md](docs/apexcode.md) for desktop shell details.

## Install

Requires Go 1.26+ and `git`.

```sh
git clone git@github.com:FNGApex/apex-claude.git && cd apex-claude
make install                  # builds apex and installs global skills (default: t3)
make install-t3               # T3 Code multi-ACP integration
make install-apexcode         # ApexCode multi-ACP integration
make install-both             # both T3 Code and ApexCode
make uninstall
```

On Windows without `make` (PowerShell 5.1 or 7+): `pwsh -NoProfile -File scripts/install.ps1 -Integration t3 -Yes`. On
Linux and macOS without `make`: `scripts/install.sh --integration t3 --yes`.

Key flags: `--integration` (`t3|apexcode|both`, alias `--harness`), `--prefix`, `--config-dir`, `--custom` /
`--interactive`, `--yes`, `--check`, `--bin` (`-Integration`, `-Prefix`, etc. in PowerShell; pass `--help` / `-Help` for
the full list).

Both T3 Code and ApexCode host ACP backends (shared `.agents`, Claude, Codex, Gemini/Antigravity), so every install
writes the four global skills (`state-protocol`, `apex-init`, `pr-review`, `reply-style`) into all four ACP user skill
roots (`~/.agents/skills`, `~/.claude/skills`, `~/.codex/skills`, `~/.gemini/config/skills`). The installer never
overwrites or deletes unmarked user skills. `apex` must be on `PATH`. Restart your frontend after installing.

Then adopt Apex in a repository by running `/apex-init` and specifying `t3` or `apexcode`. `/apex-init` installs the
airtight per-repo protocol pack (`orchestrator-protocol`, `worker-protocol`, `sign-off`, `git-discipline`) and five
starter skills (`implement`, `review`, `research`, `debug`, `draft`) into `.agents/skills/`, populates `.apex/tiers.md`
via live model discovery, writes `.apex/config.json` with integration defaults, and offers safe Git/build settings.
Re-running `/apex-init` detects template or `tiers.md` drift and refreshes drifted files cleanly.

## Repository Layout

```text
<repo>/
  AGENTS.md                     entry point framing every session
  CLAUDE.md                     thin @AGENTS.md framing bridge for Claude ACP sessions
  .apex/
    config.json                 static per-repo config (workflow: t3|apexcode, worktrees, leases, checks, doctor, env)
    LIVE.md                     shared notes: facts true for everyone in this repo
    git.md                      commit, push, and worker merge conventions
    tiers.md                    capability tiers, Dev/Review role models, and effort/quota guardrails
    ledger/orchestrator/        NNN.md items (never deleted), handoff.md, concurrent marker
    orchestrator/               private to the checkout (git-ignored): LIVE.md, RULES.md, skills/*.md
    workers/                    git-ignored: <id>.json manifests and optional <id>/ worktrees
  .agents/skills/
    orchestrator/SKILL.md       Orchestrator role card
    orchestrator-protocol/      airtight per-repo protocol pack (t3 OR apexcode, never mixed)
    worker-protocol/
    sign-off/
    git-discipline/
    implement/, review/, research/, debug/, draft/
```

Host-wide machine settings (optional) live in `<UserConfigDir>/apex/machine.json` (`scratchDir`, `scratchEnv`, default
hardware lease pools), and runtime lease locks live in a non-roaming host directory (`%LOCALAPPDATA%\apex\leases` on
Windows, `$XDG_STATE_HOME/apex/leases` on Linux).

## The `apex` CLI

All repo-scoped verbs resolve paths via `apex where` and pass `--no-optional-locks` on read-only git probes so 10–30+
concurrent workers never contend on `.git` index locks. Most verbs accept `--json`.

### Ledger

Every ledger verb takes `--agent <name>` (`--agent orchestrator` in Orchestration repos). Ledger body mutations always
enforce LF line endings on Windows.

| Verb | Does |
|---|---|
| `add <task\|followup> <title>` | files a new open item, prints its path |
| `list [--status s,s\|all] [--kind k]` | lists items; default status `in-progress,open` |
| `show <id> [--json]` | prints an item's frontmatter and body safely |
| `start <id>` | open to in-progress |
| `log <id> <line>` | appends one LF-safe entry under `## Log` |
| `set <id> --section <goal\|approach\|outcome> <text>` | replaces a body section safely with LF line endings |
| `close <id> <reason>` | to closed |
| `reopen <id>` | in-progress or closed to open |
| `retitle <id> <title>` | replaces an item's title, any status |
| `ledger fix-eol` | repairs CRLF bytes in ledger markdown files to LF |
| `where [--agent <a>] [--json]` | prints where the repo's Apex state lives |

### Workers & 6-Gate Worktree Hygiene

| Verb | Does |
|---|---|
| `worker spawn <slug> [--base b] [--skill a,b] [--item ref] [--sparse <profile>]` | creates `apex/<id>-<slug>` worktree; `--sparse` uses `--no-checkout` + `sparse-checkout set --no-cone --stdin` before checkout |
| `worker adopt <worktree-or-branch> [--slug s] [--base b] [--skill a,b] [--item ref]` | registers a frontend-created worktree or branch (supports `domain/name` skills) |
| `worker list [--state s,s\|all]` | bounded-parallel live git status (`worktree`, `ahead`, `behind`, `dirty`) |
| `worker status <id>` | manifest and live git status for one worker |
| `worker merge <id> [--message m]` | `--no-ff` merge into `base` (exits `5` on conflict) |
| `worker remove <id> [--force] [--purge]` | checks both dirty tracked/untracked files AND non-allowlisted git-ignored artifacts before removal |
| `worker prune` | removes clean `merged` workers and prunes stale worktree refs |
| `worker audit [--active-threads-file f] [--active-branch b] [--active-path p] [--stale-hours 72] [--full-sizes] [--json]` | fail-closed 6-gate audit across all git worktrees + empty orphan dirs (works even without `.apex/workers/`) |
| `worker reap [--apply] [--remove-empty-orphans] [--fetch] [--active-threads-file f] [--active-branch b] [--active-path p] [--stale-hours 72] [--json]` | dry-run by default; `--apply` safely removes only worktrees passing all 6 gates (never `--force`/`rm -rf`, preserves branches) + verified-empty orphan dirs |

### Hardware Resource Leases (`apex lease`)

Cross-process self-healing hardware lease manager with FIFO waiter queues, tiered polling, adaptive TTL-extending
heartbeats, OS JobObject/process-group tree termination (`--max-runtime`), capacity checks before GPU VRAM probes,
fail-closed state locking, and optional dual-drive scratch environment injection (`scratchDir` / `scratchEnv`):

| Verb | Does |
|---|---|
| `lease run --pool <p> --owner <o> [--ttl s] [--wait s] [--max-runtime s] [--enforce-max-runtime] [--priority idle\|low\|below_normal\|normal] -- <cmd...>` | runs a heavy GPU/build/editor/server command under a named pool lease |
| `lease status [--json]` | lists active leases, FIFO waiters, pool limits, and pause state |
| `lease reap [--json]` | cleans dead holder/waiter PIDs (using `pid_start_time` anti-PID-reuse checks) and stale temp files |
| `lease set-limit --pool <p> --max <n> [--min-free-vram mb]` | dynamically adjusts runtime pool limits in `lease-overrides.json` |
| `lease pause --pool <p> [--reason msg]` / `lease resume --pool <p>` | pauses or resumes new lease grants without killing running jobs |
| `lease set-priority --level <idle\|low\|below_normal\|normal>` | overrides default process priority for new leased jobs |

### Precommit, Doctor, Maintenance & Benchmarks

| Verb | Does |
|---|---|
| `precommit [--owned <prefix\|glob>...] [--allow-protected] [--run-checks] [--merge-gate] [--json]` | reads staged blobs directly from the Git index (unborn-HEAD safe): blocks introduced CR bytes, enforces `--owned` scope + protected paths, and computes path-scoped check routing |
| `doctor [--json]` | checks loose objects, `gc.auto`, pack count, MIDX, commit-graph, `0 B` garbage refs (capturing git stderr), disk headroom, worktree sprawl, active leases, and Tier-3 anti-patterns (Windows `core.fsmonitor=true`, auto-GC, partial clone, WindowsApps Python stub) |
| `repo maintain [--dry-run\|--apply] [--json]` | quiet-window `multi-pack-index write --verify`, `commit-graph write --reachable`, and conditional repack; refuses if active workers or active leases exist |
| `bench [--warmup 1] [--runs 3] [--json] -- <cmd...>` | discards cold warmup run(s), measures child `user+kernel` CPU vs wall time, and flags Defender/I/O contention (`wait_ratio > 2.0x`) |

### Skills, Config, Environment, Swarms, Quota & Reflections

| Verb | Does |
|---|---|
| `skill list \| search \| show \| check` | progressive discovery (`domain/name` supported) and frontmatter validation (`metadata.swarm` on `kind: orchestrator`) |
| `config show \| init \| check \| offload` | static per-repo config (`.apex/config.json`) validation and state offloading |
| `env status \| check \| map` | project environment (`local`, `wsl`, `tart`, `vm`, `remote`) inspection and path mapping |
| `swarm status \| list \| board \| features \| merges \| watchdog \| hitl \| start \| request \| conclude` | inspect and control persistent `apex-swarmd` swarms, Hardware Watchdog telemetry, feature combs, sequential merge queues, and buffered HITL updates |
| `quota status \| select \| set-limit \| clear-cooldown` | inspect per-ACP 5-hour/weekly usage limits, test same-provider tier/account selection, and manage soft limits/cooldowns |
| `reflect write \| list \| show \| stats \| digest \| consume` | manage tucked-away sign-off self-reflections under `<state>/reflections/` and generate Improvement Cycle digests |

### Exit Codes

| Code | Means |
|---|---|
| 0 | ok |
| 1 | not found / check failed |
| 2 | environment |
| 3 | illegal transition / active blocker |
| 4 | corrupt state (ledger, config, manifest, or skill frontmatter) |
| 5 | merge conflict (`apex worker merge`) |
| 64 | usage |
| 124 | runtime limit exceeded (`apex lease run --enforce-max-runtime`) |

## Skills

Global skills installed into all four ACP user skill roots:

| Skill | Scope | Use |
|---|---|---|
| `state-protocol` | global | shared `.apex/` ledger, LF-safe mutation verbs, handoff, and notes rules |
| `reply-style` | global | terse, answer-first replies backed by verification commands |
| `apex-init` | global | adopts or refreshes a repo for `t3` or `apexcode`, discovers models for `tiers.md`, offers safe Git/build defaults |
| `pr-review` | global | `/pr-review <pr> [general\|lean\|security\|mega]`: parallel reviewer/judge/auditor PR review |

Per-repo skills installed into `<repo>/.agents/skills/` by `/apex-init` (airtight to either `t3` or `apexcode`):

| Skill | Use |
|---|---|
| `orchestrator-protocol` | startup, item loop, staggered delegation, Builder-Verifier review, hardware leasing, validation discipline |
| `worker-protocol` | stateless worktree execution, `apex precommit`, `apex lease run`, `apex bench`, and reporting |
| `git-discipline` | Conventional Commits, staged index hygiene, worktree cleanup, and `git.md` rules |
| `sign-off` | log/notes/handoff upkeep, thread settlement, 6-gate worktree audit/reap, `apex doctor` check, unpushed summary |
| `implement`, `review`, `research`, `debug`, `draft` | starter worker skills |

## Capability Tiers and Quota Guardrails

Skills name a capability tier or workflow role, never a model. `.apex/tiers.md` maps each one to concrete provider,
model, and effort/reasoning settings (explicitly passed on every delegate call — never omitting `model` to inherit
`deep`).

| Role / Tier | Effort | For |
|---|---|---|
| **Dev Model** | `medium`–`high` | scoped implementation, fixes, refactors |
| **Review Model** | `medium` (always) | independent read-only diff review; sharp signal without scope creep |
| `fast` | `low`–`medium` | search, lookups, formatting, mechanical edits |
| `standard` | `medium`–`high` | everyday implementation, research, debugging |
| `deep` | `medium`–`high` | architecture, planning, judging, hard debugging |
| `audit` | `medium` | independent second opinion on settled work |
| `security` | `medium`–`high` | security review (no silent fallback) |
