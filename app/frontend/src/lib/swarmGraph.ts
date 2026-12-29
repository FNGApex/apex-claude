import { isOutgoingSwarmAgent } from './messages';
import { isApexSwarmSnapshot, type UnifiedSwarmSnapshot } from './swarm';
import type {
  AgySwarmMemberState,
  AgySwarmSnapshot,
  ApexSwarmSnapshot,
  SwarmBoardPost,
  SwarmFeatureTask,
  SwarmHardwareToolRequest,
  SwarmMergeRequest,
} from './types';

export type SwarmCoreRole =
  | 'hitl'
  | 'swarm-orchestrator'
  | 'hardware-watchdog'
  | 'merge-resolver'
  | 'coordinator';

export type SwarmEdgeKind =
  | 'mention'
  | 'delegation'
  | 'merge-submit'
  | 'merge-verdict'
  | 'watchdog';

export interface RadialGraphOptions {
  maxSeq?: number;
  hideKilled?: boolean;
  showFinished?: boolean;
  toolRequests?: readonly SwarmHardwareToolRequest[];
}

export interface RadialGraphNode {
  name: string;
  role: string;
  state: AgySwarmMemberState;
  model: string;
  harness?: string;
  featureId?: string;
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
  kind: 'apex' | 'agy';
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
  coordinator: 1,
  'hardware-watchdog': 2,
  'merge-resolver': 3,
};

