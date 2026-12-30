# Windows privacy for managed harness accounts

ApexCode restricts access to the accounts it manages under `harnesses/accounts`, the temporary login homes under `harnesses/sign-ins`, and the rollback copies under `harnesses/sign-in-backups`. It leaves installed programs under `harnesses/bin` and the user's own homes such as `~/.codex` and `~/.claude` alone.

On Windows, the harness manager repairs existing directories and files at startup, including unregistered accounts, nested provider data and old backups. A protected DACL blocks inherited permissions and grants full control to the launching user, SYSTEM and Administrators. Directory entries also supply private defaults to new children. ApexCode protects the destination before sign-in and its own temporary files before writing credentials. [Codex's Windows auth writer](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/login/src/auth/storage_file_windows.rs) uses the parent defaults for a first login but copies the existing DACL on replacement. That is why the repair covers each existing `auth.json` individually.

The repair refuses redirects such as junctions and symlinks, skips unsafe files and continues with siblings. A fixed warning means some entries may still be exposed. An existing login remains available subject to the normal host trust checks. New credential writes fail if ApexCode cannot secure their destination. POSIX account directories and credentials retain their existing creation modes of 0700 and 0600.

## Checking saved account settings

Before changing permissions, ApexCode checks the owner and write permissions on the accounts directory, each harness and account directory, and each account’s `env.json`. If another account could change those settings or ApexCode cannot verify access, it logs one warning after the accounts repair. Read and execute access alone does not trigger it. Review your saved settings. If anything looks wrong, re-enter your API key or sign in again.

Repair fixes permissions only. It cannot tell whether anyone changed the contents earlier. The host trust check sees only the new permissions after repair, so a warning about a removed write grant appears once. ApexCode keeps no access history. A failed check or a new grant can trigger another warning at a later startup.

## Private state files

On Windows, ApexCode and `apex-swarmd` repair permissions on nine existing files at startup. Each protected file grants full control only to the launching user, SYSTEM and Administrators. The state directory and installed programs keep their existing permissions. New writes use private temporary files before replacing the originals. Startup also restricts recognized older temporary files and leaves them in place because another process may still be using them.

| Files | Purpose |
| --- | --- |
| `swarm_hosts.json`, `swarmd.json`, `swarmd.token` | Paired hosts, local daemon discovery and the persistent LAN pairing token |
| `vault.enc`, `vault.key.dpapi` | Encrypted vault and its Windows-protected key |
| `vault_mcp.json`, `browser_mcp.json`, `mcp_servers.json` | Vault and browser MCP settings and global MCP servers |
| `canary-hooks.json` | Canary hook connection details |

A repair warning means some files may still be exposed. Readable regular files remain usable. Windows rejects redirects such as symlinks and junctions. If daemon discovery is unreadable or invalid, automatic startup stops and local swarm commands cannot fall back to writing the store. A sandbox denied access to discovery cannot use it to reach the daemon. Updating the desktop and daemon separately preserves the pairing and discovery formats.

### Recovering unreadable settings

If ApexCode cannot read a saved settings file at startup, it disables the affected MCP feature and leaves the file untouched. Trying to change those settings or rotate a token shows which feature is affected.

| Setting | Saved file |
| --- | --- |
| Browser MCP | `browser_mcp.json` |
| Vault MCP | `vault_mcp.json` |
| Global MCP servers | `mcp_servers.json` |

Close ApexCode and keep a private backup of the affected file. Repair the file or move it aside, then restart ApexCode. If you move it aside, you may need to reconfigure that feature. Leave `vault.enc` and `vault.key.dpapi` together and in place. Losing the key can make the vault inaccessible.

Moving the paired host registry or LAN token aside can require pairing again.

## Built-in browser and temporary SSH credentials

On Windows, ApexCode repairs permissions on `cef-cache` and its existing contents at startup. A permission error leaves the existing cache in use with a warning. If the cache or its `workspace-profile` is a link or junction, ApexCode leaves the link and target alone. Browser sign-ins start fresh in `cef-cache-private`, which persists between runs. If that folder cannot be secured, ApexCode tries a private temporary cache and removes it on normal exit where possible. If that also fails, workspace tabs use incognito mode and CEF chooses its own root.

ApexCode also protects `tmp-env` and its contents. Each SSH session uses a private directory for its key, password and askpass helper. Cleanup tries to overwrite and remove those files when released. Startup and shutdown sweeps keep directories whose process is alive or cannot be checked. They clean up after confirmed exits and allow older versions’ unlabelled directories 24 hours before cleanup.

## Codex tools

Codex manages its own `.sandbox`, `.sandbox-bin` and `.sandbox-secrets` trees directly inside a managed Codex home. ApexCode leaves those permissions alone. See [Codex sandbox provisioning](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/windows-sandbox-rs/src/setup_provisioning.rs).

If the local `CodexSandboxUsers` group exists, ApexCode grants it read and execute access on two real directory trees in managed Codex accounts. It grants no write access and adds no group entry to the account directory, `tmp`, `config.toml` or credentials.

- `skills` contains [skill packages](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/ext/skills/src/tools/read.rs), including synced files and scripts. **Everything inside is readable by the sandbox. Never put secrets in skills.**
- `tmp/arg0-windows` contains [generated command aliases](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/arg0/src/lib.rs) for `apply_patch` and their empty lifecycle lock files. Reserve it for those files.

ApexCode prepares these directories before launching a session. It never creates the group. Creating or recreating the group after preparation can leave the grant absent or tied to an old SID until the next session preparation or startup repair. A running sandbox may need a fresh session.

### Global skill sync

For managed Codex accounts on Windows, ApexCode skips the entire skill if its source contains a symlink, junction, other reparse point or hard-linked file. This prevents copying private files into a sandbox-readable directory. Other harnesses and macOS and Linux retain support for linked source files. All harnesses refuse linked destination directories and linked sync markers. A warning reports the number of skipped skills and the reason without including paths.

Startup and session preparation keep previous Codex mirrors private until sync can rebuild them. Sync publishes only complete copies. It retires stale copies, including those whose sources have disappeared or become unsafe, only from real directories with a regular, single-link `.apexcode-synced` marker. Unmarked account skills remain user overrides. A busy or inaccessible entry can prevent removal or permission repair.

## Which commands can still read private files?

[Codex ACP 2.17.0](https://github.com/agentclientprotocol/codex-acp/blob/v2.17.0/src/CodexJsonRpcConnection.ts) starts the Codex server as the launching user. It can read login, configuration, rules and session data. ApexCode does not force a Windows sandbox backend. This table describes the [Codex 0.179.0 sources](https://github.com/openai/codex/tree/rust-v0.179.0/codex-rs/windows-sandbox-rs/src). Installed versions and policy may differ.

| Command mode | Identity | Protection from this DACL |
| --- | --- | --- |
| Elevated Windows sandbox | Dedicated CodexSandboxOffline or CodexSandboxOnline account | Yes, while the permissions remain intact |
| Unelevated Windows sandbox | Launching user with a write-restricted token | No. The user retains read access. |
| Full access | Launching user | No. The user has full control. |
| [MXC](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/mxc-sandbox/README.md) | Launching user in a process container | No independent DACL barrier. Access depends on container policy. |

A protected DACL stops inheritance. An authorized process can still change it directly. [Codex setup refresh](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/windows-sandbox-rs/src/setup.rs) can grant access again to selected roots, including a working directory, temporary directory or explicit permission grant. Keep private paths and their aliases out of those selections. Startup repair cannot prevent later grants. A protected file can resist an ancestor grant while new files inherit the changed defaults.

Changing permissions cannot revoke already-open handles. ApexCode leaves ownership unchanged, so an unexpected owner may be able to restore access even after repair.
