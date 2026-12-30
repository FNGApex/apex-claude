# Requesting a temporary secret

Use `request_secret` when a program accepts a secret file. Supply a short `label` and
explain the purpose in `prompt`. Keep secret values out of both fields. The only
delivery mode is `file`, the default. On approval the tool returns only the path.

Pass the path directly to the intended program. Never read, print or copy the
contents. Do not bypass restrictions or expose the secret in model context.

The file expires 15 minutes from creation, or earlier on session end or app
shutdown. `timeoutSec` limits how long the tool waits for approval. It does
not extend the file's lifetime.

Files use mode `0600` on POSIX and protected permissions on Windows. Codex
Windows sandbox commands running as separate sandbox accounts cannot read
these files. Commands running as the operator may still have access.

If access is denied, ask the operator to perform the step. Where policy and
available tools allow, use a separately configured named vault credential with
`vault_run` (local threads only) or `vault_http`.

`request_secret` never saves to the vault or forwards the file to vault tools.
Omit the obsolete `saveToVault` argument. The prompt collects neither consent
to store the value nor the required credential details, including a unique
name, kind, and a valid environment variable name for a secret or allowed
domains for a password.
