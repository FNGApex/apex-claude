import type { BackendClient } from './backend';
import { isOutgoingSwarmAgent } from './messages';
import type {
  AccountUsage,
  AddSwarmHostRequest,
  AgySwarmMemberState,
  AgySwarmPost,
  AgySwarmSnapshot,
  ApexSwarmMember,
  ApexSwarmSnapshot,
  QuotaStatus,
  SwarmBoardPost,
  SwarmFeatureTask,
  SwarmHardwareSnapshot,
  SwarmLock,
  SwarmMergeRequest,
  SwarmNetworkMode,
  SwarmPowerState,
  SwarmPlan,
  SwarmScreenshot,
  ThreadInfo,
  UsageSnapshot,
  VaultEntryRequest,
} from './types';

export type UnifiedSwarmSnapshot = AgySwarmSnapshot | ApexSwarmSnapshot;

export interface SwarmGraphNode {
  name: string;
  role: string;
  state: AgySwarmMemberState;
  model: string;
  harness?: string;
  postCount: number;
  mentionCount: number;
}

export interface SwarmGraphEdge {
  from: string;
  to: string;
  count: number;
  lastSeq: number;
}

export interface SwarmGraph {
  nodes: SwarmGraphNode[];
  edges: SwarmGraphEdge[];
  maxSeq: number;
}

export interface SwarmPostFilterOptions {
  query?: string;
  member?: string;
  channel?: string;
}

export interface NormalizedSwarmMember {
  name: string;
  role: string;
  availability?: string;
  harness?: string;
  accountId?: string;
  model: string;
  effort?: string;
  tier?: string;
  repoPath?: string;
  featureId?: string;
  worktreePath?: string;
  branch?: string;
  workspaceMode?: string;
  state: AgySwarmMemberState;
  waitSince?: number;
  lastReadSeq?: number;
  lastPostSeq?: number;
  lastPostTime?: string;
  lastPostSnippet?: string;
  task?: string;
  killed: boolean;
  reflectionId?: string;
}

export interface NormalizedSwarmSnapshot {
  hostId?: string;
  hostName?: string;
  powerState?: SwarmPowerState;
  sleepingAt?: string;
  sleepReason?: string;
  lastActivityAt?: string;
  autoSleepAfterSec?: number;
  hostSessionId?: string;
  lock?: SwarmLock | null;
  key: string;
  kind: 'apex' | 'agy';
  swarmId: string;
  threadId: string;
  title: string;
  backend: string;
  repoPaths: string[];
  createdAt?: string;
  live: boolean;
  elastic: boolean;
  workingCount: number;
  waitingCount: number;
  stoppedCount: number;
  killedCount: number;
  postCount: number;
  members: NormalizedSwarmMember[];
  plan?: SwarmPlan;
  posts: SwarmBoardPost[];
  screenshots?: SwarmScreenshot[];
  features: SwarmFeatureTask[];
  mergeQueue: SwarmMergeRequest[];
  watchdog?: SwarmHardwareSnapshot;
  pendingHitlCount: number;
  reflectionCount: number;
}

export interface CrossAcpSwarmIntent {
  useApex: boolean;
  cleanGoal: string;
  forced: boolean;
}

export type SwarmRoleTone = 'accent' | 'ok' | 'warn' | 'muted';

export function swarmPowerLabel(state?: SwarmPowerState): string {
  if (state === 'sleeping') return 'Sleeping';
  if (state === 'waking') return 'Waking';
  return 'Awake';
}

/** A lock is present when it names a client; the lockId is usually redacted. */
function heldLock(lock: SwarmLock | null | undefined): SwarmLock | null {
  return lock?.clientId ? lock : null;
}

/**
 * Local epoch ms after which a cached lock needs confirming by the host, or null without a
 * usable time. The owner trusts its receipt time, so host clock skew cannot affect it.
 */
function swarmLockDeadline(lock: SwarmLock, owned: boolean): number | null {
  const receipt =
    lock.checkedAt !== undefined && lock.ttlSeconds > 0
      ? lock.checkedAt + lock.ttlSeconds * 1000
      : NaN;
  if (owned && Number.isFinite(receipt)) return receipt;
  const known = [receipt, Date.parse(lock.expiresAt)].filter((ms) => Number.isFinite(ms));
  return known.length > 0 ? Math.min(...known) : null;
}

/**
 * `owned` is the backend's lockOwned verdict and overrides the client id match. Only the host
 * can say a lock is gone: passing time marks a cached lock stale without changing its status.
 */
export function swarmLockState(
  lock: SwarmLock | null | undefined,
  localClientId?: string,
  owned?: boolean,
): { status: 'unlocked' | 'owned' | 'other'; label: string; stale: boolean } {
  const held = heldLock(lock);
  const mine = owned ?? Boolean(held && localClientId && held.clientId === localClientId);
  const deadline = held ? swarmLockDeadline(held, mine) : null;
  const stale = deadline !== null && deadline <= Date.now();
  if (mine) return { status: 'owned', label: 'Locked (You)', stale };
  if (!held) return { status: 'unlocked', label: 'Unlocked', stale };
  const holder = held.clientLabel?.trim() || held.clientId;
  return { status: 'other', label: `Locked by ${holder}`, stale };
}

/** Identifies one lease across heartbeats and lockId redaction. */
export function swarmLockKey(lock: SwarmLock | null | undefined): string {
  const held = heldLock(lock);
  return held ? JSON.stringify([held.swarmId, held.clientId, held.fencingToken]) : '';
}

const SWARM_LOCK_RECHECK_FLOOR_MS = 15_000;
const MAX_TIMER_DELAY_MS = 2_147_483_647;

/** Milliseconds until the host should be asked about a cached lock again. */
export function swarmLockRecheckDelay(
  lock: SwarmLock | null | undefined,
  opts: { owned?: boolean; now?: number } = {},
): number | null {
  const held = heldLock(lock);
  if (!held) return null;
  const deadline = swarmLockDeadline(held, opts.owned === true);
  if (deadline === null) return null;
  const now = opts.now ?? Date.now();
  // The floor stops a client clock running ahead from causing a tight refetch loop.
  const floor =
    held.checkedAt !== undefined ? held.checkedAt + SWARM_LOCK_RECHECK_FLOOR_MS - now : 0;
  return Math.min(MAX_TIMER_DELAY_MS, Math.max(0, deadline - now, floor));
}

