import { isOutgoingSwarmAgent } from './messages';
import type {
  ApexSwarmSnapshot,
  SwarmBoardPost,
  SwarmFeatureTask,
  SwarmHardwareToolRequest,
  SwarmMemberState,
  SwarmMergeRequest,
} from './types';

export type SwarmCoreRole =
  | 'hitl'
  | 'swarm-orchestrator'
  | 'hardware-watchdog'
  | 'merge-resolver';

export type SwarmEdgeKind =
  | 'mention'
  | 'delegation'
  | 'merge-submit'
  | 'merge-verdict'
  | 'watchdog';

export interface FeatureClusterInfo {
  clusterKey: string;
  featureId: string;
  featureTitle?: string;
  featureStatus?: string;
  expanded: boolean;
  visibleWorkerCount: number;
  totalWorkerCount: number;
  workingWorkerCount: number;
  waitingWorkerCount: number;
  stoppedWorkerCount: number;
  retiredWorkerCount: number;
  liveWorkerCount: number;
}

export interface RadialGraphOptions {
  maxSeq?: number;
  hideKilled?: boolean;
  showFinished?: boolean;
  toolRequests?: readonly SwarmHardwareToolRequest[];
  expandedFeatures?: ReadonlySet<string> | readonly string[];
  expandAll?: boolean;
}

export interface RadialGraphNode {
  name: string;
  role: string;
  state: SwarmMemberState;
  model: string;
  harness?: string;
  featureId?: string;
  spawnedBy?: string;
  branch?: string;
  tier?: string;
  postCount: number;
  mentionCount: number;
  isCore: boolean;
  coreRole?: SwarmCoreRole;
  depth: number;
  parentName?: string;
  firstSeenSeq: number;
  lastActiveSeq: number;
  killed: boolean;
  throttled?: boolean;
  watchdogSummary?: string;
  cluster?: FeatureClusterInfo;
}

export interface RadialGraphEdge {
  from: string;
  to: string;
  count: number;
  mentionCount: number;
  lastSeq: number;
  kind: SwarmEdgeKind;
  kinds: SwarmEdgeKind[];
  structural: boolean;
}

export interface SwarmRadialGraph {
  nodes: RadialGraphNode[];
  edges: RadialGraphEdge[];
  maxSeq: number;
  hubNames: string[];
  maxDepth: number;
  hiddenKilledCount: number;
  hiddenFinishedFeatureCount: number;
}

export interface PositionedRadialNode extends RadialGraphNode {
  x: number;
  y: number;
  angle: number;
  radius: number;
  ring: number;
}

export interface RadialRingGuide {
  depth: number;
  radius: number;
  label: string;
}

