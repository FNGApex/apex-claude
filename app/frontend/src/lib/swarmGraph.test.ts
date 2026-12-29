import { describe, expect, it } from 'vitest';
import {
  buildSwarmRadialGraph,
  computeEdgeGeometry,
  computeGraphHighlight,
  detectCoreRole,
  layoutSwarmRadialGraph,
  normalizeGraphActorName,
  type PositionedRadialNode,
} from './swarmGraph';
import type {
  AgySwarmSnapshot,
  ApexSwarmSnapshot,
  SwarmHardwareSnapshot,
  SwarmHardwareToolRequest,
} from './types';

function makeWatchdog(overrides: Partial<SwarmHardwareSnapshot> = {}): SwarmHardwareSnapshot {
  return {
    timestamp: '2026-12-28T10:00:00Z',
    cpuCount: 8,
    load1: 3.4,
    load5: 2.8,
    load15: 2.1,
    loadPerCpu: 0.425,
    cpuPercent: 42.5,
    ramTotalGb: 32,
    ramFreeGb: 10.2,
    ramUsedPercent: 68.4,
    diskFreeGb: 120,
    diskTotalGb: 500,
    activeLeases: 2,
    queuedWaiters: 0,
    activeCheckouts: 2,
    throttled: false,
    ...overrides,
  };
}

function makeApexSnapshot(overrides: Partial<ApexSwarmSnapshot> = {}): ApexSwarmSnapshot {
  return {
    swarmId: 'sw-apex-radial',
    title: 'Radial Graph Test Swarm',
    backend: 'apex-swarmd',
    rootThreadId: 't-root',
    repoPaths: ['/repo/app'],
    createdAt: '2026-12-28T10:00:00Z',
    live: true,
    elastic: true,
    workingCount: 2,
    waitingCount: 2,
    stoppedCount: 0,
    killedCount: 0,
    postCount: 0,
    members: [
      {
        name: 'swarm-orch',
        role: 'swarm-orchestrator',
        harness: 'claude',
        model: 'opus',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'hw-watchdog',
        role: 'hardware-watchdog',
        harness: 'codex',
        model: 'default',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'merge-app',
        role: 'merge-resolver',
        harness: 'codex',
        model: 'default',
        state: 'waiting',
        killed: false,
      },
    ],
    posts: [],
    features: [],
    mergeQueue: [],
    pendingHitlCount: 0,
    reflectionCount: 0,
    ...overrides,
  };
}

function makeAgySnapshot(overrides: Partial<AgySwarmSnapshot> = {}): AgySwarmSnapshot {
  return {
    threadId: 't-agy-1',
    sessionId: 'sess-agy-1',
    swarmId: 'sw-agy-1',
    exists: true,
    title: 'Native AGY Swarm',
    backend: 'agy',
    live: true,
    workingCount: 1,
    waitingCount: 2,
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
        name: 'ui-worker',
        conversationId: 'c-ui',
        role: 'worker',
        state: 'working',
        model: 'gemini-helium',
        killed: false,
      },
      {
        name: 'api-worker',
        conversationId: 'c-api',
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

function minPairwiseDistance(nodes: PositionedRadialNode[]): number {
  let min = Infinity;
  for (let i = 0; i < nodes.length; i += 1) {
    for (let j = i + 1; j < nodes.length; j += 1) {
      const dist = Math.hypot(nodes[i].x - nodes[j].x, nodes[i].y - nodes[j].y);
      if (dist < min) min = dist;
    }
  }
  return min;
}

const edgeKey = (from: string, to: string) => `${from}\u0000${to}`;

describe('detectCoreRole and normalizeGraphActorName', () => {
  it('classifies apex core roles and normalizes HITL aliases', () => {
    expect(detectCoreRole('hitl', undefined, 'apex')).toBe('hitl');
    expect(detectCoreRole('operator', undefined, 'apex')).toBe('hitl');
    expect(detectCoreRole('User', undefined, 'apex')).toBe('hitl');
    expect(detectCoreRole('human', undefined, 'apex')).toBe('hitl');
    expect(detectCoreRole('swarm-orch', undefined, 'apex')).toBe('swarm-orchestrator');
    expect(detectCoreRole('custom-lead', 'swarm-orchestrator', 'apex')).toBe('swarm-orchestrator');
    expect(detectCoreRole('hw-watchdog', undefined, 'apex')).toBe('hardware-watchdog');
    expect(detectCoreRole('merge-repo-a', undefined, 'apex')).toBe('merge-resolver');
    expect(detectCoreRole('merge_core', undefined, 'apex')).toBe('merge-resolver');
    expect(detectCoreRole('fo-feat-001', 'feature-orchestrator', 'apex')).toBeUndefined();
    expect(detectCoreRole('w-radial-graph', 'swarm-worker', 'apex')).toBeUndefined();

    expect(normalizeGraphActorName('@operator', 'apex')).toBe('hitl');
    expect(normalizeGraphActorName('  @Human ', 'apex')).toBe('hitl');
    expect(normalizeGraphActorName('@fo-feat-001', 'apex')).toBe('fo-feat-001');
  });

  it('classifies only coordinator as core in agy mode', () => {
    expect(detectCoreRole('coordinator', undefined, 'agy')).toBe('coordinator');
    expect(detectCoreRole('lead', 'coordinator', 'agy')).toBe('coordinator');
    expect(detectCoreRole('hitl', undefined, 'agy')).toBeUndefined();
    expect(detectCoreRole('hw-watchdog', undefined, 'agy')).toBeUndefined();
    expect(detectCoreRole('merge-app', undefined, 'agy')).toBeUndefined();
    expect(normalizeGraphActorName('@operator', 'agy')).toBe('operator');
  });
});

describe('buildSwarmRadialGraph — Core Hub synthesis', () => {
  it('places hitl (normalized aliases), swarm-orch, hw-watchdog with summary/throttled, and multiple merge resolvers in depth 0', () => {
    const snap = makeApexSnapshot({
      pendingHitlCount: 2,
      watchdog: makeWatchdog({ load1: 6.24, cpuCount: 8, ramUsedPercent: 81.6, throttled: true }),
      members: [
        {
          name: 'swarm-orch',
          role: 'swarm-orchestrator',
          harness: 'claude',
          model: 'opus',
          state: 'working',
          killed: false,
        },
        {
          name: 'merge-alpha',
          role: 'merge-resolver',
          harness: 'codex',
          model: 'default',
          state: 'waiting',
          killed: false,
        },
      ],
      posts: [
        { seq: 1, agent: 'operator', text: 'Go ahead', mentions: ['swarm-orch'] },
        { seq: 2, agent: 'user', text: 'Check RAM', mentions: ['hw-watchdog'] },
        { seq: 3, agent: 'human', text: 'Ship it', mentions: ['merge-alpha'] },
      ],
      mergeQueue: [
        {
          id: 'mr-1',
          featureId: 'feat-1',
          repoPath: '/repo/beta',
          branch: 'swarm/feat-1',
          baseBranch: 'main',
          submittedBy: 'fo-1',
          resolverName: 'merge-beta',
          status: 'reviewing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:00:00Z',
        },
      ],
    });

    const graph = buildSwarmRadialGraph(snap);
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));

    expect(byName.operator).toBeUndefined();
    expect(byName.user).toBeUndefined();
    expect(byName.human).toBeUndefined();

    expect(byName.hitl).toMatchObject({
      isCore: true,
      coreRole: 'hitl',
      role: 'hitl',
      state: 'working',
      killed: false,
      depth: 0,
      firstSeenSeq: 0,
      postCount: 3,
    });
    expect(byName['swarm-orch']).toMatchObject({
      isCore: true,
      coreRole: 'swarm-orchestrator',
      depth: 0,
      firstSeenSeq: 0,
    });
    expect(byName['hw-watchdog']).toMatchObject({
      isCore: true,
      coreRole: 'hardware-watchdog',
      depth: 0,
      firstSeenSeq: 0,
      throttled: true,
      watchdogSummary: 'CPU 6.2/8c · RAM 82%',
    });
    expect(byName['merge-alpha']).toMatchObject({
      isCore: true,
      coreRole: 'merge-resolver',
      depth: 0,
      firstSeenSeq: 0,
    });
    expect(byName['merge-beta']).toMatchObject({
      isCore: true,
      coreRole: 'merge-resolver',
      state: 'working',
      depth: 0,
      firstSeenSeq: 0,
    });
    expect(graph.hubNames).toEqual([
      'hitl',
      'swarm-orch',
      'hw-watchdog',
      'merge-alpha',
      'merge-beta',
    ]);
  });

  it('sets hitl to waiting when pendingHitlCount is 0 and never marks hitl stopped', () => {
    const snap = makeApexSnapshot({
      pendingHitlCount: 0,
      members: [
        {
          name: 'operator',
          role: 'worker',
          state: 'stopped',
          killed: true,
        },
      ],
    });
    const graph = buildSwarmRadialGraph(snap);
    const hitl = graph.nodes.find((n) => n.name === 'hitl');
    expect(hitl).toMatchObject({
      isCore: true,
      coreRole: 'hitl',
      state: 'waiting',
      killed: false,
      depth: 0,
    });
  });
});