/** Reads a swarm from the host that runs it; null when that host no longer has it. */
export async function fetchLiveSwarm(
  client: Pick<BackendClient, 'getApexSwarm' | 'listHostSwarms'>,
  hostId: string,
  swarmId: string,
): Promise<ApexSwarmSnapshot | null> {
  const snap =
    hostId === '' || hostId === 'local'
      ? await client.getApexSwarm(swarmId)
      : (await client.listHostSwarms(hostId)).find((s) => s.swarmId === swarmId);
  return snap?.swarmId ? { ...snap, hostId: hostId || 'local' } : null;
}

/**
 * Applies the host's current lock to a thread. It can drop lockOwned but never grant it: a
 * matching client id does not prove that this process holds the lock.
 */
export function applyLiveSwarmLock(
  info: ThreadInfo,
  live: SwarmLock | null | undefined,
  localClientId?: string,
): ThreadInfo {
  const lock = heldLock(live);
  const lockOwned =
    info.lockOwned === true &&
    lock !== null &&
    lock.clientId === (localClientId || info.swarmLock?.clientId);
  return {
    ...info,
    swarmLock: lock,
    lockOwned,
    lockHolderLabel: lockOwned ? undefined : lock?.clientLabel,
  };
}

export function isLocalSwarmHost(hostId: string | undefined): boolean {
  return !hostId || hostId === 'local';
}

/** Folds an incoming snapshot, which may carry metadata only, into the cached one. */
export function mergeApexSwarmSnapshot(
  existing: ApexSwarmSnapshot | null | undefined,
  next: ApexSwarmSnapshot,
): ApexSwarmSnapshot {
  if (!existing) return next;
  // The local daemon can also be listed as a LAN host; that view must not replace the local one.
  if (existing.live && isLocalSwarmHost(existing.hostId) && !isLocalSwarmHost(next.hostId)) {
    return existing;
  }
  const host = {
    hostId: next.hostId || existing.hostId,
    hostName: next.hostName || existing.hostName,
  };
  if (!next.partial) return { ...next, ...host };
  return {
    ...existing,
    ...host,
    // Go omits zero values, so a missing field here means it was cleared.
    sleepingAt: next.sleepingAt,
    sleepReason: next.sleepReason,
    lastActivityAt: next.lastActivityAt,
    autoSleepAfterSec: next.autoSleepAfterSec,
    powerState: next.powerState ?? existing.powerState,
    hostSessionId: next.hostSessionId ?? existing.hostSessionId,
    lock: next.lock !== undefined ? next.lock : existing.lock,
  };
}

/** Fencing tokens only grow per swarm, so a lower one comes from a reply that arrived late. */
export function isOlderSwarmLock(
  next: SwarmLock | null | undefined,
  cached: SwarmLock | null | undefined,
): boolean {
  const incoming = heldLock(next);
  const held = heldLock(cached);
  return incoming !== null && held !== null && incoming.fencingToken < held.fencingToken;
}

type HostedThread = Pick<ThreadInfo, 'threadId' | 'remoteHostId' | 'remoteSwarmId'>;

/**
 * Tags a snapshot with its host and links a remote one to the local thread attached to it.
 * Thread ids are per machine, so a remote host's own rootThreadId is never passed on.
 */
export function linkHostSwarm(
  snap: ApexSwarmSnapshot,
  hostId: string | undefined,
  threads: Iterable<HostedThread>,
): ApexSwarmSnapshot {
  const host = snap.hostId || hostId || 'local';
  if (isLocalSwarmHost(host)) return { ...snap, hostId: host };
  let rootThreadId: string | undefined;
  for (const thread of threads) {
    if (thread.remoteHostId === host && thread.remoteSwarmId === snap.swarmId) {
      rootThreadId = thread.threadId;
      break;
    }
  }
  return { ...snap, hostId: host, rootThreadId };
}

/**
 * Passes swarm snapshots from calls and events on to subscribers, tagged, linked and complete.
 * It remembers what each host last said so that bare responses can be merged first.
 */
export function createHostSwarmRelay(threads: () => Iterable<HostedThread>) {
  const known = new Map<string, { snap: ApexSwarmSnapshot; mark: number }>();
  const listeners = new Set<(snap: ApexSwarmSnapshot) => void>();
  const removedHosts = new Set<string>();
  let listedHosts: readonly string[] = [];
  let clock = 0;

  const keyOf = (hostId: string, swarmId: string) => JSON.stringify([hostId, swarmId]);

  // A partial snapshot has no trustworthy `live` flag, so it is never sent.
  function send(snap: ApexSwarmSnapshot): void {
    if (snap.partial) return;
    for (const listener of listeners) listener(snap);
  }

  function drop(key: string, snap: ApexSwarmSnapshot): void {
    known.delete(key);
    send({ ...snap, live: false, partial: undefined });
  }

  function accept(raw: ApexSwarmSnapshot, hostId: string, mark: number): ApexSwarmSnapshot {
    const snap = linkHostSwarm(raw, hostId, threads());
    const host = snap.hostId ?? hostId;
    if (!snap.swarmId || removedHosts.has(host)) return snap;
    const key = keyOf(host, snap.swarmId);
    const cached = known.get(key);
    if (cached && (mark < cached.mark || isOlderSwarmLock(snap.lock, cached.snap.lock))) return snap;
    const merged = linkHostSwarm(mergeApexSwarmSnapshot(cached?.snap, snap), host, threads());
    known.set(key, { snap: merged, mark });
    send(merged);
    return snap;
  }

  return {
    subscribe(listener: (snap: ApexSwarmSnapshot) => void): () => void {
      listeners.add(listener);
      return () => void listeners.delete(listener);
    },

    /** Take before a read and hand to `listed`, so that a late reply can be recognised. */
    mark(): number {
      return ++clock;
    },

    listed(hostId: string, snaps: ApexSwarmSnapshot[], mark: number): ApexSwarmSnapshot[] {
      const host = hostId || 'local';
      const result = snaps.map((snap) => accept(snap, host, mark));
      if (!isLocalSwarmHost(host)) {
        const present = new Set(result.map((snap) => snap.swarmId));
        for (const [key, { snap, mark: seen }] of known) {
          if (snap.hostId === host && !present.has(snap.swarmId) && seen < mark) drop(key, snap);
        }
      }
      return result;
    },

    /** An event, or the response to a change. */
    received(snap: ApexSwarmSnapshot, hostId = 'local'): ApexSwarmSnapshot {
      return accept(snap, hostId, ++clock);
    },

    /** Records the outcome of a lock action, so that later bare responses don't undo it. */
    setLock(hostId: string, swarmId: string, lock: SwarmLock | null): void {
      const key = keyOf(hostId || 'local', swarmId);
      const cached = known.get(key);
      if (!cached || isOlderSwarmLock(lock, cached.snap.lock)) return;
      const snap = { ...cached.snap, lock };
      known.set(key, { snap, mark: ++clock });
      // The local daemon announces its own lock changes.
      if (!isLocalSwarmHost(hostId)) send(snap);
    },

    /** Call when hosted threads appear or go away. */
    relink(): void {
      for (const entry of known.values()) {
        const snap = linkHostSwarm(entry.snap, entry.snap.hostId, threads());
        if (snap.rootThreadId === entry.snap.rootThreadId) continue;
        entry.snap = snap;
        if (snap.live) send(snap);
      }
    },

    setHosts(hostIds: readonly string[]): void {
      for (const id of listedHosts) if (!hostIds.includes(id)) removedHosts.add(id);
      for (const id of hostIds) removedHosts.delete(id);
      listedHosts = [...hostIds];
      for (const [key, { snap }] of known) {
        const host = snap.hostId ?? 'local';
        if (isLocalSwarmHost(host) || hostIds.includes(host)) continue;
        removedHosts.add(host);
        drop(key, snap);
      }
    },
  };
}

