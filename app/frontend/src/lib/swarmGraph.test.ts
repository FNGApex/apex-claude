import { describe, expect, it } from 'vitest';
import {
  buildSwarmRadialGraph,
  computeEdgeGeometry,
  computeGraphHighlight,
  detectCoreRole,
  layoutSwarmRadialGraph,
  normalizeGraphActorName,
  type PositionedRadialNode,
  type SwarmRadialGraph,
} from './swarmGraph';
import type {
  ApexSwarmMember,
  ApexSwarmSnapshot,
  SwarmBoardPost,
  SwarmFeatureTask,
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

function angularDistance(a: number, b: number): number {
  const twoPi = Math.PI * 2;
  let diff = Math.abs((a - b) % twoPi);
  if (diff > Math.PI) diff = twoPi - diff;
  return diff;
}

const edgeKey = (from: string, to: string) => `${from}\u0000${to}`;

function assertConnectedGraphInvariants(graph: SwarmRadialGraph, label: string): void {
  const nodeMap = new Map(graph.nodes.map((n) => [n.name, n]));
  const edgeSet = new Set(graph.edges.map((e) => edgeKey(e.from, e.to)));

  for (const edge of graph.edges) {
    expect(nodeMap.has(edge.from), `${label}: edge.from ${edge.from} missing from nodes`).toBe(true);
    expect(nodeMap.has(edge.to), `${label}: edge.to ${edge.to} missing from nodes`).toBe(true);
  }

  for (const node of graph.nodes) {
    if (node.isCore) {
      expect(node.depth, `${label}: core ${node.name} depth`).toBe(0);
      expect(node.parentName, `${label}: core ${node.name} parentName`).toBeUndefined();
      continue;
    }

    expect(node.parentName, `${label}: non-core ${node.name} missing parentName`).toBeTruthy();
    expect(
      nodeMap.has(node.parentName!),
      `${label}: non-core ${node.name} parent ${node.parentName} missing from nodes`,
    ).toBe(true);
    expect(
      edgeSet.has(edgeKey(node.parentName!, node.name)) ||
        edgeSet.has(edgeKey(node.name, node.parentName!)),
      `${label}: missing edge connecting ${node.parentName} and ${node.name}`,
    ).toBe(true);

    const visited = new Set<string>([node.name]);
    let curr = node;
    while (!curr.isCore) {
      const parentName = curr.parentName;
      expect(parentName, `${label}: broken chain at ${curr.name}`).toBeTruthy();
      expect(visited.has(parentName!), `${label}: cycle detected at ${parentName}`).toBe(false);
      visited.add(parentName!);
      const parent = nodeMap.get(parentName!);
      expect(parent, `${label}: missing ancestor ${parentName}`).toBeDefined();
      expect(curr.depth, `${label}: depth mismatch for ${curr.name}`).toBe(parent!.depth + 1);
      curr = parent!;
    }
    expect(curr.isCore, `${label}: chain for ${node.name} must reach Core Hub`).toBe(true);
    expect(curr.depth, `${label}: Core Hub ancestor depth`).toBe(0);
  }
}

describe('detectCoreRole and normalizeGraphActorName', () => {
  it('classifies core roles and normalizes HITL aliases', () => {
    expect(detectCoreRole('hitl', undefined)).toBe('hitl');
    expect(detectCoreRole('operator', undefined)).toBe('hitl');
    expect(detectCoreRole('User', undefined)).toBe('hitl');
    expect(detectCoreRole('human', undefined)).toBe('hitl');
    expect(detectCoreRole('swarm-orch', undefined)).toBe('swarm-orchestrator');
    expect(detectCoreRole('custom-lead', 'swarm-orchestrator')).toBe('swarm-orchestrator');
    expect(detectCoreRole('hw-watchdog', undefined)).toBe('hardware-watchdog');
    expect(detectCoreRole('merge-repo-a', undefined)).toBe('merge-resolver');
    expect(detectCoreRole('merge_core', undefined)).toBe('merge-resolver');
    expect(detectCoreRole('fo-feat-001', 'feature-orchestrator')).toBeUndefined();
    expect(detectCoreRole('w-radial-graph', 'swarm-worker')).toBeUndefined();

    expect(normalizeGraphActorName('@operator')).toBe('hitl');
    expect(normalizeGraphActorName('  @Human ')).toBe('hitl');
    expect(normalizeGraphActorName('@fo-feat-001')).toBe('fo-feat-001');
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

describe('buildSwarmRadialGraph — ghost-node suppression', () => {
  it('never synthesizes ghost nodes from board @mentions of archived/retired workers in Live or Replay mode', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        {
          name: 'fo-feat-012',
          role: 'feature-orchestrator',
          featureId: 'feat-012',
          branch: 'swarm/feat-012',
          spawnedBy: 'swarm-orch',
          state: 'working',
          killed: false,
        },
        {
          name: 'p116-frontend',
          role: 'swarm-worker',
          featureId: 'feat-012',
          branch: 'swarm/feat-012--p116-frontend',
          spawnedBy: 'fo-feat-012',
          state: 'working',
          killed: false,
        },
      ],
      features: [
        {
          id: 'feat-012',
          title: 'Connected Swarm Graph',
          prompt: 'Fix ghost nodes',
          repoPath: '/repo/app',
          branch: 'swarm/feat-012',
          orchestratorName: 'fo-feat-012',
          workerNames: ['p116-frontend'],
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:05:00Z',
        },
      ],
      posts: [
        {
          seq: 1,
          agent: 'fo-feat-008',
          text: 'Delegating archived work',
          mentions: ['p112-review', 'p112-lease', 'p112-bindings', 'p112-privacy'],
        },
        {
          seq: 2,
          agent: 'p112-review',
          text: 'Review done',
          mentions: ['fo-feat-008'],
        },
        {
          seq: 3,
          agent: 'p112-lease',
          text: 'Lease done',
          mentions: ['p112-bindings', 'p112-privacy'],
        },
        {
          seq: 4,
          agent: 'swarm-orch',
          text: 'Start feat-012',
          mentions: ['fo-feat-012'],
        },
        {
          seq: 5,
          agent: 'fo-feat-012',
          text: 'Spawn p116-frontend (replaces old @p112-review pattern)',
          mentions: ['p116-frontend', 'p112-review'],
        },
      ],
    });

    const ghostNames = ['fo-feat-008', 'p112-review', 'p112-lease', 'p112-bindings', 'p112-privacy'];

    for (const opts of [
      {},
      { expandAll: true },
      { showFinished: true, expandAll: true },
      { maxSeq: 3, expandAll: true },
      { maxSeq: 5, expandAll: true },
      { maxSeq: 5, showFinished: true, expandAll: true },
    ]) {
      const graph = buildSwarmRadialGraph(snap, opts);
      assertConnectedGraphInvariants(graph, `ghost-${JSON.stringify(opts)}`);
      for (const ghost of ghostNames) {
        expect(graph.nodes.find((n) => n.name === ghost), `ghost ${ghost} leaked`).toBeUndefined();
        expect(
          graph.edges.find((e) => e.from === ghost || e.to === ghost),
          `edge to ghost ${ghost} leaked`,
        ).toBeUndefined();
      }
    }
  });
});

describe('buildSwarmRadialGraph — strict ownership, old data & spawnedBy provenance', () => {
  it('resolves old-data ownership via featureId and exact branch prefix without spawnedBy or workerNames, and hides truly unowned orphans', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        {
          name: 'fo-1',
          role: 'feature-orchestrator',
          featureId: 'feat-1',
          branch: 'swarm/feat-1',
          state: 'working',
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
          name: 'w-by-feature-id',
          role: 'swarm-worker',
          featureId: 'feat-1',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-by-branch-1',
          role: 'swarm-worker',
          branch: 'swarm/feat-1--worker-a',
          state: 'waiting',
          killed: false,
        },
        {
          name: 'w-by-branch-10',
          role: 'swarm-worker',
          branch: 'swarm/feat-10--worker-b',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-nonmatching-prefix',
          role: 'swarm-worker',
          branch: 'swarm/feat-1-extra',
          state: 'waiting',
          killed: false,
        },
        {
          name: 'w-pure-orphan',
          role: 'swarm-worker',
          state: 'working',
          killed: false,
        },
      ],
      features: [
        {
          id: 'feat-1',
          title: 'Feature 1',
          prompt: 'F1',
          repoPath: '/repo/app',
          branch: 'swarm/feat-1',
          orchestratorName: 'fo-1',
          workerNames: [], // old swarm data without workerNames
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:01:00Z',
        },
        {
          id: 'feat-10',
          title: 'Feature 10',
          prompt: 'F10',
          repoPath: '/repo/app',
          branch: 'swarm/feat-10',
          orchestratorName: 'fo-10',
          workerNames: [],
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:01:00Z',
        },
      ],
      posts: [
        // Mentions must NOT guess ownership for unowned orphans!
        { seq: 1, agent: 'fo-1', text: 'Ping orphan', mentions: ['w-pure-orphan', 'w-nonmatching-prefix'] },
      ],
    });

    const graph = buildSwarmRadialGraph(snap, { expandAll: true });
    assertConnectedGraphInvariants(graph, 'old-data-ownership');
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));

    expect(byName['w-by-feature-id']).toMatchObject({ parentName: 'fo-1', depth: 2 });
    expect(byName['w-by-branch-1']).toMatchObject({ parentName: 'fo-1', depth: 2 });
    expect(byName['w-by-branch-10']).toMatchObject({ parentName: 'fo-10', depth: 2 });
    expect(byName['fo-1'].cluster).toMatchObject({
      totalWorkerCount: 2,
      liveWorkerCount: 2,
      workingWorkerCount: 1,
      waitingWorkerCount: 1,
    });
    expect(byName['fo-10'].cluster).toMatchObject({
      totalWorkerCount: 1,
      liveWorkerCount: 1,
      workingWorkerCount: 1,
    });

    // feat-1 must NEVER match feat-1-extra, and truly unowned orphans are hidden!
    expect(byName['w-nonmatching-prefix']).toBeUndefined();
    expect(byName['w-pure-orphan']).toBeUndefined();
  });

  it('attaches workers via spawnedBy to their Feature Owner, transitive sub-worker chain, or directly to Core Hub actors', () => {
    const snap = makeApexSnapshot({
      members: [
        ...makeApexSnapshot().members,
        {
          name: 'fo-auth',
          role: 'feature-orchestrator',
          featureId: 'feat-auth',
          spawnedBy: 'swarm-orch',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-auth-1',
          role: 'swarm-worker',
          spawnedBy: 'fo-auth',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-auth-sub',
          role: 'swarm-worker',
          spawnedBy: 'w-auth-1',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-direct-orch',
          role: 'swarm-worker',
          spawnedBy: 'swarm-orch',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-direct-hitl',
          role: 'swarm-worker',
          spawnedBy: 'hitl',
          state: 'waiting',
          killed: false,
        },
        // Cycle with no feature provenance -> hidden cleanly
        {
          name: 'w-cycle-a',
          role: 'swarm-worker',
          spawnedBy: 'w-cycle-b',
          state: 'working',
          killed: false,
        },
        {
          name: 'w-cycle-b',
          role: 'swarm-worker',
          spawnedBy: 'w-cycle-a',
          state: 'working',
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
          workerNames: [],
          status: 'implementing',
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:00:00Z',
        },
      ],
    });

    // Collapsed: direct Core Hub workers stay visible at depth 1; cluster workers stay tucked under fo-auth
    const collapsed = buildSwarmRadialGraph(snap);
    assertConnectedGraphInvariants(collapsed, 'spawnedBy-collapsed');
    const colByName = Object.fromEntries(collapsed.nodes.map((n) => [n.name, n]));
    const colEdges = new Set(collapsed.edges.map((e) => edgeKey(e.from, e.to)));

    expect(colByName['fo-auth']).toMatchObject({ depth: 1, parentName: 'swarm-orch' });
    expect(colByName['fo-auth'].cluster).toMatchObject({
      expanded: false,
      totalWorkerCount: 2,
      liveWorkerCount: 2,
      visibleWorkerCount: 2,
    });
    expect(colByName['w-auth-1']).toBeUndefined();
    expect(colByName['w-auth-sub']).toBeUndefined();
    expect(colByName['w-direct-orch']).toMatchObject({
      depth: 1,
      parentName: 'swarm-orch',
      spawnedBy: 'swarm-orch',
    });
    expect(colByName['w-direct-hitl']).toMatchObject({
      depth: 1,
      parentName: 'hitl',
      spawnedBy: 'hitl',
    });
    expect(colEdges.has(edgeKey('swarm-orch', 'w-direct-orch'))).toBe(true);
    expect(colEdges.has(edgeKey('hitl', 'w-direct-hitl'))).toBe(true);
    expect(colByName['w-cycle-a']).toBeUndefined();
    expect(colByName['w-cycle-b']).toBeUndefined();

    // Expanded: transitive sub-worker chain reveals at depth 2 -> depth 3
    const expanded = buildSwarmRadialGraph(snap, { expandedFeatures: ['feat-auth'] });
    assertConnectedGraphInvariants(expanded, 'spawnedBy-expanded');
    const expByName = Object.fromEntries(expanded.nodes.map((n) => [n.name, n]));
    const expEdges = new Set(expanded.edges.map((e) => edgeKey(e.from, e.to)));

    expect(expByName['w-auth-1']).toMatchObject({ depth: 2, parentName: 'fo-auth' });
    expect(expByName['w-auth-sub']).toMatchObject({ depth: 3, parentName: 'w-auth-1' });
    expect(expEdges.has(edgeKey('fo-auth', 'w-auth-1'))).toBe(true);
    expect(expEdges.has(edgeKey('w-auth-1', 'w-auth-sub'))).toBe(true);
    expect(expanded.maxDepth).toBe(3);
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

    const graph = buildSwarmRadialGraph(snap, { toolRequests, expandAll: true });
    assertConnectedGraphInvariants(graph, 'edge-synthesis');
    const edgeMap = Object.fromEntries(graph.edges.map((e) => [edgeKey(e.from, e.to), e]));

    expect(edgeMap[edgeKey('swarm-orch', 'swarm-orch')]).toBeUndefined();

    expect(edgeMap[edgeKey('hitl', 'swarm-orch')]).toMatchObject({
      kind: 'delegation',
      structural: true,
      mentionCount: 0,
      count: 1,
    });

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

    expect(edgeMap[edgeKey('fo-core', 'w-build')]).toMatchObject({
      kind: 'mention',
      mentionCount: 2,
      count: 2,
      lastSeq: 3,
    });
    expect(edgeMap[edgeKey('fo-core', 'w-build')].kinds).toEqual(
      expect.arrayContaining(['mention', 'delegation']),
    );

    expect(edgeMap[edgeKey('fo-core', 'merge-app')]).toMatchObject({
      kind: 'merge-submit',
      structural: true,
    });
    expect(edgeMap[edgeKey('merge-app', 'fo-core')]).toMatchObject({
      kind: 'merge-verdict',
      structural: true,
    });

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

describe('buildSwarmRadialGraph — collapsible feature clusters', () => {
  const clusterSnap = makeApexSnapshot({
    members: [
      ...makeApexSnapshot().members,
      {
        name: 'fo-1',
        role: 'feature-orchestrator',
        featureId: 'feat-1',
        spawnedBy: 'swarm-orch',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-work',
        role: 'swarm-worker',
        featureId: 'feat-1',
        spawnedBy: 'fo-1',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-wait',
        role: 'swarm-worker',
        featureId: 'feat-1',
        spawnedBy: 'fo-1',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f1-stop',
        role: 'swarm-worker',
        featureId: 'feat-1',
        spawnedBy: 'fo-1',
        state: 'stopped',
        killed: false,
      },
      {
        name: 'w-f1-retired',
        role: 'swarm-worker',
        featureId: 'feat-1',
        spawnedBy: 'fo-1',
        state: 'killed',
        killed: true,
      },
      {
        name: 'fo-2',
        role: 'feature-orchestrator',
        featureId: 'feat-2',
        spawnedBy: 'swarm-orch',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f2-work',
        role: 'swarm-worker',
        featureId: 'feat-2',
        spawnedBy: 'fo-2',
        state: 'working',
        killed: false,
      },
      {
        name: 'fo-3',
        role: 'feature-orchestrator',
        featureId: 'feat-3',
        spawnedBy: 'swarm-orch',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f3-only-retired',
        role: 'swarm-worker',
        featureId: 'feat-3',
        spawnedBy: 'fo-3',
        state: 'killed',
        killed: true,
      },
    ],
    features: [
      {
        id: 'feat-1',
        title: 'Feature One',
        prompt: 'One',
        repoPath: '/repo/app',
        branch: 'swarm/feat-1',
        orchestratorName: 'fo-1',
        workerNames: ['w-f1-work', 'w-f1-wait', 'w-f1-stop', 'w-f1-retired'],
        status: 'implementing',
        createdAt: '2026-12-28T10:00:00Z',
        updatedAt: '2026-12-28T10:02:00Z',
      },
      {
        id: 'feat-2',
        title: 'Feature Two',
        prompt: 'Two',
        repoPath: '/repo/app',
        branch: 'swarm/feat-2',
        orchestratorName: 'fo-2',
        workerNames: ['w-f2-work'],
        status: 'implementing',
        createdAt: '2026-12-28T10:01:00Z',
        updatedAt: '2026-12-28T10:02:00Z',
      },
      {
        id: 'feat-3',
        title: 'Feature Three',
        prompt: 'Three',
        repoPath: '/repo/app',
        branch: 'swarm/feat-3',
        orchestratorName: 'fo-3',
        workerNames: ['w-f3-only-retired'],
        status: 'in_merge_review',
        createdAt: '2026-12-28T10:01:30Z',
        updatedAt: '2026-12-28T10:02:00Z',
      },
    ],
    posts: [
      { seq: 1, agent: 'fo-1', text: 'Work', mentions: ['w-f1-work'] },
      { seq: 2, agent: 'fo-2', text: 'Work', mentions: ['w-f2-work'] },
    ],
  });

  it('collapses all feature clusters by default with accurate cluster metadata and zero edges to hidden workers', () => {
    const graph = buildSwarmRadialGraph(clusterSnap);
    assertConnectedGraphInvariants(graph, 'clusters-default-collapsed');
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));

    // Only Core Hub (4) + 3 Feature Owners visible
    expect(graph.nodes).toHaveLength(7);
    expect(graph.maxDepth).toBe(1);
    expect(graph.hiddenKilledCount).toBe(2); // w-f1-retired + w-f3-only-retired

    expect(byName['fo-1'].cluster).toEqual({
      clusterKey: 'feat-1',
      featureId: 'feat-1',
      featureTitle: 'Feature One',
      featureStatus: 'implementing',
      expanded: false,
      visibleWorkerCount: 3,
      totalWorkerCount: 4,
      workingWorkerCount: 1,
      waitingWorkerCount: 1,
      stoppedWorkerCount: 1,
      retiredWorkerCount: 1,
      liveWorkerCount: 3, // retired NEVER counts as live
    });
    expect(byName['fo-2'].cluster).toMatchObject({
      clusterKey: 'feat-2',
      expanded: false,
      visibleWorkerCount: 1,
      liveWorkerCount: 1,
      workingWorkerCount: 1,
      retiredWorkerCount: 0,
    });
    expect(byName['fo-3'].cluster).toMatchObject({
      clusterKey: 'feat-3',
      expanded: false,
      visibleWorkerCount: 0,
      liveWorkerCount: 0,
      retiredWorkerCount: 1,
      totalWorkerCount: 1,
    });

    // No workers or edges touching workers are present when collapsed
    expect(byName['w-f1-work']).toBeUndefined();
    expect(byName['w-f2-work']).toBeUndefined();
    expect(graph.edges.some((e) => e.from.startsWith('w-') || e.to.startsWith('w-'))).toBe(false);
  });

  it('expands ONLY the requested feature cluster and leaves other features collapsed', () => {
    const graph = buildSwarmRadialGraph(clusterSnap, { expandedFeatures: ['feat-1'] });
    assertConnectedGraphInvariants(graph, 'clusters-expand-one');
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));
    const edgeSet = new Set(graph.edges.map((e) => edgeKey(e.from, e.to)));

    expect(byName['fo-1'].cluster?.expanded).toBe(true);
    expect(byName['fo-2'].cluster?.expanded).toBe(false);
    expect(byName['w-f1-work']).toMatchObject({ depth: 2, parentName: 'fo-1' });
    expect(byName['w-f1-wait']).toMatchObject({ depth: 2, parentName: 'fo-1' });
    expect(byName['w-f1-stop']).toMatchObject({ depth: 2, parentName: 'fo-1' });
    expect(byName['w-f1-retired']).toBeUndefined(); // hideKilled is true
    expect(byName['w-f2-work']).toBeUndefined();

    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-work'))).toBe(true);
    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-wait'))).toBe(true);
    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-stop'))).toBe(true);
    expect(edgeSet.has(edgeKey('fo-2', 'w-f2-work'))).toBe(false);
  });

  it('supports expandAll and showFinished making retired workers expandable under their owner', () => {
    const allLive = buildSwarmRadialGraph(clusterSnap, { expandAll: true });
    assertConnectedGraphInvariants(allLive, 'clusters-expandAll-live');
    const liveByName = Object.fromEntries(allLive.nodes.map((n) => [n.name, n]));
    expect(liveByName['fo-1'].cluster?.expanded).toBe(true);
    expect(liveByName['fo-2'].cluster?.expanded).toBe(true);
    // fo-3 has 0 visible workers when hideKilled is true, so expanded stays false
    expect(liveByName['fo-3'].cluster?.expanded).toBe(false);
    expect(liveByName['w-f3-only-retired']).toBeUndefined();

    const allWithFinished = buildSwarmRadialGraph(clusterSnap, {
      expandAll: true,
      showFinished: true,
    });
    assertConnectedGraphInvariants(allWithFinished, 'clusters-expandAll-finished');
    const finByName = Object.fromEntries(allWithFinished.nodes.map((n) => [n.name, n]));
    expect(allWithFinished.hiddenKilledCount).toBe(0);
    expect(finByName['fo-1'].cluster).toMatchObject({
      expanded: true,
      visibleWorkerCount: 4,
      liveWorkerCount: 3,
      retiredWorkerCount: 1,
    });
    expect(finByName['fo-3'].cluster).toMatchObject({
      expanded: true,
      visibleWorkerCount: 1,
      liveWorkerCount: 0,
      retiredWorkerCount: 1,
    });
    expect(finByName['w-f1-retired']).toMatchObject({ depth: 2, parentName: 'fo-1', killed: true });
    expect(finByName['w-f3-only-retired']).toMatchObject({
      depth: 2,
      parentName: 'fo-3',
      killed: true,
    });
  });
});