describe('buildSwarmRadialGraph — depth & parent assignment', () => {
  it('assigns feature-orchestrator depth 1, owned workers depth 2, mention chains depth 3+, and BFS fallback', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        {
          name: 'fo-auth',
          role: 'feature-orchestrator',
          featureId: 'feat-auth',
          branch: 'swarm/feat-auth',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-auth-1',
          role: 'swarm-worker',
          featureId: 'feat-auth',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-auth-2',
          role: 'swarm-worker',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-chain-3',
          role: 'swarm-worker',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-chain-4',
          role: 'swarm-worker',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-orphan',
          role: 'swarm-worker',
          state: 'waiting',
          killed: false,
        },
      ],
      features: [
        {
          id: 'feat-auth',
          title: 'Auth',
          prompt: 'Build auth',
          repoPath: '/repo/app',
          branch: 'swarm/feat-auth',
          orchestratorName: 'fo-auth',
          workerNames: ['w-auth-1', 'w-auth-2'],
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:00:00Z',
        },
      ],
      posts: [
        { seq: 1, agent: 'swarm-orch', text: 'Kickoff', mentions: ['fo-auth'] },
        { seq: 2, agent: 'fo-auth', text: 'Start worker', mentions: ['w-auth-1'] },
        { seq: 3, agent: 'w-auth-1', text: 'Hand off review', mentions: ['w-chain-3'] },
        { seq: 4, agent: 'w-chain-3', text: 'Check lint', mentions: ['w-chain-4'] },
      ],
    });

    const graph = buildSwarmRadialGraph(snap);
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));

    expect(byName['fo-auth']).toMatchObject({ depth: 1, parentName: 'swarm-orch' });
    expect(byName['w-auth-1']).toMatchObject({ depth: 2, parentName: 'fo-auth' });
    expect(byName['w-auth-2']).toMatchObject({ depth: 2, parentName: 'fo-auth' });
    expect(byName['w-chain-3']).toMatchObject({ depth: 3, parentName: 'w-auth-1' });
    expect(byName['w-chain-4']).toMatchObject({ depth: 4, parentName: 'w-chain-3' });
    expect(byName['w-orphan']).toMatchObject({ depth: 1, parentName: 'swarm-orch' });
    expect(graph.maxDepth).toBe(4);
  });

  it('prefers non-merger/non-watchdog parents over secondary core nodes during mention fallback', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        { name: 'fo-1', role: 'feature-orchestrator', state: 'working', killed: false },
        { name: 'w-sub', role: 'swarm-worker', state: 'working', killed: false },
      ],
      posts: [
        { seq: 1, agent: 'merge-app', text: 'Earlier merge ping', mentions: ['w-sub'] },
        { seq: 2, agent: 'fo-1', text: 'Actual parent brief', mentions: ['w-sub'] },
      ],
    });
    const graph = buildSwarmRadialGraph(snap);
    const sub = graph.nodes.find((n) => n.name === 'w-sub');
    expect(sub).toMatchObject({ depth: 2, parentName: 'fo-1' });
  });
});