export interface RadialViewBox {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface SwarmRadialLayout {
  nodes: PositionedRadialNode[];
  nodeMap: Record<string, PositionedRadialNode>;
  edges: RadialGraphEdge[];
  rings: RadialRingGuide[];
  hubRadius: number;
  centerX: number;
  centerY: number;
  viewBox: RadialViewBox;
}

export interface RadialEdgeGeometry {
  d: string;
  labelX: number;
  labelY: number;
  bidirectional: boolean;
}

export interface GraphHighlightSet {
  nodes: Set<string>;
  edges: Set<string>;
  pathNodes: Set<string>;
}

const TWO_PI = Math.PI * 2;
const DEFAULT_VIEWBOX: RadialViewBox = { x: -380, y: -250, width: 760, height: 500 };

const CORE_ROLE_ORDER: Record<SwarmCoreRole, number> = {
  hitl: 0,
  'swarm-orchestrator': 1,
  'hardware-watchdog': 2,
  'merge-resolver': 3,
};

const SATELLITE_ROLE_ORDER: Record<SwarmCoreRole, number> = {
  hitl: 0,
  'merge-resolver': 1,
  'hardware-watchdog': 2,
  'swarm-orchestrator': 3,
};

function makeEdgeKey(from: string, to: string): string {
  return `${from}\u0000${to}`;
}

function normalizeAngle(angle: number): number {
  const mod = angle % TWO_PI;
  return mod < 0 ? mod + TWO_PI : mod;
}

function fmtCoord(value: number): string {
  return Number(value.toFixed(2)).toString();
}

function structuralPriority(kind: SwarmEdgeKind): number {
  switch (kind) {
    case 'mention':
      return 4;
    case 'merge-verdict':
      return 3;
    case 'merge-submit':
      return 2;
    case 'watchdog':
      return 2;
    case 'delegation':
      return 1;
  }
}

/**
 * Classifies whether a swarm actor belongs in the Core Hub (`depth: 0`).
 */
export function detectCoreRole(
  name: string,
  role: string | undefined,
): SwarmCoreRole | undefined {
  const lowerName = name.trim().replace(/^@+/, '').trim().toLowerCase();
  const lowerRole = (role ?? '').trim().toLowerCase();

  if (isOutgoingSwarmAgent(name) || isOutgoingSwarmAgent(lowerName) || lowerRole === 'hitl') {
    return 'hitl';
  }
  if (
    lowerRole === 'swarm-orchestrator' ||
    lowerName === 'swarm-orch' ||
    lowerName === 'swarm-orchestrator'
  ) {
    return 'swarm-orchestrator';
  }
  if (
    lowerRole === 'hardware-watchdog' ||
    lowerName === 'hw-watchdog' ||
    lowerName === 'hardware-watchdog'
  ) {
    return 'hardware-watchdog';
  }
  if (
    lowerRole === 'merge-resolver' ||
    /^merge[-_]/i.test(lowerName) ||
    lowerName === 'merge-resolver'
  ) {
    return 'merge-resolver';
  }
  return undefined;
}

/**
 * Trims leading `@` and whitespace from an actor name, collapsing HITL aliases
 * (`hitl`, `operator`, `user`, `human`) to `'hitl'`.
 */
export function normalizeGraphActorName(raw: string): string {
  const clean = raw.trim().replace(/^@+/, '').trim();
  if (!clean) return '';
  if (isOutgoingSwarmAgent(clean)) {
    return 'hitl';
  }
  return clean;
}

function compareCoreNodes(a: RadialGraphNode, b: RadialGraphNode): number {
  const rankA = a.coreRole ? CORE_ROLE_ORDER[a.coreRole] : 99;
  const rankB = b.coreRole ? CORE_ROLE_ORDER[b.coreRole] : 99;
  return rankA - rankB || a.name.localeCompare(b.name);
}

function compareGraphNodes(a: RadialGraphNode, b: RadialGraphNode): number {
  if (a.isCore !== b.isCore) return a.isCore ? -1 : 1;
  if (a.isCore && b.isCore) return compareCoreNodes(a, b);
  return a.depth - b.depth || a.firstSeenSeq - b.firstSeenSeq || a.name.localeCompare(b.name);
}

function expandPostMentions(
  post: SwarmBoardPost,
  from: string,
  rosterNames: readonly string[],
): Set<string> {
  const targets = new Set<string>();
  if (!post.mentions || post.mentions.length === 0) {
    return targets;
  }
  for (const rawMention of post.mentions) {
    const clean = rawMention.trim().replace(/^@+/, '').trim();
    if (!clean) continue;
    if (clean.toLowerCase() === 'all') {
      for (const candidate of rosterNames) {
        if (candidate && candidate !== from) {
          targets.add(candidate);
        }
      }
      continue;
    }
    const normalized = normalizeGraphActorName(clean);
    if (normalized && normalized !== from) {
      targets.add(normalized);
    }
  }
  return targets;
}

interface SeqRange {
  first: number;
  last: number;
}

function recordSeq(map: Map<string, SeqRange>, name: string, seq: number): void {
  if (!name) return;
  const existing = map.get(name);
  if (!existing) {
    map.set(name, { first: seq, last: seq });
    return;
  }
  if (seq < existing.first) existing.first = seq;
  if (seq > existing.last) existing.last = seq;
}

const COMPLETION_TEXT_RE = /\b(completed|complete|merged)\b/i;

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function matchesFeatureBranchPrefix(branch: string | undefined, featureId: string): boolean {
  if (!branch || !featureId) return false;
  const cleanBranch = branch.trim();
  const prefix = `swarm/${featureId.trim()}`;
  return (
    cleanBranch === prefix ||
    cleanBranch.startsWith(`${prefix}/`) ||
    cleanBranch.startsWith(`${prefix}--`)
  );
}

function findFeatureCompletionSeq(
  feat: SwarmFeatureTask,
  allSortedPosts: readonly SwarmBoardPost[],
  coreNodes: ReadonlyMap<string, RadialGraphNode>,
): number | undefined {
  const cleanId = feat.id.trim();
  const idPattern = cleanId ? new RegExp(`\\b${escapeRegExp(cleanId)}\\b`, 'i') : null;
  const foName = feat.orchestratorName ? normalizeGraphActorName(feat.orchestratorName) : '';

  // (a) Prefer structured feature_completed posts matching feat.id in text,
  //     falling back to matching the feature's orchestrator name.
  let foCompletedSeq: number | undefined;
  for (const post of allSortedPosts) {
    if ((post.kind ?? '').trim().toLowerCase() !== 'feature_completed') continue;
    if (idPattern && idPattern.test(post.text)) {
      return post.seq;
    }
    if (foCompletedSeq === undefined && foName) {
      const normAuthor = normalizeGraphActorName(post.agent);
      if (normAuthor && normAuthor === foName) {
        foCompletedSeq = post.seq;
      }
    }
  }
  if (foCompletedSeq !== undefined) {
    return foCompletedSeq;
  }

  // (b) Fallback: text matches feat.id and completed/complete/merged,
  //     preferring posts authored by the feature orchestrator, core orchestrator, or merge resolver.
  if (!idPattern) return undefined;
  let fallbackSeq: number | undefined;
  for (const post of allSortedPosts) {
    if (!idPattern.test(post.text) || !COMPLETION_TEXT_RE.test(post.text)) continue;
    const normAuthor = normalizeGraphActorName(post.agent);
    const authorCoreRole =
      coreNodes.get(normAuthor)?.coreRole ?? detectCoreRole(normAuthor, undefined);
    const isPreferred =
      (Boolean(foName) && normAuthor === foName) ||
      authorCoreRole === 'swarm-orchestrator' ||
      authorCoreRole === 'merge-resolver';
    if (isPreferred) {
      return post.seq;
    }
    if (fallbackSeq === undefined) {
      fallbackSeq = post.seq;
    }
  }
  return fallbackSeq;
}

interface ResolvedOwnership {
  directParent: string;
  owningFo?: string;
}

/**
 * Builds a connected, collapsible Core Hub -> Feature Owner Circles radial graph from an
 * `ApexSwarmSnapshot`.
 *
 * - Never synthesizes unattached floating ghost nodes from arbitrary board `@mentions`.
 * - Every visible non-core node has strict provenance (`spawnedBy`, exact `featureId`,
 *   `features[].workerNames`, or exact `swarm/<featureId>` branch prefix) and a cycle-free
 *   ancestor chain to a visible Core Hub node with a structural `delegation` edge.
 * - Feature clusters start collapsed by default; pass `expandedFeatures` or `expandAll` to
 *   reveal child workers anchored to their Feature Owner.
 */
export function buildSwarmRadialGraph(
  snapshot: ApexSwarmSnapshot,
  opts: RadialGraphOptions = {},
): SwarmRadialGraph {
  const posts = snapshot.posts ?? [];
  const members = snapshot.members ?? [];
  const features: readonly SwarmFeatureTask[] = snapshot.features ?? [];
  const mergeQueue: readonly SwarmMergeRequest[] = snapshot.mergeQueue ?? [];
  const watchdog = snapshot.watchdog;
  const pendingHitlCount = snapshot.pendingHitlCount ?? 0;

  let maxSeq = 0;
  for (const post of posts) {
    if (post.seq > maxSeq) maxSeq = post.seq;
  }

  const replayMode = opts.maxSeq !== undefined;
  const showFinished = Boolean(opts.showFinished);
  const hideKilled = opts.hideKilled !== undefined ? opts.hideKilled : !showFinished && !replayMode;
  const expandedSet = new Set<string>();
  if (opts.expandedFeatures) {
    for (const key of opts.expandedFeatures) {
      if (typeof key === 'string' && key.trim()) {
        expandedSet.add(key.trim());
      }
    }
  }

  const allSortedPosts = [...posts].sort((a, b) => a.seq - b.seq);
  const filteredPosts = replayMode
    ? allSortedPosts.filter((post) => post.seq <= opts.maxSeq!)
    : allSortedPosts;

  const featureById = new Map<string, SwarmFeatureTask>();
  for (const feat of features) {
    if (feat.id) featureById.set(feat.id, feat);
  }

  const coreNodes = new Map<string, RadialGraphNode>();
  const nonCoreMemberMap = new Map<string, RadialGraphNode>();

  const ensureHitlCore = (): RadialGraphNode => {
    const hitlState: SwarmMemberState = pendingHitlCount > 0 ? 'working' : 'waiting';
    let hitl = coreNodes.get('hitl');
    if (!hitl) {
      hitl = {
        name: 'hitl',
        role: 'hitl',
        state: hitlState,
        model: '',
        postCount: 0,
        mentionCount: 0,
        isCore: true,
        coreRole: 'hitl',
        depth: 0,
        firstSeenSeq: 0,
        lastActiveSeq: 0,
        killed: false,
      };
      coreNodes.set('hitl', hitl);
    } else {
      hitl.role = 'hitl';
      hitl.coreRole = 'hitl';
      hitl.state = hitlState;
      hitl.killed = false;
      hitl.isCore = true;
      hitl.depth = 0;
      hitl.firstSeenSeq = 0;
    }
    return hitl;
  };

  ensureHitlCore();

  // Classify genuine snapshot members into Core Hub vs non-core.
  for (const member of members) {
    if (!member.name) continue;
    const normName = normalizeGraphActorName(member.name);
    if (!normName) continue;

    const coreRole = detectCoreRole(normName, member.role);
    const model = member.model || '';
    const killed = Boolean(member.killed);
    const state: SwarmMemberState = killed ? 'killed' : member.state;
    const normSpawnedBy = member.spawnedBy ? normalizeGraphActorName(member.spawnedBy) || undefined : undefined;

    if (coreRole) {
      if (coreRole === 'hitl') {
        const hitl = ensureHitlCore();
        if (model && !hitl.model) hitl.model = model;
        if (member.harness && !hitl.harness) hitl.harness = member.harness;
        if (member.tier && !hitl.tier) hitl.tier = member.tier;
        continue;
      }
      coreNodes.set(normName, {
        name: normName,
        role: member.role || coreRole,
        state,
        model,
        harness: member.harness,
        featureId: member.featureId,
        spawnedBy: normSpawnedBy,
        branch: member.branch,
        tier: member.tier,
        postCount: 0,
        mentionCount: 0,
        isCore: true,
        coreRole,
        depth: 0,
        firstSeenSeq: 0,
        lastActiveSeq: 0,
        killed,
      });
      continue;
    }

    nonCoreMemberMap.set(normName, {
      name: normName,
      role: member.role || 'swarm-worker',
      state,
      model,
      harness: member.harness,
      featureId: member.featureId,
      spawnedBy: normSpawnedBy,
      branch: member.branch,
      tier: member.tier,
      postCount: 0,
      mentionCount: 0,
      isCore: false,
      depth: 1,
      firstSeenSeq: 0,
      lastActiveSeq: 0,
      killed,
    });
  }

  // Synthesize watchdog core node & annotate watchdog metadata.
  if (watchdog) {
    const hasWatchdog = [...coreNodes.values()].some((n) => n.coreRole === 'hardware-watchdog');
    if (!hasWatchdog) {
      coreNodes.set('hw-watchdog', {
        name: 'hw-watchdog',
        role: 'hardware-watchdog',
        state: 'waiting',
        model: '',
        postCount: 0,
        mentionCount: 0,
        isCore: true,
        coreRole: 'hardware-watchdog',
        depth: 0,
        firstSeenSeq: 0,
        lastActiveSeq: 0,
        killed: false,
      });
    }
    const summary = `CPU ${watchdog.load1.toFixed(1)}/${watchdog.cpuCount || '?'}c · RAM ${Math.round(watchdog.ramUsedPercent)}%`;
    for (const node of coreNodes.values()) {
      if (node.coreRole === 'hardware-watchdog') {
        node.throttled = Boolean(watchdog.throttled);
        node.watchdogSummary = summary;
      }
    }
  }

  // Synthesize merge-resolver core nodes referenced by mergeQueue.
  for (const mr of mergeQueue) {
    if (!mr.resolverName?.trim()) continue;
    const resolver = normalizeGraphActorName(mr.resolverName);
    if (!resolver || coreNodes.has(resolver)) continue;
    coreNodes.set(resolver, {
      name: resolver,
      role: 'merge-resolver',
      state: mr.status === 'reviewing' ? 'working' : 'waiting',
      model: '',
      postCount: 0,
      mentionCount: 0,
      isCore: true,
      coreRole: 'merge-resolver',
      depth: 0,
      firstSeenSeq: 0,
      lastActiveSeq: 0,
      killed: false,
    });
  }

  // Record explicit per-actor sequence appearance from filteredPosts (never expanding @all
  // into future/unknown actors so replay mode never leaks future workers).
  const seenSeq = new Map<string, SeqRange>();
  const filteredPostActors = new Set<string>();
  for (const post of filteredPosts) {
    const from = normalizeGraphActorName(post.agent);
    if (from) {
      filteredPostActors.add(from);
      recordSeq(seenSeq, from, post.seq);
    }
    for (const rawMention of post.mentions ?? []) {
      const clean = rawMention.trim().replace(/^@+/, '').trim();
      if (!clean || clean.toLowerCase() === 'all') continue;
      const to = normalizeGraphActorName(clean);
      if (to) {
        filteredPostActors.add(to);
        recordSeq(seenSeq, to, post.seq);
      }
    }
  }

  // Ensure any Core Hub actor discovered via filteredPosts is placed in coreNodes.
  for (const actor of filteredPostActors) {
    if (coreNodes.has(actor)) continue;
    const coreRole = detectCoreRole(actor, undefined);
    if (!coreRole) continue;
    if (coreRole === 'hitl') {
      ensureHitlCore();
      continue;
    }
    coreNodes.set(actor, {
      name: actor,
      role: coreRole,
      state: 'waiting',
      model: '',
      postCount: 0,
      mentionCount: 0,
      isCore: true,
      coreRole,
      depth: 0,
      firstSeenSeq: 0,
      lastActiveSeq: 0,
      killed: false,
    });
  }

  // Update lastActiveSeq for core nodes seen in filtered posts.
  for (const coreNode of coreNodes.values()) {
    const seq = seenSeq.get(coreNode.name);
    if (seq) {
      coreNode.lastActiveSeq = seq.last;
    }
  }

  // Build genuine non-core candidates ONLY from snapshot.members and explicit snapshot.features
  // orchestrators/workers. Never synthesize ghost nodes from raw board @mentions.
  const explicitFoNames = new Set<string>();
  const featureByFoName = new Map<string, SwarmFeatureTask>();
  const allNonCoreCandidates = new Map<string, RadialGraphNode>();

  for (const memberNode of nonCoreMemberMap.values()) {
    allNonCoreCandidates.set(memberNode.name, memberNode);
    if (memberNode.role.trim().toLowerCase() === 'feature-orchestrator') {
      explicitFoNames.add(memberNode.name);
    }
  }

  for (const feat of features) {
    const foName = feat.orchestratorName
      ? normalizeGraphActorName(feat.orchestratorName)
      : '';
    if (foName && !coreNodes.has(foName)) {
      explicitFoNames.add(foName);
      if (!featureByFoName.has(foName)) {
        featureByFoName.set(foName, feat);
      }
      const existingFo = allNonCoreCandidates.get(foName);
      if (existingFo) {
        if (!existingFo.featureId && feat.id) existingFo.featureId = feat.id;
        if (!existingFo.branch && feat.branch) existingFo.branch = feat.branch;
      } else {
        allNonCoreCandidates.set(foName, {
          name: foName,
          role: 'feature-orchestrator',
          state: 'stopped',
          model: '',
          featureId: feat.id,
          branch: feat.branch,
          postCount: 0,
          mentionCount: 0,
          isCore: false,
          depth: 1,
          firstSeenSeq: 0,
          lastActiveSeq: 0,
          killed: false,
        });
      }
    }

    for (const rawWorker of feat.workerNames ?? []) {
      const wName = normalizeGraphActorName(rawWorker);
      if (!wName || coreNodes.has(wName) || allNonCoreCandidates.has(wName)) continue;
      allNonCoreCandidates.set(wName, {
        name: wName,
        role: 'swarm-worker',
        state: 'stopped',
        model: '',
        featureId: feat.id,
        branch: feat.branch,
        postCount: 0,
        mentionCount: 0,
        isCore: false,
        depth: 1,
        firstSeenSeq: 0,
        lastActiveSeq: 0,
        killed: false,
      });
    }
  }

  // Identify finished features to hide (including all owned workers and transitive spawnedBy chains).
  const hiddenFinishedFeatureIds = new Set<string>();
  const hiddenFinishedNodeNames = new Set<string>();

  if (!showFinished) {
    for (const feat of features) {
      if (feat.status !== 'completed') continue;
      let shouldHide = false;
      if (!replayMode) {
        shouldHide = true;
      } else {
        const completionSeq = findFeatureCompletionSeq(feat, allSortedPosts, coreNodes);
        shouldHide = completionSeq !== undefined && opts.maxSeq! >= completionSeq;
      }
      if (!shouldHide) continue;
      if (feat.id) hiddenFinishedFeatureIds.add(feat.id);
      if (feat.orchestratorName) {
        const foName = normalizeGraphActorName(feat.orchestratorName);
        if (foName && !coreNodes.has(foName)) {
          hiddenFinishedNodeNames.add(foName);
        }
      }
      for (const rawWorker of feat.workerNames ?? []) {
        const wName = normalizeGraphActorName(rawWorker);
        if (wName && !coreNodes.has(wName)) {
          hiddenFinishedNodeNames.add(wName);
        }
      }
    }

    if (hiddenFinishedFeatureIds.size > 0 || hiddenFinishedNodeNames.size > 0) {
      let changed = true;
      while (changed) {
        changed = false;
        for (const node of allNonCoreCandidates.values()) {
          if (hiddenFinishedNodeNames.has(node.name)) continue;
          const byFeatureId = Boolean(
            node.featureId && hiddenFinishedFeatureIds.has(node.featureId),
          );
          const bySpawner = Boolean(
            node.spawnedBy && hiddenFinishedNodeNames.has(node.spawnedBy),
          );
          let byBranch = false;
          if (!byFeatureId && !bySpawner && node.branch) {
            for (const featId of hiddenFinishedFeatureIds) {
              if (matchesFeatureBranchPrefix(node.branch, featId)) {
                byBranch = true;
                break;
              }
            }
          }
          if (byFeatureId || bySpawner || byBranch) {
            hiddenFinishedNodeNames.add(node.name);
            changed = true;
          }
        }
      }
    }
  }

  const hiddenFinishedFeatureCount = hiddenFinishedFeatureIds.size;

  // Apply replay maxSeq gating and drop hidden finished-feature nodes.
  const activeCandidates = new Map<string, RadialGraphNode>();
  for (const node of allNonCoreCandidates.values()) {
    if (hiddenFinishedNodeNames.has(node.name)) continue;
    const seq = seenSeq.get(node.name);
    if (replayMode && !seq) continue;
    if (seq) {
      node.firstSeenSeq = seq.first;
      node.lastActiveSeq = seq.last;
    }
    activeCandidates.set(node.name, node);
  }

  const sortedCoreNodes = [...coreNodes.values()].sort(compareCoreNodes);
  const primarySwarmOrch = sortedCoreNodes.find((n) => n.coreRole === 'swarm-orchestrator');
  const primaryHub =
    primarySwarmOrch?.name ?? (coreNodes.has('hitl') ? 'hitl' : sortedCoreNodes[0]?.name);

  // Identify visible Feature Owners (Ring 1, depth 1).
  let hiddenKilledCount = 0;
  const visibleFoNodes = new Map<string, RadialGraphNode>();
  for (const node of activeCandidates.values()) {
    if (!explicitFoNames.has(node.name)) continue;
    if (hideKilled && (node.killed || node.state === 'killed')) {
      hiddenKilledCount += 1;
      continue;
    }
    const foParent =
      node.spawnedBy && coreNodes.has(node.spawnedBy) ? node.spawnedBy : primaryHub;
    if (!foParent) continue;
    node.parentName = foParent;
    node.depth = 1;
    visibleFoNodes.set(node.name, node);
  }

  // Exact lookup maps for visible Feature Owners (supporting both new and legacy swarm data).
  const foNameByFeatureId = new Map<string, string>();
  const foNameByWorkerName = new Map<string, string>();

  for (const feat of features) {
    const foName = feat.orchestratorName
      ? normalizeGraphActorName(feat.orchestratorName)
      : '';
    if (!foName || !visibleFoNodes.has(foName)) continue;
    if (feat.id && !foNameByFeatureId.has(feat.id)) {
      foNameByFeatureId.set(feat.id, foName);
    }
    for (const rawWorker of feat.workerNames ?? []) {
      const wName = normalizeGraphActorName(rawWorker);
      if (wName && wName !== foName && !foNameByWorkerName.has(wName)) {
        foNameByWorkerName.set(wName, foName);
      }
    }
  }

  for (const fo of visibleFoNodes.values()) {
    if (fo.featureId && !foNameByFeatureId.has(fo.featureId)) {
      foNameByFeatureId.set(fo.featureId, fo.name);
    }
  }

  const branchMatchEntries = [...foNameByFeatureId.entries()].sort(
    (a, b) => b[0].length - a[0].length || a[0].localeCompare(b[0]),
  );

  // Strict worker ownership resolution (Priorities 1-4; Priority 5 hides unowned orphans).
  const ownershipMemo = new Map<string, ResolvedOwnership | null>();

  const resolveWorkerOwnership = (
    name: string,
    visiting: Set<string>,
  ): ResolvedOwnership | null => {
    if (ownershipMemo.has(name)) {
      return ownershipMemo.get(name)!;
    }
    const node = activeCandidates.get(name);
    if (!node || explicitFoNames.has(name)) {
      ownershipMemo.set(name, null);
      return null;
    }
    if (visiting.has(name)) {
      return null;
    }
    visiting.add(name);

    let result: ResolvedOwnership | null = null;

    // 1. member.spawnedBy (normalized): Core Hub, visible Feature Owner, or another owned worker.
    if (node.spawnedBy && node.spawnedBy !== name) {
      const spawner = node.spawnedBy;
      if (coreNodes.has(spawner)) {
        result = { directParent: spawner, owningFo: undefined };
      } else if (visibleFoNodes.has(spawner)) {
        result = { directParent: spawner, owningFo: spawner };
      } else if (activeCandidates.has(spawner) && !explicitFoNames.has(spawner)) {
        const parentOwned = resolveWorkerOwnership(spawner, visiting);
        if (parentOwned) {
          result = {
            directParent: spawner,
            owningFo: parentOwned.owningFo,
          };
        }
      }
    }

    // 2. Exact member.featureId match against snapshot.features / visible FO featureIds.
    if (!result && node.featureId) {
      const foName = foNameByFeatureId.get(node.featureId);
      if (foName && visibleFoNodes.has(foName)) {
        result = { directParent: foName, owningFo: foName };
      }
    }

    // 3. Exact worker name match in features[].workerNames.
    if (!result) {
      const foName = foNameByWorkerName.get(name);
      if (foName && visibleFoNodes.has(foName)) {
        result = { directParent: foName, owningFo: foName };
      }
    }

    // 4. Exact branch prefix match (swarm/<id>, swarm/<id>/..., swarm/<id>--...).
    if (!result && node.branch) {
      for (const [featId, foName] of branchMatchEntries) {
        if (matchesFeatureBranchPrefix(node.branch, featId) && visibleFoNodes.has(foName)) {
          result = { directParent: foName, owningFo: foName };
          break;
        }
      }
    }

    visiting.delete(name);
    if (visiting.size === 0 || result !== null) {
      ownershipMemo.set(name, result);
    }
    return result;
  };

  // Partition resolved non-FO workers into feature clusters vs direct Core Hub subtrees.
  const workersByFo = new Map<string, Array<{ node: RadialGraphNode; resolved: ResolvedOwnership }>>();
  const directCoreWorkers: Array<{ node: RadialGraphNode; resolved: ResolvedOwnership }> = [];

  for (const node of activeCandidates.values()) {
    if (explicitFoNames.has(node.name)) continue;
    const resolved = resolveWorkerOwnership(node.name, new Set<string>());
    if (!resolved) {
      // Priority 5: no provenance owner -> hide cleanly (zero floating orphans).
      continue;
    }
    if (resolved.owningFo) {
      let bucket = workersByFo.get(resolved.owningFo);
      if (!bucket) {
        bucket = [];
        workersByFo.set(resolved.owningFo, bucket);
      }
      bucket.push({ node, resolved });
    } else {
      directCoreWorkers.push({ node, resolved });
    }
  }

  // Compute FeatureClusterInfo on every visible Feature Owner and assemble visibleNodeMap.
  const visibleNodeMap = new Map<string, RadialGraphNode>();
  for (const coreNode of coreNodes.values()) {
    coreNode.depth = 0;
    coreNode.parentName = undefined;
    visibleNodeMap.set(coreNode.name, coreNode);
  }

  for (const fo of visibleFoNodes.values()) {
    const owned = workersByFo.get(fo.name) ?? [];
    let workingWorkerCount = 0;
    let waitingWorkerCount = 0;
    let stoppedWorkerCount = 0;
    let retiredWorkerCount = 0;

    for (const { node: w } of owned) {
      if (w.killed || w.state === 'killed') {
        retiredWorkerCount += 1;
      } else if (w.state === 'working') {
        workingWorkerCount += 1;
      } else if (w.state === 'waiting') {
        waitingWorkerCount += 1;
      } else {
        stoppedWorkerCount += 1;
      }
    }

    const liveWorkerCount = workingWorkerCount + waitingWorkerCount + stoppedWorkerCount;
    const totalWorkerCount = liveWorkerCount + retiredWorkerCount;
    const visibleWorkerCount = hideKilled ? liveWorkerCount : totalWorkerCount;

    if (hideKilled && retiredWorkerCount > 0) {
      hiddenKilledCount += retiredWorkerCount;
    }

    const feat =
      (fo.featureId ? featureById.get(fo.featureId) : undefined) ?? featureByFoName.get(fo.name);
    const featureId = fo.featureId || feat?.id || '';
    const clusterKey = featureId || fo.name;
    const expanded =
      visibleWorkerCount > 0 &&
      (opts.expandAll === true ||
        expandedSet.has(clusterKey) ||
        (Boolean(featureId) && expandedSet.has(featureId)) ||
        expandedSet.has(fo.name));

    fo.cluster = {
      clusterKey,
      featureId,
      featureTitle: feat?.title || undefined,
      featureStatus: feat?.status || undefined,
      expanded,
      visibleWorkerCount,
      totalWorkerCount,
      workingWorkerCount,
      waitingWorkerCount,
      stoppedWorkerCount,
      retiredWorkerCount,
      liveWorkerCount,
    };

    visibleNodeMap.set(fo.name, fo);

    if (expanded) {
      for (const { node: w } of owned) {
        if (hideKilled && (w.killed || w.state === 'killed')) continue;
        visibleNodeMap.set(w.name, w);
      }
    }
  }

  for (const { node: w } of directCoreWorkers) {
    if (hideKilled && (w.killed || w.state === 'killed')) {
      hiddenKilledCount += 1;
      continue;
    }
    visibleNodeMap.set(w.name, w);
  }

  // Resolve visible parentName & cycle-free depth for every visible worker.
  const resolveVisibleParent = (name: string): string | undefined => {
    const visited = new Set<string>([name]);
    let curr = ownershipMemo.get(name)?.directParent;
    while (curr) {
      if (visited.has(curr)) break;
      visited.add(curr);
      if (visibleNodeMap.has(curr)) return curr;
      curr = ownershipMemo.get(curr)?.directParent;
    }
    const fallbackFo = ownershipMemo.get(name)?.owningFo;
    if (fallbackFo && visibleNodeMap.has(fallbackFo)) return fallbackFo;
    return undefined;
  };

  for (const node of [...visibleNodeMap.values()]) {
    if (node.isCore || visibleFoNodes.has(node.name)) continue;
    const parentName = resolveVisibleParent(node.name);
    if (!parentName || !visibleNodeMap.has(parentName)) {
      visibleNodeMap.delete(node.name);
      continue;
    }
    node.parentName = parentName;
  }

  // Compute depths & verify cycle-free ancestry reaching a visible Core Hub node.
  const depthMemo = new Map<string, number | null>();
  const computeVerifiedDepth = (name: string, stack: Set<string>): number | null => {
    if (depthMemo.has(name)) return depthMemo.get(name)!;
    const node = visibleNodeMap.get(name);
    if (!node) return null;
    if (node.isCore) {
      depthMemo.set(name, 0);
      return 0;
    }
    if (!node.parentName || !visibleNodeMap.has(node.parentName) || stack.has(name)) {
      depthMemo.set(name, null);
      return null;
    }
    stack.add(name);
    const parentDepth = computeVerifiedDepth(node.parentName, stack);
    stack.delete(name);
    const depth = parentDepth !== null ? parentDepth + 1 : null;
    depthMemo.set(name, depth);
    return depth;
  };

  for (const node of [...visibleNodeMap.values()]) {
    const depth = computeVerifiedDepth(node.name, new Set<string>());
    if (depth === null) {
      visibleNodeMap.delete(node.name);
    } else {
      node.depth = depth;
    }
  }

  // Edge synthesis (strictly between visible nodes, deduped by from\0to, ignoring self-edges).
  const edgeMap = new Map<string, RadialGraphEdge>();

  const addEdge = (
    from: string,
    to: string,
    edgeKind: SwarmEdgeKind,
    seq: number,
    isMention: boolean,
  ): void => {
    if (!from || !to || from === to) return;
    if (!visibleNodeMap.has(from) || !visibleNodeMap.has(to)) return;
    const key = makeEdgeKey(from, to);
    const existing = edgeMap.get(key);
    if (!existing) {
      edgeMap.set(key, {
        from,
        to,
        count: 1,
        mentionCount: isMention ? 1 : 0,
        lastSeq: seq,
        kind: edgeKind,
        kinds: [edgeKind],
        structural: !isMention,
      });
      return;
    }

    if (!existing.kinds.includes(edgeKind)) {
      existing.kinds.push(edgeKind);
    }
    if (isMention) {
      existing.mentionCount += 1;
      existing.count = existing.mentionCount;
      existing.kind = 'mention';
      existing.structural = false;
    } else if (existing.mentionCount === 0) {
      if (structuralPriority(edgeKind) > structuralPriority(existing.kind)) {
        existing.kind = edgeKind;
      }
      existing.count = Math.max(existing.count, 1);
      existing.structural = true;
    }
    if (seq > existing.lastSeq) {
      existing.lastSeq = seq;
    }
  };

  // 1. Board @mention posts & per-node counters (strictly between visible nodes).
  const visibleRosterNames = [...visibleNodeMap.keys()];
  for (const post of filteredPosts) {
    const from = normalizeGraphActorName(post.agent);
    if (from) {
      const authorNode = visibleNodeMap.get(from);
      if (authorNode) authorNode.postCount += 1;
    }
    if (!from || !visibleNodeMap.has(from)) continue;
    const targets = expandPostMentions(post, from, visibleRosterNames);
    for (const to of targets) {
      const targetNode = visibleNodeMap.get(to);
      if (!targetNode) continue;
      targetNode.mentionCount += 1;
      addEdge(from, to, 'mention', post.seq, true);
    }
  }

  // 2. Structural delegation edges: HITL -> primarySwarmOrch and parentName -> node.name
  //    for EVERY visible non-core node.
  if (primarySwarmOrch && visibleNodeMap.has('hitl')) {
    addEdge('hitl', primarySwarmOrch.name, 'delegation', 0, false);
  }
  for (const node of visibleNodeMap.values()) {
    if (!node.isCore && node.parentName) {
      addEdge(node.parentName, node.name, 'delegation', 0, false);
    }
  }

  // 3. Merge queue activity edges.
  const firstMergeResolver =
    sortedCoreNodes.find((n) => n.coreRole === 'merge-resolver')?.name ?? '';
  for (const mr of mergeQueue) {
    const rawSubmitter = mr.submittedBy || featureById.get(mr.featureId)?.orchestratorName || '';
    const rawResolver = mr.resolverName || firstMergeResolver;
    const submitter = rawSubmitter ? normalizeGraphActorName(rawSubmitter) : '';
    const resolver = rawResolver ? normalizeGraphActorName(rawResolver) : '';
    if (!submitter || !resolver || submitter === resolver) continue;
    addEdge(submitter, resolver, 'merge-submit', 0, false);
    if (mr.status === 'approved' || mr.status === 'rejected') {
      addEdge(resolver, submitter, 'merge-verdict', 0, false);
    }
  }

  // 4. Watchdog tool request edges.
  const primaryWatchdog = sortedCoreNodes.find((n) => n.coreRole === 'hardware-watchdog')?.name;
  if (primaryWatchdog && opts.toolRequests && opts.toolRequests.length > 0) {
    for (const req of opts.toolRequests) {
      const requester = normalizeGraphActorName(req.requestedBy);
      if (requester && requester !== primaryWatchdog) {
        addEdge(requester, primaryWatchdog, 'watchdog', 0, false);
      }
    }
  }

  const nodes = [...visibleNodeMap.values()].sort(compareGraphNodes);
  let maxDepth = 0;
  for (const node of nodes) {
    if (node.depth > maxDepth) maxDepth = node.depth;
  }

  const hubNames = nodes.filter((n) => n.isCore).map((n) => n.name);
  const edges = [...edgeMap.values()].sort(
    (a, b) =>
      b.count - a.count ||
      b.lastSeq - a.lastSeq ||
      a.from.localeCompare(b.from) ||
      a.to.localeCompare(b.to),
  );

  return {
    nodes,
    edges,
    maxSeq,
    hubNames,
    maxDepth,
    hiddenKilledCount,
    hiddenFinishedFeatureCount,
  };
}

/**
 * Computes deterministic, collision-free radial coordinates centered at `(0, 0)`.
 *
 * - Core Hub stays frozen at `(0, 0)` with `swarm-orch` centered and satellites evenly spaced.
 * - Ring 1 spaces Feature Owners (and direct Core Hub children) with >= 142px minimum chord.
 * - Ring 2+ fans expanded child workers locally behind their Feature Owner (clamped angular
 *   fan-out, generous inter-cluster gutters, and gentle alternating radial stagger when dense)
 *   guaranteeing >= 96px pairwise Euclidean separation across the entire graph.
 */
export function layoutSwarmRadialGraph(graph: SwarmRadialGraph): SwarmRadialLayout {
  if (graph.nodes.length === 0) {
    return {
      nodes: [],
      nodeMap: {},
      edges: graph.edges,
      rings: [],
      hubRadius: 56,
      centerX: 0,
      centerY: 0,
      viewBox: { ...DEFAULT_VIEWBOX },
    };
  }

  const coreNodes = graph.nodes.filter((n) => n.isCore);
  const nonCoreNodes = graph.nodes.filter((n) => !n.isCore);
  const nonCoreNameSet = new Set(nonCoreNodes.map((n) => n.name));

  const positionedCore: PositionedRadialNode[] = [];
  const coreAngleMap = new Map<string, number>();
  let hubRadius = 56;
  let coreOuterRadius = 0;

  if (coreNodes.length === 1) {
    const solo = coreNodes[0];
    positionedCore.push({ ...solo, x: 0, y: 0, angle: 0, radius: 0, ring: 0 });
    coreAngleMap.set(solo.name, -Math.PI / 2);
    hubRadius = 56;
    coreOuterRadius = 0;
  } else if (coreNodes.length >= 2) {
    const centerCore = coreNodes.find((n) => n.coreRole === 'swarm-orchestrator');
    if (centerCore) {
      positionedCore.push({ ...centerCore, x: 0, y: 0, angle: 0, radius: 0, ring: 0 });
      coreAngleMap.set(centerCore.name, -Math.PI / 2);

      const satellites = coreNodes
        .filter((n) => n.name !== centerCore.name)
        .sort((a, b) => {
          const rankA = a.coreRole ? SATELLITE_ROLE_ORDER[a.coreRole] : 99;
          const rankB = b.coreRole ? SATELLITE_ROLE_ORDER[b.coreRole] : 99;
          return rankA - rankB || a.name.localeCompare(b.name);
        });

      const minSatChord = 114;
      const chordRadius =
        satellites.length >= 2
          ? Math.ceil(minSatChord / (2 * Math.sin(Math.PI / satellites.length)))
          : 0;
      const clusterR = Math.max(98, chordRadius);
      hubRadius = clusterR + 58;
      coreOuterRadius = clusterR;

      satellites.forEach((sat, index) => {
        const angle = -Math.PI / 2 + (TWO_PI * index) / satellites.length;
        const x = clusterR * Math.cos(angle);
        const y = clusterR * Math.sin(angle);
        positionedCore.push({ ...sat, x, y, angle, radius: clusterR, ring: 0 });
        coreAngleMap.set(sat.name, angle);
      });
    } else {
      const ordered = [...coreNodes].sort((a, b) => {
        const rankA = a.coreRole ? SATELLITE_ROLE_ORDER[a.coreRole] : 99;
        const rankB = b.coreRole ? SATELLITE_ROLE_ORDER[b.coreRole] : 99;
        return rankA - rankB || a.name.localeCompare(b.name);
      });
      const minSatChord = 114;
      const chordRadius = Math.ceil(minSatChord / (2 * Math.sin(Math.PI / ordered.length)));
      const clusterR = Math.max(84, chordRadius);
      hubRadius = clusterR + 58;
      coreOuterRadius = clusterR;

      ordered.forEach((core, index) => {
        const angle = -Math.PI / 2 + (TWO_PI * index) / ordered.length;
        const x = clusterR * Math.cos(angle);
        const y = clusterR * Math.sin(angle);
        positionedCore.push({ ...core, x, y, angle, radius: clusterR, ring: 0 });
        coreAngleMap.set(core.name, angle);
      });
    }
  }

  // Build outer forest children map from parentName.
  const childrenMap = new Map<string, RadialGraphNode[]>();
  const rootBranches: RadialGraphNode[] = [];
  for (const node of nonCoreNodes) {
    if (node.parentName && nonCoreNameSet.has(node.parentName)) {
      const list = childrenMap.get(node.parentName) ?? [];
      list.push(node);
      childrenMap.set(node.parentName, list);
    } else {
      rootBranches.push(node);
    }
  }

  for (const children of childrenMap.values()) {
    children.sort((a, b) => a.firstSeenSeq - b.firstSeenSeq || a.name.localeCompare(b.name));
  }

  const leafWeightMemo = new Map<string, number>();
  const visitingWeight = new Set<string>();
  const computeLeafWeight = (nodeName: string): number => {
    const cached = leafWeightMemo.get(nodeName);
    if (cached !== undefined) return cached;
    if (visitingWeight.has(nodeName)) return 1;
    visitingWeight.add(nodeName);
    const children = childrenMap.get(nodeName) ?? [];
    const weight =
      children.length === 0
        ? 1
        : Math.max(
            1,
            children.reduce((sum, child) => sum + computeLeafWeight(child.name), 0),
          );
    visitingWeight.delete(nodeName);
    leafWeightMemo.set(nodeName, weight);
    return weight;
  };

  for (const node of nonCoreNodes) {
    computeLeafWeight(node.name);
  }

  // Sort Ring 1 branches deterministically.
  rootBranches.sort((a, b) => {
    const angleA = a.parentName ? (coreAngleMap.get(a.parentName) ?? -Math.PI / 2) : -Math.PI / 2;
    const angleB = b.parentName ? (coreAngleMap.get(b.parentName) ?? -Math.PI / 2) : -Math.PI / 2;
    const normA = normalizeAngle(angleA + Math.PI / 2);
    const normB = normalizeAngle(angleB + Math.PI / 2);
    if (Math.abs(normA - normB) > 1e-6) return normA - normB;
    return a.firstSeenSeq - b.firstSeenSeq || a.name.localeCompare(b.name);
  });

  // Allocate Ring 1 wedges and local clamped fan-out angles for child workers.
  const angleMap = new Map<string, number>();
  const MAX_CHILD_STEP = (20 * Math.PI) / 180; // ~20° max gap keeps workers tightly anchored

  const fanChildrenLocally = (
    parent: RadialGraphNode,
    parentAngle: number,
    wedgeStart: number,
    wedgeEnd: number,
  ): void => {
    angleMap.set(parent.name, parentAngle);
    const children = childrenMap.get(parent.name) ?? [];
    if (children.length === 0) return;

    const span = Math.max(0.05, wedgeEnd - wedgeStart);
    if (children.length === 1) {
      const halfSub = Math.min(span / 2, MAX_CHILD_STEP * 1.1);
      fanChildrenLocally(children[0], parentAngle, parentAngle - halfSub, parentAngle + halfSub);
      return;
    }

    const totalChildWeight = children.reduce(
      (sum, child) => sum + computeLeafWeight(child.name),
      0,
    );

    // Reserve >= 1.1 * step gutter on each side of the wedge so adjacent clusters stay separated.
    const effectiveSlots = Math.max(children.length - 1, totalChildWeight - 1) + 2.2;
    const step = Math.min(MAX_CHILD_STEP, span / effectiveSlots);
    const weights = children.map((c) => computeLeafWeight(c.name));
    const totalW = weights.reduce((a, b) => a + b, 0);

    // Total fan span across child centers (proportional to subtree weights, clamped to wedge).
    const usableSpan = Math.min(span - step * 2.2, step * Math.max(children.length - 1, totalW - 1));
    const actualSpan = Math.max(0, usableSpan);

    if (totalW === children.length) {
      const childStep = children.length > 1 ? actualSpan / (children.length - 1) : 0;
      const startAngle = parentAngle - actualSpan / 2;
      children.forEach((child, idx) => {
        const cAngle = startAngle + idx * childStep;
        const halfSlot = Math.max(0.03, childStep / 2);
        fanChildrenLocally(child, cAngle, cAngle - halfSlot, cAngle + halfSlot);
      });
    } else {
      const startEdge = parentAngle - (actualSpan + step) / 2;
      const fullSpan = actualSpan + step;
      let cursor = startEdge;
      children.forEach((child, idx) => {
        const slot = (fullSpan * weights[idx]) / totalW;
        const cAngle = cursor + slot / 2;
        fanChildrenLocally(child, cAngle, cursor, cursor + slot);
        cursor += slot;
      });
    }
  };

  if (rootBranches.length === 1) {
    const onlyRoot = rootBranches[0];
    const parentCore = onlyRoot.parentName
      ? positionedCore.find((c) => c.name === onlyRoot.parentName)
      : undefined;
    // Place a solo center-rooted feature at upper-right (-45°) so its edge avoids HITL at 12 o'clock
    // and leaves ring guide labels unobstructed.
    const anchorAngle =
      parentCore && parentCore.radius > 0
        ? (coreAngleMap.get(onlyRoot.parentName!) ?? -Math.PI / 4)
        : -Math.PI / 4;
    // Clamp virtual wedge so even 1 feature with 3-6 workers fans tightly behind its owner.
    const virtualSpan = TWO_PI * 0.65;
    fanChildrenLocally(
      onlyRoot,
      anchorAngle,
      anchorAngle - virtualSpan / 2,
      anchorAngle + virtualSpan / 2,
    );
  } else if (rootBranches.length >= 2) {
    const sectorWeights = rootBranches.map((root) => {
      const children = childrenMap.get(root.name) ?? [];
      if (children.length === 0) return 1;
      const leaves = computeLeafWeight(root.name);
      return 1 + Math.min(leaves, 12) * 0.45;
    });
    const totalSectorWeight = sectorWeights.reduce((sum, w) => sum + w, 0);

    // Start the first sector boundary at 12 o'clock (-π/2) so 12 o'clock stays an open gutter
    // for the ring guide labels (CORE HUB / FEATURES / WORKERS) and avoids slicing through HITL.
    let cursor = -Math.PI / 2;
    rootBranches.forEach((root, idx) => {
      const slice = (TWO_PI * sectorWeights[idx]) / totalSectorWeight;
      const rootEnd = cursor + slice;
      const rootAngle = (cursor + rootEnd) / 2;
      fanChildrenLocally(root, rootAngle, cursor, rootEnd);
      cursor = rootEnd;
    });
  }

  // Compute collision-free ring radii (with gentle alternating radial stagger when dense).
  const MIN_PAIRWISE_DIST = 104; // safety buffer above >= 96px visual / >= 90px invariant
  const MIN_RING1_CHORD = 142;
  const STAGGER_OFFSET = 54;
  const baseRing1 = hubRadius + 132;

  const ringNominalRadii: number[] = [hubRadius];
  const nodeRadiusMap = new Map<string, number>();

  // Ring 1 radius
  const ring1Nodes = nonCoreNodes.filter((n) => n.depth === 1);
  let r1 = Math.max(baseRing1, coreOuterRadius + 120);
  if (ring1Nodes.length >= 2) {
    const sortedAngles = ring1Nodes
      .map((n) => normalizeAngle(angleMap.get(n.name) ?? 0))
      .sort((a, b) => a - b);
    let minGap = TWO_PI;
    for (let i = 0; i < sortedAngles.length; i += 1) {
      const curr = sortedAngles[i];
      const next = i + 1 < sortedAngles.length ? sortedAngles[i + 1] : sortedAngles[0] + TWO_PI;
      const gap = next - curr;
      if (gap < minGap) minGap = gap;
    }
    const sinHalf = Math.max(0.02, Math.sin(minGap / 2));
    if (2 * r1 * sinHalf < MIN_RING1_CHORD) {
      r1 = Math.max(r1, Math.ceil(MIN_RING1_CHORD / (2 * sinHalf)));
    }
  }
  if (graph.maxDepth >= 1) {
    ringNominalRadii[1] = r1;
    for (const n of ring1Nodes) {
      nodeRadiusMap.set(n.name, r1);
    }
  }

  let prevRingOuterRadius = graph.maxDepth >= 1 ? r1 : hubRadius;

  // Rings 2..maxDepth
  for (let d = 2; d <= graph.maxDepth; d += 1) {
    const ringNodes = nonCoreNodes.filter((n) => n.depth === d);
    const baseR = prevRingOuterRadius + 126;
    if (ringNodes.length === 0) {
      ringNominalRadii[d] = baseR;
      prevRingOuterRadius = baseR;
      continue;
    }

    const sortedByAngle = [...ringNodes].sort(
      (a, b) =>
        normalizeAngle(angleMap.get(a.name) ?? 0) - normalizeAngle(angleMap.get(b.name) ?? 0) ||
        a.name.localeCompare(b.name),
    );

    let minGap = TWO_PI;
    if (sortedByAngle.length >= 2) {
      for (let i = 0; i < sortedByAngle.length; i += 1) {
        const curr = normalizeAngle(angleMap.get(sortedByAngle[i].name) ?? 0);
        const nextRaw =
          i + 1 < sortedByAngle.length
            ? normalizeAngle(angleMap.get(sortedByAngle[i + 1].name) ?? 0)
            : normalizeAngle(angleMap.get(sortedByAngle[0].name) ?? 0) + TWO_PI;
        const gap = nextRaw - curr;
        if (gap < minGap) minGap = gap;
      }
    }

    const sinHalf = Math.max(0.01, Math.sin(minGap / 2));
    const unstaggeredR =
      sortedByAngle.length >= 2
        ? Math.max(baseR, Math.ceil(MIN_PAIRWISE_DIST / (2 * sinHalf)))
        : baseR;

    const useStagger = sortedByAngle.length >= 3 && unstaggeredR > baseR + 120;

    if (!useStagger) {
      ringNominalRadii[d] = unstaggeredR;
      for (const n of sortedByAngle) {
        nodeRadiusMap.set(n.name, unstaggeredR);
      }
      prevRingOuterRadius = unstaggeredR;
    } else {
      // Gentle alternating radial stagger around rCenter keeps dense multi-cluster rings compact
      // while guaranteeing >= MIN_PAIRWISE_DIST between every pair of nodes.
      let rCenter = Math.max(baseR + STAGGER_OFFSET, prevRingOuterRadius + 112 + STAGGER_OFFSET);
      const angles = sortedByAngle.map((n) => angleMap.get(n.name) ?? 0);
      const offsets = sortedByAngle.map((_, idx) => (idx % 2 === 0 ? -STAGGER_OFFSET : STAGGER_OFFSET));

      // Compute exact minimum rCenter so every same-ring pair has Euclidean distance >= MIN_PAIRWISE_DIST.
      for (let guard = 0; guard < 200; guard += 1) {
        let worstDeficit = 0;
        for (let i = 0; i < sortedByAngle.length; i += 1) {
          const ri = rCenter + offsets[i];
          const xi = ri * Math.cos(angles[i]);
          const yi = ri * Math.sin(angles[i]);
          for (let j = i + 1; j < sortedByAngle.length; j += 1) {
            const rj = rCenter + offsets[j];
            const xj = rj * Math.cos(angles[j]);
            const yj = rj * Math.sin(angles[j]);
            const dist = Math.hypot(xi - xj, yi - yj);
            if (dist < MIN_PAIRWISE_DIST) {
              const deficit = MIN_PAIRWISE_DIST - dist;
              if (deficit > worstDeficit) worstDeficit = deficit;
            }
          }
        }
        if (worstDeficit <= 0) break;
        rCenter += Math.max(8, Math.ceil(worstDeficit * 1.4));
      }

      ringNominalRadii[d] = rCenter;
      sortedByAngle.forEach((n, idx) => {
        nodeRadiusMap.set(n.name, rCenter + offsets[idx]);
      });
      prevRingOuterRadius = rCenter + STAGGER_OFFSET;
    }
  }

  const positionedOuter: PositionedRadialNode[] = nonCoreNodes.map((node) => {
    const angle = angleMap.get(node.name) ?? 0;
    const radius = nodeRadiusMap.get(node.name) ?? ringNominalRadii[node.depth] ?? baseRing1;
    const x = radius * Math.cos(angle);
    const y = radius * Math.sin(angle);
    return {
      ...node,
      x,
      y,
      angle,
      radius,
      ring: node.depth,
    };
  });

  const positionedNodes = [...positionedCore, ...positionedOuter];
  const nodeMap: Record<string, PositionedRadialNode> = {};
  for (const node of positionedNodes) {
    nodeMap[node.name] = node;
  }

  const rings: RadialRingGuide[] = [
    {
      depth: 0,
      radius: hubRadius,
      label: 'Core Hub',
    },
  ];
  for (let d = 1; d <= graph.maxDepth; d += 1) {
    rings.push({
      depth: d,
      radius: ringNominalRadii[d],
      label: d === 1 ? 'Features' : d === 2 ? 'Workers' : `Depth ${d}`,
    });
  }

  let maxAbsX = hubRadius;
  let maxAbsY = hubRadius;
  for (const node of positionedNodes) {
    const ax = Math.abs(node.x);
    const ay = Math.abs(node.y);
    if (ax > maxAbsX) maxAbsX = ax;
    if (ay > maxAbsY) maxAbsY = ay;
  }
  const outerRingRadius = ringNominalRadii[ringNominalRadii.length - 1] ?? hubRadius;
  if (outerRingRadius > maxAbsX) maxAbsX = outerRingRadius;
  if (outerRingRadius > maxAbsY) maxAbsY = outerRingRadius;

  const padX = 112;
  const padY = 88;
  const halfW = Math.max(380, Math.ceil(maxAbsX + padX));
  const halfH = Math.max(250, Math.ceil(maxAbsY + padY));

  return {
    nodes: positionedNodes,
    nodeMap,
    edges: graph.edges,
    rings,
    hubRadius,
    centerX: 0,
    centerY: 0,
    viewBox: {
      x: -halfW,
      y: -halfH,
      width: halfW * 2,
      height: halfH * 2,
    },
  };
}

function nodeVisualRadius(node: PositionedRadialNode): number {
  if (node.isCore) return 26;
  if (node.cluster) return 28;
  return 20;
}

/**
 * Computes a smooth quadratic Bezier SVG path and label midpoint between two positioned nodes.
 * Bidirectional edge pairs curve to opposite sides using a perpendicular offset.
 */
export function computeEdgeGeometry(
  from: PositionedRadialNode,
  to: PositionedRadialNode,
  bidirectional: boolean,
): RadialEdgeGeometry {
  const fromR = nodeVisualRadius(from);
  const toR = nodeVisualRadius(to);
  const dx = to.x - from.x;
  const dy = to.y - from.y;
  const dist = Math.hypot(dx, dy);

  if (dist < 1e-3) {
    return {
      d: `M ${fmtCoord(from.x)} ${fmtCoord(from.y)} Q ${fmtCoord(from.x)} ${fmtCoord(from.y)} ${fmtCoord(to.x)} ${fmtCoord(to.y)}`,
      labelX: from.x,
      labelY: from.y,
      bidirectional,
    };
  }

  const ux = dx / dist;
  const uy = dy / dist;
  const nx = -uy;
  const ny = ux;

  const endTrim = toR + 5;
  let sx: number;
  let sy: number;
  let ex: number;
  let ey: number;
  if (dist <= fromR + endTrim) {
    const midX = (from.x + to.x) / 2;
    const midY = (from.y + to.y) / 2;
    sx = midX;
    sy = midY;
    ex = midX;
    ey = midY;
  } else {
    sx = from.x + ux * fromR;
    sy = from.y + uy * fromR;
    ex = to.x - ux * endTrim;
    ey = to.y - uy * endTrim;
  }

  const curveOffset = bidirectional ? 26 : Math.min(20, dist * 0.1);
  const mx = (sx + ex) / 2;
  const my = (sy + ey) / 2;
  const cx = mx + nx * curveOffset;
  const cy = my + ny * curveOffset;

  const labelX = 0.25 * sx + 0.5 * cx + 0.25 * ex;
  const labelY = 0.25 * sy + 0.5 * cy + 0.25 * ey;

  return {
    d: `M ${fmtCoord(sx)} ${fmtCoord(sy)} Q ${fmtCoord(cx)} ${fmtCoord(cy)} ${fmtCoord(ex)} ${fmtCoord(ey)}`,
    labelX,
    labelY,
    bidirectional,
  };
}

/**
 * Computes the highlighted node set, ancestor path set (walking `parentName` to the Core Hub),
 * and edge key set (`from\0to`) for a focused node.
 */
export function computeGraphHighlight(
  graph: SwarmRadialGraph,
  focusName: string,
): GraphHighlightSet {
  const nodes = new Set<string>();
  const edges = new Set<string>();
  const pathNodes = new Set<string>();

  const target = focusName.trim();
  if (!target) {
    return { nodes, edges, pathNodes };
  }

  const nodeMap = new Map<string, RadialGraphNode>();
  for (const node of graph.nodes) {
    nodeMap.set(node.name, node);
  }

  if (!nodeMap.has(target)) {
    return { nodes, edges, pathNodes };
  }

  nodes.add(target);
  pathNodes.add(target);

  // Walk ancestor tree path upward to the Core Hub.
  const visited = new Set<string>([target]);
  let curr = target;
  while (true) {
    const parent = nodeMap.get(curr)?.parentName;
    if (!parent || visited.has(parent)) break;
    visited.add(parent);
    pathNodes.add(parent);
    nodes.add(parent);
    for (const edge of graph.edges) {
      if (
        (edge.from === parent && edge.to === curr) ||
        (edge.from === curr && edge.to === parent)
      ) {
        edges.add(makeEdgeKey(edge.from, edge.to));
      }
    }
    curr = parent;
  }

  // Include all direct incident edges and their endpoints.
  for (const edge of graph.edges) {
    if (edge.from === target || edge.to === target) {
      edges.add(makeEdgeKey(edge.from, edge.to));
      nodes.add(edge.from);
      nodes.add(edge.to);
    }
  }

  return { nodes, edges, pathNodes };
}
