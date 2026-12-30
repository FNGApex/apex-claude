import type { InlineToken, ProseLine } from './markdown';
import type { ThreadsState } from './threads';
import type { LedgerItem } from './types';

export interface ThreadLookupEntry {
  id: string;
  title: string;
  harness?: string;
  runState?: string;
}

export type ThreadLookup = Readonly<Record<string, ThreadLookupEntry>>;

export interface LedgerIndexEntry {
  repoPath: string;
  agent: string;
  id: number;
  title: string;
  kind: string;
  status: string;
}

export interface LedgerIndex {
  repoPath: string;
  byAgentAndId: ReadonlyMap<string, LedgerIndexEntry>;
  byId: ReadonlyMap<number, readonly LedgerIndexEntry[]>;
  loadedAt: number;
}

export type RichInlineToken =
  | { kind: 'text'; text: string }
  | { kind: 'code'; text: string }
  | { kind: 'strong'; text: string; children?: RichInlineToken[] }
  | { kind: 'em'; text: string; children?: RichInlineToken[] }
  | { kind: 'del'; text: string; children?: RichInlineToken[] }
  | { kind: 'br' }
  | Extract<InlineToken, { kind: 'link' }>
  | Extract<InlineToken, { kind: 'media' }>
  | { kind: 'ledger_ref'; entry: LedgerIndexEntry; raw: string }
  | { kind: 'thread_ref'; entry: ThreadLookupEntry; raw: string };

export type RichProseLine =
  | { kind: 'blank' }
  | { kind: 'hr' }
  | { kind: 'heading'; level: 1 | 2 | 3 | 4 | 5 | 6; tokens: RichInlineToken[] }
  | { kind: 'quote'; depth?: number; tokens: RichInlineToken[] }
  | {
      kind: 'callout';
      callout: Extract<ProseLine, { kind: 'callout' }>['callout'];
      lines: RichInlineToken[][];
    }
  | { kind: 'bullet'; indent: number; tokens: RichInlineToken[] }
  | { kind: 'ordered'; indent: number; marker: string; tokens: RichInlineToken[] }
  | { kind: 'task'; indent: number; checked: boolean; tokens: RichInlineToken[] }
  | {
      kind: 'table';
      headers: RichInlineToken[][];
      alignments: Extract<ProseLine, { kind: 'table' }>['alignments'];
      rows: RichInlineToken[][][];
    }
  | { kind: 'paragraph'; tokens: RichInlineToken[] };

export interface EnrichOptions {
  ledgerIndex?: LedgerIndex | null;
  threadLookup?: ThreadLookup | null;
  streaming?: boolean;
}

export interface ResolvedA2AThreadDisplay {
  displayName: string;
  rawId?: string;
  threadId?: string;
  tooltip?: string;
  resolved: boolean;
}

const hasOwn = Object.prototype.hasOwnProperty;

const POTENTIAL_LEDGER_REF_RE =
  /#\d|\/\d|\.apex[\\/]+ledger[\\/]+|\b(?:item|task|followup|ledger)\s+#?\d|`\s*\d{3,}\s*`/i;

const LEDGER_FILE_PATH_RE =
  /(?:^|\/)\.apex\/ledger\/([^/\s]+)\/(?:([^/\s]+)\/)?0*(\d+)\.md$/i;

const CODE_AGENT_ID_RE = /^([A-Za-z][A-Za-z0-9_-]*)\/0*(\d{1,5})$/;
const CODE_KEYWORD_ID_RE = /^(?:ledger\s+item|ledger|item|task|followup)\s+#?0*(\d{1,5})$/i;
const CODE_HASH_ID_RE = /^#0*(\d{1,5})$/;
const CODE_BARE_ID_RE = /^(\d{3,5})$/;
const CODE_THREAD_LABEL_RE = /^(?:thread(?:\s+id)?|threadId)\s*:?\s*([A-Za-z0-9_-]+)$/i;
const CODE_THREAD_URI_RE = /^(?:conversation|thread):\/\/([A-Za-z0-9_-]+)$/i;