describe('buildSwarmRadialGraph — edge synthesis', () => {
  it('synthesizes mention (@all + self-ignored), delegation, merge-submit/verdict, and watchdog edges', () => {
    const toolRequests: SwarmHardwareToolRequest[] = [
      {
        id: 'tr-1',
        requestedBy: 'w-build',
        toolName: 'cargo-test',
        purpose: 'Run full tests',
        status: 'approved',
        createdAt: '2026-12-28T10:02:00Z',
      },
    ];

    const snap = makeApexSnapshot({
      watchdog: makeWatchdog(),
      members: [
        ...makeApexSnapshot().members,
        {
          name: 'fo-core',
          role: 'feature-orchestrator',
          featureId: 'feat-core',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-build',
          role: 'swarm-worker',
          featureId: 'feat-core',
          state: 'working',
          killed: false,
        },
      ],
      features: [
        {
          id: 'feat-core',
          title: 'Core',
          prompt: 'Build core',
          repoPath: '/repo/app',
          branch: 'swarm/feat-core',
          orchestratorName: 'fo-core',
          workerNames: ['w-build'],
          status: 'in_merge_review',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:03:00Z',
        },
      ],
      mergeQueue: [
        {
          id: 'mr-queued',
          featureId: 'feat-core',
          repoPath: '/repo/app',
          branch: 'swarm/feat-core',
          baseBranch: 'main',
          submittedBy: 'fo-core',
          resolverName: 'merge-app',
          status: 'approved',
          createdAt: '2026-12-28T10:03:00Z',
          updatedAt: '2026-12-28T10:04:00Z',
        },
      ],
      posts: [
        {
          seq: 1,
          agent: 'swarm-orch',
          text: 'Broadcast',
          mentions: ['@all', 'swarm-orch'],
        },
        {
          seq: 2,
          agent: 'fo-core',
          text: 'Second ping',
          mentions: ['w-build'],
        },
        {
          seq: 3,
          agent: 'fo-core',
          text: 'Third ping',
          mentions: ['w-build'],
        },
      ],
    });

    const graph = buildSwarmRadialGraph(snap, { toolRequests });
    const edgeMap = Object.fromEntries(graph.edges.map((e) => [edgeKey(e.from, e.to), e]));

    // Self-edge ignored
    expect(edgeMap[edgeKey('swarm-orch', 'swarm-orch')]).toBeUndefined();

    // Delegation: hitl -> swarm-orch
    expect(edgeMap[edgeKey('hitl', 'swarm-orch')]).toMatchObject({
      kind: 'delegation',
      structural: true,
      mentionCount: 0,
      count: 1,
    });

    // Mention merged with delegation does not inflate mentionCount
    expect(edgeMap[edgeKey('swarm-orch', 'fo-core')]).toMatchObject({
      kind: 'mention',
      structural: false,
      mentionCount: 1,
      count: 1,
      lastSeq: 1,
    });
    expect(edgeMap[edgeKey('swarm-orch', 'fo-core')].kinds).toEqual(
      expect.arrayContaining(['mention', 'delegation']),
    );

    // Multiple mentions accumulate count & lastSeq
    expect(edgeMap[edgeKey('fo-core', 'w-build')]).toMatchObject({
      kind: 'mention',
      mentionCount: 2,
      count: 2,
      lastSeq: 3,
    });
    expect(edgeMap[edgeKey('fo-core', 'w-build')].kinds).toEqual(
      expect.arrayContaining(['mention', 'delegation']),
    );

    // Merge submit & verdict
    expect(edgeMap[edgeKey('fo-core', 'merge-app')]).toMatchObject({
      kind: 'merge-submit',
      structural: true,
    });
    expect(edgeMap[edgeKey('merge-app', 'fo-core')]).toMatchObject({
      kind: 'merge-verdict',
      structural: true,
    });

    // Watchdog tool request
    expect(edgeMap[edgeKey('w-build', 'hw-watchdog')]).toMatchObject({
      kind: 'watchdog',
      structural: true,
    });
  });

  it('omits merge-verdict when merge request is still queued or reviewing', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        { name: 'fo-q', role: 'feature-orchestrator', state: 'working', killed: false },
      ],
      mergeQueue: [
        {
          id: 'mr-1',
          featureId: 'feat-q',
          repoPath: '/repo/app',
          branch: 'swarm/feat-q',
          baseBranch: 'main',
          submittedBy: 'fo-q',
          resolverName: 'merge-app',
          status: 'reviewing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:00:00Z',
        },
      ],
    });
    const graph = buildSwarmRadialGraph(snap);
    const edgeMap = Object.fromEntries(graph.edges.map((e) => [edgeKey(e.from, e.to), e]));
    expect(edgeMap[edgeKey('fo-q', 'merge-app')]?.kind).toBe('merge-submit');
    expect(edgeMap[edgeKey('merge-app', 'fo-q')]).toBeUndefined();
  });
});

