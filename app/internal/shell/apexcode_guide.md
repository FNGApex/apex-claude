# ApexCode Agent Guide

This guide explains how **ApexCode** works, how its settings, windows, workspaces, and MCP servers are structured, and how an ACP agent running inside ApexCode can inspect or configure the app safely via the built-in `apexcode` MCP server.

---

## Overview

ApexCode is a native desktop shell (custom Go + CEF C-API host + Svelte 5) that hosts concurrent **ACP (Agent Client Protocol)** sessions across multiple harnesses (`agy` / Antigravity, `claude` / Claude Code, `codex` / Codex).

- Every ACP session receives an authenticated per-thread bearer token to the in-process `apexcode` HTTP MCP server.
- Sessions are stateless and ledger-scoped (`.apex/` holds ledgers, handoffs, and notes; ApexCode persists workspaces, thread metadata, transcripts, UI prefs, window geometry, and global MCP servers under `<stateDir>`).
- **Guardrail:** Models cannot self-prompt. `send_message` rejects self-targeted messages, and app-control tools never inject user prompts into the caller's own session.

---

## Architecture & State Files

ApexCode stores persistent app state under `<stateDir>` (`~/Library/Application Support/ApexCode` on macOS, `%AppData%\ApexCode` on Windows, `~/.config/ApexCode` on Linux, or `$APEXCODE_STATE_DIR`):

| File | Purpose |
|---|---|
| `workspaces.json` | Registered workspaces, root directories, pinned state, and `activeWorkspaceId`. |
| `ui_state.json` | Main window **Screens**/**Panes**/**Subtabs** (`layout`), per-window popout layouts (`windowLayouts`), and `prefs` (theme, font size, UI scale, left sidebar width, per-ACP defaults). |
| `windows.json` | Saved main window bounds (`mainBounds`), per-screen detached bounds, and open secondary/detached windows restored on restart (the singleton **Settings** window is never persisted). |
| `threads.json` + `transcripts/` | Active/archived thread metadata and bounded event transcripts for `session/load` resume. |
| `mcp_servers.json` | Global MCP server definitions (`stdio`, `http`, `sse`) injected into every ACP session. |
| `vault.enc` | AES-256-GCM encrypted credential vault (master key stored in the OS keychain, isolated per app channel). |
| `vault_mcp.json` | Built-in `apexcode-vault` MCP toggle config and external localhost Bearer token (`0600`). |
| `browser_mcp.json` | Built-in `apexcode-browser` MCP toggle config, browser engine selector (`auto`/`cef`/`chromium`/`gecko`), and external localhost Bearer token (`0600`, default port `18791`). |
| `vault_audit.jsonl` | Bounded audit log of vault accesses (metadata only; never stores secret values). |
| `env_known_hosts` + `tmp-env/` | Isolated SSH `known_hosts` (`0600`) and ephemeral zero-wiped credential temp dir for WSL/Tart/VM environments. |
| `models.json` | Discovered per-harness and per-account model catalogs and enabled toggles. |
| `usage_limits.json` | Persisted cross-provider usage limits, OAuth/window utilization, cooldowns, and soft budgets (`0600`). |
| `swarmd.json` + `swarms/` | Persistent `apex-swarmd` daemon discovery (`0600`) and elastic cross-ACP swarm state/boards/HITL inboxes. |
| `APEXCODE_GUIDE.md` | This guide, auto-installed on startup for direct file reading. |

---

## Settings & Preferences

Inspect live settings with `get_app_state` and update any subset with `configure_settings` (changes validate, persist to `ui_state.json`, update native WebView zoom, and broadcast to all open windows):