describe('buildSwarmRadialGraph — replay maxSeq without future leakage', () => {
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
      { seq: 1, agent: 'swarm-orch', text: 'Start feature', mentions: ['fo-1', 'all'] },
      { seq: 2, agent: 'fo-1', text: 'Spawn w-live', mentions: ['w-live'] },
      { seq: 3, agent: 'fo-1', text: 'Spawn w-done', mentions: ['w-done'] },
    ],
  });

  it('progressively reveals nodes and cluster counts as maxSeq advances without leaking future workers even with @all', () => {
    const g0 = buildSwarmRadialGraph(replaySnap, { maxSeq: 0, expandAll: true });
    expect(g0.maxSeq).toBe(3);
    expect(g0.nodes.every((n) => n.isCore)).toBe(true);
    expect(g0.nodes.map((n) => n.name)).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);

    // At seq 1 (even with @all!), neither w-live nor w-done has appeared yet
    const g1 = buildSwarmRadialGraph(replaySnap, { maxSeq: 1, expandAll: true });
    const fo1At1 = g1.nodes.find((n) => n.name === 'fo-1');
    expect(fo1At1).toMatchObject({ depth: 1, firstSeenSeq: 1 });
    expect(fo1At1?.cluster).toMatchObject({
      totalWorkerCount: 0,
      liveWorkerCount: 0,
      visibleWorkerCount: 0,
      expanded: false,
    });
    expect(g1.nodes.find((n) => n.name === 'w-live')).toBeUndefined();
    expect(g1.nodes.find((n) => n.name === 'w-done')).toBeUndefined();

    // At seq 2, ONLY w-live is counted and visible
    const g2 = buildSwarmRadialGraph(replaySnap, { maxSeq: 2, expandAll: true });
    expect(g2.nodes.find((n) => n.name === 'fo-1')?.cluster).toMatchObject({
      totalWorkerCount: 1,
      liveWorkerCount: 1,
      retiredWorkerCount: 0,
      visibleWorkerCount: 1,
      expanded: true,
    });
    expect(g2.nodes.find((n) => n.name === 'w-live')).toMatchObject({
      depth: 2,
      parentName: 'fo-1',
      firstSeenSeq: 2,
    });
    expect(g2.nodes.find((n) => n.name === 'w-done')).toBeUndefined();

    // At seq 3, both workers are seen; replay shows retired w-done too
    const g3 = buildSwarmRadialGraph(replaySnap, { maxSeq: 3, expandAll: true });
    expect(g3.nodes.find((n) => n.name === 'fo-1')?.cluster).toMatchObject({
      totalWorkerCount: 2,
      liveWorkerCount: 1,
      retiredWorkerCount: 1,
      visibleWorkerCount: 2,
      expanded: true,
    });
    expect(g3.nodes.find((n) => n.name === 'w-done')).toMatchObject({
      killed: true,
      firstSeenSeq: 3,
    });

    // Live mode hides killed w-done and reports hiddenKilledCount = 1
    const gFull = buildSwarmRadialGraph(replaySnap, { expandAll: true });
    expect(gFull.nodes.find((n) => n.name === 'w-done')).toBeUndefined();
    expect(gFull.hiddenKilledCount).toBe(1);
    expect(gFull.hiddenFinishedFeatureCount).toBe(0);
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
        name: 'w-f1-live-shutdown',
        role: 'swarm-worker',
        featureId: 'feat-1',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-by-name',
        role: 'swarm-worker',
        state: 'waiting',
        killed: false,
      },
      {
        name: 'w-f1-by-spawned-chain-1',
        role: 'swarm-worker',
        spawnedBy: 'fo-1',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-by-spawned-chain-2',
        role: 'swarm-worker',
        spawnedBy: 'w-f1-by-spawned-chain-1',
        state: 'working',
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
        name: 'fo-1-extra',
        role: 'feature-orchestrator',
        featureId: 'feat-1-extra',
        branch: 'swarm/feat-1-extra',
        state: 'working',
        killed: false,
      },
      {
        name: 'w-f1-extra-branch',
        role: 'swarm-worker',
        branch: 'swarm/feat-1-extra--worker',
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
      {
        id: 'feat-1-extra',
        title: 'Active feature 1-extra',
        prompt: 'In progress',
        repoPath: '/repo/app',
        branch: 'swarm/feat-1-extra',
        orchestratorName: 'fo-1-extra',
        workerNames: [],
        status: 'implementing',
        createdAt: '2026-12-28T10:01:30Z',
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
      { seq: 2, agent: 'fo-1', text: 'Assign workers', mentions: ['w-f1-by-id', 'w-f1-by-name', 'w-f1-post-only', 'w-f1-live-shutdown'] },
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

  it('hides completed features and ALL their workers (including live shutting-down & transitive spawnedBy chains) while preserving feat-10 and feat-1-extra', () => {
    const graph = buildSwarmRadialGraph(mixedSnap, { toolRequests, expandAll: true });
    assertConnectedGraphInvariants(graph, 'finished-live');
    const byName = Object.fromEntries(graph.nodes.map((n) => [n.name, n]));
    const edgeSet = new Set(graph.edges.map((e) => edgeKey(e.from, e.to)));

    expect(graph.hiddenFinishedFeatureCount).toBe(1);
    // Only w-f10-retired counts as hiddenKilledCount; fo-1 & w-f1-by-id are NOT double-counted.
    expect(graph.hiddenKilledCount).toBe(1);
    expect(graph.hubNames).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);

    // All feat-1 nodes removed (including live working worker still shutting down & transitive spawnedBy chain).
    expect(byName['fo-1']).toBeUndefined();
    expect(byName['w-f1-by-id']).toBeUndefined();
    expect(byName['w-f1-live-shutdown']).toBeUndefined();
    expect(byName['w-f1-by-name']).toBeUndefined();
    expect(byName['w-f1-by-spawned-chain-1']).toBeUndefined();
    expect(byName['w-f1-by-spawned-chain-2']).toBeUndefined();
    expect(byName['w-f1-branch-exact']).toBeUndefined();
    expect(byName['w-f1-branch-worker']).toBeUndefined();
    expect(byName['w-f1-branch-sub']).toBeUndefined();
    expect(byName['w-f1-post-only']).toBeUndefined();

    // Active features feat-10 and feat-1-extra remain visible with their workers.
    expect(byName['fo-10']).toBeDefined();
    expect(byName['w-f10-branch']).toMatchObject({ parentName: 'fo-10', depth: 2 });
    expect(byName['fo-1-extra']).toBeDefined();
    expect(byName['w-f1-extra-branch']).toMatchObject({ parentName: 'fo-1-extra', depth: 2 });
    expect(byName['w-f10-retired']).toBeUndefined();

    // All edges touching removed nodes are dropped.
    expect(edgeSet.has(edgeKey('swarm-orch', 'fo-1'))).toBe(false);
    expect(edgeSet.has(edgeKey('fo-1', 'w-f1-by-id'))).toBe(false);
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
        { name: 'hw-watchdog', role: 'hardware-watchdog', state: 'waiting', killed: false },
        { name: 'merge-app', role: 'merge-resolver', state: 'waiting', killed: false },
        { name: 'fo-1', role: 'feature-orchestrator', featureId: 'feat-1', state: 'stopped', killed: true },
        { name: 'w-1', role: 'swarm-worker', featureId: 'feat-1', state: 'stopped', killed: true },
        { name: 'fo-2', role: 'feature-orchestrator', featureId: 'feat-2', state: 'stopped', killed: false },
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

    const graph = buildSwarmRadialGraph(allDoneSnap, { expandAll: true });
    expect(graph.hubNames).toEqual(['hitl', 'swarm-orch', 'hw-watchdog', 'merge-app']);
    expect(graph.nodes).toHaveLength(4);
    expect(graph.nodes.every((n) => n.isCore)).toBe(true);
    expect(graph.hiddenFinishedFeatureCount).toBe(2);
    expect(graph.hiddenKilledCount).toBe(0);
  });

  it('shows completed features during replay before completionSeq and removes them once feature_completed passes', () => {
    const beforeComplete = buildSwarmRadialGraph(mixedSnap, {
      maxSeq: 6,
      toolRequests,
      expandAll: true,
    });
    assertConnectedGraphInvariants(beforeComplete, 'replay-before-complete');
    expect(beforeComplete.maxSeq).toBe(8);
    expect(beforeComplete.hiddenFinishedFeatureCount).toBe(0);
    expect(beforeComplete.hiddenKilledCount).toBe(0);
    expect(beforeComplete.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(beforeComplete.nodes.find((n) => n.name === 'w-f1-by-id')).toBeDefined();
    expect(beforeComplete.nodes.find((n) => n.name === 'w-f1-live-shutdown')).toBeDefined();
    expect(beforeComplete.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();

    const atComplete = buildSwarmRadialGraph(mixedSnap, {
      maxSeq: 7,
      toolRequests,
      expandAll: true,
    });
    assertConnectedGraphInvariants(atComplete, 'replay-at-complete');
    expect(atComplete.maxSeq).toBe(8);
    expect(atComplete.hiddenFinishedFeatureCount).toBe(1);
    expect(atComplete.hiddenKilledCount).toBe(0);
    expect(atComplete.nodes.find((n) => n.name === 'fo-1')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f1-by-id')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f1-live-shutdown')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f1-post-only')).toBeUndefined();
    expect(atComplete.nodes.find((n) => n.name === 'fo-10')).toBeDefined();
    expect(atComplete.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();
    expect(atComplete.edges.find((e) => e.from === 'fo-1' || e.to === 'fo-1')).toBeUndefined();
  });

  it('restores completed features, workers, edges, and retired nodes when showFinished is true', () => {
    const liveShown = buildSwarmRadialGraph(mixedSnap, {
      showFinished: true,
      expandAll: true,
      toolRequests,
    });
    assertConnectedGraphInvariants(liveShown, 'show-finished-live');
    expect(liveShown.hiddenFinishedFeatureCount).toBe(0);
    expect(liveShown.hiddenKilledCount).toBe(0);
    expect(liveShown.nodes.find((n) => n.name === 'fo-1')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-by-id')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-by-name')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f1-post-only')).toBeDefined();
    expect(liveShown.nodes.find((n) => n.name === 'w-f10-retired')).toBeDefined();
    expect(liveShown.edges.find((e) => e.from === 'fo-1' && e.to === 'merge-app')).toBeDefined();
    expect(liveShown.edges.find((e) => e.from === 'w-f1-by-id' && e.to === 'hw-watchdog')).toBeDefined();
  });
});

describe('buildSwarmRadialGraph — generative zero-disconnected-nodes invariant', () => {
  function seededRng(seed: number): () => number {
    let s = seed >>> 0;
    return () => {
      s = (Math.imul(s, 1664525) + 1013904223) >>> 0;
      return s / 0x100000000;
    };
  }

  it('enforces connected cycle-free ancestry and valid edge endpoints across 40 varied synthetic graphs', () => {
    for (let trial = 1; trial <= 40; trial += 1) {
      const rand = seededRng(trial * 7919 + 17);
      const members: ApexSwarmMember[] = [];
      const features: SwarmFeatureTask[] = [];
      const posts: SwarmBoardPost[] = [];

      // Vary core hub composition
      if (trial % 5 !== 0) {
        members.push({
          name: 'swarm-orch',
          role: 'swarm-orchestrator',
          state: 'working',
          killed: false,
        });
      }
      if (rand() > 0.3) {
        members.push({
          name: 'hw-watchdog',
          role: 'hardware-watchdog',
          state: 'waiting',
          killed: false,
        });
      }
      if (rand() > 0.3) {
        members.push({
          name: 'merge-app',
          role: 'merge-resolver',
          state: 'waiting',
          killed: false,
        });
      }

      const featureCount = 1 + Math.floor(rand() * 6);
      const statuses = ['implementing', 'in_merge_review', 'completed'] as const;
      const workerStates = ['working', 'waiting', 'stopped', 'killed'] as const;
      let seq = 1;

      for (let f = 1; f <= featureCount; f += 1) {
        const fid = `feat-${f}`;
        const foName = `fo-${f}`;
        const status = statuses[Math.floor(rand() * statuses.length)];
        const oldData = rand() > 0.5;
        const foKilled = status === 'completed' ? rand() > 0.3 : rand() > 0.9;
        const workerNames: string[] = [];

        members.push({
          name: foName,
          role: 'feature-orchestrator',
          featureId: fid,
          branch: `swarm/${fid}`,
          spawnedBy: oldData ? undefined : 'swarm-orch',
          state: foKilled ? 'killed' : 'working',
          killed: foKilled,
        });
        posts.push({ seq: seq++, agent: 'swarm-orch', text: `Start ${fid}`, mentions: [foName] });

        const wCount = Math.floor(rand() * 5);
        let prevWorker: string | undefined;
        for (let w = 1; w <= wCount; w += 1) {
          const wName = `w-t${trial}-f${f}-${w}`;
          const st = workerStates[Math.floor(rand() * workerStates.length)];
          const killed = st === 'killed';
          const mode = Math.floor(rand() * 4);

          const m: ApexSwarmMember = {
            name: wName,
            role: 'swarm-worker',
            state: st,
            killed,
          };
          if (mode === 0) {
            m.spawnedBy = prevWorker && rand() > 0.5 ? prevWorker : foName;
          } else if (mode === 1) {
            m.featureId = fid;
          } else if (mode === 2) {
            m.branch = `swarm/${fid}--${wName}`;
          } else {
            workerNames.push(wName);
          }
          members.push(m);
          posts.push({ seq: seq++, agent: foName, text: `Task ${wName}`, mentions: [wName] });
          prevWorker = wName;
        }

        features.push({
          id: fid,
          title: `Feature ${f}`,
          prompt: `Prompt ${f}`,
          repoPath: '/repo/app',
          branch: `swarm/${fid}`,
          orchestratorName: foName,
          workerNames: oldData ? [] : workerNames,
          status,
          createdAt: '2026-12-28T10:00:00Z',
          updatedAt: '2026-12-28T10:05:00Z',
        });

        if (status === 'completed') {
          posts.push({
            seq: seq++,
            agent: foName,
            kind: 'feature_completed',
            text: `Feature ${fid} completed`,
            mentions: ['swarm-orch'],
          });
        }
      }

      // Direct-to-core worker, orphan worker, and cycle workers
      if (rand() > 0.4) {
        members.push({
          name: `w-core-${trial}`,
          role: 'swarm-worker',
          spawnedBy: rand() > 0.5 ? 'hitl' : 'swarm-orch',
          state: 'working',
          killed: false,
        });
      }
      members.push({
        name: `w-orphan-${trial}`,
        role: 'swarm-worker',
        state: 'working',
        killed: false,
      });
      members.push({
        name: `w-cyc-a-${trial}`,
        role: 'swarm-worker',
        spawnedBy: `w-cyc-b-${trial}`,
        state: 'working',
        killed: false,
      });
      members.push({
        name: `w-cyc-b-${trial}`,
        role: 'swarm-worker',
        spawnedBy: `w-cyc-a-${trial}`,
        state: 'working',
        killed: false,
      });

      // Random ghost @mentions to archived/nonexistent workers
      posts.push({
        seq: seq++,
        agent: 'fo-archived-99',
        text: 'Old mention noise',
        mentions: ['p112-review', 'p112-lease', `w-orphan-${trial}`, 'ghost-x', 'all'],
      });

      const snap = makeApexSnapshot({ members, features, posts });
      const midSeq = Math.max(1, Math.floor(seq / 2));

      const configs = [
        {},
        { expandedFeatures: ['feat-1'] },
        { expandAll: true },
        { showFinished: true, expandAll: true },
        { maxSeq: midSeq, expandAll: true },
        { maxSeq: seq, expandAll: true },
      ];

      for (const cfg of configs) {
        const graph = buildSwarmRadialGraph(snap, cfg);
        assertConnectedGraphInvariants(graph, `trial-${trial}-${JSON.stringify(cfg)}`);
        expect(graph.nodes.find((n) => n.name === 'p112-review')).toBeUndefined();
        expect(graph.nodes.find((n) => n.name === 'ghost-x')).toBeUndefined();
        expect(graph.nodes.find((n) => n.name === `w-orphan-${trial}`)).toBeUndefined();
      }
    }
  });
});

describe('layoutSwarmRadialGraph — collision-free local fan-out sweep', () => {
  function buildMultiFeatureSnapshot(featureCount: number, workersPerFeature: number): ApexSwarmSnapshot {
    const members: ApexSwarmMember[] = [...makeApexSnapshot().members];
    const features: SwarmFeatureTask[] = [];
    const posts: SwarmBoardPost[] = [];
    let seq = 1;

    for (let f = 1; f <= featureCount; f += 1) {
      const foName = `fo-feat-${f}`;
      const fid = `feat-${f}`;
      const workerNames: string[] = [];
      members.push({
        name: foName,
        role: 'feature-orchestrator',
        featureId: fid,
        spawnedBy: 'swarm-orch',
        state: 'working',
        killed: false,
      });
      posts.push({ seq: seq++, agent: 'swarm-orch', text: `Launch ${foName}`, mentions: [foName] });

      for (let w = 1; w <= workersPerFeature; w += 1) {
        const wName = `w-f${f}-${w}`;
        workerNames.push(wName);
        members.push({
          name: wName,
          role: 'swarm-worker',
          featureId: fid,
          spawnedBy: foName,
          state: 'working',
          killed: false,
        });
        posts.push({ seq: seq++, agent: foName, text: `Assign ${wName}`, mentions: [wName] });
      }

      features.push({
        id: fid,
        title: `Feature ${f}`,
        prompt: `Implement ${fid}`,
        repoPath: '/repo/app',
        branch: `swarm/${fid}`,
        orchestratorName: foName,
        workerNames,
        status: 'implementing',
        createdAt: '2026-12-28T10:00:00Z',
        updatedAt: '2026-12-28T10:05:00Z',
      });
    }

    return makeApexSnapshot({ members, features, posts });
  }

  it('lays out a 4-node idle apex Core Hub with swarm-orch centered and balanced satellites', () => {
    const graph = buildSwarmRadialGraph(makeApexSnapshot());
    const layout = layoutSwarmRadialGraph(graph);

    expect(layout.centerX).toBe(0);
    expect(layout.centerY).toBe(0);
    expect(layout.nodeMap['swarm-orch'].x).toBeCloseTo(0, 5);
    expect(layout.nodeMap['swarm-orch'].y).toBeCloseTo(0, 5);
    expect(layout.nodeMap.hitl.x).toBeCloseTo(0, 5);
    expect(layout.nodeMap.hitl.y).toBeLessThan(0);
    expect(minPairwiseDistance(layout.nodes)).toBeGreaterThanOrEqual(96);
    expect(layout.rings).toHaveLength(1);
  });

  it('guarantees zero overlaps (>= 90px) and local angular fan-out across ALL 1-8 features x 0-6 workers (collapsed, 1 expanded, partial, and all 48 expanded)', () => {
    for (let fCount = 1; fCount <= 8; fCount += 1) {
      for (let wCount = 0; wCount <= 6; wCount += 1) {
        const snap = buildMultiFeatureSnapshot(fCount, wCount);
        const expansionModes: Array<{ label: string; opts: { expandedFeatures?: string[]; expandAll?: boolean } }> = [
          { label: 'collapsed', opts: {} },
        ];
        if (wCount > 0) {
          expansionModes.push({ label: 'one-expanded', opts: { expandedFeatures: ['feat-1'] } });
          if (fCount >= 3) {
            expansionModes.push({
              label: 'partial-expanded',
              opts: { expandedFeatures: ['feat-1', `feat-${Math.ceil(fCount / 2)}`] },
            });
          }
          expansionModes.push({ label: 'all-expanded', opts: { expandAll: true } });
        }

        for (const mode of expansionModes) {
          const graph = buildSwarmRadialGraph(snap, mode.opts);
          const layout = layoutSwarmRadialGraph(graph);

          const minDist = minPairwiseDistance(layout.nodes);
          expect(
            minDist,
            `overlap for ${fCount} features x ${wCount} workers (${mode.label}): minDist=${minDist.toFixed(1)}`,
          ).toBeGreaterThanOrEqual(90);

          // ViewBox is symmetric around (0, 0)
          expect(layout.viewBox.x).toBe(-layout.viewBox.width / 2);
          expect(layout.viewBox.y).toBe(-layout.viewBox.height / 2);

          // Every expanded worker sits locally behind its Feature Owner (<= 60° from FO angle)
          for (const node of layout.nodes) {
            if (node.depth === 2 && node.parentName) {
              const parent = layout.nodeMap[node.parentName];
              expect(parent).toBeDefined();
              const diff = angularDistance(node.angle, parent.angle);
              expect(
                diff,
                `worker ${node.name} scattered (${((diff * 180) / Math.PI).toFixed(1)} deg) from ${parent.name} in ${fCount}x${wCount} (${mode.label})`,
              ).toBeLessThanOrEqual(Math.PI / 3 + 1e-6);
            }
          }
        }
      }
    }
  });
});

describe('computeEdgeGeometry and computeGraphHighlight', () => {
  it('produces valid SVG quadratic Bezier paths, separates bidirectional curves, and respects Feature Owner radius (r=28)', () => {
    const fo: PositionedRadialNode = {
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
      cluster: {
        clusterKey: 'feat-1',
        featureId: 'feat-1',
        expanded: false,
        visibleWorkerCount: 1,
        totalWorkerCount: 1,
        workingWorkerCount: 1,
        waitingWorkerCount: 0,
        stoppedWorkerCount: 0,
        retiredWorkerCount: 0,
        liveWorkerCount: 1,
      },
      x: -100,
      y: 0,
      angle: Math.PI,
      radius: 100,
      ring: 1,
    };
    const core: PositionedRadialNode = {
      ...fo,
      name: 'merge-app',
      role: 'merge-resolver',
      isCore: true,
      coreRole: 'merge-resolver',
      cluster: undefined,
      depth: 0,
      x: 100,
      y: 0,
      angle: 0,
      radius: 100,
      ring: 0,
    };

    const forward = computeEdgeGeometry(fo, core, true);
    const backward = computeEdgeGeometry(core, fo, true);
    const uni = computeEdgeGeometry(fo, core, false);

    // Feature Owner start point trimmed by r = 28 -> x = -100 + 28 = -72
    expect(forward.d.startsWith('M -72 0 ')).toBe(true);
    // Core node start point trimmed by r = 26 -> x = 100 - 26 = 74
    expect(backward.d.startsWith('M 74 0 ')).toBe(true);

    expect(forward.d).toMatch(
      /^M -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? Q -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)? -?\d+(?:\.\d+)?$/,
    );
    expect(uni.bidirectional).toBe(false);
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
        { name: 'w-peer', role: 'swarm-worker', featureId: 'f1', state: 'waiting', killed: false },
      ],
      features: [
        {
          id: 'f1',
          title: 'F1',
          prompt: 'F1',
          repoPath: '/repo/app',
          branch: 'swarm/f1',
          orchestratorName: 'fo-1',
          workerNames: ['w-1', 'w-peer'],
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

    const graph = buildSwarmRadialGraph(snap, { expandAll: true });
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