describe('buildSwarmRadialGraph — replay maxSeq & hideKilled', () => {
  const replaySnap = makeApexSnapshot({
    members: [
      ...makeApexSnapshot().members,
      {
        name: 'fo-1',
        role: 'feature-orchestrator',
        featureId: 'feat-1',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-live',
        role: 'swarm-worker',
        featureId: 'feat-1',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-done',
        role: 'swarm-worker',
        featureId: 'feat-1',
        state: 'killed',
        killed: true,
      },
    ],
    features: [
      {
        id: 'feat-1',
        title: 'Replay feature',
        prompt: 'Replay',
        repoPath: '/repo/app',
        branch: 'swarm/feat-1',
        orchestratorName: 'fo-1',
        workerNames: ['w-live', 'w-done'],
        status: 'implementing',
        createdAt: '2026-12-28T10:00:00Z',
        updatedAt: '2026-12-28T10:04:00Z',
      },
    ],
    posts: [
      { seq: 1, agent: 'swarm-orch', text: 'Start feature', mentions: ['fo-1'] },
      { seq: 2, agent: 'fo-1', text: 'Spawn w-live', mentions: ['w-live'] },
      { seq: 3, agent: 'fo-1', text: 'Spawn w-done', mentions: ['w-done'] },
    ],
  });

  it('progressively reveals nodes outward as maxSeq advances while preserving full maxSeq', () => {
    const g0 = buildSwarmRadialGraph(replaySnap, { maxSeq: 0 });
    expect(g0.maxSeq).toBe(3);
    expect(g0.nodes.every((n) => n.isCore)).toBe(true);
    expect(g0.nodes.map((n) => n.name)).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);

    const g1 = buildSwarmRadialGraph(replaySnap, { maxSeq: 1 });
    expect(g1.nodes.find((n) => n.name === 'fo-1')).toMatchObject({ depth: 1, firstSeenSeq: 1 });
    expect(g1.nodes.find((n) => n.name === 'w-live')).toBeUndefined();

    const g2 = buildSwarmRadialGraph(replaySnap, { maxSeq: 2 });
    expect(g2.nodes.find((n) => n.name === 'w-live')).toMatchObject({
      depth: 2,
      parentName: 'fo-1',
      firstSeenSeq: 2,
    });
    expect(g2.nodes.find((n) => n.name === 'w-done')).toBeUndefined();

    const gFull = buildSwarmRadialGraph(replaySnap);
    expect(gFull.nodes.find((n) => n.name === 'w-done')).toBeUndefined();
    expect(gFull.hiddenKilledCount).toBe(1);
    expect(gFull.hiddenFinishedFeatureCount).toBe(0);

    const gWithFinished = buildSwarmRadialGraph(replaySnap, { showFinished: true });
    expect(gWithFinished.hiddenKilledCount).toBe(0);
    expect(gWithFinished.nodes.find((n) => n.name === 'w-done')).toMatchObject({
      killed: true,
      firstSeenSeq: 3,
    });
  });

  it('hides killed non-core leaves when hideKilled is true and reports hiddenKilledCount', () => {
    const graph = buildSwarmRadialGraph(replaySnap, { hideKilled: true });
    expect(graph.hiddenKilledCount).toBe(1);
    expect(graph.nodes.find((n) => n.name === 'w-done')).toBeUndefined();
    expect(graph.nodes.find((n) => n.name === 'w-live')).toBeDefined();
    expect(graph.hubNames).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);
  });
});