/**
 * What the shared map should hold for a swarm after `next`; a result that is not live is to be
 * removed.
 */
export function foldApexSwarm(
  existing: ApexSwarmSnapshot | null | undefined,
  next: ApexSwarmSnapshot,
): ApexSwarmSnapshot {
  // Another host's copy ending says nothing about the one on screen.
  if (existing?.live && !next.live && !isLocalSwarmHost(next.hostId) && next.hostId !== existing.hostId) {
    return existing;
  }
  return mergeApexSwarmSnapshot(existing, next);
}

/** A reload lists only the local daemon's swarms, so the remote ones are carried over. */
export function keepRemoteSwarms(
  current: Record<string, ApexSwarmSnapshot>,
  reloaded: Record<string, ApexSwarmSnapshot>,
): Record<string, ApexSwarmSnapshot> {
  const next = { ...reloaded };
  for (const [id, snap] of Object.entries(current)) {
    if (!isLocalSwarmHost(snap.hostId) && !next[id]) next[id] = snap;
  }
  return next;
}

/**
 * Which hosts to ask about stale foreign locks now, with every foreign-locked thread on them,
 * and how long until the next one is due. `attempts` holds each host's last try.
 */
export function planSwarmLockRereads(
  infos: Iterable<ThreadInfo>,
  attempts: ReadonlyMap<string, number>,
  now = Date.now(),
): { due: Map<string, ThreadInfo[]>; delay: number | null } {
  const byHost = new Map<string, ThreadInfo[]>();
  const dueHosts = new Set<string>();
  let delay: number | null = null;
  for (const info of infos) {
    if (info.lockOwned || !info.remoteSwarmId) continue;
    const stale = swarmLockRecheckDelay(info.swarmLock, { now });
    if (stale === null) continue;
    const host = info.remoteHostId || 'local';
    byHost.set(host, [...(byHost.get(host) ?? []), info]);
    const retry = (attempts.get(host) ?? -Infinity) + SWARM_LOCK_RECHECK_FLOOR_MS - now;
    const wait = Math.max(stale, retry);
    if (wait <= 0) dueHosts.add(host);
    else delay = Math.min(delay ?? wait, wait);
  }
  const due = new Map([...byHost].filter(([host]) => dueHosts.has(host)));
  return { due, delay: due.size > 0 ? 0 : delay };
}

/** Milliseconds until a host's listed swarms should be read again, or null without a lock. */
export function swarmListRecheckDelay(
  swarms: readonly ApexSwarmSnapshot[],
  localClientId: string,
  lastAttempt: number,
  now = Date.now(),
): number | null {
  let delay: number | null = null;
  for (const swarm of swarms) {
    const owned = swarmLockState(swarm.lock, localClientId).status === 'owned';
    const next = swarmLockRecheckDelay(swarm.lock, { owned, now });
    if (next !== null) delay = Math.min(delay ?? next, next);
  }
  return delay === null ? null : Math.max(delay, lastAttempt + SWARM_LOCK_RECHECK_FLOOR_MS - now);
}

/** Applies a background re-read to a listed host, keeping any lock newer than the reply's. */
export function refreshListedSwarms(
  current: readonly ApexSwarmSnapshot[],
  reread: readonly ApexSwarmSnapshot[],
): ApexSwarmSnapshot[] {
  return reread.map((next) => {
    const cached = current.find((swarm) => swarm.swarmId === next.swarmId);
    if (cached && isOlderSwarmLock(next.lock, cached.lock)) return cached;
    return mergeApexSwarmSnapshot(cached, next);
  });
}

/** True while a modal dialog is open, so global shortcuts and autofocus can stand down. */
export function hasOpenModal(
  doc: Pick<Document, 'querySelector'> | null = typeof document === 'undefined' ? null : document,
): boolean {
  return Boolean(doc?.querySelector('[aria-modal="true"]'));
}

/** Why a command that runs on this machine is blocked in a hosted thread, or null. */
export function hostedCommandNotice(
  hosted: boolean,
  command: 'shell' | 'swarm' | 'improve',
): string | null {
  if (!hosted) return null;
  const where = "on this machine, but this thread's repository is on the swarm host.";
  if (command === 'shell') return `Shell commands run ${where}`;
  if (command === 'swarm') return `/swarm runs ${where} Send the request as a normal prompt instead.`;
  return `/improve runs ${where}`;
}

