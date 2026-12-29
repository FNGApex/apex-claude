import { describe, expect, it, vi } from 'vitest';
import {
  applyLiveSwarmLock,
  createHostSwarmRelay,
  fetchLiveSwarm,
  foldApexSwarm,
  isOlderSwarmLock,
  keepRemoteSwarms,
  linkHostSwarm,
  planSwarmLockRereads,
  refreshListedSwarms,
  swarmListRecheckDelay,
  hasOpenModal,
  hostedCommandNotice,
  mergeApexSwarmSnapshot,
  swarmLockKey,
  swarmLockRecheckDelay,
  visibleVaultRequests,
  SWARM_ZOOM_DEFAULT,
  SWARM_ZOOM_MAX,
  SWARM_ZOOM_MIN,
  SWARM_ZOOM_STEP,
  SWARM_ZOOM_STORAGE_KEY,
  buildAgySwarmCommand,
  buildSwarmGraph,
  clampSwarmZoom,
  filterSwarmPosts,
  formatAutoSleepLabel,
  formatElapsedTurn,
  formatSwarmIndicatorStatus,
  formatSwarmMemberBadge,
  formatWorkingTabTitle,
  hasLiveSwarmForThread,
  hostModeLabel,
  isApexSwarmSnapshot,
  isCrossAcpSwarmIntent,
  isSwarmBoardCommand,
  isSwarmWorking,
  isThreadWorkingState,
  latestPostSnippet,
  loadSwarmZoom,
  nonHealthyQuotaAccounts,
  normalizeApexSwarm,
  normalizeUnifiedSwarm,
  resolveSwarmTabWorkingCount,
  resolveThreadSwarm,
  saveSwarmZoom,
  shouldShowContextBar,
  stepSwarmZoom,
  swarmHarnessBadge,
  swarmLockState,
  swarmPostDirection,
  swarmPowerLabel,
  swarmRoleGroupTitle,
  swarmRoleLabel,
  swarmRoleTone,
  validateSwarmHostInput,
  worstQuotaStatus,
} from './swarm';
import type { AgySwarmPost, AgySwarmSnapshot, ApexSwarmSnapshot, ThreadInfo } from './types';

function makeSnapshot(overrides: Partial<AgySwarmSnapshot> = {}): AgySwarmSnapshot {
  return {
    threadId: 't-coord',
    sessionId: 'sess-1',
    swarmId: 'sw-1',
    exists: true,
    title: 'Ledger 104',
    live: true,
    workingCount: 1,
    waitingCount: 1,
    stoppedCount: 0,
    killedCount: 0,
    postCount: 0,
    members: [
      {
        name: 'coordinator',
        conversationId: 'c-coord',
        role: 'coordinator',
        state: 'waiting',
        model: 'gemini-pro',
        killed: false,
      },
      {
        name: 'frontend',
        conversationId: 'c-fe',
        role: 'worker',
        state: 'working',
        model: 'gemini-helium',
        killed: false,
      },
      {
        name: 'backend',
        conversationId: 'c-be',
        role: 'worker',
        state: 'waiting',
        model: 'gemini-pro',
        killed: false,
      },
    ],
    posts: [],
    ...overrides,
  };
}

describe('buildAgySwarmCommand', () => {
  it('formats empty, plain, and already-prefixed native /swarm commands', () => {
    expect(buildAgySwarmCommand('')).toBe('/swarm');
    expect(buildAgySwarmCommand('   ')).toBe('/swarm');
    expect(buildAgySwarmCommand('implement board UI')).toBe('/swarm implement board UI');
    expect(buildAgySwarmCommand('/swarm already prefixed')).toBe('/swarm already prefixed');
    expect(buildAgySwarmCommand('/SWARM uppercase prefix')).toBe('/SWARM uppercase prefix');
  });
});

describe('isSwarmBoardCommand', () => {
  it('recognizes board-opening arguments and rejects task goals', () => {
    expect(isSwarmBoardCommand('')).toBe(true);
    expect(isSwarmBoardCommand('  ')).toBe(true);
    expect(isSwarmBoardCommand('board')).toBe(true);
    expect(isSwarmBoardCommand('OPEN')).toBe(true);
    expect(isSwarmBoardCommand('ui')).toBe(true);
    expect(isSwarmBoardCommand('view')).toBe(true);
    expect(isSwarmBoardCommand('fix auth bug')).toBe(false);
    expect(isSwarmBoardCommand('board overview feature')).toBe(false);
  });
});

describe('buildSwarmGraph', () => {
  const posts: AgySwarmPost[] = [
    {
      seq: 1,
      agent: 'coordinator',
      text: 'Briefing everyone',
      kind: 'brief',
      mentions: ['@all', 'coordinator'],
    },
    {
      seq: 2,
      agent: 'frontend',
      text: 'Need schema confirmation',
      mentions: ['backend'],
    },
    {
      seq: 3,
      agent: 'backend',
      text: 'Schema locked',
      mentions: ['frontend', 'coordinator'],
    },
    {
      seq: 4,
      agent: 'ghost-auditor',
      text: 'LGTM',
      mentions: ['coordinator', 'ghost-auditor'],
    },
  ];

  it('aggregates nodes, directed edges, expands @all, and ignores self-mentions', () => {
    const graph = buildSwarmGraph(makeSnapshot({ posts, postCount: posts.length }));
    expect(graph.maxSeq).toBe(4);
    expect(graph.nodes.map((n) => n.name)).toEqual([
      'coordinator',
      'frontend',
      'backend',
      'ghost-auditor',
    ]);

    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));
    expect(byName.coordinator).toMatchObject({ postCount: 1, mentionCount: 2 });
    expect(byName.frontend).toMatchObject({ postCount: 1, mentionCount: 2 });
    expect(byName.backend).toMatchObject({ postCount: 1, mentionCount: 2 });
    expect(byName['ghost-auditor']).toMatchObject({ postCount: 1, mentionCount: 0 });

    const edgeKey = (e: { from: string; to: string }) => `${e.from}->${e.to}`;
    const edgeMap = Object.fromEntries(graph.edges.map((e) => [edgeKey(e), e]));
    expect(edgeMap['coordinator->frontend']).toEqual({
      from: 'coordinator',
      to: 'frontend',
      count: 1,
      lastSeq: 1,
    });
    expect(edgeMap['coordinator->backend']).toEqual({
      from: 'coordinator',
      to: 'backend',
      count: 1,
      lastSeq: 1,
    });
    expect(edgeMap['coordinator->coordinator']).toBeUndefined();
    expect(edgeMap['ghost-auditor->ghost-auditor']).toBeUndefined();
    expect(edgeMap['frontend->backend']).toEqual({
      from: 'frontend',
      to: 'backend',
      count: 1,
      lastSeq: 2,
    });
    expect(edgeMap['backend->frontend']).toEqual({
      from: 'backend',
      to: 'frontend',
      count: 1,
      lastSeq: 3,
    });
  });

  it('filters graph aggregation cleanly by maxSeq for replay', () => {
    const graph = buildSwarmGraph(makeSnapshot({ posts, postCount: posts.length }), 2);
    expect(graph.maxSeq).toBe(4);
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));
    expect(byName.coordinator.postCount).toBe(1);
    expect(byName.frontend.postCount).toBe(1);
    expect(byName.backend.postCount).toBe(0);
    expect(byName['ghost-auditor']).toBeUndefined();
    expect(graph.edges).toHaveLength(3);
  });
});

describe('filterSwarmPosts', () => {
  const posts: AgySwarmPost[] = [
    {
      seq: 1,
      agent: 'coordinator',
      text: 'Kickoff plan',
      kind: 'brief',
      channel: 'general',
      mentions: ['frontend'],
    },
    {
      seq: 2,
      agent: 'frontend',
      text: 'CSS vars verified',
      channel: 'ui',
      mentions: ['coordinator'],
    },
    {
      seq: 3,
      agent: 'backend',
      text: 'Watcher wired',
      channel: 'general',
      mentions: [],
    },
  ];

  it('filters by query (text, agent, #seq, kind), member (author or mention), and channel', () => {
    expect(filterSwarmPosts(posts, { query: 'brief' }).map((p) => p.seq)).toEqual([1]);
    expect(filterSwarmPosts(posts, { query: '#2' }).map((p) => p.seq)).toEqual([2]);
    expect(filterSwarmPosts(posts, { query: 'backend' }).map((p) => p.seq)).toEqual([3]);
    expect(filterSwarmPosts(posts, { query: 'CSS' }).map((p) => p.seq)).toEqual([2]);
    expect(filterSwarmPosts(posts, { member: 'frontend' }).map((p) => p.seq)).toEqual([1, 2]);
    expect(filterSwarmPosts(posts, { channel: 'general' }).map((p) => p.seq)).toEqual([1, 3]);
    expect(
      filterSwarmPosts(posts, { channel: 'general', member: 'frontend' }).map((p) => p.seq),
    ).toEqual([1]);
  });
});