describe('layoutSwarmRadialGraph — collision-free coordinates & dynamic viewBox', () => {
  it('lays out a 4-node idle apex Core Hub with swarm-orch centered and balanced satellites', () => {
    const graph = buildSwarmRadialGraph(makeApexSnapshot());
    const layout = layoutSwarmRadialGraph(graph);

    expect(layout.centerX).toBe(0);
    expect(layout.centerY).toBe(0);
    expect(layout.nodeMap['swarm-orch'].x).toBeCloseTo(0, 5);
    expect(layout.nodeMap['swarm-orch'].y).toBeCloseTo(0, 5);
    // hitl at top (-pi/2)
    expect(layout.nodeMap.hitl.x).toBeCloseTo(0, 5);
    expect(layout.nodeMap.hitl.y).toBeLessThan(0);
    expect(minPairwiseDistance(layout.nodes)).toBeGreaterThanOrEqual(72);
    expect(layout.rings).toHaveLength(1);
  });

  it('lays out a 16-node multi-feature swarm (3 feature orchestrators x 4 workers) with zero collisions and expanding viewBox', () => {
    const smallLayout = layoutSwarmRadialGraph(buildSwarmRadialGraph(makeApexSnapshot()));

    const members = [...makeApexSnapshot().members];
    const features: ApexSwarmSnapshot['features'] = [];
    const posts: ApexSwarmSnapshot['posts'] = [];
    let seq = 1;

    for (let f = 1; f <= 3; f += 1) {
      const foName = `fo-feat-${f}`;
      const workerNames: string[] = [];
      members.push({
        name: foName,
        role: 'feature-orchestrator',
        featureId: `feat-${f}`,
        state: 'working',
        killed: false,
      });
      posts.push({ seq: seq++, agent: 'swarm-orch', text: `Launch ${foName}`, mentions: [foName] });

      for (let w = 1; w <= 4; w += 1) {
        const wName = `w-f${f}-${w}`;
        workerNames.push(wName);
        members.push({
          name: wName,
          role: 'swarm-worker',
          featureId: `feat-${f}`,
          state: 'working',
          killed: false,
        });
        posts.push({ seq: seq++, agent: foName, text: `Assign ${wName}`, mentions: [wName] });
      }

      features.push({
        id: `feat-${f}`,
        title: `Feature ${f}`,
        prompt: `Implement feature ${f}`,
        repoPath: '/repo/app',
        branch: `swarm/feat-${f}`,
        orchestratorName: foName,
        workerNames,
        status: 'implementing',
        createdAt: '2026-12-28T10:00:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      });
    }

    const graph = buildSwarmRadialGraph(makeApexSnapshot({ members, features, posts }));
    expect(graph.nodes).toHaveLength(19); // 4 core + 3 FO + 12 workers

    const layout = layoutSwarmRadialGraph(graph);
    expect(minPairwiseDistance(layout.nodes)).toBeGreaterThanOrEqual(72);

    // Strictly increasing rings
    expect(layout.rings).toHaveLength(3);
    for (let i = 1; i < layout.rings.length; i += 1) {
      expect(layout.rings[i].radius).toBeGreaterThan(layout.rings[i - 1].radius);
    }

    // Dynamic viewBox expands relative to the small 4-node hub
    expect(layout.viewBox.width).toBeGreaterThan(smallLayout.viewBox.width);
    expect(layout.viewBox.height).toBeGreaterThan(smallLayout.viewBox.height);
    // Symmetric around (0, 0)
    expect(layout.viewBox.x).toBe(-layout.viewBox.width / 2);
    expect(layout.viewBox.y).toBe(-layout.viewBox.height / 2);
  });
});

describe('buildSwarmRadialGraph — auto-removal of finished features', () => {
  const mixedSnap = makeApexSnapshot({
    watchdog: makeWatchdog(),
    members: [
      ...makeApexSnapshot().members,
      {
        name: 'fo-1',
        role: 'feature-orchestrator',
        featureId: 'feat-1',
        branch: 'swarm/feat-1',
        state: 'stopped',
        killed: true,
      },
      {
        name: 'w-f1-by-id',
        role: 'swarm-worker',
        featureId: 'feat-1',
        state: 'stopped',
        killed: true,
      },
      {
        name: 'w-f1-by-name',
        role: 'swarm-worker',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f1-branch-exact',
        role: 'swarm-worker',
        branch: 'swarm/feat-1',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f1-branch-worker',
        role: 'swarm-worker',
        branch: 'swarm/feat-1--w-branch',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f1-branch-sub',
        role: 'swarm-worker',
        branch: 'swarm/feat-1/sub',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'fo-10',
        role: 'feature-orchestrator',
        featureId: 'feat-10',
        branch: 'swarm/feat-10',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f10-branch',
        role: 'swarm-worker',
        branch: 'swarm/feat-10--worker',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-extra-branch',
        role: 'swarm-worker',
        branch: 'swarm/feat-1-extra',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f10-retired',
        role: 'swarm-worker',
        featureId: 'feat-10',
        state: 'killed',
        killed: true,
      },
    ],
    features: [
      {
        id: 'feat-1',
        title: 'Completed feature',
        prompt: 'Done',
        repoPath: '/repo/app',
        branch: 'swarm/feat-1',
        orchestratorName: 'fo-1',
        workerNames: ['w-f1-by-id', 'w-f1-by-name', 'w-f1-post-only'],
        status: 'completed',
        createdAt: '2026-12-28T10:00:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      },
      {
        id: 'feat-10',
        title: 'Active feature 10',
        prompt: 'In progress',
        repoPath: '/repo/app',
        branch: 'swarm/feat-10',
        orchestratorName: 'fo-10',
        workerNames: ['w-f10-branch', 'w-f10-retired'],
        status: 'implementing',
        createdAt: '2026-12-28T10:01:00Z',
        updatedAt: '2026-12-28T10:06:00Z',
      },
    ],
    mergeQueue: [
      {
        id: 'mr-1',
        featureId: 'feat-1',
        repoPath: '/repo/app',
        branch: 'swarm/feat-1',
        baseBranch: 'main',
        submittedBy: 'fo-1',
        resolverName: 'merge-app',
        status: 'approved',
        createdAt: '2026-12-28T10:03:00Z',
        updatedAt: '2026-12-28T10:04:00Z',
      },
      {
        id: 'mr-10',
        featureId: 'feat-10',
        repoPath: '/repo/app',
        branch: 'swarm/feat-10',
        baseBranch: 'main',
        submittedBy: 'fo-10',
        resolverName: 'merge-app',
        status: 'reviewing',
        createdAt: '2026-12-28T10:05:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      },
    ],
    posts: [
      { seq: 1, agent: 'swarm-orch', text: 'Start feat-1', mentions: ['fo-1'] },
      { seq: 2, agent: 'fo-1', text: 'Assign workers', mentions: ['w-f1-by-id', 'w-f1-by-name', 'w-f1-post-only'] },
      { seq: 3, agent: 'fo-1', text: 'Status check', mentions: ['swarm-orch'] },
      { seq: 4, agent: 'swarm-orch', text: 'Start feat-10', mentions: ['fo-10'] },
      { seq: 5, agent: 'fo-10', text: 'Assign w-f10', mentions: ['w-f10-branch', 'w-f10-retired'] },
      { seq: 6, agent: 'w-f10-branch', text: 'Progress', mentions: ['fo-10'] },
      {
        seq: 7,
        agent: 'fo-1',
        kind: 'feature_completed',
        channel: 'features',
        text: '@swarm-orch Feature feat-1 (Completed feature) completed',
        mentions: ['swarm-orch'],
      },
      { seq: 8, agent: 'fo-10', text: 'Ping swarm-orch', mentions: ['swarm-orch'] },
    ],
  });

  const toolRequests: SwarmHardwareToolRequest[] = [
    {
      id: 'tr-f1',
      requestedBy: 'w-f1-by-id',
      toolName: 'cargo-test',
      purpose: 'Verify feat-1',
      status: 'approved',
      createdAt: '2026-12-28T10:02:00Z',
    },
    {
      id: 'tr-f10',
      requestedBy: 'w-f10-branch',
      toolName: 'vitest',
      purpose: 'Verify feat-10',
      status: 'approved',
      createdAt: '2026-12-28T10:05:00Z',
    },
  ];

  it('excludes completed features by featureId, workerNames, branch prefix, and post-only actors while preserving feat-10 and Core Hub in Live mode', () => {
    const graph = buildSwarmRadialGraph(mixedSnap, { toolRequests });
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));
    const edgeSet = new Set(graph.edges.map((e) => edgeKey(e.from, e.to)));

    expect(graph.hiddenFinishedFeatureCount).toBe(1);
    // Only w-f10-retired counts as hiddenKilledCount; fo-1 and w-f1-by-id are NOT double-counted.
    expect(graph.hiddenKilledCount).toBe(1);
    expect(graph.hubNames).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);

    // All feat-1 nodes removed (including post-only and branch-matched variants).
    expect(byName['fo-1']).toBeUndefined();
    expect(byName['w-f1-by-id']).toBeUndefined();
    expect(byName['w-f1-by-name']).toBeUndefined();
    expect(byName['w-f1-branch-exact']).toBeUndefined();
    expect(byName['w-f1-branch-worker']).toBeUndefined();
    expect(byName['w-f1-branch-sub']).toBeUndefined();
    expect(byName['w-f1-post-only']).toBeUndefined();

    // feat-10 and non-matching branch prefix remain visible (except killed w-f10-retired).
    expect(byName['fo-10']).toBeDefined();
    expect(byName['w-f10-branch']).toBeDefined();
    expect(byName['w-f1-extra-branch']).toBeDefined();
    expect(byName['w-f10-retired']).toBeUndefined();

    // All edges touching removed nodes (mention, delegation, merge-submit/verdict, watchdog) are dropped.
    expect(edgeSet.has(edgeKey('swarm-orch', 'fo-1'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-by-id'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-by-name'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-1', 'swarm-orch'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-1', 'merge-app'))).toBe(false);
    expect(edgeSet.has(edgeKey('merge-app', 'fo-1'))).toBe(false);
    expect(edgeSet.has(edgeKey('w-f1-by-id', 'hw-watchdog'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-10', 'w-f10-retired'))).toBe(false);

    // Active feature edges remain intact.
    expect(edgeSet.has(edgeKey('swarm-orch', 'fo-10'))).toBe(true);
    expect(edgeSet.has(edgeKey('fo-10', 'w-f10-branch'))).toBe(true);
    expect(edgeSet.has(edgeKey('fo-10', 'merge-app'))).toBe(true);
    expect(edgeSet.has(edgeKey('w-f10-branch', 'hw-watchdog'))).toBe(true);
    expect(edgeSet.has(edgeKey('hitl', 'swarm-orch'))).toBe(true);

    // Mention counts reflect only visible endpoints (swarm-orch sees only fo-10's mention, not fo-1's 2 mentions).
    expect(byName['swarm-orch'].mentionCount).toBe(1);
    expect(byName['swarm-orch'].postCount).toBe(2);
    expect(byName['fo-10'].mentionCount).toBe(2);
  });

  it('collapses cleanly back to the Core Hub when all features complete', () => {
    const allDoneSnap = makeApexSnapshot({
      watchdog: makeWatchdog(),
      members: [
        {
          name: 'swarm-orch',
          role: 'swarm-orchestrator',
          featureId: 'feat-1',
          branch: 'swarm/feat-1',
          state: 'waiting',
          killed: false,
        },
        {
          name: 'hw-watchdog',
          role: 'hardware-watchdog',
          state: 'waiting',
          killed: false,
        },
        {
          name: 'merge-app',
          role: 'merge-resolver',
          state: 'waiting',
          killed: false,
        },
        {
          name: 'fo-1',
          role: 'feature-orchestrator',
          featureId: 'feat-1',
          state: 'stopped',
          killed: true,
        },
        {
          name: 'w-1',
          role: 'swarm-worker',
          featureId: 'feat-1',
          state: 'stopped',
          killed: true,
        },
        {
          name: 'fo-2',
          role: 'feature-orchestrator',
          featureId: 'feat-2',
          state: 'stopped',
          killed: false,
        },
      ],
      features: [
        {
          id: 'feat-1',
          title: 'F1',
          prompt: 'F1',
          repoPath: '/repo/app',
          branch: 'swarm/feat-1',
          orchestratorName: 'fo-1',
          workerNames: ['w-1'],
          status: 'completed',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:02:00Z',
        },
        {
          id: 'feat-2',
          title: 'F2',
          prompt: 'F2',
          repoPath: '/repo/app',
          branch: 'swarm/feat-2',
          orchestratorName: 'fo-2',
          workerNames: [],
          status: 'completed',
          createdAt: '2026-12-28T10:01:00Z',
          updatedAt: '2026-12-28T10:03:00Z',
        },
      ],
      posts: [
        { seq: 1, agent: 'swarm-orch', text: 'Go', mentions: ['fo-1', 'fo-2'] },
        { seq: 2, agent: 'fo-1', text: 'Done', mentions: ['swarm-orch'], kind: 'feature_completed' },
        { seq: 3, agent: 'fo-2', text: 'Done', mentions: ['swarm-orch'], kind: 'feature_completed' },
      ],
    });

    const graph = buildSwarmRadialGraph(allDoneSnap);
    expect(graph.hubNames).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);
    expect(graph.nodes).toHaveLength(4);
    expect(graph.nodes.every((n) => n.isCore)).toBe(true);
    expect(graph.hiddenFinishedFeatureCount).toBe(2);
    expect(graph.hiddenKilledCount).toBe(0);
    expect(graph.edges.every((e) => graph.hubNames.includes(e.from) && graph.hubNames.includes(e.to))).toBe(true);
  });

  it('shows completed features during replay before completionSeq and removes them once feature_completed passes', () => {
    const beforeComplete = buildSwarmRadialGraph(mixedSnap, { maxSeq: 6, toolRequests });
    expect(beforeComplete.maxSeq).toBe(8);
    expect(beforeComplete.hiddenFinishedFeatureCount).toBe(0);
    expect(beforeComplete.hiddenKilledCount).toBe(0);
    expect(beforeComplete.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(beforeComplete.nodes.find((n) => n.name === 'w-f1-by-id')).toBeDefined();
    expect(beforeComplete.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();

    const atComplete = buildSwarmRadialGraph(mixedSnap, { maxSeq: 7, toolRequests });
    expect(atComplete.maxSeq).toBe(8);
    expect(atComplete.hiddenFinishedFeatureCount).toBe(1);
    expect(atComplete.hiddenKilledCount).toBe(0);
    expect(atComplete.nodes.find((n) => n.name === 'fo-1')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f1-by-id')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f1-post-only')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'fo-10')).toBeDefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();
    expect(atComplete.edges.find((e) => e.from === 'fo-1' || e.to === 'fo-1')).toBeUndefined();
  });

  it('supports feature_completed matching by orchestratorName when feat.id is omitted from text', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        { name: 'fo-alpha', role: 'feature-orchestrator', featureId: 'feat-alpha', state: 'working', killed: false },
      ],
      features: [
        {
          id: 'feat-alpha',
          title: 'Alpha',
          prompt: 'Alpha',
          repoPath: '/repo/app',
          branch: 'swarm/feat-alpha',
          orchestratorName: 'fo-alpha',
          workerNames: [],
          status: 'completed',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:02:00Z',
        },
      ],
      posts: [
        { seq: 1, agent: 'swarm-orch', text: 'Start', mentions: ['fo-alpha'] },
        { seq: 2, agent: 'fo-alpha', kind: 'feature_completed', text: '@swarm-orch All wrapped up', mentions: ['swarm-orch'] },
      ],
    });

    expect(buildSwarmRadialGraph(snap, { maxSeq: 1 }).nodes.find((n) => n.name === 'fo-alpha')).toBeDefined();
    expect(buildSwarmRadialGraph(snap, { maxSeq: 2 }).nodes.find((n) => n.name === 'fo-alpha')).toBeUndefined();
  });

  it('uses text fallback with author priority and word boundaries during replay, and keeps features without completion posts visible', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        { name: 'fo-1', role: 'feature-orchestrator', featureId: 'feat-1', state: 'working', killed: false },
        { name: 'w-casual', role: 'swarm-worker', state: 'working', killed: false },
        { name: 'fo-no-post', role: 'feature-orchestrator', featureId: 'feat-nopost', state: 'working', killed: false },
      ],
      features: [
        {
          id: 'feat-1',
          title: 'F1',
          prompt: 'F1',
          repoPath: '/repo/app',
          branch: 'swarm/feat-1',
          orchestratorName: 'fo-1',
          workerNames: [],
          status: 'completed',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:04:00Z',
        },
        {
          id: 'feat-nopost',
          title: 'No post',
          prompt: 'No post',
          repoPath: '/repo/app',
          branch: 'swarm/feat-nopost',
          orchestratorName: 'fo-no-post',
          workerNames: [],
          status: 'completed',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:04:00Z',
        },
      ],
      posts: [
        { seq: 1, agent: 'swarm-orch', text: 'Start', mentions: ['fo-1', 'fo-no-post'] },
        { seq: 2, agent: 'w-casual', text: 'feat-10 is completed already', mentions: ['fo-1'] },
        { seq: 3, agent: 'w-casual', text: 'Is feat-1 complete?', mentions: ['fo-1'] },
        { seq: 4, agent: 'merge-app', text: 'feat-1 merged to feat/apexcode', mentions: ['fo-1'] },
      ],
    });

    // At seq 3, only casual worker mentioned feat-1 complete; preferred merge-app post is seq 4.
    const g3 = buildSwarmRadialGraph(snap, { maxSeq: 3 });
    expect(g3.hiddenFinishedFeatureCount).toBe(0);
    expect(g3.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(g3.nodes.find((n) => n.name === 'fo-no-post')).toBeDefined();

    // At seq 4, feat-1 hides while feat-nopost (no completion post) remains visible in replay.
    const g4 = buildSwarmRadialGraph(snap, { maxSeq: 4 });
    expect(g4.hiddenFinishedFeatureCount).toBe(1);
    expect(g4.nodes.find((n) => n.name === 'fo-1')).toBeUndefined();
    expect(g4.nodes.find((n) => n.name === 'fo-no-post')).toBeDefined();

    // In Live mode, both completed features are hidden.
    const gLive = buildSwarmRadialGraph(snap);
    expect(gLive.hiddenFinishedFeatureCount).toBe(2);
    expect(gLive.nodes.find((n) => n.name === 'fo-1')).toBeUndefined();
    expect(gLive.nodes.find((n) => n.name === 'fo-no-post')).toBeUndefined();
  });

  it('restores completed features, workers, edges, and retired nodes when showFinished is true', () => {
    const liveShown = buildSwarmRadialGraph(mixedSnap, { showFinished: true, toolRequests });
    expect(liveShown.hiddenFinishedFeatureCount).toBe(0);
    expect(liveShown.hiddenKilledCount).toBe(0);
    expect(liveShown.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-by-id')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-by-name')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-post-only')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();
    expect(liveShown.edges.find((e) => e.from === 'fo-1' && e.to === 'merge-app')).toBeDefined();
    expect(liveShown.edges.find((e) => e.from === 'w-f1-by-id' && e.to === 'hw-watchdog')).toBeDefined();

    const replayShown = buildSwarmRadialGraph(mixedSnap, {
      maxSeq: 8,
      showFinished: true,
      toolRequests,
    });
    expect(replayShown.hiddenFinishedFeatureCount).toBe(0);
    expect(replayShown.hiddenKilledCount).toBe(0);
    expect(replayShown.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(replayShown.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();
  });
});