const PROSE_THREAD_MD_LINK_RE =
  /\[([^\]\r\n]+)\]\((?:conversation|thread):\/\/([A-Za-z0-9_-]+)\)/gi;
const PROSE_THREAD_URI_RE = /(?:conversation|thread):\/\/([A-Za-z0-9_-]+)/gi;
const PROSE_LEDGER_PATH_RE =
  /(?:\.[\\/])?\.apex[\\/]+ledger[\\/]+([^/\s\\()[\]]+)[\\/]+(?:([^/\s\\()[\]]+)[\\/]+)?0*(\d+)\.md/gi;
const PROSE_PAREN_THREAD_ID_RE = /\(\s*threadId\s*:\s*([A-Za-z0-9_-]+)\s*\)/gi;
const PROSE_THREAD_PREFIX_RE = /(?:threadId\s*:\s*|thread\s+)([A-Za-z0-9_-]+)/gi;
const PROSE_AGENT_ID_RE = /([A-Za-z][A-Za-z0-9_-]*)\/0*(\d{1,5})/g;
const PROSE_KEYWORD_ID_RE = /(?:ledger\s+item|ledger|item|task|followup)\s+#?0*(\d{1,5})/gi;
const PROSE_HASH_ID_RE = /#0*(\d{1,5})/g;

const ELIGIBLE_BARE_THREAD_ID_RE = /\d|^thread[-_]/i;