/** Vault requests a thread view should prompt for. Requests without a thread are global. */
export function visibleVaultRequests(
  requests: readonly VaultEntryRequest[],
  view: { threadId: string; focused: boolean; viewOnly: boolean },
): VaultEntryRequest[] {
  return requests.filter((request) =>
    request.threadId ? request.threadId === view.threadId && !view.viewOnly : view.focused,
  );
}

export function formatAutoSleepLabel(afterSec?: number): string {
  if (!afterSec || !Number.isFinite(afterSec) || afterSec < 1) return 'Off';
  if (afterSec % 3600 === 0) return `${afterSec / 3600}h`;
  if (afterSec % 60 === 0) return `${afterSec / 60}m`;
  return `${afterSec}s`;
}

export function hostModeLabel(mode?: SwarmNetworkMode): string {
  if (mode === 'lan') return 'LAN';
  if (mode === 'tunnel') return 'Tunnel';
  return 'Local';
}

export function validateSwarmHostInput(input: AddSwarmHostRequest): string | null {
  if (!input.name.trim()) return 'Enter a host name.';
  const url = input.url.trim();
  if (!/^https?:\/\/[^/\\\s]/i.test(url) || /[\\\s]/.test(url)) {
    return 'Enter an HTTP or HTTPS host URL.';
  }
  try {
    const parsed = new URL(url);
    if (parsed.username || parsed.password || /[?#]/.test(url)) {
      return 'Remove credentials, query parameters and fragments from the host URL.';
    }
  } catch {
    return 'Enter a valid host URL.';
  }
  if (!input.token.trim() || /\s/.test(input.token.trim())) return 'Enter a valid bearer token.';
  if (input.mode !== undefined && input.mode !== 'lan' && input.mode !== 'tunnel') {
    return 'Choose LAN or Tunnel for a networked host.';
  }
  return null;
}

/**
 * Type guard distinguishing a persistent cross-ACP `ApexSwarmSnapshot` from a native `AgySwarmSnapshot`.
 */
export function isApexSwarmSnapshot(snap: UnifiedSwarmSnapshot): snap is ApexSwarmSnapshot {
  return (
    snap.backend === 'apex-swarmd' ||
    ('features' in snap && Array.isArray(snap.features)) ||
    ('mergeQueue' in snap && Array.isArray(snap.mergeQueue)) ||
    !('exists' in snap)
  );
}

/**
 * Normalizes a persistent cross-ACP `ApexSwarmSnapshot` into the unified presentation model.
 */
export function normalizeApexSwarm(snap: ApexSwarmSnapshot): NormalizedSwarmSnapshot {
  const members: NormalizedSwarmMember[] = (snap.members ?? []).map((m: ApexSwarmMember) => ({
    name: m.name,
    role: m.role || 'swarm-worker',
    availability: m.availability,
    harness: m.harness,
    accountId: m.accountId,
    model: m.model ?? '',
    effort: m.effort,
    tier: m.tier,
    repoPath: m.repoPath,
    featureId: m.featureId,
    worktreePath: m.worktreePath,
    branch: m.branch,
    state: m.killed ? 'killed' : m.state,
    waitSince: m.waitSince,
    lastReadSeq: m.lastReadSeq,
    lastPostSeq: m.lastPostSeq,
    lastPostTime: m.lastPostTime,
    lastPostSnippet: m.lastPostSnippet,
    task: m.task,
    killed: Boolean(m.killed),
    reflectionId: m.reflectionId,
  }));

  return {
    key: `apex:${snap.swarmId}`,
    kind: 'apex',
    hostId: snap.hostId,
    hostName: snap.hostName,
    powerState: snap.powerState ?? (snap.live ? 'awake' : undefined),
    sleepingAt: snap.sleepingAt,
    sleepReason: snap.sleepReason,
    lastActivityAt: snap.lastActivityAt,
    autoSleepAfterSec: snap.autoSleepAfterSec,
    hostSessionId: snap.hostSessionId,
    lock: snap.lock,
    swarmId: snap.swarmId,
    threadId: snap.rootThreadId ?? '',
    title: snap.title || snap.swarmId || 'Apex Swarm',
    backend: snap.backend || 'apex-swarmd',
    repoPaths: snap.repoPaths ?? [],
    createdAt: snap.createdAt,
    live: Boolean(snap.live),
    elastic: Boolean(snap.elastic),
    workingCount: snap.workingCount ?? 0,
    waitingCount: snap.waitingCount ?? 0,
    stoppedCount: snap.stoppedCount ?? 0,
    killedCount: snap.killedCount ?? 0,
    postCount: snap.postCount ?? (snap.posts?.length ?? 0),
    members,
    plan: snap.plan,
    posts: snap.posts ?? [],
    screenshots: snap.screenshots,
    features: snap.features ?? [],
    mergeQueue: snap.mergeQueue ?? [],
    watchdog: snap.watchdog,
    pendingHitlCount: snap.pendingHitlCount ?? 0,
    reflectionCount: snap.reflectionCount ?? 0,
  };
}

/**
 * Normalizes either an `ApexSwarmSnapshot` or an `AgySwarmSnapshot` into the unified model.
 */
export function normalizeUnifiedSwarm(snap: UnifiedSwarmSnapshot): NormalizedSwarmSnapshot {
  if (isApexSwarmSnapshot(snap)) {
    return normalizeApexSwarm(snap);
  }
  const members: NormalizedSwarmMember[] = (snap.members ?? []).map((m) => ({
    name: m.name,
    role: m.role || (m.name === 'coordinator' ? 'coordinator' : 'worker'),
    harness: 'agy',
    model: m.appliedModel || m.model || m.desiredModel || '',
    workspaceMode: m.workspaceMode,
    state: m.killed ? 'killed' : m.state,
    waitSince: m.waitSince,
    lastReadSeq: m.lastReadSeq,
    lastPostSeq: m.lastPostSeq,
    lastPostTime: m.lastPostTime,
    lastPostSnippet: m.lastPostSnippet,
    task: m.task,
    killed: Boolean(m.killed),
  }));
  return {
    key: `agy:${snap.threadId}`,
    kind: 'agy',
    swarmId: snap.swarmId,
    threadId: snap.threadId,
    title: snap.title || snap.swarmId || 'Antigravity Swarm',
    backend: snap.backend || 'agy',
    repoPaths: [],
    createdAt: snap.createdAt,
    live: Boolean(snap.live),
    elastic: false,
    workingCount: snap.workingCount ?? 0,
    waitingCount: snap.waitingCount ?? 0,
    stoppedCount: snap.stoppedCount ?? 0,
    killedCount: snap.killedCount ?? 0,
    postCount: snap.postCount ?? (snap.posts?.length ?? 0),
    members,
    plan: snap.plan,
    posts: snap.posts ?? [],
    screenshots: snap.screenshots,
    features: [],
    mergeQueue: [],
    pendingHitlCount: 0,
    reflectionCount: 0,
  };
}

/**
 * Determines whether `/swarm <goal>` should route to the persistent cross-ACP `apex-swarmd`
 * daemon or to Antigravity's native `/swarm` command.
 *
 * - Explicit `--apex` flag forces cross-ACP on any harness (stripping `--apex` from `cleanGoal`).
 * - Non-`agy` harnesses (`claude`, `codex`, etc.) always route to cross-ACP `apex-swarmd`.
 * - On `agy`, routes to `apex-swarmd` when an `apex-swarmd` swarm is already attached to the thread;
 *   otherwise preserves native Antigravity `/swarm`.
 */
export function isCrossAcpSwarmIntent(
  goal: string,
  harness: string,
  hasAttachedApexSwarm = false,
): CrossAcpSwarmIntent {
  const trimmed = goal.trim();
  const apexFlagMatch = /^--apex(?:\s+([\s\S]*))?$/i.exec(trimmed);
  if (apexFlagMatch) {
    return {
      useApex: true,
      cleanGoal: (apexFlagMatch[1] ?? '').trim(),
      forced: true,
    };
  }
  const normalizedHarness = harness.trim().toLowerCase();
  if (normalizedHarness !== 'agy' && normalizedHarness !== 'antigravity') {
    return {
      useApex: true,
      cleanGoal: trimmed,
      forced: false,
    };
  }
  if (hasAttachedApexSwarm) {
    return {
      useApex: true,
      cleanGoal: trimmed,
      forced: false,
    };
  }
  return {
    useApex: false,
    cleanGoal: trimmed,
    forced: false,
  };
}

/**
 * Crisp short role pill label for `SwarmPane` and member lists.
 */
export function swarmRoleLabel(role: string): string {
  switch (role.trim().toLowerCase()) {
    case 'swarm-orchestrator':
      return 'Swarm Orch';
    case 'feature-orchestrator':
      return 'Feature';
    case 'merge-resolver':
      return 'Merge';
    case 'hardware-watchdog':
      return 'Watchdog';
    case 'swarm-worker':
    case 'worker':
      return 'Worker';
    case 'hitl':
      return 'HITL';
    case 'coordinator':
      return 'Coordinator';
    default: {
      const clean = role.trim();
      if (!clean) return 'Worker';
      return clean.charAt(0).toUpperCase() + clean.slice(1);
    }
  }
}

/**
 * Group heading title for the Members tab grouped by Swarm Mode role.
 */
export function swarmRoleGroupTitle(role: string): string {
  switch (role.trim().toLowerCase()) {
    case 'swarm-orchestrator':
      return 'Swarm Orchestrator';
    case 'feature-orchestrator':
      return 'Feature Orchestrators';
    case 'merge-resolver':
      return 'Merge Resolvers';
    case 'hardware-watchdog':
      return 'Hardware Watchdog';
    case 'swarm-worker':
    case 'worker':
      return 'Workers';
    case 'hitl':
      return 'HITL';
    case 'coordinator':
      return 'Coordinator';
    default: {
      const clean = role.trim();
      if (!clean) return 'Workers';
      return clean.charAt(0).toUpperCase() + clean.slice(1);
    }
  }
}

/**
 * Visual accent tone for role pills.
 */
export function swarmRoleTone(role: string): SwarmRoleTone {
  switch (role.trim().toLowerCase()) {
    case 'swarm-orchestrator':
    case 'feature-orchestrator':
    case 'coordinator':
      return 'accent';
    case 'merge-resolver':
    case 'hitl':
      return 'ok';
    case 'hardware-watchdog':
      return 'warn';
    default:
      return 'muted';
  }
}

/**
 * Canonical bracketed harness badge (`[AGY]`, `[CLD]`, `[CDX]`, `[GRK]`, `[VIB]`).
 */
export function swarmHarnessBadge(harness?: string): string {
  const h = (harness ?? '').trim().toLowerCase();
  if (!h) return '';
  if (h === 'agy' || h === 'antigravity') return '[AGY]';
  if (h === 'claude' || h === 'claude-code' || h === 'claudecode') return '[CLD]';
  if (h === 'codex') return '[CDX]';
  if (h === 'grok' || h === 'grok-build') return '[GRK]';
  if (h === 'vibe' || h === 'mistral-vibe') return '[VIB]';
  return `[${h.slice(0, 3).toUpperCase()}]`;
}

/**
 * Returns tracked provider accounts currently in `constrained`, `throttled`, or `cooldown` state.
 */
export function nonHealthyQuotaAccounts(snapshot?: UsageSnapshot | null): AccountUsage[] {
  if (!snapshot?.accounts?.length) return [];
  return snapshot.accounts.filter(
    (a) => a.status === 'constrained' || a.status === 'throttled' || a.status === 'cooldown',
  );
}

/**
 * Returns the most severe non-healthy quota status across accounts, or `null` if all are healthy.
 */
export function worstQuotaStatus(
  accounts: readonly AccountUsage[],
): Exclude<QuotaStatus, 'healthy'> | null {
  let worst: 'constrained' | 'throttled' | 'cooldown' | null = null;
  for (const acc of accounts) {
    if (acc.status === 'cooldown') return 'cooldown';
    if (acc.status === 'throttled') worst = 'throttled';
    else if (acc.status === 'constrained' && worst === null) worst = 'constrained';
  }
  return worst;
}

/**
 * Formats a goal string as a native Google Antigravity `/swarm` command.
 * Does not wrap prompts for non-agy harnesses.
 */
export function buildAgySwarmCommand(goal: string): string {
  const trimmed = goal.trim();
  if (!trimmed) return '/swarm';
  return /^\/swarm(?:\s|$)/i.test(trimmed) ? trimmed : `/swarm ${trimmed}`;
}

/**
 * Returns true when `/swarm <arg>` should open the Swarm Board UI
 * instead of starting a new swarm or submitting a feature request.
 */
export function isSwarmBoardCommand(arg: string): boolean {
  const lower = arg.trim().toLowerCase();
  return lower === '' || lower === 'board' || lower === 'open' || lower === 'ui' || lower === 'view';
}

function normalizeMentionName(raw: string): string {
  return raw.trim().replace(/^@+/, '');
}

/**
 * Builds the directed `@mention` communication graph from either an Antigravity or Apex swarm snapshot,
 * optionally filtered to posts with `seq <= maxSeq` for timeline replay.
 */
export function buildSwarmGraph(snapshot: UnifiedSwarmSnapshot, maxSeq?: number): SwarmGraph {
  const posts = snapshot.posts ?? [];
  let highestSeq = 0;
  for (const post of posts) {
    if (post.seq > highestSeq) {
      highestSeq = post.seq;
    }
  }

  const nodeMap = new Map<string, SwarmGraphNode>();
  for (const member of snapshot.members ?? []) {
    if (!member.name) continue;
    const agyMember = member as { appliedModel?: string; desiredModel?: string; harness?: string };
    nodeMap.set(member.name, {
      name: member.name,
      role: member.role || (member.name === 'coordinator' ? 'coordinator' : 'worker'),
      state: member.killed ? 'killed' : member.state,
      model: agyMember.appliedModel || member.model || agyMember.desiredModel || '',
      harness: agyMember.harness,
      postCount: 0,
      mentionCount: 0,
    });
  }

  // Ensure all post authors appear even if absent from members snapshot (respecting maxSeq).
  const rosterNames = [...nodeMap.keys()];
  for (const post of posts) {
    if (maxSeq !== undefined && post.seq > maxSeq) continue;
    if (post.agent && !nodeMap.has(post.agent)) {
      nodeMap.set(post.agent, {
        name: post.agent,
        role:
          post.agent === 'coordinator'
            ? 'coordinator'
            : post.agent === 'swarm-orchestrator' || post.agent === 'swarm-orch'
              ? 'swarm-orchestrator'
              : 'worker',
        state: 'stopped',
        model: '',
        postCount: 0,
        mentionCount: 0,
      });
    }
  }

  const edgeMap = new Map<string, SwarmGraphEdge>();

  for (const post of posts) {
    if (maxSeq !== undefined && post.seq > maxSeq) continue;

    const from = post.agent;
    if (from) {
      const authorNode = nodeMap.get(from);
      if (authorNode) {
        authorNode.postCount += 1;
      }
    }

    if (!from || !post.mentions || post.mentions.length === 0) continue;

    const targets = new Set<string>();
    for (const rawMention of post.mentions) {
      const name = normalizeMentionName(rawMention);
      if (!name) continue;
      if (name.toLowerCase() === 'all') {
        for (const candidate of rosterNames) {
          if (candidate !== from) {
            targets.add(candidate);
          }
        }
      } else if (name !== from) {
        targets.add(name);
      }
    }

    for (const to of targets) {
      let targetNode = nodeMap.get(to);
      if (!targetNode) {
        targetNode = {
          name: to,
          role:
            to === 'coordinator'
              ? 'coordinator'
              : to === 'swarm-orchestrator' || to === 'swarm-orch'
                ? 'swarm-orchestrator'
                : 'worker',
          state: 'stopped',
          model: '',
          postCount: 0,
          mentionCount: 0,
        };
        nodeMap.set(to, targetNode);
      }
      targetNode.mentionCount += 1;

      const edgeKey = `${from}\u0000${to}`;
      const existing = edgeMap.get(edgeKey);
      if (existing) {
        existing.count += 1;
        if (post.seq > existing.lastSeq) {
          existing.lastSeq = post.seq;
        }
      } else {
        edgeMap.set(edgeKey, {
          from,
          to,
          count: 1,
          lastSeq: post.seq,
        });
      }
    }
  }

  return {
    nodes: [...nodeMap.values()],
    edges: [...edgeMap.values()].sort((a, b) => b.count - a.count || b.lastSeq - a.lastSeq),
    maxSeq: highestSeq,
  };
}

/**
 * Filters swarm board posts by free-text query, participating member, and optional channel.
 */
export function filterSwarmPosts<T extends AgySwarmPost | SwarmBoardPost>(
  posts: readonly T[],
  opts: SwarmPostFilterOptions = {},
): T[] {
  const query = (opts.query ?? '').trim().toLowerCase();
  const member = (opts.member ?? '').trim();
  const memberNormalized = normalizeMentionName(member);
  const channel = (opts.channel ?? '').trim();

  return posts.filter((post) => {
    if (channel && post.channel !== channel) {
      return false;
    }

    if (memberNormalized) {
      const isAuthor = post.agent === memberNormalized;
      const isMentioned = Boolean(
        post.mentions?.some((m) => normalizeMentionName(m) === memberNormalized),
      );
      if (!isAuthor && !isMentioned) {
        return false;
      }
    }

    if (query) {
      const seqToken = `#${post.seq}`;
      const haystack = [
        post.text,
        post.agent,
        seqToken,
        post.kind ?? '',
      ]
        .join('\n')
        .toLowerCase();
      if (!haystack.includes(query)) {
        return false;
      }
    }

    return true;
  });
}

/**
 * Returns the chat-bubble direction for a swarm board post author.
 * Operator / HITL / user / human posts align right (`'outgoing'`);
 * all swarm agent posts align left (`'incoming'`).
 */
export function swarmPostDirection(agent: string): 'incoming' | 'outgoing' {
  return isOutgoingSwarmAgent(agent) ? 'outgoing' : 'incoming';
}

/**
 * Formats a concise badge string for a swarm board bubble from member role and/or post kind.
 * Prefers the member role when present, appending a distinct kind like `brief`, or falls back to kind.
 */
export function formatSwarmMemberBadge(
  member: Pick<NormalizedSwarmMember, 'role' | 'harness'> | undefined,
  kind?: string,
): string | undefined {
  const cleanRole = member?.role?.trim() ?? '';
  const cleanKind = kind?.trim() ?? '';
  if (cleanRole && cleanKind && cleanKind.toLowerCase() !== cleanRole.toLowerCase()) {
    return `${cleanRole} · ${cleanKind.replace(/_/g, ' ')}`;
  }
  if (cleanRole) {
    return cleanRole;
  }
  if (cleanKind) {
    return cleanKind.replace(/_/g, ' ');
  }
  return undefined;
}

/**
 * Returns the latest post's `#seq`, author, and single-line trimmed snippet (<= 96 chars)
 * for the compact live swarm status row in ChatCanvas.
 */
export function latestPostSnippet(
  snapshot: UnifiedSwarmSnapshot,
): { seq: number; agent: string; snippet: string } | null {
  if (!snapshot.posts || snapshot.posts.length === 0) {
    return null;
  }
  let latest = snapshot.posts[0];
  for (let i = 1; i < snapshot.posts.length; i += 1) {
    if (snapshot.posts[i].seq >= latest.seq) {
      latest = snapshot.posts[i];
    }
  }
  const singleLine = latest.text.replace(/\s+/g, ' ').trim();
  const snippet = singleLine.length > 96 ? `${singleLine.slice(0, 95)}…` : singleLine;
  return {
    seq: latest.seq,
    agent: latest.agent,
    snippet,
  };
}

export interface ResolveThreadSwarmOptions {
  harness?: string;
  liveOnlyApex?: boolean;
  liveOnlyAgy?: boolean;
}

function apexSwarmCreatedAtMs(snap: ApexSwarmSnapshot): number {
  return snap.createdAt ? Date.parse(snap.createdAt) || 0 : 0;
}

/**
 * Resolves the active swarm snapshot associated with a thread, preferring persistent
 * `apex-swarmd` swarms over native Antigravity swarms.
 * By default only live swarms are returned so concluded/archived swarms disappear from the UI.
 */
export function resolveThreadSwarm(
  threadId: string,
  apexSwarms: Record<string, ApexSwarmSnapshot>,
  agySwarms: Record<string, AgySwarmSnapshot>,
  opts: ResolveThreadSwarmOptions = {},
): ApexSwarmSnapshot | AgySwarmSnapshot | null {
  if (!threadId) return null;

  const liveOnlyApex = opts.liveOnlyApex !== false;
  let bestApex: ApexSwarmSnapshot | null = null;
  let bestApexMs = -Infinity;
  for (const s of Object.values(apexSwarms)) {
    if (!s.swarmId) continue;
    if (s.rootThreadId !== threadId && s.swarmId !== threadId) continue;
    if (liveOnlyApex && !s.live) continue;
    if (!s.live && !(s.postCount > 0) && !((s.members?.length ?? 0) > 0)) continue;
    const ms = apexSwarmCreatedAtMs(s);
    if (!bestApex) {
      bestApex = s;
      bestApexMs = ms;
      continue;
    }
    if (s.live !== bestApex.live) {
      if (s.live) {
        bestApex = s;
        bestApexMs = ms;
      }
      continue;
    }
    if (ms > bestApexMs) {
      bestApex = s;
      bestApexMs = ms;
    }
  }
  if (bestApex) return bestApex;

  if (opts.harness && opts.harness !== 'agy') return null;
  const agy = agySwarms[threadId];
  if (!agy || !agy.exists) return null;
  if (opts.liveOnlyAgy !== false && !agy.live) return null;
  return agy;
}

/**
 * Reports whether `threadId` currently owns any live swarm (either cross-ACP apex-swarmd or native AGY).
 */
export function hasLiveSwarmForThread(
  threadId: string,
  apexSwarms: Record<string, ApexSwarmSnapshot>,
  agySwarms: Record<string, AgySwarmSnapshot>,
): boolean {
  return resolveThreadSwarm(threadId, apexSwarms, agySwarms, {
    liveOnlyApex: true,
    liveOnlyAgy: true,
  }) !== null;
}

/**
 * Returns true when a swarm snapshot is live and currently has at least one working member.
 */
export function isSwarmWorking(snap: UnifiedSwarmSnapshot | null | undefined): boolean {
  if (!snap) return false;
  if (!isApexSwarmSnapshot(snap) && !snap.exists) return false;
  return Boolean(snap.live && snap.workingCount > 0);
}

/**
 * Computes the working member count for the Swarm tab.
 * When `rootThreadId` is set, scopes to that thread's live apex swarm (falling back to a live
 * AGY swarm on that thread). Otherwise sums live apex and AGY swarms without double-counting
 * a thread already counted from a live apex swarm.
 */
export function resolveSwarmTabWorkingCount(
  rootThreadId: string | undefined,
  apexSwarms: Record<string, ApexSwarmSnapshot>,
  agySwarms: Record<string, AgySwarmSnapshot>,
): number {
  if (rootThreadId) {
    let bestApex: ApexSwarmSnapshot | null = null;
    let bestApexMs = -Infinity;
    for (const s of Object.values(apexSwarms)) {
      if (!s.swarmId || !s.live) continue;
      if (s.rootThreadId !== rootThreadId && s.swarmId !== rootThreadId) continue;
      const ms = apexSwarmCreatedAtMs(s);
      if (
        !bestApex ||
        s.workingCount > bestApex.workingCount ||
        (s.workingCount === bestApex.workingCount && ms > bestApexMs)
      ) {
        bestApex = s;
        bestApexMs = ms;
      }
    }
    if (bestApex) {
      return Math.max(0, bestApex.workingCount);
    }
    const agy = agySwarms[rootThreadId];
    if (agy && agy.exists && agy.live && agy.workingCount > 0) {
      return agy.workingCount;
    }
    return 0;
  }

  let total = 0;
  const countedThreadIds = new Set<string>();
  for (const s of Object.values(apexSwarms)) {
    if (!s.swarmId || !s.live || !(s.workingCount > 0)) continue;
    total += s.workingCount;
    countedThreadIds.add(s.rootThreadId || s.swarmId);
  }
  for (const [key, s] of Object.entries(agySwarms)) {
    if (!s.exists || !s.live || !(s.workingCount > 0)) continue;
    const tid = s.threadId || key;
    if (countedThreadIds.has(tid)) continue;
    total += s.workingCount;
  }
  return total;
}

/**
 * Formats the concise status string shown in the top-bar Swarm indicator.
 */
export function formatSwarmIndicatorStatus(snap: UnifiedSwarmSnapshot): string {
  if (snap.live && snap.workingCount > 0) {
    return `${snap.workingCount} working`;
  }
  if (snap.live && snap.waitingCount > 0) {
    return `${snap.waitingCount} waiting`;
  }
  if (snap.live) {
    return 'waiting';
  }
  const memberCount = (snap.members ?? []).length;
  if (memberCount > 0) {
    return `${memberCount} ${memberCount === 1 ? 'member' : 'members'}`;
  }
  return 'idle';
}

/**
 * Returns true when the top context bar should be displayed for a thread view.
 */
export function shouldShowContextBar(opts: {
  isWorker: boolean;
  subagentCount: number;
  hasSwarm: boolean;
}): boolean {
  return Boolean(opts.isWorker || opts.subagentCount > 0 || opts.hasSwarm);
}

/**
 * Returns true when a thread should display as actively working (excluding recovery states).
 */
export function isThreadWorkingState(runState?: string, recovering?: boolean): boolean {
  return Boolean(!recovering && (runState === 'running' || runState === 'starting'));
}

/**
 * Formats an elapsed turn duration in seconds (`42s` or `1:05`).
 */
export function formatElapsedTurn(sec: number): string {
  if (!Number.isFinite(sec) || sec <= 0) return '0s';
  const whole = Math.floor(sec);
  if (whole < 60) return `${whole}s`;
  return `${Math.floor(whole / 60)}:${String(whole % 60).padStart(2, '0')}`;
}

export interface WorkingTabTooltipOptions {
  runState?: string;
  recovering?: boolean;
  awaitingAnswer?: boolean;
  activeToolCount?: number;
  activeToolTitle?: string;
  elapsedSec?: number;
}

/**
 * Formats the tooltip title for a working tab indicator, optionally appending elapsed time.
 */
export function formatWorkingTabTitle(opts: WorkingTabTooltipOptions): string {
  let base: string;
  if (opts.recovering) {
    base = opts.runState === 'starting' ? 'Reconnecting…' : 'Recovering…';
  } else if (opts.runState === 'starting') {
    base = 'Starting session…';
  } else if (opts.awaitingAnswer) {
    base = 'Waiting for your answer…';
  } else if (opts.runState === 'waiting-permission') {
    base = 'Waiting for approval…';
  } else if (opts.runState === 'running') {
    const count = opts.activeToolCount ?? 0;
    const rawTitle = (opts.activeToolTitle ?? '').trim();
    const truncated = rawTitle.length > 44;
    const title = truncated ? `${rawTitle.slice(0, 43)}…` : rawTitle;
    if (count > 1) {
      base = title ? `Running ${count} tools · ${title}` : `Running ${count} tools…`;
    } else if (count === 1) {
      base = title ? (truncated ? `Running ${title}` : `Running ${title}…`) : 'Running 1 tool…';
    } else {
      base = 'Working…';
    }
  } else {
    return '';
  }

  if (opts.elapsedSec && opts.elapsedSec > 0) {
    return `${base} · ${formatElapsedTurn(opts.elapsedSec)}`;
  }
  return base;
}

export const SWARM_ZOOM_MIN = 0.7;
export const SWARM_ZOOM_MAX = 1.5;
export const SWARM_ZOOM_STEP = 0.1;
export const SWARM_ZOOM_DEFAULT = 1;
export const SWARM_ZOOM_STORAGE_KEY = 'apexcode.swarm.zoom';

/**
 * Snaps a Swarm pane zoom value to 2 decimal places and clamps it to `[0.7, 1.5]`.
 * Non-finite inputs fall back to `SWARM_ZOOM_DEFAULT` (`1`).
 */
export function clampSwarmZoom(value: number): number {
  if (!Number.isFinite(value)) return SWARM_ZOOM_DEFAULT;
  const snapped = Math.round(value * 100) / 100;
  return Math.min(SWARM_ZOOM_MAX, Math.max(SWARM_ZOOM_MIN, snapped));
}

/**
 * Steps a Swarm pane zoom value by `delta`, rounding cleanly to the nearest 10% step
 * without floating-point drift, and clamping to `[0.7, 1.5]`.
 */
export function stepSwarmZoom(current: number, delta: number): number {
  const base = Number.isFinite(current) ? current : SWARM_ZOOM_DEFAULT;
  if (!Number.isFinite(delta)) return clampSwarmZoom(base);
  const stepped = Math.round((base + delta) / SWARM_ZOOM_STEP) * SWARM_ZOOM_STEP;
  return clampSwarmZoom(stepped);
}

/**
 * Loads the persisted Swarm pane zoom factor from `storage` (or `globalThis.localStorage`),
 * falling back to `SWARM_ZOOM_DEFAULT` (`1`) when unavailable, invalid, or throwing.
 */
export function loadSwarmZoom(storage?: Pick<Storage, 'getItem'> | null): number {
  try {
    const store = storage === undefined ? globalThis.localStorage : storage;
    if (!store) return SWARM_ZOOM_DEFAULT;
    const raw = store.getItem(SWARM_ZOOM_STORAGE_KEY);
    if (raw === null || raw === '') return SWARM_ZOOM_DEFAULT;
    return clampSwarmZoom(Number.parseFloat(raw));
  } catch {
    return SWARM_ZOOM_DEFAULT;
  }
}

/**
 * Persists a clamped Swarm pane zoom factor to `storage` (or `globalThis.localStorage`),
 * silently ignoring missing storage or quota/security errors.
 */
export function saveSwarmZoom(zoom: number, storage?: Pick<Storage, 'setItem'> | null): void {
  try {
    const store = storage === undefined ? globalThis.localStorage : storage;
    if (!store) return;
    store.setItem(SWARM_ZOOM_STORAGE_KEY, String(clampSwarmZoom(zoom)));
  } catch {
    // Ignore storage quota/security errors.
  }
}