describe('native AGY swarm fallback', () => {
  it('places coordinator at (0, 0) with no synthetic apex hub nodes and webs workers outward', () => {
    const snap = makeAgySnapshot({
      posts: [
        { seq: 1, agent: 'coordinator', text: 'Start UI', mentions: ['ui-worker'] },
        { seq: 2, agent: 'ui-worker', text: 'Need API schema', mentions: ['api-worker'] },
      ],
    });
    const graph = buildSwarmRadialGraph(snap);
    expect(graph.kind).toBe('agy');
    expect(graph.hubNames).toEqual(['coordinator']);
    expect(graph.nodes.find((n) => n.name === 'hitl')).toBeUndefined();
    expect(graph.nodes.find((n) => n.name === 'hw-watchdog')).toBeUndefined();
    expect(graph.nodes.find((n) => n.name === 'merge-app')).toBeUndefined();

    const layout = layoutSwarmRadialGraph(graph);
    expect(layout.nodeMap.coordinator).toMatchObject({
      isCore: true,
      coreRole: 'coordinator',
      depth: 0,
      x: 0,
      y: 0,
    });
    expect(layout.nodeMap['ui-worker']).toMatchObject({ depth: 1, parentName: 'coordinator' });
    expect(layout.nodeMap['api-worker']).toMatchObject({ depth: 2, parentName: 'ui-worker' });
    expect(layout.rings[0].label).toBe('Coordinator');
    expect(layout.rings[1].label).toBe('Workers');
  });

  it('hides killed non-coordinator workers by default in Live mode unless showFinished is true', () => {
    const snap = makeAgySnapshot({
      members: [
        {
          name: 'coordinator',
          conversationId: 'c-coord',
          role: 'coordinator',
          state: 'waiting',
          model: 'gemini-pro',
          killed: true,
        },
        {
          name: 'ui-worker',
          conversationId: 'c-ui',
          role: 'worker',
          state: 'working',
          model: 'gemini-helium',
          killed: false,
        },
        {
          name: 'done-worker',
          conversationId: 'c-done',
          role: 'worker',
          state: 'killed',
          model: 'gemini-pro',
          killed: true,
        },
      ],
      posts: [
        { seq: 1, agent: 'coordinator', text: 'Start UI', mentions: ['ui-worker'] },
        { seq: 2, agent: 'coordinator', text: 'Start done', mentions: ['done-worker'] },
      ],
    });

    const liveDefault = buildSwarmRadialGraph(snap);
    expect(liveDefault.hiddenFinishedFeatureCount).toBe(0);
    expect(liveDefault.hiddenKilledCount).toBe(1);
    expect(liveDefault.hubNames).toEqual(['coordinator']);
    expect(liveDefault.nodes.find((n) => n.name === 'coordinator')).toBeDefined();
    expect(liveDefault.nodes.find((n) => n.name === 'ui-worker')).toBeDefined();
    expect(liveDefault.nodes.find((n) => n.name === 'done-worker')).toBeUndefined();
    expect(liveDefault.edges.find((e) => e.to === 'done-worker')).toBeUndefined();

    const liveShowFinished = buildSwarmRadialGraph(snap, { showFinished: true });
    expect(liveShowFinished.hiddenKilledCount).toBe(0);
    expect(liveShowFinished.nodes.find((n) => n.name === 'done-worker')).toBeDefined();

    const replayDefault = buildSwarmRadialGraph(snap, { maxSeq: 2 });
    expect(replayDefault.hiddenKilledCount).toBe(0);
    expect(replayDefault.nodes.find((n) => n.name === 'done-worker')).toBeDefined();

    const replayHideKilled = buildSwarmRadialGraph(snap, { maxSeq: 2, hideKilled: true });
    expect(replayHideKilled.hiddenKilledCount).toBe(1);
    expect(replayHideKilled.nodes.find((n) => n.name === 'done-worker')).toBeUndefined();
  });
});

