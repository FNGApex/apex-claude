# apex-claude

## Apex Agents

- **Start:** invoke the Orchestrator skill, `/orchestrator`, or `/main` in this repo. Run `apex startup --agent <name>`
  first and read only the paths it returns.
- **Sign off:** say "sign off" or run `/sign-off`.
- **Paths:** `apex where` prints them. State lives in `.apex/`, skills in `.agents/skills/`.
- **Workers:** a session spawned by `apex worker spawn` (or `delegate_worker`) is a stateless worker: it follows
  `worker-protocol`, stays in its worktree and never writes `.apex/` state.
- **Boundaries:** local work is granted by default. Anything that stays on this machine and alters no external or shared
  state—reading, research, code edits, local builds and tests, spawning and verifying workers, and ledger/handoff
  upkeep—needs no operator approval. Ask the operator only for gated actions (leaving the machine, external or
  irreversible changes, or git actions not granted by `.apex/git.md` or `RULES.md`) and genuine tradeoffs—never for
  permission to do work.
- **Keep working:** open ledger items, code work and research are standing work. Once an item closes, take the next
  actionable item from the ledger and keep going until the ledger is dry, a real blocker hits, or a gated action needs
  the operator's word.