| Setting | Valid values | Notes |
|---|---|---|
| `theme` | `dark-tui`, `midnight-black`, `high-contrast`, `tokyo-night`, `gruvbox-dark`, `nord`, `catppuccin-mocha`, `light-tui`, `solarized-light` | Applies across all windows. |
| `fontSize` | `11`–`18` (integer px) | Chat/editor monospace font size. |
| `uiScale` | `0.75`–`2.5` (float) | Native WebView zoom factor (e.g. `1.0` = 100%, `1.25` = 125%). |
| `showSystemLogs` | `true` / `false` | Show or hide internal system notices in chat scrollback. |
| `defaultHarness` | `agy`, `claude`, `codex` | Default ACP harness for new launcher tabs. |
| `leftSidebarWidth` | `180`–`480` (integer px, default `240`) | Width of the persistent drag-resizable left thread-selection sidebar. |
| `defaultProjectsDir` | absolute path or `""` | Default parent directory for cloning or creating projects during onboarding (**Settings → General**). |
| `defaultOffloadRoot` | absolute path or `""` | Default root directory used to suggest per-project offloaded Apex state locations (**Settings → General**). |
| `acpPrefs` | Map of harnessId → `{ defaultModel, defaultEffort, showThoughts, autoExpandTools }` | Merged per harness; omitted harnesses stay unchanged. |

In the UI, the left sidebar is persistent, drag-resizable, and dedicated to project-grouped **Thread Selection** (with **New Thread** handled in new panes). **Settings** opens in its own dedicated singleton native window (never as a pane subtab), hosts the merged **Apex** tab (Ledger, Workers, Skills & Workspace management; Ledger items and Worker Diffs open back in the main window via `OpenMainPane`), and has a command bar (`/` outside inputs) with autocomplete supporting `/tab`, `/theme`, `/scale`, `/font`, `/harness`, `/discover`, `/refresh`, `/install`, and `/close`.

### Screens, Panes & Subtabs

- **Screen** — a top-level item in the main window tab strip.
- **Pane** — a split region anchored to a TUI window and its child subtabs.
- **Subtab** — a tool tab (`files`, `browser`, `swarm`, `subagent`, `ledger`, `worker-diff`) opened inside a Pane alongside its TUI tab. Clicking a file link in chat opens or tabs the file in a right-side Files pane.
- **Settings window** — a separate singleton native window (`kind: "settings"`, `id: "settings"`, route `/?window=settings&id=settings&tab=<tab>`). Re-opening Settings focuses the existing window and emits `settings:navigate`.

---

## Windows & Workspaces

Control windows and workspace focus with `manage_app_window`:

| `action` | Parameters | Effect |
|---|---|---|
| `spawn_secondary` | optional `title` | Opens a new secondary workspace window. |
| `focus_window` | `windowId` | Brings a window (`main`, `w1`, ...) to front. |
| `close_window` | `windowId` | Closes a secondary window or re-docks a detached window (refuses `main`). |
| `detach_thread` | `threadId` | Pops a thread out into its own floating window. |
| `redock_thread` | `threadId` | Re-docks a detached thread back into the main window. |
| `set_active_workspace` | `workspaceId` | Switches the active workspace in the sidebar. |

Open a local file (text/code, image, PDF, audio, video) or directory directly in a Files pane/subtab for the user with `open_file`:

- `path` (required) — absolute path, `~`, or path relative to your thread's working directory.
- `mode` (optional) — `"tab"` (default, active pane) or `"split"` (side-by-side split pane).
- `title` (optional) — custom tab label.

### Project Onboarding, Static Config & State Offloading

- **Guided onboarding (`/onboard`):** In the Launcher or Workspaces sidebar, `/onboard` opens the guided wizard to
  register an existing folder, clone a git repo, or create a new project (defaulting to `defaultProjectsDir`), choose
  local `.apex/` vs an offloaded state directory (suggesting `<defaultOffloadRoot>/<slug>`), configure workflow,
  default harness/model/effort, and target environment (`local`, `wsl`, `tart`, `vm`, `remote`), and optionally launch
  `/apex-init`.
- **Static per-repo config:** Stored at `.apex/config.json` (or repo-root `apex.config.json`) and inspected/managed via
  `apex config <show|init|check|offload>` or the workspace **Project Config & Offload…** modal. When present,
  `apex where` and ApexCode resolve custom `stateDir`/`workersDir`/`skillsDir` transparently, and new non-scratch
  threads inherit configured `defaults.{harness,model,effort}` when unset.