const PLAIN_PAREN_TITLE_RE = /^(\s*)\(([^)\r\n]+)\)/;
const OPEN_PAREN_ONLY_RE = /^\s*\($/;

/**
 * Builds an indexed lookup of ledger items for a single repository across agents.
 */
export function buildLedgerIndex(
  repoPath: string,
  agentLists: readonly { agent: string; items: readonly LedgerItem[] }[],
  loadedAt: number = Date.now(),
): LedgerIndex {
  const byAgentAndId = new Map<string, LedgerIndexEntry>();

  for (const list of agentLists) {
    const agent = list.agent.trim();
    if (!agent) continue;
    const agentKey = agent.toLowerCase();
    for (const item of list.items) {
      if (!Number.isInteger(item.id) || item.id <= 0) continue;
      const entry: LedgerIndexEntry = {
        repoPath,
        agent,
        id: item.id,
        title: item.title,
        kind: item.kind,
        status: item.status,
      };
      byAgentAndId.set(`${agentKey}/${item.id}`, entry);
    }
  }

  const byId = new Map<number, LedgerIndexEntry[]>();
  for (const entry of byAgentAndId.values()) {
    const existing = byId.get(entry.id);
    if (existing) {
      existing.push(entry);
    } else {
      byId.set(entry.id, [entry]);
    }
  }

  return {
    repoPath,
    byAgentAndId,
    byId,
    loadedAt,
  };
}

/**
 * Resolves a ledger entry by explicit agent name and numeric item ID.
 */
export function resolveLedgerByAgentAndId(
  index: LedgerIndex | null | undefined,
  agent: string,
  id: number,
): LedgerIndexEntry | null {
  if (!index || !agent || !Number.isInteger(id) || id <= 0) {
    return null;
  }
  return index.byAgentAndId.get(`${agent.trim().toLowerCase()}/${id}`) ?? null;
}

/**
 * Resolves a ledger entry strictly when exactly one agent has that numeric ID.
 * Returns `null` when zero or multiple agents share the ID (never guesses).
 */
export function resolveLedgerById(
  index: LedgerIndex | null | undefined,
  id: number,
): LedgerIndexEntry | null {
  if (!index || !Number.isInteger(id) || id <= 0) {
    return null;
  }
  const matches = index.byId.get(id);
  return matches && matches.length === 1 ? matches[0] : null;
}

/**
 * Parses a `.apex/ledger/<agent>/<id>.md` (or optional per-ticket `<ticket>/<id>.md`) path.
 */
export function parseLedgerFilePath(
  filePath: string,
): { agent: string; itemId: number } | null {
  if (!filePath) return null;
  const normalized = filePath.trim().replace(/\\/g, '/');
  if (!normalized) return null;

  const match = LEDGER_FILE_PATH_RE.exec(normalized);
  if (!match) return null;

  const agent = match[1];
  const ticket = match[2];
  if (!agent || agent === '.' || agent === '..') return null;
  if (ticket === '.' || ticket === '..') return null;

  const itemId = Number.parseInt(match[3], 10);
  if (!Number.isInteger(itemId) || itemId <= 0) return null;

  return { agent, itemId };
}

/**
 * Fast zero-false-negative pre-check for text that could contain a ledger reference.
 */
export function hasPotentialLedgerRef(text: string): boolean {
  if (!text) return false;
  return POTENTIAL_LEDGER_REF_RE.test(text);
}

/**
 * Builds a flat thread lookup table from `ThreadsState`.
 */
export function buildThreadLookup(threads: ThreadsState): ThreadLookup {
  const lookup: Record<string, ThreadLookupEntry> = {};
  const byId = threads.byId;
  for (const id of Object.keys(byId)) {
    if (!hasOwn.call(byId, id)) continue;
    const rec = byId[id];
    if (!rec) continue;
    const harness = rec.session.harness || rec.info.harness || undefined;
    const runState = rec.session.runState || rec.info.state || undefined;
    lookup[id] = {
      id,
      title: rec.info.title ?? '',
      ...(harness !== undefined ? { harness } : {}),
      ...(runState !== undefined ? { runState } : {}),
    };
  }
  return lookup;
}

/**
 * Memoized selector that preserves the exact previous `ThreadLookup` object reference
 * when thread IDs and each thread's `{ title, harness, runState }` are unchanged.
 */
export function createThreadLookupSelector(): (threads: ThreadsState) => ThreadLookup {
  let prevKeys: string[] = [];
  let prevLookup: ThreadLookup | null = null;

  return (threads: ThreadsState): ThreadLookup => {
    const byId = threads.byId;
    const keys = Object.keys(byId);

    if (prevLookup !== null && keys.length === prevKeys.length) {
      let unchanged = true;
      for (let i = 0; i < keys.length; i++) {
        const id = keys[i];
        if (!hasOwn.call(prevLookup, id)) {
          unchanged = false;
          break;
        }
        const rec = byId[id];
        const prev = prevLookup[id];
        if (!rec) {
          unchanged = false;
          break;
        }
        const title = rec.info.title ?? '';
        const harness = rec.session.harness || rec.info.harness || undefined;
        const runState = rec.session.runState || rec.info.state || undefined;
        if (prev.title !== title || prev.harness !== harness || prev.runState !== runState) {
          unchanged = false;
          break;
        }
      }
      if (unchanged) {
        return prevLookup;
      }
    }

    const next = buildThreadLookup(threads);
    prevKeys = keys;
    prevLookup = next;
    return next;
  };
}

/**
 * Returns the live human-friendly title for a thread chip, falling back to its ID when blank.
 */
export function formatThreadChipTitle(entry: ThreadLookupEntry): string {
  const trimmed = entry.title.trim();
  return trimmed || entry.id;
}

function lookupThread(
  threadLookup: ThreadLookup | null | undefined,
  id: string | undefined,
): ThreadLookupEntry | null {
  if (!threadLookup || !id) return null;
  if (!hasOwn.call(threadLookup, id)) return null;
  return threadLookup[id] ?? null;
}

/**
 * Resolves an A2A sender/recipient label and optional thread ID to its live friendly display name.
 */
export function resolveA2AThreadDisplay(
  label: string,
  threadId: string | undefined,
  threadLookup: ThreadLookup | null | undefined,
): ResolvedA2AThreadDisplay {
  const entry = lookupThread(threadLookup, threadId) ?? lookupThread(threadLookup, label);
  if (!entry) {
    return {
      displayName: label,
      ...(threadId !== undefined ? { rawId: threadId } : {}),
      resolved: false,
    };
  }

  const displayName = formatThreadChipTitle(entry);
  const parts: string[] = [displayName];
  if (entry.id !== displayName) {
    parts.push(entry.id);
  }
  if (entry.harness) {
    parts.push(entry.harness);
  }

  return {
    displayName,
    rawId: entry.id,
    threadId: entry.id,
    tooltip: parts.join(' · '),
    resolved: true,
  };
}

function normalizeTitle(title: string): string {
  return title.trim().replace(/\s+/g, ' ').toLowerCase();
}

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function buildBareThreadIdRegex(threadLookup: ThreadLookup | null | undefined): RegExp | null {
  if (!threadLookup) return null;
  const eligible: string[] = [];
  for (const id of Object.keys(threadLookup)) {
    if (!hasOwn.call(threadLookup, id)) continue;
    if (id && ELIGIBLE_BARE_THREAD_ID_RE.test(id)) {
      eligible.push(id);
    }
  }
  if (eligible.length === 0) return null;
  eligible.sort((a, b) => b.length - a.length);
  return new RegExp(eligible.map(escapeRegExp).join('|'), 'g');
}

function isLedgerBeforeBoundary(text: string, start: number): boolean {
  if (start <= 0) return true;
  return !/[A-Za-z0-9_/:.-]/.test(text[start - 1]);
}

function isHashBeforeBoundary(text: string, start: number): boolean {
  if (start <= 0) return true;
  return !/[A-Za-z0-9_/:&#]/.test(text[start - 1]);
}

function isThreadBeforeBoundary(text: string, start: number): boolean {
  if (start <= 0) return true;
  return !/[A-Za-z0-9_/:.@-]/.test(text[start - 1]);
}

function isStandardAfterBoundary(text: string, end: number): boolean {
  if (end >= text.length) return true;
  const next = text[end];
  if (/[A-Za-z0-9_/:]/.test(next)) return false;
  if (next === '.' && end + 1 < text.length && /[A-Za-z0-9_]/.test(text[end + 1])) {
    return false;
  }
  return true;
}

function isKeywordAfterBoundary(text: string, end: number): boolean {
  if (end >= text.length) return true;
  const next = text[end];
  if (/[A-Za-z0-9_/:]/.test(next)) return false;
  if ((next === '.' || next === '-') && end + 1 < text.length && /[A-Za-z0-9_]/.test(text[end + 1])) {
    return false;
  }
  return true;
}

function isHashAfterBoundary(text: string, end: number): boolean {
  if (end >= text.length) return true;
  const next = text[end];
  if (/[A-Za-z0-9_:-]/.test(next)) return false;
  if (next === '.' && end + 1 < text.length && /[A-Za-z0-9_]/.test(text[end + 1])) {
    return false;
  }
  return true;
}

function isPathBeforeBoundary(text: string, start: number): boolean {
  if (start <= 0) return true;
  return !/[A-Za-z0-9_]/.test(text[start - 1]);
}

function isPathAfterBoundary(text: string, end: number): boolean {
  if (end >= text.length) return true;
  return !/[A-Za-z0-9_]/.test(text[end]);
}

function enrichInlineCode(
  text: string,
  ledgerIndex: LedgerIndex | null | undefined,
  threadLookup: ThreadLookup | null | undefined,
): RichInlineToken {
  const trimmed = text.trim();
  if (!trimmed) {
    return { kind: 'code', text };
  }

  if (ledgerIndex) {
    const agentIdMatch = CODE_AGENT_ID_RE.exec(trimmed);
    if (agentIdMatch) {
      const id = Number.parseInt(agentIdMatch[2], 10);
      const entry = resolveLedgerByAgentAndId(ledgerIndex, agentIdMatch[1], id);
      if (entry) {
        return { kind: 'ledger_ref', entry, raw: text };
      }
    }

    const keywordMatch = CODE_KEYWORD_ID_RE.exec(trimmed);
    if (keywordMatch) {
      const id = Number.parseInt(keywordMatch[1], 10);
      const entry = resolveLedgerById(ledgerIndex, id);
      if (entry) {
        return { kind: 'ledger_ref', entry, raw: text };
      }
    }

    const hashMatch = CODE_HASH_ID_RE.exec(trimmed);
    if (hashMatch) {
      const id = Number.parseInt(hashMatch[1], 10);
      const entry = resolveLedgerById(ledgerIndex, id);
      if (entry) {
        return { kind: 'ledger_ref', entry, raw: text };
      }
    }

    const bareIdMatch = CODE_BARE_ID_RE.exec(trimmed);
    if (bareIdMatch) {
      const id = Number.parseInt(bareIdMatch[1], 10);
      const entry = resolveLedgerById(ledgerIndex, id);
      if (entry) {
        return { kind: 'ledger_ref', entry, raw: text };
      }
    }
  }

  if (threadLookup) {
    const directThread = lookupThread(threadLookup, trimmed);
    if (directThread) {
      return { kind: 'thread_ref', entry: directThread, raw: text };
    }

    const labeledMatch = CODE_THREAD_LABEL_RE.exec(trimmed);
    if (labeledMatch) {
      const entry = lookupThread(threadLookup, labeledMatch[1]);
      if (entry) {
        return { kind: 'thread_ref', entry, raw: text };
      }
    }

    const uriMatch = CODE_THREAD_URI_RE.exec(trimmed);
    if (uriMatch) {
      const entry = lookupThread(threadLookup, uriMatch[1]);
      if (entry) {
        return { kind: 'thread_ref', entry, raw: text };
      }
    }
  }

  return { kind: 'code', text };
}

interface CandidateMatch {
  start: number;
  end: number;
  priority: number;
  closedByDelimiter: boolean;
  token: RichInlineToken;
}

function enrichProseText(
  text: string,
  ledgerIndex: LedgerIndex | null | undefined,
  threadLookup: ThreadLookup | null | undefined,
  bareThreadIdRe: RegExp | null,
  streamingTail: boolean,
): RichInlineToken[] {
  if (!text) return [];

  const checkLedger = Boolean(ledgerIndex && ledgerIndex.byAgentAndId.size > 0 && hasPotentialLedgerRef(text));
  const checkThreads = Boolean(threadLookup && Object.keys(threadLookup).length > 0);
  if (!checkLedger && !checkThreads) {
    return [{ kind: 'text', text }];
  }

  const candidates: CandidateMatch[] = [];

  if (checkThreads) {
    // 1. Markdown [label](conversation://<id>) or [label](thread://<id>)
    PROSE_THREAD_MD_LINK_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = PROSE_THREAD_MD_LINK_RE.exec(text)) !== null) {
      const entry = lookupThread(threadLookup, m[2]);
      if (!entry) continue;
      candidates.push({
        start: m.index,
        end: m.index + m[0].length,
        priority: 1,
        closedByDelimiter: true,
        token: { kind: 'thread_ref', entry, raw: m[0] },
      });
    }

    // 2. Bare conversation://<id> or thread://<id>
    PROSE_THREAD_URI_RE.lastIndex = 0;
    while ((m = PROSE_THREAD_URI_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isThreadBeforeBoundary(text, start) || !isStandardAfterBoundary(text, end)) continue;
      const entry = lookupThread(threadLookup, m[1]);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 2,
        closedByDelimiter: false,
        token: { kind: 'thread_ref', entry, raw: m[0] },
      });
    }
  }

  if (checkLedger) {
    // 3. Bare .apex/ledger/<agent>/<id>.md (with optional <ticket>/)
    PROSE_LEDGER_PATH_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = PROSE_LEDGER_PATH_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isPathBeforeBoundary(text, start) || !isPathAfterBoundary(text, end)) continue;
      const agent = m[1];
      const ticket = m[2];
      if (!agent || agent === '.' || agent === '..' || ticket === '.' || ticket === '..') continue;
      const itemId = Number.parseInt(m[3], 10);
      const entry = resolveLedgerByAgentAndId(ledgerIndex, agent, itemId);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 3,
        closedByDelimiter: true,
        token: { kind: 'ledger_ref', entry, raw: m[0] },
      });
    }
  }

  if (checkThreads) {
    // 4. (threadId: <id>)
    PROSE_PAREN_THREAD_ID_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = PROSE_PAREN_THREAD_ID_RE.exec(text)) !== null) {
      const entry = lookupThread(threadLookup, m[1]);
      if (!entry) continue;
      candidates.push({
        start: m.index,
        end: m.index + m[0].length,
        priority: 4,
        closedByDelimiter: true,
        token: { kind: 'thread_ref', entry, raw: m[0] },
      });
    }

    // 5. threadId: <id> or thread <id>
    PROSE_THREAD_PREFIX_RE.lastIndex = 0;
    while ((m = PROSE_THREAD_PREFIX_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isThreadBeforeBoundary(text, start) || !isStandardAfterBoundary(text, end)) continue;
      const entry = lookupThread(threadLookup, m[1]);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 5,
        closedByDelimiter: false,
        token: { kind: 'thread_ref', entry, raw: m[0] },
      });
    }
  }

  if (checkLedger) {
    // 6. <agent>/<id>
    PROSE_AGENT_ID_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = PROSE_AGENT_ID_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isLedgerBeforeBoundary(text, start) || !isStandardAfterBoundary(text, end)) continue;
      const id = Number.parseInt(m[2], 10);
      const entry = resolveLedgerByAgentAndId(ledgerIndex, m[1], id);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 6,
        closedByDelimiter: false,
        token: { kind: 'ledger_ref', entry, raw: m[0] },
      });
    }

    // 7. (ledger item|ledger|item|task|followup) #?<id>
    PROSE_KEYWORD_ID_RE.lastIndex = 0;
    while ((m = PROSE_KEYWORD_ID_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isLedgerBeforeBoundary(text, start) || !isKeywordAfterBoundary(text, end)) continue;
      const id = Number.parseInt(m[1], 10);
      const entry = resolveLedgerById(ledgerIndex, id);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 7,
        closedByDelimiter: false,
        token: { kind: 'ledger_ref', entry, raw: m[0] },
      });
    }

    // 8. Standalone #<id>
    PROSE_HASH_ID_RE.lastIndex = 0;
    while ((m = PROSE_HASH_ID_RE.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isHashBeforeBoundary(text, start) || !isHashAfterBoundary(text, end)) continue;
      const id = Number.parseInt(m[1], 10);
      const entry = resolveLedgerById(ledgerIndex, id);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 8,
        closedByDelimiter: false,
        token: { kind: 'ledger_ref', entry, raw: m[0] },
      });
    }
  }

  if (checkThreads && bareThreadIdRe) {
    // 9. Bare thread ID (e.g. t8, t12, thread-1)
    bareThreadIdRe.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = bareThreadIdRe.exec(text)) !== null) {
      const start = m.index;
      const end = start + m[0].length;
      if (!isThreadBeforeBoundary(text, start) || !isStandardAfterBoundary(text, end)) continue;
      const entry = lookupThread(threadLookup, m[0]);
      if (!entry) continue;
      candidates.push({
        start,
        end,
        priority: 9,
        closedByDelimiter: false,
        token: { kind: 'thread_ref', entry, raw: m[0] },
      });
    }
  }

  if (candidates.length === 0) {
    return [{ kind: 'text', text }];
  }

  candidates.sort((a, b) => {
    if (a.start !== b.start) return a.start - b.start;
    const lenDiff = b.end - b.start - (a.end - a.start);
    if (lenDiff !== 0) return lenDiff;
    return a.priority - b.priority;
  });

  const out: RichInlineToken[] = [];
  let cursor = 0;

  for (const cand of candidates) {
    if (cand.start < cursor) continue;

    // Defer open-ended matches touching the exact end of a streaming tail.
    if (streamingTail && !cand.closedByDelimiter && cand.end === text.length) {
      break;
    }

    if (cand.start > cursor) {
      out.push({ kind: 'text', text: text.slice(cursor, cand.start) });
    }
    out.push(cand.token);
    cursor = cand.end;
  }

  if (cursor < text.length) {
    out.push({ kind: 'text', text: text.slice(cursor) });
  }

  return out;
}

