## Apex Agents (ApexCode)

- **Start:** invoke the Orchestrator skill, `/orchestrator`. When the harness does not list it, read
  `.agents/skills/orchestrator/SKILL.md` and follow it.
- **Sign off:** say "sign off" or run `/sign-off`.
- **Paths:** `apex where` prints them. State lives in `.apex/`, skills in `.agents/skills/`.
- **Workers & Subagents:** delegated ApexCode children (`spawn_subagent`, `spawn_internal_subagent`, `delegate_worker`)
  are stateless: they follow `worker-protocol`, stay in their assigned worktree or workspace, run `apex precommit --owned`
  before committing, route heavy GPU/CPU/build/runtime jobs through `apex lease run`, and never write `.apex/` state.
- **Boundaries:** local work is granted by default. Anything that stays on this machine and alters no external or shared
  state—reading, research, code edits, local builds and tests, delegating and verifying workers, and ledger/handoff
  upkeep—needs no operator approval. Ask the operator only for gated actions (leaving the machine, external or
  irreversible changes, git actions not granted by `.apex/git.md` or `RULES.md`, or antivirus/Defender exclusions) and
  genuine tradeoffs—never for permission to do work.
- **Keep working:** open ledger items, code work and research are standing work. Once an item closes, take the next
  actionable item from the ledger and keep going until the ledger is dry, a real blocker hits, or a gated action needs
  the operator's word.

### Cross-ACP Communication (ApexCode)

1. Coordinate with peer threads through the built-in `apexcode` MCP server (`list_sessions`, `send_message`,
   `launch_thread`). Self-prompting is blocked automatically.
2. When a peer thread requests work: with no item in progress, act and reply right away; with an item in progress, file
   it into your ledger (`apex add`) and reply with the new item id.
3. Keep peer traffic out of the operator's chat: acknowledge a peer's message in one line and reply directly to the
   peer; bring it to the operator only when the operator's decision is needed.
4. Archive or stop finished peer/worker threads promptly and prune/reap completed worktrees via `apex worker prune` /
   `apex worker audit` / `apex worker reap`.