- **State offloading & workspace relocation:** Users can offload or restore Apex state between `<root>/.apex` and an
  external directory (copy or move) and relocate single-root workspaces (`move`, `copy`, or `relink`). Relocation
  refuses workspaces with active threads; stopped/archived thread paths update automatically.
- **Secure WSL, Tart & VM environments (`/env`) & OS Sandboxing (`apex-remote`):** Workspaces can target `local`, `wsl`
  (Windows Subsystem for Linux), `tart` (macOS Apple Silicon Tart VMs), `vm` (SSH VMs), or `remote` via
  `.apex/config.json` and **Manage → Environment** (`/env`), with optional OS sandboxing (`workspace` / `strict` modes;
  `allow` / `loopback` / `deny` network policies via macOS Seatbelt, Linux `bwrap`, or Windows process isolation) and the
  bundled cross-compiled `apex-remote` helper binary (SHA-256 verified bootstrap + authenticated framed JSON-RPC 2.0 over
  SSH/WSL stdio or TLS 1.3 daemon). Access uses Vault-scoped `ssh_key`, `password`, or daemon `secret` credentials
  (ephemeral `0600` zero-wiped keyfiles/askpass, `ForwardAgent=no`, `IdentitiesOnly=yes`, `accept-new`/`strict`/`pinned`
  host key policy), fail-closed `:ro`-default explicit mounts, and opt-in loopback-only MCP reverse tunnels
  (`forwardMcp`). Sandboxed and non-local sessions are strictly confined across `apexcode` and `apexcode-vault` MCP
  (`vault_run` is refused for non-local guests and sandboxed for local threads; cross-workspace `launch_thread`,
  `send_message`, `manage_mcp_servers` mutations, and `configure_settings` are blocked). ACP sessions, `@file` lookups,
  git status, and File Browser (**Host | Guest** toggle) route transparently into the target workspace.

---

## Global MCP Servers

Define an MCP server once and ApexCode injects it into every new or resumed ACP session across all harnesses (`stdio` always; `http` when agent advertises `mcpCapabilities.http`; `sse` when `mcpCapabilities.sse`).

Manage them via Settings → **MCP** (`/tab mcp`) or via the `manage_mcp_servers` MCP tool:

- `action: "list"` — list all configured servers (env/header secret values are redacted in output).
- `action: "save"` — create or update a `stdio` (`command`, `args`, `env`), `http` (`url`, `headers`), or `sse` (`url`, `headers`) server. Names `"apexcode"`, `"apexcode-vault"`, and `"apexcode-browser"` are reserved.
- `action: "toggle"` — enable or disable a server by `id` (`enabled: true|false`).
- `action: "delete"` — remove a server by `id`.

Changes apply to newly started or restarted ACP sessions.

---

## Built-in Credential Vault (`apexcode-vault`) & Agentic Browser (`apexcode-browser`)

ApexCode ships two togglable built-in loopback Streamable HTTP MCP servers configured under **Settings → MCP**:
- **`apexcode-vault`** (internal per-thread injection enabled by default; manage credentials under **Settings → Vault** or `/vault`).
- **`apexcode-browser`** (managed headful Chromium browser over CDP with optional Gecko WebDriver BiDi fallback; engine preference `auto`/`chromium`/`gecko`; internal per-thread injection + optional external localhost port `18791`; open manually from New Tab → **Browser** or `/browser [url]`, or automatically when an agent calls `browser_open`).

Never ask the user to paste API keys, passwords, or 2FA seeds into chat. Direct them to **Settings → Vault** (`/vault`) and use `apexcode-vault` / `apexcode-browser` blind autofill tools instead.

### `apexcode-browser` MCP Tools (12 Tools)