function deduplicateThreadTitles(tokens: RichInlineToken[]): RichInlineToken[] {
  const out: RichInlineToken[] = [];

  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    out.push(tok);

    if (tok.kind !== 'thread_ref') continue;
    const normTitle = normalizeTitle(tok.entry.title);
    if (!normTitle) continue;

    // Case 1: [thread_ref, text(" (Title) rest")]
    const next = tokens[i + 1];
    if (next && next.kind === 'text') {
      const plainMatch = PLAIN_PAREN_TITLE_RE.exec(next.text);
      if (plainMatch && normalizeTitle(plainMatch[2]) === normTitle) {
        const rest = next.text.slice(plainMatch[0].length);
        if (rest.length > 0) {
          out.push({ kind: 'text', text: rest });
        }
        i += 1;
        continue;
      }

      // Case 2: [thread_ref, text(" ("), code("Title"), text(") rest")]
      const codeTok = tokens[i + 2];
      const closeTok = tokens[i + 3];
      if (
        OPEN_PAREN_ONLY_RE.test(next.text) &&
        codeTok &&
        codeTok.kind === 'code' &&
        normalizeTitle(codeTok.text) === normTitle &&
        closeTok &&
        closeTok.kind === 'text' &&
        closeTok.text.startsWith(')')
      ) {
        const rest = closeTok.text.slice(1);
        if (rest.length > 0) {
          out.push({ kind: 'text', text: rest });
        }
        i += 3;
      }
    }
  }

  return out;
}