const SATELLITE_ROLE_ORDER: Record<SwarmCoreRole, number> = {
  hitl: 0,
  'merge-resolver': 1,
  'hardware-watchdog': 2,
  'swarm-orchestrator': 3,
  coordinator: 3,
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

function extractMemberModel(
  member: AgySwarmSnapshot['members'][number] | ApexSwarmSnapshot['members'][number],
): string {
  const m = member as { appliedModel?: string; model?: string; desiredModel?: string };
  return m.appliedModel || m.model || m.desiredModel || '';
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
  kind: 'apex' | 'agy',
): SwarmCoreRole | undefined {
  const lowerName = name.trim().replace(/^@+/, '').trim().toLowerCase();
  const lowerRole = (role ?? '').trim().toLowerCase();

  if (kind === 'agy') {
    if (lowerRole === 'coordinator' || lowerName === 'coordinator') {
      return 'coordinator';
    }
    return undefined;
  }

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
 * (`hitl`, `operator`, `user`, `human`) to `'hitl'` in `apex` mode.
 */
export function normalizeGraphActorName(raw: string, kind: 'apex' | 'agy'): string {
  const clean = raw.trim().replace(/^@+/, '').trim();
  if (!clean) return '';
  if (kind === 'apex' && isOutgoingSwarmAgent(clean)) {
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
  kind: 'apex' | 'agy',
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
    const normalized = normalizeGraphActorName(clean, kind);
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

interface MentionInteraction {
  seq: number;
  from: string;
  to: string;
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
  kind: 'apex' | 'agy',
): number | undefined {
  const cleanId = feat.id.trim();
  const idPattern = cleanId ? new RegExp(`\\b${escapeRegExp(cleanId)}\\b`, 'i') : null;
  const foName = feat.orchestratorName ? normalizeGraphActorName(feat.orchestratorName, kind) : '';

  // (a) Prefer structured feature_completed posts matching feat.id in text,
  //     falling back to matching the feature's orchestrator name.
  let foCompletedSeq: number | undefined;
  for (const post of allSortedPosts) {
    if ((post.kind ?? '').trim().toLowerCase() !== 'feature_completed') continue;
    if (idPattern && idPattern.test(post.text)) {
      return post.seq;
    }
    if (foCompletedSeq === undefined && foName) {
      const normAuthor = normalizeGraphActorName(post.agent, kind);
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
    const normAuthor = normalizeGraphActorName(post.agent, kind);
    const authorCoreRole =
      coreNodes.get(normAuthor)?.coreRole ?? detectCoreRole(normAuthor, undefined, kind);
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

/**
 * Builds a radial interaction-tree graph from either an `ApexSwarmSnapshot` or an `AgySwarmSnapshot`.
 *
 * When `opts.maxSeq` is provided (replay mode), non-core nodes only appear once they have authored
 * or been mentioned in at least one post with `seq <= opts.maxSeq`, while Core Hub nodes stay visible.
 *
 * By default (`showFinished: false`), Live mode hides completed apex features (and their non-core
 * members/edges) as well as killed non-core nodes; Replay mode keeps features visible while active
 * and removes them once their completion post passes (`maxSeq >= completionSeq`). Passing
 * `showFinished: true` restores completed features and retired workers.
 *
 * Edge merging keeps `mentionCount` equal to the number of board `@mention` interactions; when a
 * structural edge (`delegation`, `merge-submit`, `merge-verdict`, `watchdog`) shares `(from, to)`
 * with a mention edge, its kind is appended to `kinds` without inflating `mentionCount` or `count`.
 */
export function buildSwarmRadialGraph(
  snapshot: UnifiedSwarmSnapshot,
  opts: RadialGraphOptions = {},
): SwarmRadialGraph {
  const isApex = isApexSwarmSnapshot(snapshot);
  const kind: 'apex' | 'agy' = isApex ? 'apex' : 'agy';
  const posts = snapshot.posts ?? [];
  const members = snapshot.members ?? [];
  const features: readonly SwarmFeatureTask[] = isApex ? (snapshot.features ?? []) : [];
  const mergeQueue: readonly SwarmMergeRequest[] = isApex ? (snapshot.mergeQueue ?? []) : [];
  const watchdog = isApex ? snapshot.watchdog : undefined;
  const pendingHitlCount = isApex ? (snapshot.pendingHitlCount ?? 0) : 0;

  let maxSeq = 0;
  for (const post of posts) {
    if (post.seq > maxSeq) maxSeq = post.seq;
  }

  const replayMode = opts.maxSeq !== undefined;
  const showFinished = Boolean(opts.showFinished);
  const hideKilled = opts.hideKilled !== undefined ? opts.hideKilled : !showFinished && !replayMode;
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
  const rosterNameSet = new Set<string>();

  const ensureHitlCore = (): RadialGraphNode => {
    const hitlState: AgySwarmMemberState = pendingHitlCount > 0 ? 'working' : 'waiting';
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

  if (isApex) {
    ensureHitlCore();
  }

  // Classify snapshot members into core vs non-core.
  for (const member of members) {
    if (!member.name) continue;
    const normName = normalizeGraphActorName(member.name, kind);
    if (!normName) continue;
    rosterNameSet.add(normName);

    const apexFields = member as Partial<ApexSwarmSnapshot['members'][number]>;
    const coreRole = detectCoreRole(normName, member.role, kind);
    const model = extractMemberModel(member);
    const killed = Boolean(member.killed);
    const state: AgySwarmMemberState = killed ? 'killed' : member.state;

    if (coreRole) {
      if (coreRole === 'hitl') {
        const hitl = ensureHitlCore();
        if (model && !hitl.model) hitl.model = model;
        if (apexFields.harness && !hitl.harness) hitl.harness = apexFields.harness;
        if (apexFields.tier && !hitl.tier) hitl.tier = apexFields.tier;
        continue;
      }
      coreNodes.set(normName, {
        name: normName,
        role: member.role || coreRole,
        state,
        model,
        harness: isApex ? apexFields.harness : 'agy',
        featureId: apexFields.featureId,
        branch: apexFields.branch,
        tier: apexFields.tier,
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
      role: member.role || (isApex ? 'swarm-worker' : 'worker'),
      state,
      model,
      harness: isApex ? apexFields.harness : 'agy',
      featureId: apexFields.featureId,
      branch: apexFields.branch,
      tier: apexFields.tier,
      postCount: 0,
      mentionCount: 0,
      isCore: false,
      depth: 1,
      firstSeenSeq: 0,
      lastActiveSeq: 0,
      killed,
    });
  }

  // Synthesize watchdog core node & annotate watchdog metadata in apex mode.
  if (isApex && watchdog) {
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

  // Synthesize merge-resolver core nodes referenced by mergeQueue in apex mode.
  if (isApex) {
    for (const mr of mergeQueue) {
      if (!mr.resolverName?.trim()) continue;
      const resolver = normalizeGraphActorName(mr.resolverName, kind);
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
  }

  // Synthesize coordinator for native AGY swarms when there are members or posts.
  if (!isApex) {
    const hasCoordinator = [...coreNodes.values()].some((n) => n.coreRole === 'coordinator');
    if (!hasCoordinator && (members.length > 0 || posts.length > 0)) {
      coreNodes.set('coordinator', {
        name: 'coordinator',
        role: 'coordinator',
        state: 'waiting',
        model: '',
        harness: 'agy',
        postCount: 0,
        mentionCount: 0,
        isCore: true,
        coreRole: 'coordinator',
        depth: 0,
        firstSeenSeq: 0,
        lastActiveSeq: 0,
        killed: false,
      });
    }
  }

  const rosterNames = [...rosterNameSet];
  const seenSeq = new Map<string, SeqRange>();
  const postMentions: MentionInteraction[] = [];
  const filteredPostActors = new Set<string>();

  for (const post of filteredPosts) {
    const from = normalizeGraphActorName(post.agent, kind);
    if (from) {
      filteredPostActors.add(from);
      recordSeq(seenSeq, from, post.seq);
    }
    const targets = expandPostMentions(post, from, rosterNames, kind);
    for (const to of targets) {
      filteredPostActors.add(to);
      recordSeq(seenSeq, to, post.seq);
      if (from && to !== from) {
        postMentions.push({ seq: post.seq, from, to });
      }
    }
  }

  // Ensure any core actor discovered via filteredPosts is placed in coreNodes.
  for (const actor of filteredPostActors) {
    if (coreNodes.has(actor)) continue;
    const coreRole = detectCoreRole(actor, undefined, kind);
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

  // Record explicit feature ownership from features[].workerNames and member.featureId.
  const featureOwnerByNode = new Map<string, string>();
  const featureNodeCandidates = new Map<
    string,
    { role: string; featureId: string; branch?: string }
  >();

  for (const feat of features) {
    const foName = feat.orchestratorName
      ? normalizeGraphActorName(feat.orchestratorName, kind)
      : '';
    if (foName && !coreNodes.has(foName)) {
      if (!featureNodeCandidates.has(foName)) {
        featureNodeCandidates.set(foName, {
          role: 'feature-orchestrator',
          featureId: feat.id,
          branch: feat.branch,
        });
      }
    }
    for (const rawWorker of feat.workerNames ?? []) {
      const wName = normalizeGraphActorName(rawWorker, kind);
      if (!wName) continue;
      if (foName && wName !== foName && !featureOwnerByNode.has(wName)) {
        featureOwnerByNode.set(wName, foName);
      }
      if (!coreNodes.has(wName) && !featureNodeCandidates.has(wName)) {
        featureNodeCandidates.set(wName, {
          role: 'swarm-worker',
          featureId: feat.id,
          branch: feat.branch,
        });
      }
    }
  }

  for (const memberNode of nonCoreMemberMap.values()) {
    if (!memberNode.featureId) continue;
    const feat = featureById.get(memberNode.featureId);
    const foName = feat?.orchestratorName
      ? normalizeGraphActorName(feat.orchestratorName, kind)
      : '';
    if (foName && foName !== memberNode.name && !featureOwnerByNode.has(memberNode.name)) {
      featureOwnerByNode.set(memberNode.name, foName);
    }
  }

  // Identify finished features to hide in apex mode.
  const hiddenFinishedFeatureIds = new Set<string>();
  const hiddenFinishedNodeNames = new Set<string>();

  if (isApex && !showFinished) {
    for (const feat of features) {
      if (feat.status !== 'completed') continue;
      let shouldHide = false;
      if (!replayMode) {
        shouldHide = true;
      } else {
        const completionSeq = findFeatureCompletionSeq(feat, allSortedPosts, coreNodes, kind);
        shouldHide = completionSeq !== undefined && opts.maxSeq! >= completionSeq;
      }
      if (!shouldHide) continue;
      if (feat.id) hiddenFinishedFeatureIds.add(feat.id);
      if (feat.orchestratorName) {
        const foName = normalizeGraphActorName(feat.orchestratorName, kind);
        if (foName && !coreNodes.has(foName)) {
          hiddenFinishedNodeNames.add(foName);
        }
      }
      for (const rawWorker of feat.workerNames ?? []) {
        const wName = normalizeGraphActorName(rawWorker, kind);
        if (wName && !coreNodes.has(wName)) {
          hiddenFinishedNodeNames.add(wName);
        }
      }
    }
  }

  const hiddenFinishedFeatureCount = hiddenFinishedFeatureIds.size;

  const isNodeInHiddenFinishedFeature = (node: {
    name: string;
    featureId?: string;
    branch?: string;
  }): boolean => {
    if (hiddenFinishedFeatureIds.size === 0 && hiddenFinishedNodeNames.size === 0) {
      return false;
    }
    if (coreNodes.has(node.name)) return false;
    if (node.featureId && hiddenFinishedFeatureIds.has(node.featureId)) return true;
    if (hiddenFinishedNodeNames.has(node.name)) return true;
    if (node.branch) {
      for (const featId of hiddenFinishedFeatureIds) {
        if (matchesFeatureBranchPrefix(node.branch, featId)) return true;
      }
    }
    return false;
  };

  // Assemble non-core nodes respecting replay mode (maxSeq), finished features, and hideKilled.
  const nonCoreCandidates = new Map<string, RadialGraphNode>();
  const includeNonCore = (node: RadialGraphNode): void => {
    if (coreNodes.has(node.name)) return;
    const seq = seenSeq.get(node.name);
    if (replayMode && !seq) return;
    if (seq) {
      node.firstSeenSeq = seq.first;
      node.lastActiveSeq = seq.last;
    }
    nonCoreCandidates.set(node.name, node);
  };

  for (const memberNode of nonCoreMemberMap.values()) {
    includeNonCore(memberNode);
  }

  if (!replayMode) {
    for (const [name, meta] of featureNodeCandidates) {
      if (nonCoreCandidates.has(name) || coreNodes.has(name)) continue;
      if (hiddenFinishedFeatureIds.has(meta.featureId) || hiddenFinishedNodeNames.has(name)) {
        continue;
      }
      includeNonCore({
        name,
        role: meta.role,
        state: 'stopped',
        model: '',
        featureId: meta.featureId,
        branch: meta.branch,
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

  for (const actor of filteredPostActors) {
    if (coreNodes.has(actor) || nonCoreCandidates.has(actor)) continue;
    const meta = featureNodeCandidates.get(actor);
    if (
      hiddenFinishedNodeNames.has(actor) ||
      (meta?.featureId && hiddenFinishedFeatureIds.has(meta.featureId))
    ) {
      continue;
    }
    const memberFallback = nonCoreMemberMap.get(actor);
    if (memberFallback && isNodeInHiddenFinishedFeature(memberFallback)) {
      continue;
    }
    includeNonCore({
      name: actor,
      role: meta?.role ?? (isApex ? 'swarm-worker' : 'worker'),
      state: 'stopped',
      model: '',
      featureId: meta?.featureId,
      branch: meta?.branch,
      postCount: 0,
      mentionCount: 0,
      isCore: false,
      depth: 1,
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

  // Filter hidden finished-feature nodes and killed non-core nodes when requested.
  let hiddenKilledCount = 0;
  const visibleNodeMap = new Map<string, RadialGraphNode>();
  for (const coreNode of coreNodes.values()) {
    visibleNodeMap.set(coreNode.name, coreNode);
  }
  for (const node of nonCoreCandidates.values()) {
    if (isNodeInHiddenFinishedFeature(node)) {
      continue;
    }
    if (hideKilled && node.killed) {
      hiddenKilledCount += 1;
      continue;
    }
    visibleNodeMap.set(node.name, node);
  }

  // Edge synthesis (deduped by from\0to, ignoring self-edges and hidden endpoints).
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

  // 1. Board @mention posts & per-node counters.
  const nodesWithIncomingMention = new Set<string>();
  for (const post of filteredPosts) {
    const from = normalizeGraphActorName(post.agent, kind);
    if (from) {
      const authorNode = visibleNodeMap.get(from);
      if (authorNode) authorNode.postCount += 1;
    }
    if (!from) continue;
    const targets = expandPostMentions(post, from, rosterNames, kind);
    for (const to of targets) {
      const targetNode = visibleNodeMap.get(to);
      if (!targetNode) continue;
      if (!visibleNodeMap.has(from)) continue;
      targetNode.mentionCount += 1;
      nodesWithIncomingMention.add(to);
      addEdge(from, to, 'mention', post.seq, true);
    }
  }

  const sortedCoreNodes = [...coreNodes.values()].sort(compareCoreNodes);
  const primarySwarmOrch = sortedCoreNodes.find((n) => n.coreRole === 'swarm-orchestrator');
  const primaryCoordinator = sortedCoreNodes.find((n) => n.coreRole === 'coordinator');
  const primaryHub = isApex
    ? (primarySwarmOrch?.name ?? (visibleNodeMap.has('hitl') ? 'hitl' : sortedCoreNodes[0]?.name))
    : (primaryCoordinator?.name ?? sortedCoreNodes[0]?.name);

  // 2. Feature delegation edges.
  if (isApex) {
    if (primarySwarmOrch && visibleNodeMap.has('hitl')) {
      addEdge('hitl', primarySwarmOrch.name, 'delegation', 0, false);
    }
    if (primarySwarmOrch) {
      for (const node of visibleNodeMap.values()) {
        if (!node.isCore && node.role.trim().toLowerCase() === 'feature-orchestrator') {
          addEdge(primarySwarmOrch.name, node.name, 'delegation', 0, false);
        }
      }
    }
    for (const feat of features) {
      const foName = feat.orchestratorName
        ? normalizeGraphActorName(feat.orchestratorName, kind)
        : '';
      if (!foName) continue;
      if (primarySwarmOrch && foName !== primarySwarmOrch.name) {
        addEdge(primarySwarmOrch.name, foName, 'delegation', 0, false);
      }
      for (const rawWorker of feat.workerNames ?? []) {
        const wName = normalizeGraphActorName(rawWorker, kind);
        if (wName && wName !== foName) {
          addEdge(foName, wName, 'delegation', 0, false);
        }
      }
    }
    for (const node of visibleNodeMap.values()) {
      if (node.isCore || !node.featureId) continue;
      const feat = featureById.get(node.featureId);
      const foName = feat?.orchestratorName
        ? normalizeGraphActorName(feat.orchestratorName, kind)
        : '';
      if (foName && foName !== node.name) {
        addEdge(foName, node.name, 'delegation', 0, false);
      }
    }
  } else if (primaryHub) {
    for (const node of visibleNodeMap.values()) {
      if (!node.isCore && !nodesWithIncomingMention.has(node.name)) {
        addEdge(primaryHub, node.name, 'delegation', 0, false);
      }
    }
  }

  // 3. Merge queue activity edges (apex only).
  if (isApex) {
    const firstMergeResolver =
      sortedCoreNodes.find((n) => n.coreRole === 'merge-resolver')?.name ?? '';
    for (const mr of mergeQueue) {
      const rawSubmitter = mr.submittedBy || featureById.get(mr.featureId)?.orchestratorName || '';
      const rawResolver = mr.resolverName || firstMergeResolver;
      const submitter = rawSubmitter ? normalizeGraphActorName(rawSubmitter, kind) : '';
      const resolver = rawResolver ? normalizeGraphActorName(rawResolver, kind) : '';
      if (!submitter || !resolver || submitter === resolver) continue;
      addEdge(submitter, resolver, 'merge-submit', 0, false);
      if (mr.status === 'approved' || mr.status === 'rejected') {
        addEdge(resolver, submitter, 'merge-verdict', 0, false);
      }
    }
  }

  // 4. Watchdog tool request edges.
  const primaryWatchdog = sortedCoreNodes.find((n) => n.coreRole === 'hardware-watchdog')?.name;
  if (primaryWatchdog && opts.toolRequests && opts.toolRequests.length > 0) {
    for (const req of opts.toolRequests) {
      const requester = normalizeGraphActorName(req.requestedBy, kind);
      if (requester && requester !== primaryWatchdog) {
        addEdge(requester, primaryWatchdog, 'watchdog', 0, false);
      }
    }
  }

  // Deterministic tree parent & depth calculation.
  const placed = new Set<string>();
  const assignParent = (node: RadialGraphNode, parent: RadialGraphNode): void => {
    if (placed.has(node.name) || node.name === parent.name) return;
    node.parentName = parent.name;
    node.depth = parent.depth + 1;
    placed.add(node.name);
  };

  for (const coreNode of coreNodes.values()) {
    coreNode.depth = 0;
    coreNode.parentName = undefined;
    placed.add(coreNode.name);
  }

  // Step A — Feature Orchestrators branch directly from primaryHub at depth 1.
  if (primaryHub) {
    const hubNode = visibleNodeMap.get(primaryHub);
    if (hubNode) {
      const foNodes = [...visibleNodeMap.values()]
        .filter((n) => !n.isCore && n.role.trim().toLowerCase() === 'feature-orchestrator')
        .sort((a, b) => a.firstSeenSeq - b.firstSeenSeq || a.name.localeCompare(b.name));
      for (const foNode of foNodes) {
        assignParent(foNode, hubNode);
      }
    }
  }

  // Step B — Explicit feature ownership (supports fixed-point chaining if needed).
  let stepBProgress = true;
  while (stepBProgress) {
    stepBProgress = false;
    const unplaced = [...visibleNodeMap.values()]
      .filter((n) => !placed.has(n.name))
      .sort((a, b) => a.name.localeCompare(b.name));
    for (const node of unplaced) {
      const ownerName = featureOwnerByNode.get(node.name);
      if (!ownerName || !placed.has(ownerName)) continue;
      const ownerNode = visibleNodeMap.get(ownerName);
      if (!ownerNode) continue;
      assignParent(node, ownerNode);
      stepBProgress = true;
    }
  }

  // Step C — First interaction parent fallback (iteratively handles depth 2 -> 3 -> 4 chains).
  const isSecondaryCore = (node: RadialGraphNode): boolean =>
    node.coreRole === 'merge-resolver' || node.coreRole === 'hardware-watchdog';

  const visibleMentionInteractions = postMentions.filter(
    (m) => visibleNodeMap.has(m.from) && visibleNodeMap.has(m.to),
  );

  interface ParentCandidate {
    node: RadialGraphNode;
    parent: RadialGraphNode;
    rolePenalty: number;
    incomingPenalty: number;
    seq: number;
  }

  const compareCandidates = (a: ParentCandidate, b: ParentCandidate): number =>
    a.rolePenalty - b.rolePenalty ||
    a.incomingPenalty - b.incomingPenalty ||
    a.seq - b.seq ||
    a.parent.depth - b.parent.depth ||
    a.parent.name.localeCompare(b.parent.name);

  while (true) {
    let chosen: ParentCandidate | null = null;
    for (const node of visibleNodeMap.values()) {
      if (placed.has(node.name)) continue;
      let bestForNode: ParentCandidate | null = null;

      for (const interaction of visibleMentionInteractions) {
        let parentName: string | null = null;
        let incomingPenalty = 0;
        if (interaction.to === node.name && placed.has(interaction.from)) {
          parentName = interaction.from;
          incomingPenalty = 0;
        } else if (interaction.from === node.name && placed.has(interaction.to)) {
          parentName = interaction.to;
          incomingPenalty = 1;
        }
        if (!parentName) continue;
        const parent = visibleNodeMap.get(parentName);
        if (!parent) continue;

        const candidate: ParentCandidate = {
          node,
          parent,
          rolePenalty: isSecondaryCore(parent) ? 1 : 0,
          incomingPenalty,
          seq: interaction.seq,
        };
        if (!bestForNode || compareCandidates(candidate, bestForNode) < 0) {
          bestForNode = candidate;
        }
      }

      if (bestForNode) {
        const isBetterGlobal =
          !chosen ||
          bestForNode.rolePenalty < chosen.rolePenalty ||
          (bestForNode.rolePenalty === chosen.rolePenalty &&
            (bestForNode.incomingPenalty < chosen.incomingPenalty ||
              (bestForNode.incomingPenalty === chosen.incomingPenalty &&
                (bestForNode.seq < chosen.seq ||
                  (bestForNode.seq === chosen.seq &&
                    (bestForNode.parent.depth < chosen.parent.depth ||
                      (bestForNode.parent.depth === chosen.parent.depth &&
                        (bestForNode.parent.name.localeCompare(chosen.parent.name) < 0 ||
                          (bestForNode.parent.name === chosen.parent.name &&
                            bestForNode.node.name.localeCompare(chosen.node.name) < 0)))))))));
        if (isBetterGlobal) {
          chosen = bestForNode;
        }
      }
    }

    if (!chosen) break;
    assignParent(chosen.node, chosen.parent);
  }

  // Step D — BFS fallback over remaining undirected edges.
  const adjacency = new Map<string, Set<string>>();
  for (const edge of edgeMap.values()) {
    if (!adjacency.has(edge.from)) adjacency.set(edge.from, new Set());
    if (!adjacency.has(edge.to)) adjacency.set(edge.to, new Set());
    adjacency.get(edge.from)!.add(edge.to);
    adjacency.get(edge.to)!.add(edge.from);
  }

  const queue = [...visibleNodeMap.values()]
    .filter((n) => placed.has(n.name))
    .sort((a, b) => {
      if (a.depth !== b.depth) return a.depth - b.depth;
      if (a.isCore !== b.isCore) return a.isCore ? -1 : 1;
      return a.name.localeCompare(b.name);
    });

  let head = 0;
  while (head < queue.length) {
    const curr = queue[head++];
    const neighbors = [...(adjacency.get(curr.name) ?? [])].sort((a, b) => a.localeCompare(b));
    for (const neighborName of neighbors) {
      if (placed.has(neighborName)) continue;
      const neighbor = visibleNodeMap.get(neighborName);
      if (!neighbor) continue;
      assignParent(neighbor, curr);
      queue.push(neighbor);
    }
  }

  // Step E — Disconnected fallback attaches to primaryHub at depth 1.
  if (primaryHub) {
    const hubNode = visibleNodeMap.get(primaryHub);
    if (hubNode) {
      const remaining = [...visibleNodeMap.values()]
        .filter((n) => !placed.has(n.name))
        .sort((a, b) => a.name.localeCompare(b.name));
      for (const node of remaining) {
        assignParent(node, hubNode);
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
    kind,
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
 * Computes deterministic, non-overlapping radial coordinates and weighted angular wedges
 * centered at `(0, 0)` with dynamically expanding rings and symmetric `viewBox`.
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

  if (coreNodes.length === 1) {
    const solo = coreNodes[0];
    positionedCore.push({ ...solo, x: 0, y: 0, angle: 0, radius: 0, ring: 0 });
    coreAngleMap.set(solo.name, -Math.PI / 2);
    hubRadius = 56;
  } else if (coreNodes.length >= 2) {
    const centerCore = coreNodes.find(
      (n) => n.coreRole === 'swarm-orchestrator' || n.coreRole === 'coordinator',
    );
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

      const minSatChord = 112;
      const chordRadius =
        satellites.length >= 2
          ? Math.ceil(minSatChord / (2 * Math.sin(Math.PI / satellites.length)))
          : 0;
      const clusterR = Math.max(96, chordRadius);
      hubRadius = clusterR + 58;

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
      const minSatChord = 112;
      const chordRadius = Math.ceil(minSatChord / (2 * Math.sin(Math.PI / ordered.length)));
      const clusterR = Math.max(84, chordRadius);
      hubRadius = clusterR + 58;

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

  const weightMemo = new Map<string, number>();
  const visiting = new Set<string>();
  const computeWeight = (nodeName: string): number => {
    const cached = weightMemo.get(nodeName);
    if (cached !== undefined) return cached;
    if (visiting.has(nodeName)) return 1;
    visiting.add(nodeName);
    const children = childrenMap.get(nodeName) ?? [];
    const weight =
      children.length === 0
        ? 1
        : Math.max(
            1,
            children.reduce((sum, child) => sum + computeWeight(child.name), 0),
          );
    visiting.delete(nodeName);
    weightMemo.set(nodeName, weight);
    return weight;
  };

  for (const node of nonCoreNodes) {
    computeWeight(node.name);
  }

  // Sort top-level branches by parent satellite angle (if any), then firstSeenSeq, then name.
  rootBranches.sort((a, b) => {
    const angleA = a.parentName ? (coreAngleMap.get(a.parentName) ?? -Math.PI / 2) : -Math.PI / 2;
    const angleB = b.parentName ? (coreAngleMap.get(b.parentName) ?? -Math.PI / 2) : -Math.PI / 2;
    const normA = normalizeAngle(angleA + Math.PI / 2);
    const normB = normalizeAngle(angleB + Math.PI / 2);
    if (Math.abs(normA - normB) > 1e-6) return normA - normB;
    return a.firstSeenSeq - b.firstSeenSeq || a.name.localeCompare(b.name);
  });

  // Allocate weighted angular wedges recursively.
  const angleMap = new Map<string, number>();
  const assignWedge = (node: RadialGraphNode, wedgeStart: number, wedgeEnd: number): void => {
    angleMap.set(node.name, (wedgeStart + wedgeEnd) / 2);
    const children = childrenMap.get(node.name) ?? [];
    if (children.length === 0) return;

    const span = wedgeEnd - wedgeStart;
    const totalWeight = children.reduce((sum, child) => sum + computeWeight(child.name), 0);
    const rawGutter = children.length > 1 ? Math.min(span * 0.04, 0.06) : 0;
    const usable =
      children.length > 1 ? Math.max(span * 0.72, span - rawGutter * (children.length - 1)) : span;
    const stepGutter = children.length > 1 ? (span - usable) / (children.length - 1) : 0;

    let cursor = wedgeStart;
    for (const child of children) {
      const slice = (usable * computeWeight(child.name)) / Math.max(1, totalWeight);
      const childEnd = cursor + slice;
      assignWedge(child, cursor, childEnd);
      cursor = childEnd + stepGutter;
    }
  };

  if (rootBranches.length > 0) {
    const totalRootWeight = rootBranches.reduce(
      (sum, root) => sum + computeWeight(root.name),
      0,
    );
    const rootGutter = rootBranches.length > 1 ? Math.min(0.14, 0.5 / rootBranches.length) : 0;
    const usable =
      rootBranches.length > 1
        ? Math.max(TWO_PI * 0.76, TWO_PI - rootGutter * rootBranches.length)
        : TWO_PI;
    const stepGutter = rootBranches.length > 1 ? (TWO_PI - usable) / rootBranches.length : 0;

    let cursor = -Math.PI / 2 + stepGutter / 2;
    for (const root of rootBranches) {
      const slice = (usable * computeWeight(root.name)) / Math.max(1, totalRootWeight);
      const rootEnd = cursor + slice;
      assignWedge(root, cursor, rootEnd);
      cursor = rootEnd + stepGutter;
    }
  }

  // Compute dynamically expanding ring radii guaranteeing zero overlaps.
  const baseRing1 = hubRadius + 110;
  const ringStep = 116;
  const minChord = 118;
  const ringRadii: number[] = [hubRadius];

  for (let d = 1; d <= graph.maxDepth; d += 1) {
    let r = d === 1 ? baseRing1 : ringRadii[d - 1] + ringStep;
    const ringNodes = nonCoreNodes.filter((n) => n.depth === d);
    if (ringNodes.length >= 2) {
      const sortedAngles = ringNodes
        .map((n) => normalizeAngle(angleMap.get(n.name) ?? 0))
        .sort((a, b) => a - b);
      let minGap = TWO_PI;
      for (let i = 0; i < sortedAngles.length; i += 1) {
        const curr = sortedAngles[i];
        const next = i + 1 < sortedAngles.length ? sortedAngles[i + 1] : sortedAngles[0] + TWO_PI;
        const gap = next - curr;
        if (gap < minGap) minGap = gap;
      }
      const sinHalf = Math.max(0.05, Math.sin(minGap / 2));
      if (2 * r * Math.sin(minGap / 2) < minChord) {
        r = Math.max(r, Math.ceil(minChord / (2 * sinHalf)));
      }
    }
    ringRadii[d] = r;
  }

  const positionedOuter: PositionedRadialNode[] = nonCoreNodes.map((node) => {
    const angle = angleMap.get(node.name) ?? 0;
    const radius = ringRadii[node.depth] ?? baseRing1;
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
      label: graph.kind === 'apex' ? 'Core Hub' : 'Coordinator',
    },
  ];
  for (let d = 1; d <= graph.maxDepth; d += 1) {
    rings.push({
      depth: d,
      radius: ringRadii[d],
      label: d === 1 ? (graph.kind === 'apex' ? 'Features' : 'Workers') : `Depth ${d}`,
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
  const outerRingRadius = ringRadii[ringRadii.length - 1] ?? hubRadius;
  if (outerRingRadius > maxAbsX) maxAbsX = outerRingRadius;
  if (outerRingRadius > maxAbsY) maxAbsY = outerRingRadius;

  const padX = 104;
  const padY = 80;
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

/**
 * Computes a smooth quadratic Bezier SVG path and label midpoint between two positioned nodes.
 * Bidirectional edge pairs curve to opposite sides using a perpendicular offset.
 */
export function computeEdgeGeometry(
  from: PositionedRadialNode,
  to: PositionedRadialNode,
  bidirectional: boolean,
): RadialEdgeGeometry {
  const fromR = from.isCore ? 26 : 21;
  const toR = to.isCore ? 26 : 21;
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