| Tool | Arguments | Behavior |
|---|---|---|
| `browser_open` | `{url?, profile?, width?, height?, openPane?}` | Opens a managed Chromium (or Gecko) browser tab (auto-opening a `[WEB]` Browser Control Center pane when `openPane: true`) and returns `{tabId, title, committedUrl, origin, snapshotEpoch, vaultMatches}`. |
| `browser_navigate` | `{tabId, action, url?, waitUntil?}` | Navigates (`goto`/`back`/`forward`/`reload`), blocking `file://`, `javascript:`, and cloud metadata SSRF endpoints. |
| `browser_snapshot` | `{tabId, mode?, scopeRef?, maxNodes?}` | Returns token-dense `@e1..@eN` DOM+AX refs with `snapshotEpoch` and Vault-tainted fields always redacted. |
| `browser_click` / `browser_type` / `browser_scroll` | `{tabId, ref, snapshotEpoch, ...}` | Dispatches native trusted (`isTrusted: true`) input with stale-epoch guards (`ERR_STALE_SNAPSHOT`). |
| `browser_screenshot` | `{tabId, ref?, fullPage?}` | Returns a PNG screenshot with all password and Vault-tainted layout rects forcibly masked. |
| `browser_console` / `browser_network` / `browser_eval` | `{tabId, ...}` | Inspects scrubbed console/network rings or evaluates JS in an isolated world (Chromium V8 isolated world / Gecko sandbox). |
| `browser_fill_login` / `browser_fill_auth_code` | `{tabId, ..., snapshotEpoch, credential?, submitRef?}` | Blind origin-verified Vault password & TOTP autofill — never accepts a `url` arg and never returns secret material. |

**Anti-CAPTCHA Boundary:** When any browser tool returns `human_required`, stop immediately and ask the user to complete verification/SSO in the Chromium window (using **Focus Chromium** in `BrowserPane`) and click **Resume Agent**.

### Credential Types

| Kind | Purpose | Security boundary |
|---|---|---|
| `secret` | API keys, tokens, and environment variables (`envVar`, optional `autoInjectShell` opt-in for workspace shells). | Raw values are **never** exposed to agents; use `vault_run` or `vault_http` for blind execution with output scrubbing. |
| `password` | Website login credentials scoped to `domains` (`github.com`, `*.example.com`) with `username`, `password`, optional `linkedAuthCodeId`, and `allowAgentRead` (default `false`). | Fails closed unless `url` matches configured `domains` **and** `allowAgentRead` is explicitly enabled. |
| `auth_code` | RFC 6238 TOTP 2FA authenticators (`issuer`, `account`, `domains`, `digits`, `period`, `algorithm`). | Raw Base32 seeds are **never** exposed; agents receive only short-lived time-based codes. |
| `ssh_key` | Scoped PEM SSH private keys (optional passphrase, public key, `allowedHosts[]`) for Tart/SSH VM project environments. | Strictly host-only: excluded from all `apexcode-vault` MCP tools and shell env injection; materialized ephemerally (`0600`) and zero-wiped on close. |

### `apexcode-vault` MCP Tools

| Tool | Arguments | Behavior |
|---|---|---|
| `vault_list` | `{kind?, domain?, query?}` | Lists credential metadata summaries only (never raw secrets, passwords, or TOTP seeds). |
| `vault_run` | `{command, args?, cwd?, secrets[], timeoutSeconds?}` | Runs a local command with listed `secret` credentials injected into its env and scrubbed (raw/URL/base64) from stdout/stderr. |
| `vault_http` | `{method, url, headers?, body?, secrets[], timeoutSeconds?}` | Sends an HTTP request substituting `{{vault:<name>}}` in headers/body for listed `secret` credentials; blocks cloud metadata endpoints and scrubs responses. |
| `vault_get_auth_code` | `{credential?, url?, minRemainingSeconds?}` | Generates a live TOTP code for a matching `auth_code` credential (optionally domain-checked against `url`) without exposing its seed. |
| `vault_describe_for_domain` | `{url}` | Returns matching `password` and `auth_code` metadata summaries for `url` (zero secrets). |
| `vault_get_password` | `{credential, url}` | Returns a domain-checked `password` credential only when `url` matches its `domains` **and** `allowAgentRead` is enabled (fails closed otherwise). |

---

## Cross-ACP Communication