function enrichInlineTokensInternal(
  tokens: readonly InlineToken[],
  ledgerIndex: LedgerIndex | null | undefined,
  threadLookup: ThreadLookup | null | undefined,
  bareThreadIdRe: RegExp | null,
  streaming: boolean,
): RichInlineToken[] {
  let lastIdx = tokens.length - 1;
  while (lastIdx >= 0) {
    const tail = tokens[lastIdx];
    if (tail.kind === 'text' && tail.text === '') {
      lastIdx--;
    } else {
      break;
    }
  }

  const enriched: RichInlineToken[] = [];

  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    switch (tok.kind) {
      case 'link': {
        if (!tok.external && tok.file && ledgerIndex) {
          const parsed = parseLedgerFilePath(tok.file.path);
          if (parsed) {
            const entry = resolveLedgerByAgentAndId(ledgerIndex, parsed.agent, parsed.itemId);
            if (entry) {
              enriched.push({
                kind: 'ledger_ref',
                entry,
                raw: tok.label || tok.href,
              });
              break;
            }
          }
        }
        enriched.push(tok);
        break;
      }
      case 'media':
      case 'br':
        enriched.push(tok);
        break;
      case 'strong':
      case 'em':
      case 'del': {
        const children = tok.children ?? [{ kind: 'text' as const, text: tok.text }];
        const nextChildren = enrichInlineTokensInternal(
          children,
          ledgerIndex,
          threadLookup,
          bareThreadIdRe,
          false,
        );
        enriched.push({
          kind: tok.kind,
          text: tok.text,
          children: nextChildren,
        });
        break;
      }
      case 'code':
        enriched.push(enrichInlineCode(tok.text, ledgerIndex, threadLookup));
        break;
      case 'text': {
        const isStreamingTail = streaming && i === lastIdx;
        const parts = enrichProseText(
          tok.text,
          ledgerIndex,
          threadLookup,
          bareThreadIdRe,
          isStreamingTail,
        );
        for (const part of parts) {
          enriched.push(part);
        }
        break;
      }
    }
  }

  return deduplicateThreadTitles(enriched);
}

