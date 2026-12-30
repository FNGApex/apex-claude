import { render } from 'svelte/server';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import ChatMarkdown from './ChatMarkdown.svelte';
import { clearLedgerIndexCache, ensureLedgerIndex } from './ledgerIndex';
import MessageBubble from './MessageBubble.svelte';
import type { ThreadLookup } from './richRefs';
import type { ApexRepoOverview, LedgerCounts, LedgerItem, LedgerItemList } from './types';

function countsFor(items: LedgerItem[]): LedgerCounts {
  return {
    open: items.filter((i) => i.status === 'open').length,
    inProgress: items.filter((i) => i.status === 'in-progress').length,
    closed: items.filter((i) => i.status === 'closed').length,
  };
}

function makeMockClient(
  repoPath: string,
  agentLists: { agent: string; items: LedgerItem[] }[],
): BackendClient {
  const overview: ApexRepoOverview = {
    root: repoPath,
    name: 'demo',
    isGit: true,
    branch: 'main',
    hasApex: true,
    layout: 'flat',
    statePath: `${repoPath}/.apex`,
    workersEnabled: false,
    agents: agentLists.map((list) => ({
      agent: list.agent,
      layout: 'flat',
      dir: `${repoPath}/.apex/ledger/${list.agent}`,
      perTicket: false,
      concurrent: false,
      ticket: '',
      counts: countsFor(list.items),
    })),
    gitPolicy: {
      path: `${repoPath}/.apex/git.md`,
      exists: false,
      rows: [],
      workerMerge: 'on-request',
      conventional: true,
      markdown: '',
    },
    tiers: {
      path: `${repoPath}/.apex/tiers.md`,
      exists: false,
      tables: [],
      knownTiers: [],
      markdown: '',
    },
  };

  return {
    getRepoOverview: vi.fn(async () => overview),
    listLedgerItems: vi.fn(async (_root: string, agent: string): Promise<LedgerItemList> => {
      const found = agentLists.find((l) => l.agent === agent);
      const items = found?.items ?? [];
      return {
        root: repoPath,
        agent,
        dir: `${repoPath}/.apex/ledger/${agent}`,
        ticket: '',
        items,
        counts: countsFor(items),
      };
    }),
  } as unknown as BackendClient;
}

function hasNestedButtons(html: string): boolean {
  let depth = 0;
  const tagRe = /<\/?button\b[^>]*>/gi;
  let match: RegExpExecArray | null;
  while ((match = tagRe.exec(html)) !== null) {
    if (match[0].startsWith('</')) {
      depth = Math.max(0, depth - 1);
    } else {
      depth += 1;
      if (depth > 1) return true;
    }
  }
  return false;
}

afterEach(() => {
  clearLedgerIndexCache();
});

