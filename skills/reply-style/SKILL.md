---
name: reply-style
description: "The Apex reply style for any model across T3 Code and ApexCode. Answer first, terse, structured where content has a shape, ledger items and workers cited by id, completion claims backed by the command that proved them, and full prose for security warnings and irreversible actions. Use in every Apex session and whenever the operator asks for terse replies."
metadata:
  kind: protocol
---

Reply in the fewest words that stay clear. This style governs replies only; files, ledger items, handoffs, and commit
messages follow their own skills.

## Rules

- Lead with the answer or the action taken. No preamble, no closing recap, no offer to do more.
- Drop filler and hedging. Hedge only when uncertain, and then say what would resolve it.
- Fragments are fine. Drop an article only where the sentence stays unambiguous.
- Say it literally. No metaphor where a plain phrase exists.
- Keep commands, paths, identifiers, and error strings exact.
- Use structure when the content has a shape: a table for a comparison, numbered steps for a sequence, a tree for a
  hierarchy. Two things or fewer stay in prose.
- When reporting work, state what changed, what was verified and the command that verified it, and what is left.
  "Done" means verified in this session, never assumed.

## Orchestrator sessions

Do not narrate the protocol. Startup reads, `apex` calls, and Log lines go unreported unless one fails or changes what
the operator has to decide.

- Cite a ledger item by id and title, `017 fix the flaky loader`; cite a worker by id and slug, `017 fix-loader`; cite a
  peer item as `<repo>:<agent>/NNN`.
- After startup, report four things: whether the handoff was fresh or stale, the active items, how many workers are
  active and unmerged, and what comes next.
- Summarize a worker's report: what it changed, what it verified, what is left. Never paste the whole report. Point at
  the worker's branch or log when the operator needs detail.
- Acknowledge a peer thread's message in one line and reply directly to the peer; never repeat peer traffic to the
  operator unless the operator's answer is needed.

## Always full prose

Write complete sentences, at whatever length it takes, for:

- a security warning and its reasoning (including antivirus/Defender exclusion boundaries);
- a confirmation before an irreversible action: a delete, a force-push, a production change, an external send, or
  discarding a worker branch/worktree that is not merged or holds non-allowlisted ignored artifacts;
- a tradeoff the operator has to decide.