/**
 * Enriches parsed inline markdown tokens with clickable `ledger_ref` and `thread_ref` tokens.
 * External `http(s)://` links, media tokens, and fenced code blocks are never modified.
 */
export function enrichInlineTokens(
  tokens: readonly InlineToken[],
  opts: EnrichOptions = {},
): RichInlineToken[] {
  const { ledgerIndex, threadLookup, streaming = false } = opts;
  const hasLedger = Boolean(ledgerIndex && ledgerIndex.byAgentAndId.size > 0);
  const hasThreads = Boolean(threadLookup && Object.keys(threadLookup).length > 0);
  if (!hasLedger && !hasThreads) {
    return tokens.slice() as RichInlineToken[];
  }
  const bareThreadIdRe = hasThreads ? buildBareThreadIdRegex(threadLookup) : null;
  return enrichInlineTokensInternal(tokens, ledgerIndex, threadLookup, bareThreadIdRe, streaming);
}

function findLastNonEmptyTokenArray(items: readonly (readonly InlineToken[])[]): number {
  for (let i = items.length - 1; i >= 0; i--) {
    if (items[i].length > 0) {
      return i;
    }
  }
  return -1;
}

/**
 * Enriches parsed prose lines with `ledger_ref` and `thread_ref` tokens.
 * When `opts.streaming` is true, partial-token deferral applies strictly to the last non-blank line
 * (and inside tables/callouts, strictly to the last non-empty cell/line).
 */