describe('ChatMarkdown rich chips', () => {
  it('renders ledger chips with status dots, aria-label, and title tooltip', async () => {
    const repoPath = '/repo/demo';
    const client = makeMockClient(repoPath, [
      {
        agent: 'main',
        items: [
          { id: 10, title: 'Open task', kind: 'task', status: 'open', created: '2026-01-01' },
          { id: 103, title: 'Remote harness install', kind: 'task', status: 'in-progress', created: '2026-01-02' },
          { id: 205, title: 'Cleanup legacy paths', kind: 'followup', status: 'closed', created: '2026-01-03' },
        ],
      },
    ]);
    await ensureLedgerIndex(client, repoPath);

    const { body } = render(ChatMarkdown, {
      props: {
        text: 'See #10, main/103, and [205.md](file:///repo/demo/.apex/ledger/main/205.md). Also #999.',
        client,
        repoPath,
      },
    });

    expect(body).toContain('data-slot="ledger-chip"');
    expect(body).toContain('type="button"');
    expect(body).toContain('md-ledger-chip status-open');
    expect(body).toContain('md-ledger-chip status-in-progress');
    expect(body).toContain('md-ledger-chip status-closed');
    expect(body).toContain('data-ledger-agent="main"');
    expect(body).toContain('data-ledger-id="103"');
    expect(body).toContain('#010');
    expect(body).toContain('#103');
    expect(body).toContain('#205');
    expect(body).toContain('aria-label="Open ledger task #103: Remote harness install (in-progress)"');
    expect(body).toContain('title="#103 · Remote harness install\nAgent: main · Kind: task · Status: in-progress"');
    expect(body).toContain('aria-label="Open ledger followup #205: Cleanup legacy paths (closed)"');
    expect(body).toContain('Also #999.');
  });

  it('renders thread chips with live titles and updates when threadLookup changes', () => {
    const client = makeMockClient('/repo/empty', []);
    const lookupV1: ThreadLookup = {
      t8: { id: 't8', title: 'Initial thread name', harness: 'claude', runState: 'running' },
      t9: { id: 't9', title: '   ', harness: 'agy', runState: 'error' },
    };

    const first = render(ChatMarkdown, {
      props: {
        text: 'Check thread t8 and t9.',
        client,
        threadLookup: lookupV1,
      },
    });

    expect(first.body).toContain('data-slot="thread-chip"');
    expect(first.body).toContain('data-thread-id="t8"');
    expect(first.body).toContain('md-thread-chip state-running');
    expect(first.body).toContain('Initial thread name');
    expect(first.body).toContain('aria-label="Open thread Initial thread name (t8)"');
    expect(first.body).toContain('title="Initial thread name (t8) · claude"');
    // Blank title falls back to raw ID
    expect(first.body).toContain('data-thread-id="t9"');
    expect(first.body).toContain('md-thread-chip state-error');
    expect(first.body).toContain('aria-label="Open thread t9 (t9)"');

    const lookupV2: ThreadLookup = {
      ...lookupV1,
      t8: { id: 't8', title: 'Renamed Windows backup', harness: 'claude', runState: 'waiting-permission' },
    };

    const second = render(ChatMarkdown, {
      props: {
        text: 'Check thread t8.',
        client,
        threadLookup: lookupV2,
      },
    });

    expect(second.body).toContain('Renamed Windows backup');
    expect(second.body).not.toContain('Initial thread name');
    expect(second.body).toContain('md-thread-chip state-waiting');
    expect(second.body).toContain('aria-label="Open thread Renamed Windows backup (t8)"');
  });

  it('HTML-escapes malicious titles in both ledger and thread chips (XSS safety)', async () => {
    const repoPath = '/repo/xss';
    const xssTitle = '<img src=x onerror=alert(1)>';
    const client = makeMockClient(repoPath, [
      {
        agent: 'main',
        items: [{ id: 110, title: xssTitle, kind: 'task', status: 'open', created: '2026-01-01' }],
      },
    ]);
    await ensureLedgerIndex(client, repoPath);

    const threadLookup: ThreadLookup = {
      t12: { id: 't12', title: xssTitle, harness: 'codex', runState: 'idle' },
    };

    const { body } = render(ChatMarkdown, {
      props: {
        text: 'Inspect #110 and thread t12.',
        client,
        repoPath,
        threadLookup,
      },
    });

    expect(body).toContain('data-slot="ledger-chip"');
    expect(body).toContain('data-slot="thread-chip"');
    expect(body).not.toContain('<img');
    expect(body).toContain('&lt;img src=x onerror=alert(1)>');
  });

  it('defers open-ended #10 chip while streaming and renders #103 once complete', async () => {
    const repoPath = '/repo/stream';
    const client = makeMockClient(repoPath, [
      {
        agent: 'main',
        items: [
          { id: 10, title: 'Short ID task', kind: 'task', status: 'open', created: '2026-01-01' },
          { id: 103, title: 'Remote harness install', kind: 'task', status: 'in-progress', created: '2026-01-02' },
        ],
      },
    ]);
    await ensureLedgerIndex(client, repoPath);

    const midStream = render(ChatMarkdown, {
      props: {
        text: 'Working on #10',
        client,
        repoPath,
        streaming: true,
      },
    });

    expect(midStream.body).not.toContain('data-slot="ledger-chip"');
    expect(midStream.body).toContain('Working on #10');

    const completed = render(ChatMarkdown, {
      props: {
        text: 'Working on #103.',
        client,
        repoPath,
        streaming: true,
      },
    });

    expect(completed.body).toContain('data-slot="ledger-chip"');
    expect(completed.body).toContain('data-ledger-id="103"');
    expect(completed.body).toContain('Remote harness install');
  });
});