describe('latestPostSnippet', () => {
  it('returns null when empty and trims/caps latest post to <= 96 chars', () => {
    expect(latestPostSnippet(makeSnapshot({ posts: [] }))).toBeNull();

    const longText = 'line one\n   line two   ' + 'x'.repeat(120);
    const res = latestPostSnippet(
      makeSnapshot({
        posts: [
          { seq: 5, agent: 'backend', text: 'older' },
          { seq: 9, agent: 'frontend', text: longText },
          { seq: 7, agent: 'coordinator', text: 'middle' },
        ],
      }),
    );
    expect(res).not.toBeNull();
    expect(res!.seq).toBe(9);
    expect(res!.agent).toBe('frontend');
    expect(res!.snippet.includes('\n')).toBe(false);
    expect(res!.snippet.length).toBe(96);
    expect(res!.snippet.endsWith('…')).toBe(true);
  });
});

describe('cross-ACP apex-swarmd helpers', () => {
  const apexSnap: ApexSwarmSnapshot = {
    swarmId: 'sw-apex-1',
    title: 'Cross-ACP Build',
    backend: 'apex-swarmd',
    rootThreadId: 't-hitl-1',
    repoPaths: ['/repo/a'],
    createdAt: '2026-12-28T10:00:00Z',
    live: true,
    elastic: true,
    workingCount: 2,
    waitingCount: 1,
    stoppedCount: 0,
    killedCount: 0,
    postCount: 2,
    members: [
      {
        name: 'swarm-orch',
        role: 'swarm-orchestrator',
        availability: 'high',
        harness: 'claude',
        model: 'opus',
        tier: 'deep',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'feat-auth',
        role: 'feature-orchestrator',
        availability: 'medium',
        harness: 'agy',
        model: 'Gemini Helium (High)',
        tier: 'standard',
        branch: 'swarm/feat-auth',
        state: 'working',
        killed: false,
      },
      {
        name: 'merge-repo-a',
        role: 'merge-resolver',
        availability: 'high',
        harness: 'codex',
        model: 'default',
        state: 'working',
        killed: false,
      },
    ],
    posts: [
      {
        seq: 1,
        agent: 'swarm-orch',
        text: 'Launch auth feature',
        kind: 'brief',
        mentions: ['feat-auth'],
      },
      {
        seq: 2,
        agent: 'feat-auth',
        text: 'Submitted PR to merge queue',
        mentions: ['merge-repo-a', 'swarm-orch'],
      },
    ],
    features: [
      {
        id: 'feat-1',
        title: 'Auth refactor',
        prompt: 'Implement OAuth PKCE',
        repoPath: '/repo/a',
        branch: 'swarm/feat-1',
        orchestratorName: 'feat-auth',
        workerNames: ['w1'],
        status: 'in_merge_review',
        mergeRequestId: 'mr-1',
        createdAt: '2026-12-28T10:01:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      },
    ],
    mergeQueue: [
      {
        id: 'mr-1',
        featureId: 'feat-1',
        repoPath: '/repo/a',
        branch: 'swarm/feat-1',
        baseBranch: 'main',
        submittedBy: 'feat-auth',
        resolverName: 'merge-repo-a',
        status: 'reviewing',
        createdAt: '2026-12-28T10:05:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      },
    ],
    pendingHitlCount: 1,
    reflectionCount: 2,
  };

  it('distinguishes and normalizes ApexSwarmSnapshot vs AgySwarmSnapshot', () => {
    expect(isApexSwarmSnapshot(apexSnap)).toBe(true);
    expect(isApexSwarmSnapshot(makeSnapshot())).toBe(false);

    const norm = normalizeApexSwarm(apexSnap);
    expect(norm.key).toBe('apex:sw-apex-1');
    expect(norm.kind).toBe('apex');
    expect(norm.elastic).toBe(true);
    expect(norm.features).toHaveLength(1);
    expect(norm.mergeQueue).toHaveLength(1);
    expect(norm.members[1]?.branch).toBe('swarm/feat-auth');

    const normAgy = normalizeUnifiedSwarm(makeSnapshot());
    expect(normAgy.kind).toBe('agy');
    expect(normAgy.key).toBe('agy:t-coord');
  });

  it('builds graph and extracts latest snippet cleanly for ApexSwarmSnapshot', () => {
    const graph = buildSwarmGraph(apexSnap);
    expect(graph.maxSeq).toBe(2);
    expect(graph.nodes).toHaveLength(3);
    expect(graph.edges).toHaveLength(3);
    expect(latestPostSnippet(apexSnap)).toEqual({
      seq: 2,
      agent: 'feat-auth',
      snippet: 'Submitted PR to merge queue',
    });

    // When swarm-orch appears in posts without an explicit members entry, role is inferred as swarm-orchestrator.
    const inferred = buildSwarmGraph({ ...apexSnap, members: [] });
    expect(inferred.nodes.find((n) => n.name === 'swarm-orch')?.role).toBe('swarm-orchestrator');
  });

  it('routes cross-ACP swarm intents across harnesses and --apex flag', () => {
    expect(isCrossAcpSwarmIntent('build api', 'agy', false)).toEqual({
      useApex: false,
      cleanGoal: 'build api',
      forced: false,
    });
    expect(isCrossAcpSwarmIntent('--apex build api', 'agy', false)).toEqual({
      useApex: true,
      cleanGoal: 'build api',
      forced: true,
    });
    expect(isCrossAcpSwarmIntent('build api', 'agy', true)).toEqual({
      useApex: true,
      cleanGoal: 'build api',
      forced: false,
    });
    expect(isCrossAcpSwarmIntent('build api', 'claude', false)).toEqual({
      useApex: true,
      cleanGoal: 'build api',
      forced: false,
    });
    expect(isCrossAcpSwarmIntent('build api', 'codex', false)).toEqual({
      useApex: true,
      cleanGoal: 'build api',
      forced: false,
    });
  });

  it('formats swarm role pills, group titles, tones, and harness badges', () => {
    expect(swarmRoleLabel('swarm-orchestrator')).toBe('Swarm Orch');
    expect(swarmRoleLabel('feature-orchestrator')).toBe('Feature');
    expect(swarmRoleLabel('merge-resolver')).toBe('Merge');
    expect(swarmRoleLabel('hardware-watchdog')).toBe('Watchdog');
    expect(swarmRoleLabel('swarm-worker')).toBe('Worker');
    expect(swarmRoleLabel('hitl')).toBe('HITL');

    expect(swarmRoleGroupTitle('swarm-orchestrator')).toBe('Swarm Orchestrator');
    expect(swarmRoleGroupTitle('feature-orchestrator')).toBe('Feature Orchestrators');
    expect(swarmRoleGroupTitle('merge-resolver')).toBe('Merge Resolvers');
    expect(swarmRoleGroupTitle('hardware-watchdog')).toBe('Hardware Watchdog');
    expect(swarmRoleGroupTitle('swarm-worker')).toBe('Workers');

    expect(swarmRoleTone('swarm-orchestrator')).toBe('accent');
    expect(swarmRoleTone('merge-resolver')).toBe('ok');
    expect(swarmRoleTone('hardware-watchdog')).toBe('warn');
    expect(swarmRoleTone('swarm-worker')).toBe('muted');

    expect(swarmHarnessBadge('agy')).toBe('[AGY]');
    expect(swarmHarnessBadge('claude')).toBe('[CLD]');
    expect(swarmHarnessBadge('codex')).toBe('[CDX]');
    expect(swarmHarnessBadge('grok')).toBe('[GRK]');
    expect(swarmHarnessBadge('mistral-vibe')).toBe('[VIB]');
    expect(swarmHarnessBadge('')).toBe('');
  });

  it('identifies non-healthy quota accounts and worst status', () => {
    expect(nonHealthyQuotaAccounts(null)).toEqual([]);
    const nonHealthy = nonHealthyQuotaAccounts({
      updatedAt: '2026-12-28T10:00:00Z',
      accounts: [
        {
          harness: 'claude',
          accountId: 'default',
          modelFamily: 'sonnet',
          inputTokens: 100,
          outputTokens: 50,
          totalTokens: 150,
          costUsd: 0.01,
          turnCount: 1,
          headroom: 0.9,
          status: 'healthy',
        },
        {
          harness: 'agy',
          accountId: 'default',
          modelFamily: 'neon',
          inputTokens: 500,
          outputTokens: 100,
          totalTokens: 600,
          costUsd: 0.05,
          turnCount: 2,
          headroom: 0.2,
          status: 'constrained',
        },
        {
          harness: 'claude',
          accountId: 'work',
          modelFamily: 'opus',
          inputTokens: 1000,
          outputTokens: 200,
          totalTokens: 1200,
          costUsd: 0.2,
          turnCount: 3,
          headroom: 0,
          status: 'cooldown',
        },
      ],
    });
    expect(nonHealthy).toHaveLength(2);
    expect(worstQuotaStatus(nonHealthy)).toBe('cooldown');
    expect(worstQuotaStatus([nonHealthy[0]])).toBe('constrained');
  });
});

describe('swarmPostDirection', () => {
  it('marks HITL/operator/user/human agents as outgoing (case-insensitive) and swarm members as incoming', () => {
    expect(swarmPostDirection('hitl')).toBe('outgoing');
    expect(swarmPostDirection('HITL')).toBe('outgoing');
    expect(swarmPostDirection('  Operator  ')).toBe('outgoing');
    expect(swarmPostDirection('user')).toBe('outgoing');
    expect(swarmPostDirection('Human')).toBe('outgoing');

    expect(swarmPostDirection('coordinator')).toBe('incoming');
    expect(swarmPostDirection('swarm-orchestrator')).toBe('incoming');
    expect(swarmPostDirection('fo-feat-001')).toBe('incoming');
    expect(swarmPostDirection('w-swarm-pane')).toBe('incoming');
    expect(swarmPostDirection('hardware-watchdog')).toBe('incoming');
    expect(swarmPostDirection('merge-resolver')).toBe('incoming');
    expect(swarmPostDirection('')).toBe('incoming');
  });
});

describe('formatSwarmMemberBadge', () => {
  it('formats role, combines distinct kind, falls back to kind, and handles missing members', () => {
    expect(formatSwarmMemberBadge({ role: 'coordinator', harness: 'agy' })).toBe('coordinator');
    expect(formatSwarmMemberBadge({ role: 'feature-orchestrator', harness: 'claude' })).toBe(
      'feature-orchestrator',
    );
    expect(formatSwarmMemberBadge({ role: 'swarm-worker', harness: 'codex' }, 'brief')).toBe(
      'swarm-worker · brief',
    );
    expect(formatSwarmMemberBadge({ role: 'coordinator', harness: 'agy' }, 'coordinator')).toBe(
      'coordinator',
    );
    expect(formatSwarmMemberBadge(undefined, 'brief')).toBe('brief');
    expect(formatSwarmMemberBadge(undefined, 'needs_approval')).toBe('needs approval');
    expect(formatSwarmMemberBadge({ role: '  ', harness: 'agy' }, 'update')).toBe('update');
    expect(formatSwarmMemberBadge(undefined)).toBeUndefined();
    expect(formatSwarmMemberBadge({ role: '', harness: 'agy' }, '')).toBeUndefined();
  });
});

function makeApexSnapshot(overrides: Partial<ApexSwarmSnapshot> = {}): ApexSwarmSnapshot {
  return {
    swarmId: 'sw-apex-1',
    title: 'Cross-ACP Build',
    backend: 'apex-swarmd',
    rootThreadId: 't-root',
    repoPaths: ['/repo/a'],
    createdAt: '2026-12-28T10:00:00Z',
    live: true,
    elastic: true,
    workingCount: 1,
    waitingCount: 1,
    stoppedCount: 0,
    killedCount: 0,
    postCount: 1,
    members: [
      {
        name: 'swarm-orch',
        role: 'swarm-orchestrator',
        harness: 'claude',
        model: 'opus',
        state: 'waiting',
        killed: false,
      },
    ],
    posts: [{ seq: 1, agent: 'swarm-orch', text: 'hello' }],
    features: [],
    mergeQueue: [],
    pendingHitlCount: 0,
    reflectionCount: 0,
    ...overrides,
  };
}

describe('swarm hosts and power', () => {
  const lock = {
    lockId: 'l1', swarmId: 's1', clientId: 'c1', clientLabel: 'Desk',
    acquiredAt: '2026-01-01T00:00:00Z', heartbeatAt: '2026-01-01T00:00:05Z',
    expiresAt: '2026-01-01T00:01:05Z', ttlSeconds: 60, fencingToken: 3,
  };

  it('preserves host, power and lock metadata without inferring power for archived or AGY swarms', () => {
    const fields = {
      hostId: 'remote', hostName: 'Desk', powerState: 'sleeping' as const,
      sleepingAt: lock.heartbeatAt, lastActivityAt: lock.acquiredAt, sleepReason: 'idle',
      autoSleepAfterSec: 0, hostSessionId: 'session', lock,
    };
    expect(normalizeUnifiedSwarm(makeApexSnapshot(fields))).toMatchObject(fields);
    expect(normalizeApexSwarm(makeApexSnapshot({ lock: null }))).toMatchObject({
      powerState: 'awake', lock: null,
    });
    expect(normalizeApexSwarm(makeApexSnapshot({ live: false })).powerState).toBeUndefined();
    expect(normalizeUnifiedSwarm(makeSnapshot()).powerState).toBeUndefined();
  });

  it('labels power states and network modes with defaults for older snapshots', () => {
    expect([swarmPowerLabel(), swarmPowerLabel('awake'), swarmPowerLabel('sleeping'), swarmPowerLabel('waking')])
      .toEqual(['Awake', 'Awake', 'Sleeping', 'Waking']);
    expect([hostModeLabel(), hostModeLabel('local'), hostModeLabel('lan'), hostModeLabel('tunnel')])
      .toEqual(['Local', 'Local', 'LAN', 'Tunnel']);
  });

  it('distinguishes owner and another client, and goes stale at the exact deadline', () => {
    const clock = vi.spyOn(Date, 'now').mockReturnValue(Date.parse(lock.expiresAt) - 1);
    try {
      const unlocked = { status: 'unlocked', label: 'Unlocked', stale: false };
      expect(swarmLockState(undefined)).toEqual(unlocked);
      expect(swarmLockState(null, 'c1')).toEqual(unlocked);
      expect(swarmLockState({ ...lock, clientId: '' }, 'c1')).toEqual(unlocked);
      expect(swarmLockState(lock, 'c1')).toEqual({
        status: 'owned', label: 'Locked (You)', stale: false,
      });
      expect(swarmLockState(lock, 'c2')).toEqual({
        status: 'other', label: 'Locked by Desk', stale: false,
      });
      expect(swarmLockState({ ...lock, clientLabel: ' ' }).label).toBe('Locked by c1');
      expect(swarmLockState({ ...lock, expiresAt: 'bad' })).toMatchObject({
        status: 'other', stale: false,
      });
      clock.mockReturnValue(Date.parse(lock.expiresAt));
      expect(swarmLockState(lock, 'c1')).toMatchObject({ status: 'owned', stale: true });
      expect(swarmLockState(lock, 'c2')).toMatchObject({ status: 'other', stale: true });
    } finally {
      clock.mockRestore();
    }
  });

  it('lets the backend ownership verdict override the client id', () => {
    expect(swarmLockState(lock, 'c2', true).status).toBe('owned');
    expect(swarmLockState(null, 'c1', true).status).toBe('owned');
    expect(swarmLockState(lock, 'c1', false).status).toBe('other');
    expect(swarmLockState(null, 'c1', false).status).toBe('unlocked');
    expect(swarmLockState(lock, 'c1', undefined).status).toBe('owned');
  });

  it('asks the host again about an expired foreign lock instead of dropping it', () => {
    const checkedAt = Date.parse(lock.expiresAt) + 1_000;
    const cached = { ...lock, lockId: '', checkedAt };
    const clock = vi.spyOn(Date, 'now').mockReturnValue(checkedAt);
    try {
      expect(swarmLockState(cached, 'c2')).toMatchObject({ status: 'other', stale: true });
      expect(swarmLockRecheckDelay(cached)).toBe(15_000);
      clock.mockReturnValue(checkedAt + 15_000);
      expect(swarmLockRecheckDelay(cached)).toBe(0);
      clock.mockReturnValue(checkedAt + 3_600_000);
      expect(swarmLockState(cached, 'c2')).toMatchObject({ status: 'other', stale: true });
      expect(swarmLockRecheckDelay(cached)).toBe(0);
    } finally {
      clock.mockRestore();
    }
  });

  it('is unaffected by clock skew for the owner and floors the foreign recheck', () => {
    const local = Date.parse('2026-06-01T12:00:00Z');
    const skew = 10 * 60_000;
    const clock = vi.spyOn(Date, 'now').mockReturnValue(local);
    try {
      // The host writes expiresAt with its own clock.
      for (const hostNow of [local - skew, local + skew]) {
        const cached = { ...lock, expiresAt: new Date(hostNow + 60_000).toISOString(), checkedAt: local };
        expect(swarmLockState(cached, 'c1')).toMatchObject({ status: 'owned', stale: false });
        expect(swarmLockRecheckDelay(cached, { owned: true })).toBe(60_000);
        expect(swarmLockRecheckDelay(cached, { owned: true, now: local + 30_000 })).toBe(30_000);
      }
      const clientAhead = { ...lock, expiresAt: new Date(local - skew).toISOString(), checkedAt: local };
      expect(swarmLockRecheckDelay(clientAhead)).toBe(15_000);
      expect(swarmLockRecheckDelay(clientAhead, { now: local + 15_000 })).toBe(0);
      const clientBehind = { ...lock, expiresAt: new Date(local + skew).toISOString(), checkedAt: local };
      expect(swarmLockRecheckDelay(clientBehind)).toBe(60_000);
    } finally {
      clock.mockRestore();
    }
  });

  it('computes recheck delays only from usable deadlines and keeps them timer safe', () => {
    const now = Date.parse(lock.acquiredAt);
    expect(swarmLockRecheckDelay(null)).toBeNull();
    expect(swarmLockRecheckDelay(undefined)).toBeNull();
    expect(swarmLockRecheckDelay({ ...lock, expiresAt: 'bad' }, { now })).toBeNull();
    expect(swarmLockRecheckDelay(lock, { now })).toBe(65_000);
    expect(swarmLockRecheckDelay(lock, { owned: true, now })).toBe(65_000);
    expect(swarmLockRecheckDelay({ ...lock, ttlSeconds: 0, checkedAt: now }, { owned: true, now }))
      .toBe(65_000);
    expect(swarmLockRecheckDelay({ ...lock, expiresAt: '9999-01-01T00:00:00Z' }, { now }))
      .toBe(2_147_483_647);
  });

  it('keys a lease by swarm, client and fencing token', () => {
    const key = swarmLockKey(lock);
    expect(swarmLockKey({
      ...lock, lockId: '', heartbeatAt: 'later', expiresAt: 'later', checkedAt: 5,
    })).toBe(key);
    for (const change of [{ swarmId: 's2' }, { clientId: 'c2' }, { fencingToken: 4 }]) {
      expect(swarmLockKey({ ...lock, ...change })).not.toBe(key);
    }
    expect(swarmLockKey(null)).toBe('');
    expect(swarmLockKey({ ...lock, clientId: '' })).toBe('');
  });

  it('applies the live lock to a thread without ever granting ownership', () => {
    const info: ThreadInfo = {
      threadId: 't', title: 't', workspaceId: '', harness: 'codex', cwd: '', branch: '',
      state: 'idle', sessionId: 's', model: '', error: '', createdAt: '',
      remoteSwarmId: 's1', swarmLock: lock, lockOwned: true,
    };
    const live = { ...lock, lockId: '', heartbeatAt: 'later' };
    const other = { ...live, clientId: 'c2', clientLabel: 'Laptop', fencingToken: 4 };
    expect(applyLiveSwarmLock(info, live, 'c1')).toMatchObject({ lockOwned: true, swarmLock: live });
    expect(applyLiveSwarmLock(info, live).lockOwned).toBe(true);
    expect(applyLiveSwarmLock(info, live, 'c1').lockHolderLabel).toBeUndefined();
    expect(applyLiveSwarmLock(info, other, 'c1')).toMatchObject({
      lockOwned: false, swarmLock: other, lockHolderLabel: 'Laptop',
    });
    expect(applyLiveSwarmLock(info, other).lockOwned).toBe(false);
    for (const released of [null, undefined]) {
      const result = applyLiveSwarmLock(info, released, 'c1');
      expect(result).toMatchObject({ lockOwned: false, swarmLock: null });
      expect(result.lockHolderLabel).toBeUndefined();
    }
    for (const lockOwned of [false, undefined]) {
      expect(applyLiveSwarmLock({ ...info, lockOwned }, live, 'c1')).toMatchObject({
        lockOwned: false, lockHolderLabel: 'Desk',
      });
    }
    expect(info).toMatchObject({ lockOwned: true, swarmLock: lock });
  });

  it('fetches a live swarm from the host that runs it', async () => {
    const snap = makeApexSnapshot({ swarmId: 's1' });
    const client = {
      getApexSwarm: vi.fn(async () => snap),
      listHostSwarms: vi.fn(async () => [makeApexSnapshot({ swarmId: 'other' }), snap]),
    };
    for (const hostId of ['', 'local']) {
      expect(await fetchLiveSwarm(client, hostId, 's1')).toEqual({ ...snap, hostId: 'local' });
    }
    expect(client.listHostSwarms).not.toHaveBeenCalled();
    expect(await fetchLiveSwarm(client, 'h1', 's1')).toEqual({ ...snap, hostId: 'h1' });
    expect(client.listHostSwarms).toHaveBeenCalledWith('h1');
    expect(await fetchLiveSwarm(client, 'h1', 'gone')).toBeNull();
    client.getApexSwarm.mockResolvedValueOnce(makeApexSnapshot({ swarmId: '' }));
    expect(await fetchLiveSwarm(client, 'local', 's1')).toBeNull();
    client.getApexSwarm.mockRejectedValueOnce(new Error('offline'));
    await expect(fetchLiveSwarm(client, 'local', 's1')).rejects.toThrow('offline');
    client.listHostSwarms.mockRejectedValueOnce(new Error('unreachable'));
    await expect(fetchLiveSwarm(client, 'h1', 's1')).rejects.toThrow('unreachable');
  });

  describe('merging snapshots', () => {
    const full = makeApexSnapshot({
      swarmId: 's1', hostId: 'h1', hostName: 'Desk', live: true, powerState: 'awake',
      autoSleepAfterSec: 900, sleepReason: 'idle', sleepingAt: lock.heartbeatAt,
      hostSessionId: 'session', lock, workingCount: 2, postCount: 9,
      members: [{ name: 'a', role: 'swarm-worker', state: 'working' }] as ApexSwarmSnapshot['members'],
      posts: [{ seq: 1, agent: 'a', text: 'hi' }] as ApexSwarmSnapshot['posts'],
    });
    const meta = makeApexSnapshot({
      swarmId: 's1', partial: true, live: false, members: [], posts: [], workingCount: 0,
      postCount: 0, lastActivityAt: 'now',
    });

    it('keeps the cached board when only metadata arrives', () => {
      const merged = mergeApexSwarmSnapshot(full, meta);
      expect(merged).toMatchObject({
        members: full.members, posts: full.posts, features: full.features,
        mergeQueue: full.mergeQueue, lock, live: true, workingCount: 2, postCount: 9,
        powerState: 'awake', hostSessionId: 'session', hostId: 'h1', hostName: 'Desk',
        lastActivityAt: 'now',
      });
      expect(merged.partial).toBeUndefined();
      // Omitted zero values mean off or cleared.
      expect(merged.autoSleepAfterSec).toBeUndefined();
      expect(merged.sleepReason).toBeUndefined();
      expect(merged.sleepingAt).toBeUndefined();
    });

    it('takes power, session and lock changes from metadata', () => {
      expect(mergeApexSwarmSnapshot(full, {
        ...meta, lock: null, powerState: 'sleeping', hostSessionId: 'next',
      })).toMatchObject({ lock: null, powerState: 'sleeping', hostSessionId: 'next' });
    });

    it('replaces the cache with a full snapshot and keeps the host tag', () => {
      const next = makeApexSnapshot({ swarmId: 's1', lock: null });
      const merged = mergeApexSwarmSnapshot(full, next);
      expect(merged).toEqual({ ...next, hostId: 'h1', hostName: 'Desk' });
      expect(mergeApexSwarmSnapshot(undefined, next)).toBe(next);
      expect(mergeApexSwarmSnapshot(null, meta)).toBe(meta);
    });

    it('does not let a remote listing replace a live local swarm', () => {
      for (const hostId of [undefined, 'local']) {
        const local = { ...full, hostId };
        expect(mergeApexSwarmSnapshot(local, { ...full, hostId: 'h2' })).toBe(local);
        expect(mergeApexSwarmSnapshot(local, { ...meta, hostId: 'h2' })).toBe(local);
        const update = makeApexSnapshot({ swarmId: 's1', hostId: 'local' });
        expect(mergeApexSwarmSnapshot(local, update)).not.toBe(local);
        expect(mergeApexSwarmSnapshot({ ...local, live: false }, { ...full, hostId: 'h2' }).hostId)
          .toBe('h2');
      }
    });
  });

  it('detects an open modal dialog', () => {
    const querySelector = vi.fn((selector: string) =>
      selector === '[aria-modal="true"]' ? ({} as Element) : null,
    );
    expect(hasOpenModal({ querySelector })).toBe(true);
    expect(hasOpenModal({ querySelector: () => null })).toBe(false);
    expect(hasOpenModal(null)).toBe(false);
    expect(hasOpenModal()).toBe(false);
  });

  it('blocks local commands only in hosted threads', () => {
    for (const command of ['shell', 'swarm', 'improve'] as const) {
      expect(hostedCommandNotice(false, command)).toBeNull();
      expect(hostedCommandNotice(true, command)).toBeTruthy();
    }
  });

  it('shows thread vault requests to their thread and global ones to the focused view', () => {
    const requests = [{ id: 'global' }, { id: 'mine', threadId: 't' }, { id: 'theirs', threadId: 'u' }]
      .map((r) => ({ kind: 'secret' as const, name: 'n', reason: 'r', ...r }));
    const ids = (focused: boolean, viewOnly: boolean) =>
      visibleVaultRequests(requests, { threadId: 't', focused, viewOnly }).map((r) => r.id);
    expect(ids(true, false)).toEqual(['global', 'mine']);
    expect(ids(false, false)).toEqual(['mine']);
    expect(ids(true, true)).toEqual(['global']);
    expect(ids(false, true)).toEqual([]);
  });

  it('formats auto-sleep durations without rounding away seconds', () => {
    expect([undefined, 0, -1, NaN, Infinity, 45, 900, 1800, 3600, 5400, 7200].map(formatAutoSleepLabel))
      .toEqual(['Off', 'Off', 'Off', 'Off', 'Off', '45s', '15m', '30m', '1h', '90m', '2h']);
  });

  const host = { name: 'Desk', url: 'http://192.168.1.5:48910', token: 'example' };

  it('allows LAN, IPv6 and HTTPS tunnel hosts', () => {
    expect(validateSwarmHostInput(host)).toBeNull();
    expect(validateSwarmHostInput({ ...host, mode: 'lan', url: 'http://[::1]:8080' })).toBeNull();
    expect(validateSwarmHostInput({
      ...host, mode: 'tunnel', url: 'https://host.example/apex', defaultRepoPath: '/repo',
    })).toBeNull();
  });

  it('requires a name, a single bearer token and a network host mode', () => {
    expect(validateSwarmHostInput({ ...host, name: ' ' })).toMatch(/name/i);
    expect(validateSwarmHostInput({ ...host, token: ' ' })).toMatch(/token/i);
    expect(validateSwarmHostInput({ ...host, token: 'one two' })).toMatch(/token/i);
    expect(validateSwarmHostInput({ ...host, mode: 'local' })).toMatch(/LAN/);
  });

  it.each([
    '', 'localhost:48910', 'ftp://host', 'http:///host', 'https://', 'https://host:99999',
    'https://a b', 'https://user:secret@host', 'http://host?token=secret', 'http://host/#hash',
  ])('rejects invalid or credential-bearing host URL %s', (url) => {
    const error = validateSwarmHostInput({ ...host, url });
    expect(error).toMatch(/URL/);
    expect(error).not.toContain('secret');
  });
});

describe('resolveThreadSwarm', () => {
  it('returns null for empty threadId or empty non-live apex stub', () => {
    const emptyStub = makeApexSnapshot({
      swarmId: 'sw-empty',
      live: false,
      postCount: 0,
      members: [],
      posts: [],
    });
    const noIdStub = makeApexSnapshot({ swarmId: '', live: true });
    expect(resolveThreadSwarm('', { sw: makeApexSnapshot() }, {})).toBeNull();
    expect(resolveThreadSwarm('t-root', { sw: emptyStub }, {})).toBeNull();
    expect(resolveThreadSwarm('t-root', { sw: noIdStub }, {})).toBeNull();
  });

  it('prefers apex swarm over agy swarm and matches by rootThreadId or swarmId', () => {
    const apex = makeApexSnapshot({ swarmId: 'sw-a', rootThreadId: 't-1' });
    const agy = makeSnapshot({ threadId: 't-1', swarmId: 'agy-1', live: true });
    expect(resolveThreadSwarm('t-1', { 'sw-a': apex }, { 't-1': agy })).toBe(apex);
    expect(resolveThreadSwarm('sw-a', { 'sw-a': apex }, { 'sw-a': agy })).toBe(apex);
  });

  it('picks live apex swarm over stopped and newest createdAt among ties', () => {
    const stoppedNewer = makeApexSnapshot({
      swarmId: 'sw-stopped',
      rootThreadId: 't-1',
      live: false,
      createdAt: '2026-12-28T12:00:00Z',
    });
    const liveOlder = makeApexSnapshot({
      swarmId: 'sw-live-old',
      rootThreadId: 't-1',
      live: true,
      createdAt: '2026-12-28T09:00:00Z',
    });
    expect(
      resolveThreadSwarm('t-1', { a: stoppedNewer, b: liveOlder }, {}),
    ).toBe(liveOlder);

    const liveNewer = makeApexSnapshot({
      swarmId: 'sw-live-new',
      rootThreadId: 't-1',
      live: true,
      createdAt: '2026-12-28T11:00:00Z',
    });
    expect(
      resolveThreadSwarm('t-1', { a: liveOlder, b: liveNewer, c: stoppedNewer }, {}),
    ).toBe(liveNewer);

    const stoppedOlder = makeApexSnapshot({
      swarmId: 'sw-stopped-old',
      rootThreadId: 't-1',
      live: false,
      createdAt: '2026-12-28T08:00:00Z',
    });
    // Concluded/non-live apex swarms are hidden by default so closed swarms disappear from UI.
    expect(
      resolveThreadSwarm('t-1', { a: stoppedOlder, b: stoppedNewer }, {}),
    ).toBeNull();
    expect(hasLiveSwarmForThread('t-1', { a: stoppedOlder, b: stoppedNewer }, {})).toBe(false);
    expect(hasLiveSwarmForThread('t-1', { a: liveOlder }, {})).toBe(true);
    // Opt-in liveOnlyApex: false still picks newest non-live snapshot for explicit historical lookups.
    expect(
      resolveThreadSwarm('t-1', { a: stoppedOlder, b: stoppedNewer }, {}, { liveOnlyApex: false }),
    ).toBe(stoppedNewer);
  });

  it('falls back to agy swarm respecting harness, exists, and liveOnlyAgy options', () => {
    const liveAgy = makeSnapshot({ threadId: 't-agy', exists: true, live: true });
    const killedAgy = makeSnapshot({
      threadId: 't-dead',
      exists: true,
      live: false,
      workingCount: 2,
    });
    const missingAgy = makeSnapshot({ threadId: 't-miss', exists: false, live: true });

    expect(resolveThreadSwarm('t-agy', {}, { 't-agy': liveAgy })).toBe(liveAgy);
    expect(resolveThreadSwarm('t-agy', {}, { 't-agy': liveAgy }, { harness: 'agy' })).toBe(liveAgy);
    expect(resolveThreadSwarm('t-agy', {}, { 't-agy': liveAgy }, { harness: 'claude' })).toBeNull();
    expect(resolveThreadSwarm('t-agy', {}, { 't-agy': liveAgy }, { harness: 'codex' })).toBeNull();
    expect(resolveThreadSwarm('t-miss', {}, { 't-miss': missingAgy })).toBeNull();
    expect(resolveThreadSwarm('t-dead', {}, { 't-dead': killedAgy })).toBeNull();
    expect(
      resolveThreadSwarm('t-dead', {}, { 't-dead': killedAgy }, { liveOnlyAgy: false }),
    ).toBe(killedAgy);
    expect(
      resolveThreadSwarm('t-miss', {}, { 't-miss': missingAgy }, { liveOnlyAgy: false }),
    ).toBeNull();
  });
});

describe('isSwarmWorking', () => {
  it('returns true only for live existing swarms with workingCount > 0', () => {
    expect(isSwarmWorking(null)).toBe(false);
    expect(isSwarmWorking(undefined)).toBe(false);
    expect(isSwarmWorking(makeApexSnapshot({ live: true, workingCount: 2 }))).toBe(true);
    expect(isSwarmWorking(makeApexSnapshot({ live: true, workingCount: 0 }))).toBe(false);
    expect(isSwarmWorking(makeApexSnapshot({ live: false, workingCount: 2 }))).toBe(false);
    expect(isSwarmWorking(makeSnapshot({ exists: true, live: true, workingCount: 1 }))).toBe(true);
    expect(isSwarmWorking(makeSnapshot({ exists: true, live: true, workingCount: 0 }))).toBe(false);
    expect(isSwarmWorking(makeSnapshot({ exists: true, live: false, workingCount: 3 }))).toBe(false);
    expect(isSwarmWorking(makeSnapshot({ exists: false, live: true, workingCount: 2 }))).toBe(false);
  });
});

describe('resolveSwarmTabWorkingCount', () => {
  it('scopes to matching apex swarm by rootThreadId or swarmId and falls back to live AGY', () => {
    const apexLive = makeApexSnapshot({
      swarmId: 'sw-1',
      rootThreadId: 't-1',
      live: true,
      workingCount: 3,
      createdAt: '2026-12-28T10:00:00Z',
    });
    const apexLiveTie = makeApexSnapshot({
      swarmId: 'sw-1b',
      rootThreadId: 't-1',
      live: true,
      workingCount: 4,
      createdAt: '2026-12-28T09:00:00Z',
    });
    const apexDead = makeApexSnapshot({
      swarmId: 'sw-dead',
      rootThreadId: 't-2',
      live: false,
      workingCount: 5,
    });
    const agyLive = makeSnapshot({ threadId: 't-2', exists: true, live: true, workingCount: 2 });
    const agyDead = makeSnapshot({ threadId: 't-3', exists: true, live: false, workingCount: 4 });

    expect(
      resolveSwarmTabWorkingCount('t-1', { a: apexLive, b: apexLiveTie }, {}),
    ).toBe(4);
    expect(resolveSwarmTabWorkingCount('sw-1', { a: apexLive }, {})).toBe(3);
    expect(
      resolveSwarmTabWorkingCount('t-2', { d: apexDead }, { 't-2': agyLive }),
    ).toBe(2);
    expect(resolveSwarmTabWorkingCount('t-3', {}, { 't-3': agyDead })).toBe(0);
    expect(resolveSwarmTabWorkingCount('t-missing', { a: apexLive }, { 't-2': agyLive })).toBe(0);

    const apexZeroLive = makeApexSnapshot({
      swarmId: 'sw-zero',
      rootThreadId: 't-zero',
      live: true,
      workingCount: 0,
    });
    expect(
      resolveSwarmTabWorkingCount(
        't-zero',
        { z: apexZeroLive },
        { 't-zero': makeSnapshot({ threadId: 't-zero', exists: true, live: true, workingCount: 2 }) },
      ),
    ).toBe(0);
  });

  it('sums live apex and AGY swarms without double-counting shared rootThreadId', () => {
    const apex1 = makeApexSnapshot({
      swarmId: 'sw-1',
      rootThreadId: 't-shared',
      live: true,
      workingCount: 2,
    });
    const apex2 = makeApexSnapshot({
      swarmId: 'sw-2',
      rootThreadId: 't-apex-only',
      live: true,
      workingCount: 3,
    });
    const apexDead = makeApexSnapshot({
      swarmId: 'sw-dead',
      rootThreadId: 't-dead',
      live: false,
      workingCount: 9,
    });
    const agyShared = makeSnapshot({
      threadId: 't-shared',
      exists: true,
      live: true,
      workingCount: 7,
    });
    const agyOnly = makeSnapshot({
      threadId: 't-agy-only',
      exists: true,
      live: true,
      workingCount: 1,
    });
    const agyDead = makeSnapshot({
      threadId: 't-agy-dead',
      exists: true,
      live: false,
      workingCount: 5,
    });
    const agyMissing = makeSnapshot({
      threadId: 't-agy-missing',
      exists: false,
      live: true,
      workingCount: 4,
    });

    expect(
      resolveSwarmTabWorkingCount(
        undefined,
        { a: apex1, b: apex2, c: apexDead },
        {
          't-shared': agyShared,
          't-agy-only': agyOnly,
          't-agy-dead': agyDead,
          't-agy-missing': agyMissing,
        },
      ),
    ).toBe(6);
  });
});

describe('formatSwarmIndicatorStatus', () => {
  it('formats working, waiting, member counts, and idle states', () => {
    expect(formatSwarmIndicatorStatus(makeApexSnapshot({ live: true, workingCount: 2, waitingCount: 1 }))).toBe(
      '2 working',
    );
    expect(formatSwarmIndicatorStatus(makeApexSnapshot({ live: true, workingCount: 0, waitingCount: 3 }))).toBe(
      '3 waiting',
    );
    expect(formatSwarmIndicatorStatus(makeApexSnapshot({ live: true, workingCount: 0, waitingCount: 0 }))).toBe(
      'waiting',
    );
    expect(
      formatSwarmIndicatorStatus(
        makeApexSnapshot({
          live: false,
          workingCount: 2,
          waitingCount: 1,
          members: [
            { name: 'w1', role: 'swarm-worker', model: 'x', state: 'stopped', killed: false },
          ],
        }),
      ),
    ).toBe('1 member');
    expect(
      formatSwarmIndicatorStatus(
        makeSnapshot({
          live: false,
          workingCount: 0,
          waitingCount: 0,
        }),
      ),
    ).toBe('3 members');
    expect(
      formatSwarmIndicatorStatus(
        makeApexSnapshot({ live: false, workingCount: 0, waitingCount: 0, members: [] }),
      ),
    ).toBe('idle');
  });
});

describe('shouldShowContextBar', () => {
  it('covers all boolean combinations', () => {
    expect(shouldShowContextBar({ isWorker: false, subagentCount: 0, hasSwarm: false })).toBe(false);
    expect(shouldShowContextBar({ isWorker: true, subagentCount: 0, hasSwarm: false })).toBe(true);
    expect(shouldShowContextBar({ isWorker: false, subagentCount: 1, hasSwarm: false })).toBe(true);
    expect(shouldShowContextBar({ isWorker: false, subagentCount: 0, hasSwarm: true })).toBe(true);
    expect(shouldShowContextBar({ isWorker: true, subagentCount: 2, hasSwarm: false })).toBe(true);
    expect(shouldShowContextBar({ isWorker: true, subagentCount: 0, hasSwarm: true })).toBe(true);
    expect(shouldShowContextBar({ isWorker: false, subagentCount: 2, hasSwarm: true })).toBe(true);
    expect(shouldShowContextBar({ isWorker: true, subagentCount: 2, hasSwarm: true })).toBe(true);
  });
});

describe('isThreadWorkingState', () => {
  it('returns true only for non-recovering running or starting states', () => {
    expect(isThreadWorkingState('running', false)).toBe(true);
    expect(isThreadWorkingState('starting', false)).toBe(true);
    expect(isThreadWorkingState('running')).toBe(true);
    expect(isThreadWorkingState('running', true)).toBe(false);
    expect(isThreadWorkingState('starting', true)).toBe(false);
    expect(isThreadWorkingState('idle', false)).toBe(false);
    expect(isThreadWorkingState('waiting-permission', false)).toBe(false);
    expect(isThreadWorkingState('stopped', false)).toBe(false);
    expect(isThreadWorkingState('error', false)).toBe(false);
    expect(isThreadWorkingState(undefined, false)).toBe(false);
  });
});

describe('formatElapsedTurn and formatWorkingTabTitle', () => {
  it('formats elapsed durations cleanly', () => {
    expect(formatElapsedTurn(-5)).toBe('0s');
    expect(formatElapsedTurn(Number.NaN)).toBe('0s');
    expect(formatElapsedTurn(0)).toBe('0s');
    expect(formatElapsedTurn(42.9)).toBe('42s');
    expect(formatElapsedTurn(60)).toBe('1:00');
    expect(formatElapsedTurn(125)).toBe('2:05');
  });

  it('formats tooltips for recovering, reconnecting, starting, approval, running tools, and idle', () => {
    expect(formatWorkingTabTitle({ runState: 'idle' })).toBe('');
    expect(formatWorkingTabTitle({})).toBe('');
    expect(formatWorkingTabTitle({ runState: 'starting', recovering: true })).toBe('Reconnecting…');
    expect(formatWorkingTabTitle({ runState: 'running', recovering: true })).toBe('Recovering…');
    expect(formatWorkingTabTitle({ runState: 'starting' })).toBe('Starting session…');
    expect(formatWorkingTabTitle({ runState: 'waiting-permission' })).toBe('Waiting for approval…');
    expect(formatWorkingTabTitle({ runState: 'idle', awaitingAnswer: true })).toBe('Waiting for your answer…');
    expect(formatWorkingTabTitle({ runState: 'running' })).toBe('Working…');
    expect(formatWorkingTabTitle({ runState: 'running', activeToolCount: 1 })).toBe('Running 1 tool…');
    expect(
      formatWorkingTabTitle({ runState: 'running', activeToolCount: 1, activeToolTitle: 'Read file' }),
    ).toBe('Running Read file…');
    expect(
      formatWorkingTabTitle({ runState: 'running', activeToolCount: 3 }),
    ).toBe('Running 3 tools…');
    expect(
      formatWorkingTabTitle({
        runState: 'running',
        activeToolCount: 2,
        activeToolTitle: 'Run tests',
        elapsedSec: 65,
      }),
    ).toBe('Running 2 tools · Run tests · 1:05');

    const longTool = 'a'.repeat(60);
    expect(
      formatWorkingTabTitle({
        runState: 'running',
        activeToolCount: 1,
        activeToolTitle: longTool,
        elapsedSec: 12,
      }),
    ).toBe(`Running ${'a'.repeat(43)}… · 12s`);
  });
});

describe('swarm zoom helpers', () => {
  it('exports expected zoom constants', () => {
    expect(SWARM_ZOOM_MIN).toBe(0.7);
    expect(SWARM_ZOOM_MAX).toBe(1.5);
    expect(SWARM_ZOOM_STEP).toBe(0.1);
    expect(SWARM_ZOOM_DEFAULT).toBe(1);
    expect(SWARM_ZOOM_STORAGE_KEY).toBe('apexcode.swarm.zoom');
  });

  it('clamps, rounds to 2 decimals, and handles non-finite inputs', () => {
    expect(clampSwarmZoom(1)).toBe(1);
    expect(clampSwarmZoom(0.7)).toBe(0.7);
    expect(clampSwarmZoom(1.5)).toBe(1.5);
    expect(clampSwarmZoom(0.5)).toBe(0.7);
    expect(clampSwarmZoom(2.1)).toBe(1.5);
    expect(clampSwarmZoom(1.124)).toBe(1.12);
    expect(clampSwarmZoom(1.126)).toBe(1.13);
    expect(clampSwarmZoom(Number.NaN)).toBe(1);
    expect(clampSwarmZoom(Number.POSITIVE_INFINITY)).toBe(1);
    expect(clampSwarmZoom(Number.NEGATIVE_INFINITY)).toBe(1);
  });

  it('steps zoom cleanly without floating-point drift and respects 70%-150% bounds', () => {
    expect(stepSwarmZoom(1.0, 0.1)).toBe(1.1);
    expect(stepSwarmZoom(1.1, 0.1)).toBe(1.2);
    expect(stepSwarmZoom(1.2, -0.1)).toBe(1.1);
    expect(stepSwarmZoom(0.7, 0.1)).toBe(0.8);
    expect(stepSwarmZoom(0.8, 0.1)).toBe(0.9);
    expect(stepSwarmZoom(1.4, 0.1)).toBe(1.5);
    expect(stepSwarmZoom(1.5, 0.1)).toBe(1.5);
    expect(stepSwarmZoom(0.7, -0.1)).toBe(0.7);
    expect(stepSwarmZoom(Number.NaN, 0.1)).toBe(1.1);
    expect(stepSwarmZoom(1.2, Number.NaN)).toBe(1.2);
  });

  it('loads and saves zoom safely across valid, invalid, missing, and throwing storage', () => {
    const data = new Map<string, string>();
    const memoryStorage = {
      getItem: (key: string) => data.get(key) ?? null,
      setItem: (key: string, value: string) => {
        data.set(key, value);
      },
    };

    expect(loadSwarmZoom(null)).toBe(1);
    expect(loadSwarmZoom(memoryStorage)).toBe(1);

    saveSwarmZoom(1.3, memoryStorage);
    expect(data.get(SWARM_ZOOM_STORAGE_KEY)).toBe('1.3');
    expect(loadSwarmZoom(memoryStorage)).toBe(1.3);

    saveSwarmZoom(9, memoryStorage);
    expect(data.get(SWARM_ZOOM_STORAGE_KEY)).toBe('1.5');
    expect(loadSwarmZoom(memoryStorage)).toBe(1.5);

    saveSwarmZoom(0.2, memoryStorage);
    expect(data.get(SWARM_ZOOM_STORAGE_KEY)).toBe('0.7');
    expect(loadSwarmZoom(memoryStorage)).toBe(0.7);

    saveSwarmZoom(Number.NaN, memoryStorage);
    expect(data.get(SWARM_ZOOM_STORAGE_KEY)).toBe('1');

    data.set(SWARM_ZOOM_STORAGE_KEY, 'not-a-number');
    expect(loadSwarmZoom(memoryStorage)).toBe(1);

    data.set(SWARM_ZOOM_STORAGE_KEY, '2.4');
    expect(loadSwarmZoom(memoryStorage)).toBe(1.5);

    data.set(SWARM_ZOOM_STORAGE_KEY, '0.1');
    expect(loadSwarmZoom(memoryStorage)).toBe(0.7);

    const throwingStorage = {
      getItem: () => {
        throw new Error('security error');
      },
      setItem: () => {
        throw new Error('quota exceeded');
      },
    };
    expect(loadSwarmZoom(throwingStorage)).toBe(1);
    expect(() => saveSwarmZoom(1.2, throwingStorage)).not.toThrow();
    expect(() => saveSwarmZoom(1.2, null)).not.toThrow();
  });
});

describe('remote swarms in the shared map', () => {
  const lock = (fencingToken: number, clientId = 'c2') => ({
    lockId: '', swarmId: 's1', clientId, acquiredAt: '', heartbeatAt: '',
    expiresAt: new Date(Date.now() + 60_000).toISOString(), ttlSeconds: 60, fencingToken,
  });
  // The remote host calls its own thread t5, and so do we for something unrelated.
  const remote = (overrides: Partial<ApexSwarmSnapshot> = {}) => makeApexSnapshot({
    swarmId: 's1', rootThreadId: 't5', live: true, powerState: 'awake',
    posts: [{ seq: 1, agent: 'a', text: 'hi' }] as ApexSwarmSnapshot['posts'], ...overrides,
  });
  const bare = (overrides: Partial<ApexSwarmSnapshot> = {}) => makeApexSnapshot({
    swarmId: 's1', partial: true, live: false, members: [], posts: [], ...overrides,
  });
  const attached = { threadId: 't9', remoteHostId: 'h1', remoteSwarmId: 's1' };

  function setup() {
    const threads: Array<typeof attached> = [];
    const relay = createHostSwarmRelay(() => threads);
    const sent: ApexSwarmSnapshot[] = [];
    relay.subscribe((snap) => sent.push(snap));
    const list = (...snaps: ApexSwarmSnapshot[]) => relay.listed('h1', snaps, relay.mark());
    return { threads, relay, sent, list };
  }

  it('links a remote swarm to the attached local thread, never to the host’s thread id', () => {
    expect(linkHostSwarm(remote(), 'h1', [attached])).toMatchObject({ hostId: 'h1', rootThreadId: 't9' });
    const unattached = linkHostSwarm(remote(), 'h1', [
      { threadId: 't5' }, { ...attached, remoteHostId: 'h2' }, { ...attached, remoteSwarmId: 's2' },
    ]);
    expect(unattached.rootThreadId).toBeUndefined();
    expect(linkHostSwarm(remote(), 'local', [attached])).toMatchObject({ hostId: 'local', rootThreadId: 't5' });
    // A host id already on the snapshot wins over the call argument.
    expect(linkHostSwarm(remote({ hostId: 'h1' }), 'local', [attached]).rootThreadId).toBe('t9');
  });

  it('relinks and resends when a hosted thread appears or goes away', () => {
    const { threads, relay, sent, list } = setup();
    list(remote());
    threads.push(attached);
    relay.relink();
    relay.relink();
    threads.length = 0;
    relay.relink();
    expect(sent.map((s) => s.rootThreadId)).toEqual([undefined, 't9', undefined]);
  });

  it('merges a bare response before sending it on, and holds one it cannot merge', () => {
    const { relay, sent, list } = setup();
    const returned = relay.received(bare({ powerState: 'sleeping' }), 'h1');
    expect(returned).toMatchObject({ partial: true, hostId: 'h1' });
    expect(sent).toEqual([]);
    list(remote({ lock: lock(3) }));
    relay.received(bare({ powerState: 'sleeping' }), 'h1');
    expect(sent.at(-1)).toMatchObject({ live: true, powerState: 'sleeping', lock: { fencingToken: 3 } });
    expect(sent.at(-1)?.posts).toHaveLength(1);
    expect(sent.at(-1)?.partial).toBeUndefined();
  });

  it('keeps a recorded lock action through a later bare response', () => {
    const { relay, sent, list } = setup();
    list(remote());
    relay.setLock('h1', 's1', lock(4, 'me'));
    relay.received(bare(), 'h1');
    expect(sent.at(-1)?.lock).toMatchObject({ clientId: 'me', fencingToken: 4 });
  });

  it('ignores late replies', () => {
    const { relay, sent, list } = setup();
    list(remote({ lock: lock(5) }));
    list(remote({ lock: lock(4) }));
    expect(sent).toHaveLength(1);

    const early = relay.mark();
    relay.received(remote({ lock: lock(5), powerState: 'sleeping' }), 'h1');
    relay.listed('h1', [remote({ lock: lock(5) })], early);
    // A list that started before the swarm was last heard of can't declare it gone either.
    relay.listed('h1', [], early);
    expect(sent.at(-1)).toMatchObject({ live: true, powerState: 'sleeping' });
    expect(sent).toHaveLength(2);
  });

  it('retires swarms that left their host, and swarms of removed hosts', () => {
    const { relay, sent, list } = setup();
    relay.setHosts(['h1', 'h2']);
    list(remote());
    list();
    expect(sent.at(-1)).toMatchObject({ swarmId: 's1', hostId: 'h1', live: false });

    list(remote());
    relay.setHosts(['h2']);
    expect(sent.at(-1)).toMatchObject({ live: false });
    const count = sent.length;
    list(remote()); // Was still in flight when the host was removed.
    expect(sent).toHaveLength(count);
  });

  it('does not let a remote duplicate replace or remove a local swarm', () => {
    const local = remote({ hostId: 'local' });
    for (const live of [true, false]) {
      expect(foldApexSwarm(local, remote({ hostId: 'h1', live }))).toBe(local);
    }
    expect(foldApexSwarm(local, remote({ hostId: 'local', live: false })).live).toBe(false);
    const viaLan = remote({ hostId: 'h1' });
    expect(foldApexSwarm(viaLan, remote({ hostId: 'h2', live: false }))).toBe(viaLan);
    expect(foldApexSwarm(viaLan, remote({ hostId: 'h1', live: false })).live).toBe(false);
  });

  it('carries remote entries across a reload of the local list', () => {
    const current = {
      a: remote({ swarmId: 'a', hostId: 'h1' }), b: remote({ swarmId: 'b', hostId: 'local' }),
      c: remote({ swarmId: 'c', hostId: 'h1' }),
    };
    const reloaded = { c: remote({ swarmId: 'c' }) };
    const next = keepRemoteSwarms(current, reloaded);
    expect(Object.keys(next).sort()).toEqual(['a', 'c']);
    expect(next.c).toBe(reloaded.c);
  });
});

describe('asking a host about a stale lock again', () => {
  const now = Date.parse('2026-01-01T00:10:00Z');
  const lock = {
    lockId: '', swarmId: 's1', clientId: 'c2', acquiredAt: '', heartbeatAt: '',
    expiresAt: '2026-01-01T00:00:00Z', ttlSeconds: 60, fencingToken: 3,
  };
  const info = (threadId: string, overrides: Partial<ThreadInfo> = {}) => ({
    threadId, remoteHostId: 'h1', remoteSwarmId: 's1', swarmLock: lock, ...overrides,
  }) as ThreadInfo;
  const fresh = { ...lock, expiresAt: '2026-01-01T00:10:40Z' };

  it('groups foreign locks by host and leaves owned and unlocked threads alone', () => {
    const { due, delay } = planSwarmLockRereads([
      info('a'),
      info('b', { swarmLock: fresh }),
      info('c', { remoteHostId: 'h2', swarmLock: fresh }),
      info('d', { remoteHostId: 'h3', lockOwned: true }),
      info('e', { remoteHostId: 'h4', swarmLock: null }),
    ], new Map(), now);
    expect([...due.keys()]).toEqual(['h1']);
    expect(due.get('h1')?.map((i) => i.threadId)).toEqual(['a', 'b']);
    expect(delay).toBe(0);
  });

  it('waits 15 s between attempts on one host, whether or not they worked', () => {
    const attempts = new Map([['h1', now - 5_000]]);
    expect(planSwarmLockRereads([info('a')], attempts, now)).toEqual({ due: new Map(), delay: 10_000 });
    expect(planSwarmLockRereads([info('a')], attempts, now + 10_000).due.size).toBe(1);
    expect(planSwarmLockRereads([], attempts, now).delay).toBeNull();
  });

  it('times a listed host by its stalest lock, with the same spacing', () => {
    const swarms = [makeApexSnapshot({ lock: fresh }), makeApexSnapshot({ lock: null })];
    expect(swarmListRecheckDelay(swarms, 'me', 0, now)).toBe(40_000);
    expect(swarmListRecheckDelay([makeApexSnapshot({ lock })], 'me', now - 1_000, now)).toBe(14_000);
    expect(swarmListRecheckDelay([makeApexSnapshot({ lock: null })], 'me', 0, now)).toBeNull();
  });

  it('never lets an older lock replace a newer one', () => {
    const newer = { ...lock, fencingToken: 4 };
    expect(isOlderSwarmLock(lock, newer)).toBe(true);
    expect(isOlderSwarmLock(newer, lock)).toBe(false);
    expect(isOlderSwarmLock(null, newer)).toBe(false);
    const cached = makeApexSnapshot({ swarmId: 's1', hostId: 'h1', lock: newer });
    const reread = makeApexSnapshot({ swarmId: 's1', hostId: 'h1', lock });
    expect(refreshListedSwarms([cached], [reread])).toEqual([cached]);
    expect(refreshListedSwarms([reread], [cached])[0].lock).toBe(newer);
    expect(refreshListedSwarms([cached], [])).toEqual([]);
  });
});