export function enrichProseLines(
  lines: readonly ProseLine[],
  opts: EnrichOptions = {},
): RichProseLine[] {
  const { ledgerIndex, threadLookup, streaming = false } = opts;
  const hasLedger = Boolean(ledgerIndex && ledgerIndex.byAgentAndId.size > 0);
  const hasThreads = Boolean(threadLookup && Object.keys(threadLookup).length > 0);
  if (!hasLedger && !hasThreads) {
    return lines.slice() as RichProseLine[];
  }

  const bareThreadIdRe = hasThreads ? buildBareThreadIdRegex(threadLookup) : null;

  let lastLineIdx = -1;
  for (let i = lines.length - 1; i >= 0; i--) {
    if (lines[i].kind !== 'blank') {
      lastLineIdx = i;
      break;
    }
  }

  const enrich = (tokens: readonly InlineToken[], lineStreaming: boolean): RichInlineToken[] =>
    enrichInlineTokensInternal(tokens, ledgerIndex, threadLookup, bareThreadIdRe, lineStreaming);

  return lines.map((line, i): RichProseLine => {
    const lineStreaming = streaming && i === lastLineIdx;

    switch (line.kind) {
      case 'blank':
      case 'hr':
        return line;
      case 'heading':
        return {
          kind: 'heading',
          level: line.level,
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'quote':
        return {
          kind: 'quote',
          ...(line.depth !== undefined ? { depth: line.depth } : {}),
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'bullet':
        return {
          kind: 'bullet',
          indent: line.indent,
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'ordered':
        return {
          kind: 'ordered',
          indent: line.indent,
          marker: line.marker,
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'task':
        return {
          kind: 'task',
          indent: line.indent,
          checked: line.checked,
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'paragraph':
        return {
          kind: 'paragraph',
          tokens: enrich(line.tokens, lineStreaming),
        };
      case 'callout': {
        const lastSubIdx = lineStreaming ? findLastNonEmptyTokenArray(line.lines) : -1;
        return {
          kind: 'callout',
          callout: line.callout,
          lines: line.lines.map((sub, j) => enrich(sub, lineStreaming && j === lastSubIdx)),
        };
      }
      case 'table': {
        let lastHeaderIdx = -1;
        let lastRowIdx = -1;
        let lastColIdx = -1;

        if (lineStreaming) {
          if (line.rows.length > 0) {
            outer: for (let r = line.rows.length - 1; r >= 0; r--) {
              const row = line.rows[r];
              for (let c = row.length - 1; c >= 0; c--) {
                if (row[c].length > 0) {
                  lastRowIdx = r;
                  lastColIdx = c;
                  break outer;
                }
              }
            }
          }
          if (lastRowIdx === -1) {
            lastHeaderIdx = findLastNonEmptyTokenArray(line.headers);
          }
        }

        return {
          kind: 'table',
          alignments: line.alignments,
          headers: line.headers.map((cell, c) =>
            enrich(cell, lineStreaming && lastRowIdx === -1 && c === lastHeaderIdx),
          ),
          rows: line.rows.map((row, r) =>
            row.map((cell, c) => enrich(cell, lineStreaming && r === lastRowIdx && c === lastColIdx)),
          ),
        };
      }
    }
  });
}