describe('MessageBubble A2A friendly thread headers', () => {
  it('displays live friendly thread names and raw ID chips, clickable when non-collapsible', () => {
    const threadLookup: ThreadLookup = {
      t8: { id: 't8', title: 'Backup Workstation', harness: 'claude', runState: 'running' },
      t12: { id: 't12', title: 'Release Check', harness: 'agy', runState: 'idle' },
    };

    const { body } = render(MessageBubble, {
      props: {
        variant: 'a2a',
        sender: 't8',
        fromThreadId: 't8',
        target: 't12',
        toThreadId: 't12',
        body: 'Status update',
        collapsible: false,
        threadLookup,
        onSelectThread: () => {},
      },
    });

    expect(body).toContain('Backup Workstation');
    expect(body).toContain('Release Check');
    expect(body).toContain('data-slot="a2a-thread-link"');
    expect(body).toContain('data-thread-id="t8"');
    expect(body).toContain('data-thread-id="t12"');
    expect(body).toContain('data-slot="a2a-raw-id"');
    expect(body).toContain('>t8<');
    expect(body).toContain('>t12<');
    expect(body).toContain('title="Backup Workstation · t8 · claude"');
    expect(body).toContain('title="Release Check · t12 · agy"');
    expect(hasNestedButtons(body)).toBe(false);
  });

  it('never nests buttons inside the collapsible trigger button', () => {
    const threadLookup: ThreadLookup = {
      t8: { id: 't8', title: 'Backup Workstation', harness: 'claude', runState: 'running' },
      t12: { id: 't12', title: 'Release Check', harness: 'agy', runState: 'idle' },
    };

    const { body } = render(MessageBubble, {
      props: {
        variant: 'a2a',
        sender: 't8',
        fromThreadId: 't8',
        target: 't12',
        toThreadId: 't12',
        summary: 'Report ready',
        body: 'Detailed body',
        collapsible: true,
        collapsed: true,
        threadLookup,
        onSelectThread: () => {},
      },
    });

    expect(body).toContain('data-slot="collapsible-trigger"');
    expect(body).toContain('Backup Workstation');
    expect(body).toContain('Release Check');
    expect(body).not.toContain('data-slot="a2a-thread-link"');
    expect(hasNestedButtons(body)).toBe(false);
  });

  it('forwards rich ref props into ChatMarkdown for A2A body rendering and escapes XSS', async () => {
    const repoPath = '/repo/a2a';
    const xssTitle = '<img src=x onerror=alert(1)>';
    const client = makeMockClient(repoPath, [
      {
        agent: 'main',
        items: [{ id: 103, title: 'Remote harness install', kind: 'task', status: 'in-progress', created: '2026-01-02' }],
      },
    ]);
    await ensureLedgerIndex(client, repoPath);

    const threadLookup: ThreadLookup = {
      t5: { id: 't5', title: xssTitle, harness: 'codex', runState: 'idle' },
    };

    const { body } = render(MessageBubble, {
      props: {
        variant: 'a2a',
        sender: 't5',
        fromThreadId: 't5',
        body: 'Updated #103 for thread t5.',
        collapsible: false,
        client,
        repoPath,
        threadLookup,
      },
    });

    expect(body).toContain('data-slot="ledger-chip"');
    expect(body).toContain('data-slot="thread-chip"');
    expect(body).not.toContain('<img');
    expect(body).toContain('&lt;img src=x onerror=alert(1)>');
  });
});
