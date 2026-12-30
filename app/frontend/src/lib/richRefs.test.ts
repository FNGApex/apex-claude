import { afterEach, describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import {
  LEDGER_INDEX_NEGATIVE_TTL_MS,
  LEDGER_INDEX_TTL_MS,
  clearLedgerIndexCache,
  ensureLedgerIndex,
  getCachedLedgerIndex,
  invalidateLedgerIndexForEvent,
  normalizeLedgerRepoKey,
  subscribeLedgerIndex,
} from './ledgerIndex';
import { parseInlineTokens, parseMessageSegments, parseProseLines } from './markdown';
import {
  buildLedgerIndex,
  buildThreadLookup,
  createThreadLookupSelector,
  enrichInlineTokens,
  enrichProseLines,
  formatThreadChipTitle,
  hasPotentialLedgerRef,
  parseLedgerFilePath,
  resolveA2AThreadDisplay,
  resolveLedgerByAgentAndId,
  resolveLedgerById,
  type LedgerIndex,
  type RichInlineToken,
  type ThreadLookup,
} from './richRefs';
import { createInitialSessionState } from './stream';
import { createInitialThreadsState, type ThreadRecord, type ThreadsState } from './threads';
import type { ApexRepoOverview, LedgerItemList, ThreadInfo } from './types';

function makeIndex(repoPath = '/repo'): LedgerIndex {
  return buildLedgerIndex(
    repoPath,
    [
      {
        agent: 'main',
        items: [
          { id: 1, title: 'Bootstrap repo', kind: 'task', status: 'closed', created: '2026-01-01' },
          { id: 10, title: 'Short ID task', kind: 'task', status: 'open', created: '2026-01-02' },
          { id: 17, title: 'Fix flaky loader', kind: 'task', status: 'in-progress', created: '2026-01-03' },
          { id: 92, title: 'Add telemetry', kind: 'followup', status: 'open', created: '2026-01-04' },
          { id: 103, title: 'Remote harness install', kind: 'task', status: 'in-progress', created: '2026-01-05' },
          { id: 110, title: 'Rich chat chips', kind: 'task', status: 'open', created: '2026-01-06' },
        ],
      },
      {
        agent: 'orchestrator',
        items: [
          { id: 17, title: 'Orchestrator item 17', kind: 'task', status: 'open', created: '2026-01-03' },
          { id: 103, title: 'Orchestrator duplicate 103', kind: 'task', status: 'closed', created: '2026-01-05' },
          { id: 205, title: 'Unique orchestrator task', kind: 'task', status: 'open', created: '2026-01-07' },
        ],
      },
    ],
    1_000,
  );
}

function makeThreadLookup(): ThreadLookup {
  return {
    t1: { id: 't1', title: 'Alpha thread', harness: 'codex', runState: 'idle' },
    t8: {
      id: 't8',
      title: 'Backup and setup Windows workstation',
      harness: 'claude',
      runState: 'running',
    },
    t12: { id: 't12', title: 'Release verification', harness: 'agy', runState: 'idle' },
    'thread-blank': { id: 'thread-blank', title: '   ', harness: 'agy', runState: 'stopped' },
    'thread-ops': { id: 'thread-ops', title: 'Ops desk', harness: 'codex', runState: 'idle' },
  };
}

function makeThreadRecord(overrides: Partial<ThreadInfo> & { threadId: string }): ThreadRecord {
  const info: ThreadInfo = {
    title: overrides.title ?? overrides.threadId,
    workspaceId: 'ws-1',
    harness: overrides.harness ?? 'agy',
    cwd: '/repo',
    branch: 'main',
    state: overrides.state ?? 'idle',
    sessionId: `sess-${overrides.threadId}`,
    model: 'default',
    error: '',
    createdAt: '2026-01-01T00:00:00Z',
    ...overrides,
  };
  return {
    info,
    session: {
      ...createInitialSessionState(),
      sessionId: info.sessionId,
      runState: info.state,
      harness: info.harness,
      model: info.model,
      cwd: info.cwd,
      branch: info.branch,
    },
    hydrated: true,
    seenInRoster: true,
    bufferedEvents: [],
    unread: false,
    unreadA2A: false,
    unreadA2ACount: 0,
  };
}

function makeOverview(
  root: string,
  agents: string[],
  opts?: { hasApex?: boolean; erroredAgents?: string[] },
): ApexRepoOverview {
  const errored = new Set(opts?.erroredAgents ?? []);
  return {
    root,
    name: root.split(/[\\/]/).pop() || 'repo',
    isGit: true,
    branch: 'main',
    hasApex: opts?.hasApex ?? true,
    layout: 'flat',
    statePath: `${root}/.apex`,
    workersEnabled: true,
    agents: agents.map((agent) => ({
      agent,
      layout: 'flat',
      dir: `${root}/.apex/ledger/${agent}`,
      perTicket: false,
      concurrent: false,
      ticket: '',
      counts: { open: 1, inProgress: 0, closed: 0 },
      ...(errored.has(agent) ? { error: 'boom' } : {}),
    })),
    gitPolicy: {
      path: `${root}/.apex/git.md`,
      exists: true,
      rows: [],
      workerMerge: 'on-request',
      conventional: true,
      markdown: '',
    },
    tiers: {
      path: `${root}/.apex/tiers.md`,
      exists: true,
      tables: [],
      knownTiers: [],
      markdown: '',
    },
  };
}

function makeList(root: string, agent: string, ids: number[]): LedgerItemList {
  return {
    root,
    agent,
    dir: `${root}/.apex/ledger/${agent}`,
    ticket: '',
    items: ids.map((id) => ({
      id,
      title: `${agent} task ${id}`,
      kind: 'task',
      status: 'open',
      created: '2026-01-01',
    })),
    counts: { open: ids.length, inProgress: 0, closed: 0 },
  };
}

function enrich(text: string, opts?: { ledgerIndex?: LedgerIndex | null; threadLookup?: ThreadLookup | null; streaming?: boolean }): RichInlineToken[] {
  return enrichInlineTokens(parseInlineTokens(text), opts);
}

describe('parseLedgerFilePath', () => {
  it('parses Windows, POSIX, relative, zero-padded, and per-ticket ledger paths', () => {
    expect(parseLedgerFilePath('C:\\repo\\.apex\\ledger\\main\\103.md')).toEqual({
      agent: 'main',
      itemId: 103,
    });
    expect(parseLedgerFilePath('C:/repo/.apex/ledger/main/103.md')).toEqual({
      agent: 'main',
      itemId: 103,
    });
    expect(parseLedgerFilePath('/home/u/repo/.apex/ledger/main/103.md')).toEqual({
      agent: 'main',
      itemId: 103,
    });
    expect(parseLedgerFilePath('.apex/ledger/main/103.md')).toEqual({
      agent: 'main',
      itemId: 103,
    });
    expect(parseLedgerFilePath('./.apex/ledger/main/017.md')).toEqual({
      agent: 'main',
      itemId: 17,
    });
    expect(parseLedgerFilePath('/repo/.apex/ledger/orchestrator/feat-42/009.md')).toEqual({
      agent: 'orchestrator',
      itemId: 9,
    });
  });

  it('rejects non-positive IDs, traversal segments, extra depth, and non-markdown files', () => {
    expect(parseLedgerFilePath('.apex/ledger/main/0.md')).toBeNull();
    expect(parseLedgerFilePath('.apex/ledger/main/000.md')).toBeNull();
    expect(parseLedgerFilePath('.apex/ledger/../103.md')).toBeNull();
    expect(parseLedgerFilePath('.apex/ledger/main/../103.md')).toBeNull();
    expect(parseLedgerFilePath('.apex/ledger/main/a/b/103.md')).toBeNull();
    expect(parseLedgerFilePath('.apex/ledger/main/103.txt')).toBeNull();
    expect(parseLedgerFilePath('')).toBeNull();
  });
});

describe('buildLedgerIndex & resolvers', () => {
  it('indexes by agent/id case-insensitively and enforces strict uniqueness in resolveLedgerById', () => {
    const idx = makeIndex();

    expect(resolveLedgerByAgentAndId(idx, 'MAIN', 103)?.title).toBe('Remote harness install');
    expect(resolveLedgerByAgentAndId(idx, 'orchestrator', 103)?.title).toBe(
      'Orchestrator duplicate 103',
    );
    expect(resolveLedgerByAgentAndId(idx, 'main', 999)).toBeNull();

    // Unique numeric IDs resolve cleanly.
    expect(resolveLedgerById(idx, 110)?.title).toBe('Rich chat chips');
    expect(resolveLedgerById(idx, 205)?.agent).toBe('orchestrator');

    // Ambiguous numeric IDs NEVER guess.
    expect(resolveLedgerById(idx, 103)).toBeNull();
    expect(resolveLedgerById(idx, 17)).toBeNull();

    // Missing or invalid IDs return null.
    expect(resolveLedgerById(idx, 999)).toBeNull();
    expect(resolveLedgerById(idx, 0)).toBeNull();
    expect(resolveLedgerById(null, 110)).toBeNull();
  });

  it('deduplicates repeated agent+id input so it does not falsely appear ambiguous', () => {
    const idx = buildLedgerIndex('/repo', [
      {
        agent: 'main',
        items: [{ id: 50, title: 'First', kind: 'task', status: 'open', created: '2026-01-01' }],
      },
      {
        agent: 'Main',
        items: [{ id: 50, title: 'Updated', kind: 'task', status: 'closed', created: '2026-01-01' }],
      },
    ]);
    expect(resolveLedgerById(idx, 50)?.title).toBe('Updated');
  });
});

describe('hasPotentialLedgerRef', () => {
  it('matches every ledger reference syntax without false negatives', () => {
    expect(hasPotentialLedgerRef('#103')).toBe(true);
    expect(hasPotentialLedgerRef('main/103')).toBe(true);
    expect(hasPotentialLedgerRef('.apex/ledger/main/103.md')).toBe(true);
    expect(hasPotentialLedgerRef('item 103')).toBe(true);
    expect(hasPotentialLedgerRef('task #17')).toBe(true);
    expect(hasPotentialLedgerRef('followup 92')).toBe(true);
    expect(hasPotentialLedgerRef('ledger 110')).toBe(true);
    expect(hasPotentialLedgerRef('ledger item 110')).toBe(true);
    expect(hasPotentialLedgerRef('check `092` please')).toBe(true);
    expect(hasPotentialLedgerRef('plain prose without any numbers')).toBe(false);
    expect(hasPotentialLedgerRef('')).toBe(false);
  });
});

describe('enrichInlineTokens — ledger references', () => {
  const ledgerIndex = makeIndex();

  it('replaces Windows, POSIX, relative, and titled ledger file links with ONE ledger_ref chip', () => {
    const cases = [
      {
        md: '[103.md](file:///C:/repo/.apex/ledger/main/103.md)',
        agent: 'main',
        id: 103,
        raw: '103.md',
      },
      {
        md: '[110.md](file:///home/u/repo/.apex/ledger/main/110.md)',
        agent: 'main',
        id: 110,
        raw: '110.md',
      },
      {
        md: '[item](.apex/ledger/orchestrator/205.md)',
        agent: 'orchestrator',
        id: 205,
        raw: 'item',
      },
      {
        md: '[017 fix loader](file:///C:/repo/.apex/ledger/main/017.md)',
        agent: 'main',
        id: 17,
        raw: '017 fix loader',
      },
    ];

    for (const tc of cases) {
      const tokens = enrich(tc.md, { ledgerIndex });
      expect(tokens).toHaveLength(1);
      expect(tokens[0]).toMatchObject({
        kind: 'ledger_ref',
        raw: tc.raw,
        entry: { agent: tc.agent, id: tc.id },
      });
    }
  });

  it('keeps non-existent ledger file links as plain file links', () => {
    const tokens = enrich('[999.md](file:///C:/repo/.apex/ledger/main/999.md)', { ledgerIndex });
    expect(tokens).toHaveLength(1);
    expect(tokens[0].kind).toBe('link');
  });

  it('matches explicit prose and inline-code ledger references', () => {
    const proseCases = [
      ['main/103', 'main', 103],
      ['orchestrator/017', 'orchestrator', 17],
      ['item 110', 'main', 110],
      ['item #110', 'main', 110],
      ['task 110', 'main', 110],
      ['followup 92', 'main', 92],
      ['ledger 110', 'main', 110],
      ['ledger item 110', 'main', 110],
      ['#110', 'main', 110],
      ['`110`', 'main', 110],
      ['`092`', 'main', 92],
      ['`#110`', 'main', 110],
      ['`main/103`', 'main', 103],
      ['`item 110`', 'main', 110],
      ['`ledger item 92`', 'main', 92],
      ['.apex/ledger/main/103.md', 'main', 103],
    ] as const;

    for (const [input, agent, id] of proseCases) {
      const tokens = enrich(input, { ledgerIndex });
      expect(tokens, `input: ${input}`).toHaveLength(1);
      expect(tokens[0], `input: ${input}`).toMatchObject({
        kind: 'ledger_ref',
        entry: { agent, id },
      });
    }
  });

  it('allows sentence-ending period after agent/id and #id', () => {
    const tokens = enrich('Fixed main/103. Also closed #110.', { ledgerIndex });
    expect(tokens.filter((t) => t.kind === 'ledger_ref')).toHaveLength(2);
    expect(tokens[1]).toMatchObject({ kind: 'ledger_ref', entry: { agent: 'main', id: 103 } });
    expect(tokens[3]).toMatchObject({ kind: 'ledger_ref', entry: { agent: 'main', id: 110 } });
  });

  it('never guesses ambiguous IDs shared across multiple agents', () => {
    const tokens = enrich('See main/103, orchestrator/103, #103, item 103, and `103`.', {
      ledgerIndex,
    });
    const refs = tokens.filter((t) => t.kind === 'ledger_ref');
    expect(refs).toHaveLength(2);
    expect(refs[0]).toMatchObject({ entry: { agent: 'main', id: 103 } });
    expect(refs[1]).toMatchObject({ entry: { agent: 'orchestrator', id: 103 } });
    expect(tokens.some((t) => t.kind === 'code' && t.text === '103')).toBe(true);
    expect(tokens.some((t) => t.kind === 'text' && t.text.includes('#103, item 103'))).toBe(true);
  });

  it('leaves non-existent IDs untouched', () => {
    const tokens = enrich('Check main/999, item 999, #999, and `999`.', { ledgerIndex });
    expect(tokens.some((t) => t.kind === 'ledger_ref')).toBe(false);
    expect(tokens.some((t) => t.kind === 'code' && t.text === '999')).toBe(true);
  });

  it('enriches tokens inside strong, em, and del formatting', () => {
    const tokens = enrich('**#110** *main/103* ~~task 92~~', { ledgerIndex });
    expect(tokens[0]).toMatchObject({
      kind: 'strong',
      children: [{ kind: 'ledger_ref', entry: { agent: 'main', id: 110 } }],
    });
    expect(tokens[2]).toMatchObject({
      kind: 'em',
      children: [{ kind: 'ledger_ref', entry: { agent: 'main', id: 103 } }],
    });
    expect(tokens[4]).toMatchObject({
      kind: 'del',
      children: [{ kind: 'ledger_ref', entry: { agent: 'main', id: 92 } }],
    });
  });

  it('produces zero false positives on ports, HTTP codes, durations, short code numbers, URLs, and paths', () => {
    const inputs = [
      'HTTP 404 and 500 on port 8080',
      'Status `404` and exit code `1`',
      'Jump to :103 or file.ts:103',
      'Took 100ms and #103ms',
      'Bare 103 and 110 in prose stay plain',
      'Check main/103.md and main/103.5 and main/103:5 and a/main/103',
      'Issue #110-draft or #110:2 or ##110 or &#110;',
      'https://github.com/a/b/issues/110 and https://example.com/#110',
      '`const t8 = 1` and `localhost:8080` and `100ms`',
    ];

    const threadLookup = makeThreadLookup();
    for (const input of inputs) {
      const tokens = enrich(input, { ledgerIndex, threadLookup });
      expect(
        tokens.some((t) => t.kind === 'ledger_ref' || t.kind === 'thread_ref'),
        `false positive in: ${input}`,
      ).toBe(false);
    }
  });

  it('never enriches fenced code blocks in full message parsing pipeline', () => {
    const message = [
      'Before main/103.',
      '```ts',
      '// main/103 #110 t8 item 92',
      'const ref = "threadId: t8";',
      '```',
      'After #110.',
    ].join('\n');

    const segments = parseMessageSegments(message);
    expect(segments).toHaveLength(3);
    expect(segments[1]).toMatchObject({
      kind: 'code',
      lang: 'ts',
      code: '// main/103 #110 t8 item 92\nconst ref = "threadId: t8";',
    });

    const beforeLines = enrichProseLines(parseProseLines(segments[0].kind === 'text' ? segments[0].text : ''), {
      ledgerIndex,
      threadLookup: makeThreadLookup(),
    });
    expect(beforeLines[0].kind === 'paragraph' && beforeLines[0].tokens.some((t) => t.kind === 'ledger_ref')).toBe(
      true,
    );

    const afterLines = enrichProseLines(parseProseLines(segments[2].kind === 'text' ? segments[2].text : ''), {
      ledgerIndex,
      threadLookup: makeThreadLookup(),
    });
    expect(afterLines[0].kind === 'paragraph' && afterLines[0].tokens.some((t) => t.kind === 'ledger_ref')).toBe(
      true,
    );
  });
});

describe('enrichInlineTokens — thread references & deduplication', () => {
  const threadLookup = makeThreadLookup();

  it('matches known thread IDs across prose, inline code, prefixes, and URIs', () => {
    const cases = [
      ['t8', 't8'],
      ['t12', 't12'],
      ['thread t8', 't8'],
      ['threadId: t8', 't8'],
      ['(threadId: t8)', 't8'],
      ['`t8`', 't8'],
      ['`threadId: t8`', 't8'],
      ['`thread://t12`', 't12'],
      ['[Old](conversation://t8)', 't8'],
      ['thread://t12', 't12'],
      ['conversation://t8', 't8'],
      ['thread-ops', 'thread-ops'],
    ] as const;

    for (const [input, expectedId] of cases) {
      const tokens = enrich(input, { threadLookup });
      expect(tokens, `input: ${input}`).toHaveLength(1);
      expect(tokens[0], `input: ${input}`).toMatchObject({
        kind: 'thread_ref',
        entry: { id: expectedId },
      });
    }
  });

  it('ignores unknown thread IDs and falls back to ID for blank titles', () => {
    expect(enrich('t999 and thread t999 and thread://t999', { threadLookup }).some((t) => t.kind === 'thread_ref')).toBe(
      false,
    );
    expect(formatThreadChipTitle(threadLookup['thread-blank'])).toBe('thread-blank');
    expect(formatThreadChipTitle(threadLookup.t8)).toBe('Backup and setup Windows workstation');
  });

  it('deduplicates matching plain and backticked parenthetical titles while preserving unrelated parens', () => {
    const backticked = enrich('`t8` (`Backup and setup Windows workstation`) is ready', {
      threadLookup,
    });
    expect(backticked).toEqual([
      { kind: 'thread_ref', entry: threadLookup.t8, raw: 't8' },
      { kind: 'text', text: ' is ready' },
    ]);

    const plain = enrich('t8 (  backup   and setup windows workstation )', { threadLookup });
    expect(plain).toEqual([{ kind: 'thread_ref', entry: threadLookup.t8, raw: 't8' }]);

    const unrelated = enrich('t8 (see logs) is ready', { threadLookup });
    expect(unrelated).toEqual([
      { kind: 'thread_ref', entry: threadLookup.t8, raw: 't8' },
      { kind: 'text', text: ' (see logs) is ready' },
    ]);
  });
});

describe('streaming partial-token guard', () => {
  const ledgerIndex = buildLedgerIndex(
    '/repo',
    [
      {
        agent: 'main',
        items: [
          { id: 10, title: 'Short ID task', kind: 'task', status: 'open', created: '2026-01-02' },
          { id: 103, title: 'Remote harness install', kind: 'task', status: 'in-progress', created: '2026-01-05' },
        ],
      },
    ],
    1_000,
  );
  const threadLookup = makeThreadLookup();

  it('defers open-ended #10 and t1 at EOF while streaming, then resolves when completed or closed', () => {
    const partialHash = enrich('Working on #10', { ledgerIndex, streaming: true });
    expect(partialHash.some((t) => t.kind === 'ledger_ref')).toBe(false);

    const completeHash = enrich('Working on #103 ', { ledgerIndex, streaming: true });
    expect(completeHash.some((t) => t.kind === 'ledger_ref' && t.entry.id === 103)).toBe(true);

    const finalizedHash = enrich('Working on #10', { ledgerIndex, streaming: false });
    expect(finalizedHash.some((t) => t.kind === 'ledger_ref' && t.entry.id === 10)).toBe(true);

    const partialThread = enrich('Ping t1', { threadLookup, streaming: true });
    expect(partialThread.some((t) => t.kind === 'thread_ref')).toBe(false);

    const completeThread = enrich('Ping t12 ', { threadLookup, streaming: true });
    expect(completeThread.some((t) => t.kind === 'thread_ref' && t.entry.id === 't12')).toBe(true);

    const finalizedThread = enrich('Ping t1', { threadLookup, streaming: false });
    expect(finalizedThread.some((t) => t.kind === 'thread_ref' && t.entry.id === 't1')).toBe(true);
  });

  it('still resolves delimiter-closed references while streaming', () => {
    const mdLink = enrich('[Old](conversation://t8)', { threadLookup, streaming: true });
    expect(mdLink).toHaveLength(1);
    expect(mdLink[0].kind).toBe('thread_ref');

    const parenId = enrich('See (threadId: t8)', { threadLookup, streaming: true });
    expect(parenId.some((t) => t.kind === 'thread_ref' && t.entry.id === 't8')).toBe(true);

    const codeRef = enrich('See `#10`', { ledgerIndex, streaming: true });
    expect(codeRef.some((t) => t.kind === 'ledger_ref' && t.entry.id === 10)).toBe(true);
  });

  it('applies streaming guard only to the last non-blank line, callout line, and table cell', () => {
    const lines = parseProseLines('First #10\n\nSecond #10\n\n');
    const enriched = enrichProseLines(lines, { ledgerIndex, streaming: true });
    expect(enriched[0].kind === 'paragraph' && enriched[0].tokens.some((t) => t.kind === 'ledger_ref')).toBe(
      true,
    );
    expect(enriched[2].kind === 'paragraph' && enriched[2].tokens.some((t) => t.kind === 'ledger_ref')).toBe(
      false,
    );

    const tableLines = parseProseLines('| A | B |\n| --- | --- |\n| #10 | #10 |');
    const enrichedTable = enrichProseLines(tableLines, { ledgerIndex, streaming: true });
    expect(enrichedTable[0].kind).toBe('table');
    if (enrichedTable[0].kind === 'table') {
      expect(enrichedTable[0].rows[0][0].some((t) => t.kind === 'ledger_ref')).toBe(true);
      expect(enrichedTable[0].rows[0][1].some((t) => t.kind === 'ledger_ref')).toBe(false);
    }

    const calloutLines = parseProseLines('> [!NOTE]\n> First #10\n> Second #10');
    const enrichedCallout = enrichProseLines(calloutLines, { ledgerIndex, streaming: true });
    expect(enrichedCallout[0].kind).toBe('callout');
    if (enrichedCallout[0].kind === 'callout') {
      expect(enrichedCallout[0].lines[0].some((t) => t.kind === 'ledger_ref')).toBe(true);
      expect(enrichedCallout[0].lines[1].some((t) => t.kind === 'ledger_ref')).toBe(false);
    }
  });
});

describe('createThreadLookupSelector & resolveA2AThreadDisplay', () => {
  it('memoizes across streaming chunk updates and updates immediately on rename/state/add/remove', () => {
    const selector = createThreadLookupSelector();
    let state: ThreadsState = {
      ...createInitialThreadsState(),
      order: ['t8'],
      byId: {
        t8: makeThreadRecord({ threadId: 't8', title: 'Initial Title', harness: 'claude', state: 'running' }),
      },
    };

    const lookup1 = selector(state);
    expect(lookup1.t8.title).toBe('Initial Title');

    // Mutate session.blocks during streaming without changing title/harness/runState.
    state = {
      ...state,
      byId: {
        t8: {
          ...state.byId.t8,
          session: {
            ...state.byId.t8.session,
            blocks: [
              { id: 'b1', kind: 'assistant', text: 'streaming chunk...' },
            ],
          },
        },
      },
    };
    const lookup2 = selector(state);
    expect(lookup2).toBe(lookup1);

    // Rename thread -> fresh object with updated friendly title.
    state = {
      ...state,
      byId: {
        t8: {
          ...state.byId.t8,
          info: { ...state.byId.t8.info, title: 'Renamed Thread' },
        },
      },
    };
    const lookup3 = selector(state);
    expect(lookup3).not.toBe(lookup1);
    expect(lookup3.t8.title).toBe('Renamed Thread');

    // Re-enriching reflects the new title immediately.
    const tokens = enrich('t8 (Renamed Thread) done', { threadLookup: lookup3 });
    expect(tokens).toEqual([
      { kind: 'thread_ref', entry: lookup3.t8, raw: 't8' },
      { kind: 'text', text: ' done' },
    ]);

    // Direct buildThreadLookup matches selector output.
    expect(buildThreadLookup(state)).toEqual(lookup3);

    // Adding a thread invalidates cache.
    state = {
      ...state,
      order: ['t8', 't12'],
      byId: {
        ...state.byId,
        t12: makeThreadRecord({ threadId: 't12', title: 'Second', harness: 'codex', state: 'idle' }),
      },
    };
    const lookup4 = selector(state);
    expect(lookup4).not.toBe(lookup3);
    expect(lookup4.t12.title).toBe('Second');
  });

  it('resolves A2A sender/recipient display names and falls back cleanly for unknown IDs', () => {
    const threadLookup = makeThreadLookup();

    const byId = resolveA2AThreadDisplay('Old Alias', 't8', threadLookup);
    expect(byId).toEqual({
      displayName: 'Backup and setup Windows workstation',
      rawId: 't8',
      threadId: 't8',
      tooltip: 'Backup and setup Windows workstation · t8 · claude',
      resolved: true,
    });

    const byLabel = resolveA2AThreadDisplay('t12', undefined, threadLookup);
    expect(byLabel.resolved).toBe(true);
    expect(byLabel.displayName).toBe('Release verification');
    expect(byLabel.threadId).toBe('t12');

    const unknown = resolveA2AThreadDisplay('External Agent', 't999', threadLookup);
    expect(unknown).toEqual({
      displayName: 'External Agent',
      rawId: 't999',
      resolved: false,
    });
  });
});

describe('ledgerIndex cache', () => {
  afterEach(() => {
    clearLedgerIndexCache();
    vi.restoreAllMocks();
  });

  it('normalizes Windows and POSIX repo paths consistently', () => {
    expect(normalizeLedgerRepoKey('C:\\Users\\Dev\\Repo\\')).toBe('c:/Users/Dev/Repo');
    expect(normalizeLedgerRepoKey('C:\\')).toBe('c:/');
    expect(normalizeLedgerRepoKey('  /home/u/repo///  ')).toBe('/home/u/repo');
    expect(normalizeLedgerRepoKey('/')).toBe('/');
    expect(normalizeLedgerRepoKey('   ')).toBe('');
  });

  it('deduplicates concurrent calls, serves TTL hits, and refetches after expiry', async () => {
    const getRepoOverview = vi.fn(async () => makeOverview('/repo-a', ['main']));
    const listLedgerItems = vi.fn(async () => makeList('/repo-a', 'main', [103]));
    const client = { getRepoOverview, listLedgerItems } as unknown as BackendClient;

    const [a, b] = await Promise.all([
      ensureLedgerIndex(client, '/repo-a', { now: 1_000 }),
      ensureLedgerIndex(client, '/repo-a/', { now: 1_000 }),
    ]);

    expect(a).toBe(b);
    expect(getRepoOverview).toHaveBeenCalledTimes(1);
    expect(listLedgerItems).toHaveBeenCalledTimes(1);
    expect(getCachedLedgerIndex('/repo-a', 1_000 + LEDGER_INDEX_TTL_MS - 1)).toBe(a);

    // Within TTL -> no refetch.
    const c = await ensureLedgerIndex(client, '/repo-a', { now: 1_000 + LEDGER_INDEX_TTL_MS - 1 });
    expect(c).toBe(a);
    expect(getRepoOverview).toHaveBeenCalledTimes(1);

    // After TTL -> refetch.
    expect(getCachedLedgerIndex('/repo-a', 1_000 + LEDGER_INDEX_TTL_MS)).toBeNull();
    await ensureLedgerIndex(client, '/repo-a', { now: 1_000 + LEDGER_INDEX_TTL_MS });
    expect(getRepoOverview).toHaveBeenCalledTimes(2);
  });

  it('fails quietly and negative-caches missing .apex repos and failed fetches', async () => {
    const noApexClient = {
      getRepoOverview: vi.fn(async () => makeOverview('/no-apex', [], { hasApex: false })),
      listLedgerItems: vi.fn(),
    } as unknown as BackendClient;

    const r1 = await ensureLedgerIndex(noApexClient, '/no-apex', { now: 1_000 });
    expect(r1).toBeNull();
    const r2 = await ensureLedgerIndex(noApexClient, '/no-apex', {
      now: 1_000 + LEDGER_INDEX_NEGATIVE_TTL_MS - 1,
    });
    expect(r2).toBeNull();
    expect(noApexClient.getRepoOverview).toHaveBeenCalledTimes(1);

    const errClient = {
      getRepoOverview: vi.fn(async () => {
        throw new Error('network down');
      }),
      listLedgerItems: vi.fn(),
    } as unknown as BackendClient;

    expect(await ensureLedgerIndex(errClient, '/broken', { now: 2_000 })).toBeNull();
    expect(
      await ensureLedgerIndex(errClient, '/broken', {
        now: 2_000 + LEDGER_INDEX_NEGATIVE_TTL_MS - 1,
      }),
    ).toBeNull();
    expect(errClient.getRepoOverview).toHaveBeenCalledTimes(1);

    // Client missing methods returns null quietly.
    expect(await ensureLedgerIndex({} as BackendClient, '/x')).toBeNull();
  });

  it('isolates multiple repos and builds partial indexes when one agent fails', async () => {
    const client = {
      getRepoOverview: vi.fn(async (repo: string) => {
        if (repo === '/repo-1') return makeOverview('/repo-1', ['main', 'ops']);
        return makeOverview('/repo-2', ['main']);
      }),
      listLedgerItems: vi.fn(async (repo: string, agent: string) => {
        if (repo === '/repo-1' && agent === 'ops') throw new Error('ops unreadable');
        return makeList(repo, agent, repo === '/repo-1' ? [101] : [202]);
      }),
    } as unknown as BackendClient;

    const idx1 = await ensureLedgerIndex(client, '/repo-1', { now: 1_000 });
    const idx2 = await ensureLedgerIndex(client, '/repo-2', { now: 1_000 });

    expect(resolveLedgerById(idx1, 101)?.title).toBe('main task 101');
    expect(resolveLedgerById(idx1, 202)).toBeNull();
    expect(resolveLedgerById(idx2, 202)?.title).toBe('main task 202');
    expect(resolveLedgerById(idx2, 101)).toBeNull();
  });

  it('invalidates matching repos and canonical-root worktree aliases on apex:changed and refreshes subscribers', async () => {
    let version = 1;
    const client = {
      getRepoOverview: vi.fn(async () => makeOverview('/repo', ['main'])),
      listLedgerItems: vi.fn(async () => makeList('/repo', 'main', [version === 1 ? 10 : 20])),
    } as unknown as BackendClient;

    const seen: (LedgerIndex | null)[] = [];
    const unsub = subscribeLedgerIndex('/repo/worktrees/w1', (idx) => {
      seen.push(idx);
    });

    const initial = await ensureLedgerIndex(client, '/repo/worktrees/w1', { now: 1_000 });
    expect(resolveLedgerById(initial, 10)).not.toBeNull();

    // Unrelated scope is ignored.
    invalidateLedgerIndexForEvent({ repoPath: '/repo', scope: 'workers' }, client);
    expect(getCachedLedgerIndex('/repo/worktrees/w1', 1_100)).toBe(initial);

    // Canonical root ledger event invalidates worktree alias and refreshes subscriber!
    version = 2;
    invalidateLedgerIndexForEvent({ repoPath: '/repo', scope: 'ledger' }, client);
    expect(getCachedLedgerIndex('/repo/worktrees/w1', 1_200)).toBeNull();

    await vi.waitFor(() => {
      expect(seen.length).toBeGreaterThanOrEqual(2);
      expect(resolveLedgerById(seen[seen.length - 1], 20)).not.toBeNull();
    });

    unsub();
  });
});