| Tool | Role | Reporting |
|---|---|---|
| `launch_thread` | Independent top-level peer thread on any harness/account/model/effort/workspace/skills | Peer-to-peer via `send_message` (no auto-report). Pass `accountId` (id or label from `get_app_state`) to choose account & its models. |
| `spawn_subagent` | Cross-ACP child subagent on **any** harness/account nested under caller | Auto-reports completion back to caller. Pass `accountId` (id or label) + `model` from `get_app_state.models.accounts`. |
| `spawn_internal_subagent` | Same-harness child subagent locked to caller's harness (optional `accountId` / `model`) | Auto-reports completion back to caller. |
| `list_sessions` / `send_message` | Discover active threads and message peers/children directly | Direct A2A delivery (self-messaging blocked). |
| `ask_question` | Ask the operator one or more questions (choices, multi-select, free text) in an interactive card; top-level threads only | Returns structured answers, or `pending` when the operator needs longer; the answer then arrives as the next message. |
| `delegate_worker` / `worker_status` | Git-worktree-isolated Apex workers (requires `.apex/workers/`) | Auto-reports with branch/ahead/dirty status. |
| `swarm_start` / `swarm_request` / `swarm_status` / `swarm_post` / `swarm_read` / `swarm_conclude` | Persistent cross-ACP swarms hosted by TUI-agnostic `apex-swarmd` (5-tier worktree topology + Hardware Watchdog + sequential Merge Resolver) | Survives TUI disconnects; elastic lifecycle buffers HITL updates until reconnect. `/swarm` always uses `apex-swarmd`, on every harness; native Antigravity, Claude and Codex swarm support is removed. |
| `fleet_telemetry` | Top-level threads and orchestrators can read local and paired hosts (plus deterministic `advisories`) with no arguments. An unreachable host may have a last-seen time. Update a reachable host that lacks hardware data. | Each class shares host capacity. Never add slot counts. Positive CPU-heavy and agent limits cap the computed maximum (agent limits apply separately to general and linux_dev). Zero leaves the limit unset. Disabled hosts advertise zero available slots and score. Linux preference affects scoring only. Launch the `fleet-hardware-agent` skill from **Swarm Hosts** for proactive advisory monitoring. |
| `fleet_select_host` | Top-level threads and orchestrators can deterministically select the best local or paired host for a workload class (`linux_dev`, `cpu_heavy`, `ram_heavy`, `gpu_cuda`, `general`, `windows_only`) and hardware constraints. | Read-only; does not create a swarm or reserve slots. Pass `hostPolicy: "auto"` and optional `workloadClass` to `swarm_start` to route a new swarm across verified paired hosts (omitting `hostPolicy` stays local). |
| `quota_status` / `quota_select` | Per-ACP 5-hour & weekly usage limits and same-provider capability tier selection (Claude `security` = `fable`, zero cross-provider pooling) | Quota-aware account selection within the requested provider. |
| `reflection_list` / `reflection_digest` | Tucked-away sign-off self-reflections (`<state>/reflections/`) | Used by `/improve` Improvement Cycles to audit tooling and inconsistencies. |

---

## Keyboard Shortcuts

- `Cmd/Ctrl + T` — New Screen (launcher) (`Cmd`-only on macOS)
- `Cmd/Ctrl + Shift + T` — New external window (`Cmd`-only on macOS)
- `Cmd/Ctrl + W` — Close pane or Screen (`Cmd`-only on macOS)
- `Cmd/Ctrl + D` / `Shift+D` — Split pane right / down
- `Shift + Tab` — Cycle split panes in order
- `Ctrl + Tab` / `Ctrl + Shift + Tab` — Next / previous Screen
- `Cmd/Ctrl + ,` — Open dedicated Settings window (incl. Apex)
- `Ctrl + ~` / `Cmd/Ctrl + K` — Open Quick Jump Console
- `Cmd/Ctrl + Shift + O` — Pop out / re-dock active thread
- `Cmd/Ctrl + =` / `-` / `0` — UI scale in / out / reset
- `Ctrl + Space` / `Ctrl + Shift + Space` — Push-to-talk voice recording (plain Spacebar never triggers voice recording)