describe('computeEdgeGeometry and computeGraphHighlight', () => {
  it('produces valid SVG quadratic Bezier paths and separates bidirectional curves', () => {
    const a: PositionedRadialNode = {
      name: 'fo-1',
      role: 'feature-orchestrator',
      state: 'working',
      model: '',
      postCount: 1,
      mentionCount: 1,
      isCore: false,
      depth: 1,
      firstSeenSeq: 1,
      lastActiveSeq: 2,
      killed: false,
      x: -100,
      y: 0,
      angle: Math.PI,
      radius: 100,
      ring: 1,
    };
    const b: PositionedRadialNode = {
      ...a,
      name: 'merge-app',
      role: 'merge-resolver',
      isCore: true,
      coreRole: 'merge-resolver',
      depth: 0,
      x: 100,
      y: 0,
      angle: 0,
      radius: 100,
      ring: 0,
    };

    const forward = computeEdgeGeometry(a, b, true);
    const backward = computeEdgeGeometry(b, a, true);
    const uni = computeEdgeGeometry(a, b, false);

    expect(forward.d).toMatch(/^M -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? Q -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)?$/);
    expect(backward.d).toMatch(/^M -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? Q -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)?$/);
    expect(uni.bidirectional).toBe(false);
    // Bidirectional midpoints bow to opposite sides of the horizontal axis
    expect(forward.labelY).toBeGreaterThan(0);
    expect(backward.labelY).toBeLessThan(0);
    expect(Math.abs(forward.labelY - backward.labelY)).toBeGreaterThan(20);
  });

  it('traces ancestor path to Core Hub and includes direct incident edges', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        { name: 'fo-1', role: 'feature-orchestrator', featureId: 'f1', state: 'working', killed: false },
        { name: 'w-1', role: 'swarm-worker', featureId: 'f1', state: 'working', killed: false },
        { name: 'w-peer', role: 'swarm-worker', state: 'waiting', killed: false },
      ],
      features: [
        {
          id: 'f1',
          title: 'F1',
          prompt: 'F1',
          repoPath: '/repo/app',
          branch: 'swarm/f1',
          orchestratorName: 'fo-1',
          workerNames: ['w-1'],
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:00:00Z',
        },
      ],
      posts: [
        { seq: 1, agent: 'swarm-orch', text: 'go', mentions: ['fo-1'] },
        { seq: 2, agent: 'fo-1', text: 'work', mentions: ['w-1'] },
        { seq: 3, agent: 'w-1', text: 'ping peer', mentions: ['w-peer'] },
      ],
    });

    const graph = buildSwarmRadialGraph(snap);
    const empty = computeGraphHighlight(graph, '');
    expect(empty.nodes.size).toBe(0);
    expect(empty.edges.size).toBe(0);
    expect(empty.pathNodes.size).toBe(0);

    const hl = computeGraphHighlight(graph, 'w-1');
    expect([...hl.pathNodes].sort()).toEqual(['fo-1', 'swarm-orch', 'w-1']);
    expect([...hl.nodes].sort()).toEqual(['fo-1', 'swarm-orch', 'w-1', 'w-peer']);
    expect(hl.edges.has(edgeKey('swarm-orch', 'fo-1'))).toBe(true);
    expect(hl.edges.has(edgeKey('fo-1', 'w-1'))).toBe(true);
    expect(hl.edges.has(edgeKey('w-1', 'w-peer'))).toBe(true);
    expect(hl.edges.has(edgeKey('hitl', 'swarm-orch'))).toBe(false);
  });
});
